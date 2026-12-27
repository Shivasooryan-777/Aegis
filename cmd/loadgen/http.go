package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxAnswerBytes = 2 << 20

// openCounter counts open connections and remembers the highest number.
type openCounter struct{ now, most atomic.Int64 }

func (c *openCounter) dial(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	n := c.now.Add(1)
	for {
		most := c.most.Load()
		if n <= most || c.most.CompareAndSwap(most, n) {
			return &countedConn{Conn: conn, counter: c}, nil
		}
	}
}

// countedConn is a connection that reports when it is closed. sync.Once makes
// sure that closing it twice counts once.
type countedConn struct {
	net.Conn
	once    sync.Once
	counter *openCounter
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.counter.now.Add(-1) })
	return c.Conn.Close()
}

// newTransport opens at most 50 connections, uses no system proxy and closes
// unused connections early, so none is reused while the other side closes it.
func newTransport(open *openCounter) *http.Transport {
	return &http.Transport{
		DialContext:         open.dial,
		Proxy:               nil,
		DisableCompression:  true,
		MaxConnsPerHost:     maxConnections,
		MaxIdleConns:        maxConnections,
		MaxIdleConnsPerHost: maxConnections,
		IdleConnTimeout:     10 * time.Second,
	}
}

// checkLocal makes sure that nothing is sent to another machine.
func checkLocal(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "" || u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("%q is not allowed: use http://127.0.0.1:<port>", address)
	}
	return nil
}

// httpSender sends attempts to one address.
func httpSender(t *http.Transport, address string) sender {
	return func(ctx context.Context, q Request, retry int) reply {
		var sent atomic.Bool
		trace := &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				sent.Store(true)
			}
		}}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost,
			address+"/v1/chat/completions", bytes.NewReader(q.Body))
		if err != nil {
			return reply{}
		}
		req.GetBody = nil // without this Go cannot resend the request by itself
		req.Header = headers(q, retry)
		res, err := t.RoundTrip(req) // does not follow redirects
		if err != nil {
			return reply{Sent: sent.Load()}
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, maxAnswerBytes))
		if err != nil {
			return reply{Sent: sent.Load()}
		}
		got := reply{Status: res.StatusCode, Sent: sent.Load(), NoRetry: res.Header.Get("X-Should-Retry") == "false"}
		if n, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && n > 0 {
			got.RetryAfter = time.Duration(n) * time.Second
		}
		if res.StatusCode >= 300 {
			got.Reason = reasonIn(data)
		}
		return got
	}
}

// headers are the same whether or not AEGIS is in the way.
func headers(q Request, retry int) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-Aegis-Tenant", q.Tenant)
	h.Set("X-Aegis-Priority", q.Priority)
	h.Set("X-Stainless-Retry-Count", strconv.Itoa(retry))
	h.Set("X-Mock-Kind", q.Kind)
	h.Set("X-Mock-Request-Id", q.ID)
	h.Set("X-Mock-Attempt", strconv.Itoa(retry+1))
	h.Set("X-Mock-Answer-Tokens", strconv.Itoa(q.Output))
	if q.RunID != "" {
		h.Set("X-Aegis-Run-Id", q.RunID)
		h.Set("X-Mock-Run-Id", q.RunID)
	}
	return h
}

func reasonIn(data []byte) string {
	var in struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &in) != nil || in.Error.Code == "" || len(in.Error.Code) > 40 {
		return "unknown"
	}
	return in.Error.Code
}

// Totals and Records are the parts of the provider's answers used here.
type Totals struct {
	Valid        bool     `json:"valid"`
	Problems     []string `json:"problems"`
	Seed         uint64   `json:"seed"`
	StartedNanos int64    `json:"started_ns"`
	InProgress   int      `json:"in_progress"`
	MostAtOnce   int      `json:"most_in_progress"`
	SafetyHits   int      `json:"safety_cap_hits"`
	Dropped      int      `json:"records_dropped"`
	All          struct {
		Arrivals  int `json:"arrivals"`
		Originals int `json:"originals"`
		Repeats   int `json:"repeats"`
	} `json:"all"`
	ByOutcome map[string]int `json:"by_outcome"`
}

type Record struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	Attempt   int    `json:"attempt"`        // as the provider counted
	Sender    string `json:"sender_attempt"` // as this program numbered it
	Accepted  int    `json:"accepted"`
	Start     int64  `json:"start_ns"`
	Stop      int64  `json:"stop_ns"`
	Outcome   string `json:"outcome"`
	Status    int    `json:"status"`
	Charged   int    `json:"tokens_charged"`
}

// provider talks to the simulated provider's control addresses.
type provider struct {
	address string
	client  *http.Client
}

func newProviderClient(address string) provider {
	return provider{address: address, client: &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}}
}

func (p provider) ask(ctx context.Context, method, path string, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, p.address+path, nil)
	if err != nil {
		return err
	}
	res, err := p.client.Do(req)
	if err != nil {
		return errors.New("the simulated provider does not answer on " + p.address)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the simulated provider answered %d to %s", res.StatusCode, path)
	}
	return json.NewDecoder(res.Body).Decode(into)
}

// checkSettings compares the running provider with the scenario.
func (p provider) checkSettings(ctx context.Context, want map[string]string) (map[string]string, error) {
	var got map[string]string
	if err := p.ask(ctx, http.MethodGet, "/mock/config", &got); err != nil {
		return nil, err
	}
	perRun := map[string]bool{"port": true, "seed": true, "time-limit": true}
	var wrong []string
	for name, value := range got {
		if !perRun[name] && want[name] != value {
			wrong = append(wrong, fmt.Sprintf("%s is %s, the scenario says %q", name, value, want[name]))
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			wrong = append(wrong, name+" is not a setting of the provider")
		}
	}
	if len(wrong) > 0 {
		sort.Strings(wrong)
		return nil, errors.New("the provider's settings do not match the scenario: " + strings.Join(wrong, "; "))
	}
	return got, nil
}

// settle waits until the provider has finished with every request.
func (p provider) settle(ctx context.Context, wait time.Duration) (Totals, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		var t Totals
		if err := p.ask(ctx, http.MethodGet, "/mock/totals", &t); err != nil {
			return t, err
		}
		if t.InProgress == 0 {
			return t, nil
		}
		select {
		case <-ctx.Done():
			return t, nil // the caller sees that requests are still running
		case <-time.After(50 * time.Millisecond):
		}
	}
}

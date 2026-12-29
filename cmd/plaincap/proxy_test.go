package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const patience = 10 * time.Second // for a slow machine; nothing here should take that long

// Windows turns connections away if hundreds are opened at the same instant. The
// real load has at most 50.
var client = &http.Client{Transport: &http.Transport{MaxConnsPerHost: 100, MaxIdleConnsPerHost: 100}}

// logBuffer can be written and read at the same time.
type logBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// setup is the plain cap in front of a provider that a test plays.
type setup struct {
	url  string
	line *line
	log  *logBuffer
}

func start(t *testing.T, chatFirst bool, longest time.Duration, provider http.HandlerFunc) *setup {
	t.Helper()
	behind := httptest.NewServer(provider)
	t.Cleanup(behind.Close)
	s := &setup{line: newLine(places, mostWaiting, chatFirst), log: &logBuffer{}}
	front := httptest.NewServer(newProxy(behind.URL, s.line, longest, slog.New(slog.NewJSONHandler(s.log, nil))))
	t.Cleanup(front.Close)
	s.url = front.URL
	return s
}

// ask sends one request. The headers come in pairs. A client that leaves gets
// the status 0.
func (s *setup) ask(ctx context.Context, body string, headers ...string) (status int, header http.Header, answer string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/v1/chat/completions?a=b", strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, ""
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(data)
}

type logged struct {
	Msg      string `json:"msg"`
	Reason   string `json:"reason"`
	Status   int    `json:"status"`
	Wait     *int   `json:"wait_for_place_ms"`
	Tenant   string `json:"tenant"`
	RunID    string `json:"run_id"`
	Call     string `json:"provider_call"`
	Provider int    `json:"provider_status"`
	Tries    int    `json:"tries"`
}

// lines waits until n requests are in the log.
func (s *setup) lines(t *testing.T, n int) []logged {
	t.Helper()
	var list []logged
	until(t, fmt.Sprintf("%d lines in the log", n), func() bool {
		list = nil
		for lines := bufio.NewScanner(strings.NewReader(s.log.String())); lines.Scan(); {
			var l logged
			if json.Unmarshal(lines.Bytes(), &l) == nil {
				list = append(list, l)
			}
		}
		return len(list) >= n
	})
	return list
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited too long for: %s", what)
		}
	}
}

func (s *setup) waiting(n int) func() bool {
	return func() bool {
		s.line.mu.Lock()
		defer s.line.mu.Unlock()
		return len(s.line.first)+len(s.line.rest) == n
	}
}

// Whatever the provider answers reaches the app as it is, after one call.
func TestAnswersPassUnchanged(t *testing.T) {
	for _, tt := range []struct {
		status     int
		retryAfter string
		body       string
	}{
		{200, "", `{"choices":[]}`},
		{429, "7", `{"error":{"code":"rate_limited"}}`},
		{500, "", `{"error":{"code":"failed"}}`},
		{503, "2", "not even JSON"},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			var calls atomic.Int64
			var got string
			var gotHeader http.Header
			s := start(t, false, patience, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				data, _ := io.ReadAll(r.Body)
				got, gotHeader = r.URL.String()+" "+string(data), r.Header
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.Header().Set("X-Of-The-Provider", "yes")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			status, header, body := s.ask(t.Context(), `{"model":"m"}`, "Authorization", "Bearer k", "X-Mock-Kind", "chat", "Keep-Alive", "5")
			if status != tt.status || body != tt.body || header.Get("Retry-After") != tt.retryAfter || header.Get("X-Of-The-Provider") != "yes" {
				t.Errorf("the app got %d %q %v", status, body, header)
			}
			if got != `/v1/chat/completions?a=b {"model":"m"}` || gotHeader.Get("Authorization") != "Bearer k" || gotHeader.Get("X-Mock-Kind") != "chat" || gotHeader.Get("Keep-Alive") != "" {
				t.Errorf("the provider got %s %v", got, gotHeader)
			}
			l := s.lines(t, 1)[0]
			if calls.Load() != 1 || l.Reason != "forwarded" || l.Status != tt.status || l.Provider != tt.status || l.Call != "finished" || l.Tries != 1 || l.Wait == nil {
				t.Errorf("%d calls, log %+v", calls.Load(), l)
			}
			s.line.expectEmpty(t, places)
		})
	}
}

// slow is a provider that answers when it is told to. It writes down the bodies
// in the order in which they came.
type slow struct {
	mu   sync.Mutex
	came []string
	gone atomic.Int64 // calls that were cancelled
	let  chan struct{}
}

func newSlow() *slow { return &slow{let: make(chan struct{})} }

func (p *slow) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.came = append(p.came, string(body))
	p.mu.Unlock()
	select {
	case <-p.let:
	case <-r.Context().Done():
		p.gone.Add(1)
	}
}

func (p *slow) seen() []string { p.mu.Lock(); defer p.mu.Unlock(); return slices.Clone(p.came) }

func (p *slow) calls(n int) func() bool { return func() bool { return len(p.seen()) == n } }

// The label decides, also over HTTP: 7 calls run, the others stand in line.
func TestTheLineOverHTTP(t *testing.T) {
	for _, tt := range []struct {
		chatFirst bool
		want      []string
	}{
		{false, []string{"batch", "agent", "chat", "no label", "unknown label"}},
		{true, []string{"chat", "no label", "batch", "agent", "unknown label"}},
	} {
		t.Run(fmt.Sprintf("chat first %v", tt.chatFirst), func(t *testing.T) {
			p := newSlow()
			s := start(t, tt.chatFirst, patience, p.serve)
			var all sync.WaitGroup
			for i := range places {
				all.Go(func() { s.ask(t.Context(), "running") })
				until(t, "a call", p.calls(i+1))
			}
			for i, one := range [][2]string{{"batch", "batch"}, {"agent", "agent"}, {"chat", "interactive"}, {"no label", ""}, {"unknown label", "Interactive"}} {
				all.Go(func() {
					if one[1] == "" {
						s.ask(t.Context(), one[0])
						return
					}
					s.ask(t.Context(), one[0], "X-Aegis-Priority", one[1])
				})
				until(t, one[0]+" standing in line", s.waiting(i+1))
			}
			if n := len(p.seen()); n != places {
				t.Errorf("%d calls run at once", n)
			}
			for i := range tt.want {
				p.let <- struct{}{} // one call ends, so one more may begin
				until(t, "the next call", p.calls(places+i+1))
			}
			close(p.let)
			all.Wait()
			if got := p.seen()[places:]; !slices.Equal(got, tt.want) {
				t.Errorf("the order was %v, want %v", got, tt.want)
			}
			s.line.expectEmpty(t, places)
		})
	}
}

func TestClientsThatLeave(t *testing.T) {
	p := newSlow()
	s := start(t, false, patience, p.serve)
	var all sync.WaitGroup
	for i := range places - 1 {
		all.Go(func() { s.ask(t.Context(), "stays") })
		until(t, "a call", p.calls(i+1))
	}
	during, leaveCall := context.WithCancel(t.Context())
	all.Go(func() { s.ask(during, "leaves during its call", "X-Aegis-Tenant", "during") })
	until(t, "the seventh call", p.calls(places))
	inLine, leaveLine := context.WithCancel(t.Context())
	all.Go(func() { s.ask(inLine, "leaves in line", "X-Aegis-Tenant", "in line") })
	until(t, "one in line", s.waiting(1))
	all.Go(func() { s.ask(t.Context(), "next") })
	until(t, "two in line", s.waiting(2))

	leaveLine()
	if l := s.lines(t, 1)[0]; l.Tenant != "in line" || l.Reason != "client_left" || l.Tries != 0 || l.Call != "" {
		t.Errorf("left in line: %+v", l)
	}
	began := time.Now()
	leaveCall()
	until(t, "the provider's call to be cancelled", func() bool { return p.gone.Load() == 1 })
	if took := time.Since(began); took > time.Second {
		t.Errorf("the provider went on for %v", took)
	}
	if l := s.lines(t, 2)[1]; l.Tenant != "during" || l.Reason != "client_left" || l.Tries != 1 || l.Call != "cancelled" {
		t.Errorf("left during its call: %+v", l)
	}
	until(t, "the next one to take the place", p.calls(places+1))
	close(p.let)
	all.Wait()
	if came := p.seen(); slices.Contains(came, "leaves in line") || came[places] != "next" {
		t.Errorf("the provider got %v", came)
	}
	s.line.expectEmpty(t, places)
}

// When something goes wrong the app gets a plain error, and the place is free
// again.
func TestWhatGoesWrong(t *testing.T) {
	const small = "{}"
	for _, tt := range []struct {
		name     string
		provider http.HandlerFunc
		body     string
		status   int
		reason   string
		call     string
	}{
		{"too slow", func(w http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body); <-r.Context().Done() }, small, 504, "provider_timeout", "timed_out"},
		{"drops the connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, small, 502, "provider_unreachable", "failed"},
		{"answer too large", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, mostAnswer+1)) }, small, 502, "provider_answer_too_large", "answer_too_large"},
		{"largest answer", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, mostAnswer)) }, small, 200, "forwarded", "finished"},
		{"request too large", func(http.ResponseWriter, *http.Request) { t.Error("it reached the provider") }, strings.Repeat("x", mostBody+1), 413, "too_large", ""},
		{"largest request", func(_ http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body) }, strings.Repeat("x", mostBody), 200, "forwarded", "finished"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			longest := patience
			if tt.status == 504 {
				longest = 50 * time.Millisecond
			}
			s := start(t, false, longest, tt.provider)
			status, _, body := s.ask(t.Context(), tt.body)
			if status != tt.status || (status != 200 && !strings.Contains(body, `"code":"`+tt.reason+`"`)) {
				t.Errorf("the app got %d %.200q", status, body)
			}
			if l := s.lines(t, 1)[0]; l.Reason != tt.reason || l.Status != tt.status || l.Call != tt.call {
				t.Errorf("log %+v", l)
			}
			s.line.expectEmpty(t, places)
		})
	}
	t.Run("nobody there", func(t *testing.T) {
		gone := httptest.NewServer(nil)
		gone.Close()
		l := newLine(places, mostWaiting, false)
		front := httptest.NewServer(newProxy(gone.URL, l, patience, slog.New(slog.DiscardHandler)))
		defer front.Close()
		if status, _, _ := (&setup{url: front.URL}).ask(t.Context(), small); status != 502 {
			t.Errorf("the app got %d", status)
		}
		l.expectEmpty(t, places)
	})
	t.Run("full line", func(t *testing.T) {
		p := newSlow()
		s := start(t, false, patience, p.serve)
		s.line.free, s.line.room = 0, 0 // nothing has been sent yet, so no lock is needed
		if status, _, body := s.ask(t.Context(), small); status != 503 || !strings.Contains(body, "queue_full") {
			t.Errorf("the app got %d %s", status, body)
		}
	})
	t.Run("another path", func(t *testing.T) {
		s := start(t, false, patience, func(http.ResponseWriter, *http.Request) { t.Error("it reached the provider") })
		res, err := http.Get(s.url + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		if res.Body.Close(); res.StatusCode != 404 {
			t.Errorf("got %d", res.StatusCode)
		}
	})
}

func TestNoSecretsInTheLog(t *testing.T) {
	s := start(t, true, patience, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "SECRET-answer") })
	s.ask(t.Context(), "SECRET-prompt", "Authorization", "Bearer SECRET-key", "X-Api-Key", "SECRET-key", "X-Aegis-Tenant", "chat", "X-Aegis-Run-Id", "run-1")
	if l := s.lines(t, 1)[0]; l.Tenant != "chat" || l.RunID != "run-1" || strings.Contains(s.log.String(), "SECRET") {
		t.Errorf("the log says %s", s.log)
	}
}

// Everything stays on this machine.
func TestOnlyLocal(t *testing.T) {
	if !strings.HasPrefix(address, "127.0.0.1:") || !strings.HasPrefix(provider, "http://127.0.0.1:") {
		t.Errorf("it listens on %s and calls %s", address, provider)
	}
}

// 300 requests over 100 real connections, a quarter with a client that leaves.
func TestManyOverHTTP(t *testing.T) {
	for _, chatFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("chat first %v", chatFirst), func(t *testing.T) {
			var now, most, calls atomic.Int64
			s := start(t, chatFirst, patience, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				n := now.Add(1)
				calls.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(2 * time.Millisecond)
				now.Add(-1) // before the answer, because the place is free after it
				// Not an empty answer: after one, Go can end the next request on
				// the same connection when the client before it leaves. The
				// simulated provider never sends one.
				_, _ = io.WriteString(w, "{}")
			})
			const requests = 300
			var all sync.WaitGroup
			for i := range requests {
				all.Go(func() {
					ctx := t.Context()
					if i%4 == 0 {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, time.Duration(i)*time.Millisecond/4)
						defer cancel()
					}
					status, _, _ := s.ask(ctx, "{}", "X-Aegis-Priority", []string{"interactive", "agent", "batch"}[i%3])
					if i%4 != 0 && status != 200 {
						t.Errorf("request %d got %d", i, status)
					}
				})
			}
			all.Wait()
			until(t, "every place to be free", func() bool {
				s.line.mu.Lock()
				defer s.line.mu.Unlock()
				return s.line.free == places
			})
			// After a cancelled call the provider may notice a moment later that
			// it has ended, so it can count more than 7 for that moment.
			t.Logf("%d calls, at most %d at once", calls.Load(), most.Load())
			if calls.Load() < requests*3/4 {
				t.Errorf("%d calls", calls.Load())
			}
		})
	}
}

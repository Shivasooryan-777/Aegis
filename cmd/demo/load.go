package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const mostRetries = 2 // as the OpenAI SDK does by default

// numbers is what one half of the demo showed.
type numbers struct {
	chatPlanned  int
	chatSeconds  []float64 // for each answered chat request
	batchDone    int       // while traffic was being sent
	lateAgent    int       // the stuck agent's calls after 5 identical ones
	atProvider   int       // calls that reached the provider, retries included
	attemptsSent int
}

// reply is what one attempt got back. Its status is 0 if there was no answer.
type reply struct {
	status     int
	retryAfter time.Duration
	final      bool // the answer said that trying again is useless
}

// load sends the traffic of one half.
type load struct {
	o    options
	send func(ctx context.Context, q request, retry int) reply // replaced in tests
	stop context.CancelCauseFunc

	mu sync.Mutex // whoever holds this lock may change the numbers
	n  numbers
}

var errLimit = errors.New("the demo reached its limit of requests and stopped")

// sendHalf clears the simulated provider, sends the traffic to a port and asks
// the provider what arrived.
func sendHalf(ctx context.Context, o options, port int) (numbers, error) {
	provider := address(o.providerPort)
	if err := call(ctx, http.MethodPost, provider+"/mock/reset?seed="+strconv.Itoa(seed), &struct{}{}); err != nil {
		return numbers{}, err
	}
	transport := &http.Transport{Proxy: nil, DisableCompression: true, MaxIdleConnsPerHost: chatConnections + batchWorkers + 1}
	defer transport.CloseIdleConnections()
	l := &load{o: o, send: httpSender(transport, address(port)+"/v1/chat/completions")}
	if err := l.run(ctx); err != nil {
		return numbers{}, err
	}
	err := l.askProvider(ctx, provider)
	return l.n, err
}

// run sends everything and returns when the last request has ended.
func (l *load) run(parent context.Context) error {
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	l.stop = stop
	// Batch and the agent stop when the time for sending is over. Chat users get
	// a little longer, so that the last ones are not counted as unanswered.
	sending, done := context.WithTimeout(ctx, l.o.send)
	defer done()
	chat, chatDone := context.WithTimeout(ctx, l.o.chatEnd)
	defer chatDone()

	// A WaitGroup counts goroutines, so we know when all have ended.
	var all sync.WaitGroup
	all.Go(func() { l.chat(chat, &all) })
	for worker := range batchWorkers {
		all.Go(func() { l.batch(sending, worker) })
	}
	all.Go(func() { l.agent(sending) })
	all.Wait()
	return context.Cause(ctx)
}

// chat starts each user at the planned moment, however slow the answers are.
// The clock of a user who has to wait for a free connection is running too.
func (l *load) chat(ctx context.Context, all *sync.WaitGroup) {
	plan, began := chatPlan(l.o.send), time.Now()
	l.change(func(n *numbers) { n.chatPlanned = len(plan) })
	// A channel with room for 12 items works like 12 chairs: who finds no free
	// one waits.
	connections := make(chan struct{}, chatConnections)
	for _, q := range plan {
		if !sleep(ctx, time.Until(began.Add(q.due))) {
			return
		}
		all.Go(func() {
			select {
			case connections <- struct{}{}:
				defer func() { <-connections }()
			case <-ctx.Done():
				return
			}
			if answered, _ := l.ask(ctx, q); answered {
				took := time.Since(began.Add(q.due)).Seconds()
				l.change(func(n *numbers) { n.chatSeconds = append(n.chatSeconds, took) })
			}
		})
	}
}

// batch is one worker that always has more to do. An item that fails for good
// is left behind.
func (l *load) batch(ctx context.Context, worker int) {
	for n := 1; ctx.Err() == nil; n++ {
		answered, final := l.ask(ctx, batchItem(worker, n))
		if answered {
			l.change(func(n *numbers) { n.batchDone++ })
		} else if final {
			sleep(ctx, time.Second) // so that refusals cannot turn into a fast loop
		}
	}
}

// agent repeats its tool call until it is told that trying again is useless.
func (l *load) agent(ctx context.Context) {
	for turn, try := 1, 1; ctx.Err() == nil; try++ {
		answered, final := l.ask(ctx, agentTurn(turn, try))
		switch {
		case final:
			return
		case answered:
			turn, try = turn+1, 0
			sleep(ctx, agentPause)
		default:
			sleep(ctx, agentRetryPause)
		}
	}
}

// ask sends a request and repeats it up to 2 times, as the OpenAI SDK does. It
// waits as long as the answer says.
func (l *load) ask(ctx context.Context, q request) (answered, final bool) {
	for retry := 0; ; retry++ {
		if ctx.Err() != nil || !l.mayTry() {
			return false, false
		}
		got := l.send(ctx, q, retry)
		switch {
		case got.status == http.StatusOK:
			return true, false
		case got.final || (got.status >= 400 && got.status < 500 && got.status != http.StatusTooManyRequests):
			return false, true
		case retry == mostRetries:
			return false, false
		}
		sleep(ctx, max(got.retryAfter, 500*time.Millisecond<<retry))
	}
}

// mayTry counts an attempt and stops the whole half at the limit.
func (l *load) mayTry() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n.attemptsSent >= l.o.limit {
		l.stop(errLimit)
		return false
	}
	l.n.attemptsSent++
	return true
}

func (l *load) change(do func(*numbers)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	do(&l.n)
}

// askProvider waits until the provider is done and reads what arrived there.
func (l *load) askProvider(ctx context.Context, provider string) error {
	var totals struct {
		Valid      bool     `json:"valid"`
		Problems   []string `json:"problems"`
		InProgress int      `json:"in_progress"`
		All        struct {
			Arrivals int `json:"arrivals"`
		} `json:"all"`
		ByKind map[string]struct {
			Arrivals int `json:"arrivals"`
		} `json:"by_kind"`
	}
	for range 100 {
		if err := getJSON(ctx, provider+"/mock/totals", &totals); err != nil {
			return err
		}
		if totals.InProgress == 0 {
			break
		}
		if !sleep(ctx, 50*time.Millisecond) {
			return context.Cause(ctx)
		}
	}
	if !totals.Valid {
		return fmt.Errorf("the simulated provider reached a safety limit: %q", totals.Problems)
	}
	l.n.atProvider, l.n.lateAgent = totals.All.Arrivals, totals.ByKind[kindAgentLate].Arrivals
	return nil
}

// httpSender sends attempts to one address. The headers are the same without
// and with AEGIS; the provider ignores those for AEGIS.
func httpSender(transport *http.Transport, url string) func(context.Context, request, int) reply {
	return func(ctx context.Context, q request, retry int) reply {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(q.body))
		if err != nil {
			return reply{}
		}
		for name, value := range map[string]string{
			"Content-Type":            "application/json",
			"X-Aegis-Priority":        q.priority,
			"X-Aegis-Run-Id":          q.runID,
			"X-Stainless-Retry-Count": strconv.Itoa(retry), // the OpenAI SDK sends this one
			"X-Mock-Kind":             q.kind,
			"X-Mock-Request-Id":       q.id,
			"X-Mock-Answer-Tokens":    strconv.Itoa(q.answer),
		} {
			if value != "" {
				req.Header.Set(name, value)
			}
		}
		res, err := transport.RoundTrip(req)
		if err != nil {
			return reply{}
		}
		defer res.Body.Close()
		if _, err := io.Copy(io.Discard, res.Body); err != nil { // the answer counts when all of it is here
			return reply{}
		}
		got := reply{status: res.StatusCode, final: res.Header.Get("X-Should-Retry") == "false"}
		if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 {
			got.retryAfter = time.Duration(min(seconds, 60)) * time.Second
		}
		return got
	}
}

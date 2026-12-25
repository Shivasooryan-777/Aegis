package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"
)

// How a request ended, after its retries.
const (
	endAnswered   = "answered"
	endRefused    = "refused" // 429, 503 or 504
	endFailed     = "failed"
	endLeft       = "left"       // the client chose to leave
	endUnfinished = "unfinished" // cut off when the run ended
)

// reply is what one attempt got back.
type reply struct {
	Status     int           // 0 if there was no answer
	RetryAfter time.Duration // 0 if the answer did not say
	NoRetry    bool          // x-should-retry: false
	Reason     string        // the machine-readable reason of a refusal
	Sent       bool          // the whole request left this program
}

// sender makes one attempt. Tests replace it.
type sender func(ctx context.Context, q Request, retry int) reply

// ending is the final result of one request.
type ending struct {
	how     string
	status  int
	noRetry bool
	tries   int
	reasons []string // of every refusal on the way
}

// runner sends the traffic of one run. now is a clock in nanoseconds and zero
// is the moment the run began on that clock.
type runner struct {
	s     Scenario
	seed  uint64
	send  sender
	now   func() int64
	zero  int64
	limit int // attempts
	slots chan struct{}
	stop  context.CancelCauseFunc

	mu       sync.Mutex // guards everything below
	attempts int
	sent     int
	reasons  map[string]int
	byKind   map[string]map[string]int // kind of traffic, then the reason of a refusal
	chat     []ChatResult
	turns    map[string]turnTry        // by agent request ID
	ends     map[string]map[string]int // kind of traffic, then how requests ended
	busy     int
	mostBusy int
	agentEnd map[string]string
	lag      float64 // the latest that a chat request was started
	left     []leave
}

// turnTry says which turn of an agent a request was, and which try at it.
type turnTry struct{ turn, try int }

// ChatResult is one chat request in the result file.
type ChatResult struct {
	ID        string  `json:"id"`
	Scheduled float64 `json:"scheduled_s"`
	Seconds   float64 `json:"seconds"` // from its scheduled time to its end
	End       string  `json:"end"`
	Status    int     `json:"status"`
	Attempts  int     `json:"attempts"`
	NoMax     bool    `json:"no_max_tokens"`
	// Why its attempts were refused, also if a later one was answered.
	Reasons []string `json:"refusal_reasons,omitempty"`
}

var (
	errRunOver    = errors.New("the run is over")
	errAttemptCap = errors.New("the cap on attempts was reached")
	errLeft       = errors.New("the client left")
)

func newRunner(s Scenario, seed uint64, send sender, now func() int64, zero int64) *runner {
	return &runner{s: s, seed: seed, send: send, now: now, zero: zero, limit: maxAttempts,
		slots: make(chan struct{}, maxConnections), reasons: map[string]int{}, byKind: map[string]map[string]int{}, turns: map[string]turnTry{}, ends: map[string]map[string]int{}, agentEnd: map[string]string{}}
}

func (r *runner) at() float64 { return float64(r.now()-r.zero) / 1e9 }

// run sends everything and returns when the last request has ended. The error
// says why it stopped early, if it did.
func (r *runner) run(parent context.Context, chatOnly bool) error {
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	r.stop = stop
	// The hard stop. Every request in this run hears it through ctx.
	end := time.AfterFunc(toDuration(r.s.Length-r.at()), func() { stop(errRunOver) })
	defer end.Stop()

	// A WaitGroup counts running goroutines, so we know when all have ended.
	var wg sync.WaitGroup
	wg.Go(func() { r.runChat(ctx, &wg) })
	if !chatOnly {
		for w := range r.s.Batch.Workers {
			wg.Go(func() { r.runBatch(ctx, w) })
		}
		for _, a := range r.s.Agents {
			state := &agentState{}
			for range a.AtOnce {
				wg.Go(func() { r.runAgent(ctx, a, state) })
			}
		}
	}
	wg.Wait()
	if parent.Err() != nil {
		return errors.New("stopped by hand")
	}
	if errors.Is(context.Cause(ctx), errAttemptCap) {
		return errAttemptCap
	}
	return nil
}

// runChat starts each chat request at its scheduled time. If all of chat's
// connections are busy the request waits, and its clock is already running.
func (r *runner) runChat(ctx context.Context, wg *sync.WaitGroup) {
	free := make(chan struct{}, r.s.Chat.Connections)
	for _, q := range chatPlan(r.s, r.seed) {
		if !r.sleepUntil(ctx, q.At) {
			r.recordChat(q, ending{how: endUnfinished})
			continue // keep going, so that every planned request is reported
		}
		r.mu.Lock()
		r.lag = max(r.lag, r.at()-q.At)
		r.mu.Unlock()
		wg.Go(func() {
			own, leave := r.untilLeaving(ctx, q, q.At)
			defer leave()
			select {
			case free <- struct{}{}:
				e := r.do(own, q)
				<-free
				r.recordChat(q, e)
			case <-own.Done():
				r.recordChat(q, ending{how: howStopped(own)})
			}
		})
	}
}

func (r *runner) recordChat(q Request, e ending) {
	took := max(0, r.at()-q.At)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.countEnd(q.Kind, e.how)
	r.chat = append(r.chat, ChatResult{ID: q.ID, Scheduled: q.At, Seconds: took, End: e.how, Status: e.status, Attempts: e.tries, NoMax: q.MaxTokens == 0, Reasons: e.reasons})
}

func (r *runner) runBatch(ctx context.Context, worker int) {
	for n := 1; ctx.Err() == nil && r.at() < r.s.StopSending; n++ {
		q := batchItem(r.s, r.seed, worker, n)
		own, leave := r.untilLeaving(ctx, q, r.at())
		e := r.do(own, q)
		leave()
		r.recordEnd(q.Kind, e.how)
		if (e.how == endRefused || e.how == endFailed) && r.s.Batch.Pause > 0 {
			r.sleep(ctx, r.s.Batch.Pause)
		}
	}
}

// agentState is shared by the connections of one agent run.
type agentState struct {
	mu    sync.Mutex
	turn  int
	ended bool
}

func (st *agentState) next(limit int) (int, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.ended || st.turn >= limit {
		return 0, false
	}
	st.turn++
	return st.turn, true
}

func (st *agentState) over() bool { st.mu.Lock(); defer st.mu.Unlock(); return st.ended }

func (st *agentState) finish() { st.mu.Lock(); st.ended = true; st.mu.Unlock() }

func (r *runner) runAgent(ctx context.Context, a Agent, st *agentState) {
	active := func() bool { return ctx.Err() == nil && r.at() < r.s.StopSending && !st.over() }
	for active() {
		turn, more := st.next(a.MaxTurns)
		if !more {
			return
		}
		for try := 1; active(); try++ {
			q := agentTurn(a, r.seed, turn, try)
			r.mu.Lock()
			r.turns[q.ID] = turnTry{turn, try}
			r.mu.Unlock()
			e := r.do(ctx, q)
			r.recordEnd(q.Kind, e.how)
			if e.how == endAnswered {
				r.sleep(ctx, a.Pause)
				break
			}
			if e.noRetry { // told not to try again: the run is over
				st.finish()
				r.mu.Lock()
				r.agentEnd[a.Name] = fmt.Sprintf("told not to retry at turn %d", turn)
				r.mu.Unlock()
				return
			}
			r.sleep(ctx, a.Wait)
		}
	}
}

// do sends a request and its retries.
func (r *runner) do(ctx context.Context, q Request) ending {
	var reasons []string
	for retry := 0; ; retry++ {
		if ctx.Err() != nil {
			return r.stopped(ctx, q, ending{tries: retry, reasons: reasons}, false)
		}
		if !r.countAttempt() {
			return ending{how: endUnfinished, tries: retry, reasons: reasons}
		}
		r.slots <- struct{}{} // at most 50 at once, whatever the scenario says
		r.changeBusy(1)
		got := r.send(ctx, q, retry)
		r.changeBusy(-1)
		<-r.slots
		r.countReply(q.Kind, got)
		if got.Reason != "" {
			reasons = append(reasons, got.Reason)
		}
		e := ending{status: got.Status, noRetry: got.NoRetry, tries: retry + 1, reasons: reasons}
		switch {
		case got.Status >= 200 && got.Status < 300:
			e.how = endAnswered
			return e
		case ctx.Err() != nil:
			return r.stopped(ctx, q, ending{tries: retry + 1, reasons: reasons}, true)
		case got.Status == 429 || got.Status == 503 || got.Status == 504:
			e.how = endRefused
		default:
			e.how = endFailed
		}
		if got.NoRetry || !worthRetrying(got.Status) {
			e.noRetry = true
			return e
		}
		if retry >= r.s.Retry.Max {
			return e
		}
		r.sleep(ctx, r.wait(q.ID, retry, got.RetryAfter))
	}
}

// stopped ends a request whose client left, or that the end of the run cut off.
func (r *runner) stopped(ctx context.Context, q Request, e ending, waiting bool) ending {
	e.how = howStopped(ctx)
	if due, ok := ctx.Deadline(); ok && e.how == endLeft {
		r.noteLeaving(q, due, waiting)
	}
	return e
}

// worthRetrying follows the OpenAI SDK. A status of 0 is a dropped connection.
func worthRetrying(status int) bool {
	return status == 0 || status == http.StatusRequestTimeout || status == http.StatusConflict ||
		status == http.StatusTooManyRequests || status >= 500
}

// wait is how long to wait before a retry, in seconds: what the answer said, or
// a wait that doubles each time with a random part taken off. The random part
// depends on the request, so it is the same in every run.
func (r *runner) wait(id string, retry int, retryAfter time.Duration) float64 {
	if retryAfter > 0 {
		return retryAfter.Seconds()
	}
	w := min(r.s.Retry.FirstWait*math.Pow(2, float64(retry)), r.s.Retry.LongestWait)
	return w * (1 - r.s.Retry.Jitter*stream(r.seed, fmt.Sprintf("wait %s %d", id, retry)).Float64())
}

func (r *runner) recordEnd(kind, how string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.countEnd(kind, how)
}

// countEnd needs the lock.
func (r *runner) countEnd(kind, how string) {
	if r.ends[kind] == nil {
		r.ends[kind] = map[string]int{}
	}
	r.ends[kind][how]++
}

func (r *runner) changeBusy(by int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy += by
	r.mostBusy = max(r.mostBusy, r.busy)
}

func (r *runner) countAttempt() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attempts >= r.limit {
		r.stop(errAttemptCap)
		return false
	}
	r.attempts++
	return true
}

func (r *runner) countReply(kind string, got reply) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if got.Sent {
		r.sent++
	}
	if got.Reason != "" {
		r.reasons[got.Reason]++
		if r.byKind[kind] == nil {
			r.byKind[kind] = map[string]int{}
		}
		r.byKind[kind][got.Reason]++
	}
}

// untilLeaving gives a request its own stop signal if its client will leave.
func (r *runner) untilLeaving(ctx context.Context, q Request, from float64) (context.Context, context.CancelFunc) {
	if q.LeaveIn <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, toDuration(from+q.LeaveIn-r.at()), errLeft)
}

func howStopped(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), errLeft) {
		return endLeft
	}
	return endUnfinished
}

func toDuration(seconds float64) time.Duration { return time.Duration(seconds * 1e9) }

func (r *runner) sleepUntil(ctx context.Context, at float64) bool { return r.sleep(ctx, at-r.at()) }

// sleep waits, and reports false if the run stopped meanwhile.
func (r *runner) sleep(ctx context.Context, seconds float64) bool {
	if seconds <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(toDuration(seconds))
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

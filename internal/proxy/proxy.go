// Package proxy receives requests from apps and passes them to the provider.
//
// Requests wait in a bounded queue for their turn, by priority and tenant, and
// for enough tokens. Agent runs have a budget, and agents that repeat themselves
// are stopped. A failed call can be tried once more, repeats are limited, and a
// circuit breaker, off by default, can hold calls back while the provider is failing.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/metrics"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
	"github.com/Shivasooryan-777/Aegis/internal/runguard"
	"github.com/Shivasooryan-777/Aegis/internal/scheduler"
)

const (
	bodyTimeout  = 30 * time.Second // for reading a request from the app
	replyTimeout = 10 * time.Second // for writing a reply to the app
)

// Server handles the app's requests.
type Server struct {
	cfg       config.Config
	log       *slog.Logger
	target    *url.URL
	transport *http.Transport
	sender    http.RoundTripper // the transport, unless a test replaces it
	queue     *scheduler.Scheduler
	budget    *budget.Budget // the queue uses it, under the queue's lock
	runs      *runguard.Guard
	repeats   *retry.Allowance
	unsent    *retry.Unsent
	prints    *fingerprinter
	random    func() float64 // from 0 up to 1, for the wait before a second try
	between   atomic.Int64   // requests between their two tries
	stopping  chan struct{}  // closed when waiting has to end
	stopOnce  sync.Once
	replyTime time.Duration
	calls     context.Context // cancelled when AEGIS stops
	atOnce    atomic.Int64
	pages     *metrics.Pages       // /metrics and the page for people
	count     func(metrics.Record) // adds one request to the counters
	uncounted atomic.Int64         // requests for which that crashed
}

// New prepares a Server. Cancelling calls ends every provider call.
func New(calls context.Context, cfg config.Config, log *slog.Logger) (*Server, error) {
	target, err := targetURL(cfg)
	if err != nil {
		return nil, err
	}
	limits, err := budget.New(cfg.Limits(), time.Now())
	if err != nil {
		return nil, err
	}
	runs, err := runguard.New(cfg.Runs(), time.Now)
	if err != nil {
		return nil, err
	}
	repeats, err := retry.NewAllowance(cfg.Allowance())
	if err != nil {
		return nil, err
	}
	unsent, err := retry.NewUnsent(time.Duration(cfg.RepeatLimit.UnsentKeptFor), cfg.RepeatLimit.MostUnsent, time.Now)
	if err != nil {
		return nil, err
	}
	var breaker *retry.Breaker // nil is off
	if cfg.Breaker.On {
		if breaker, err = retry.NewBreaker(cfg.BreakerRules()); err != nil {
			return nil, err
		}
	}
	queue, err := scheduler.New(scheduler.Settings{
		Places:     cfg.MaxCallsAtOnce,
		KeptPlaces: cfg.PlacesKeptForChat,
		Lines:      [3]int{cfg.QueueLengths.Interactive, cfg.QueueLengths.Agent, cfg.QueueLengths.Batch},
		Overdue:    time.Duration(cfg.OverdueAfter),
		AgentShare: cfg.AgentStartsPerBatch,
		KeptTokens: cfg.TokensKeptForChat,
		Tokens:     limits,
		Breaker:    breaker,
	}, time.Now)
	if err != nil {
		return nil, err
	}
	transport := newTransport(cfg)
	counters := metrics.New(namedTenants(cfg), time.Now)
	s := &Server{cfg: cfg, log: log, target: target, transport: transport, sender: transport,
		queue: queue, budget: limits, runs: runs, repeats: repeats, unsent: unsent, prints: newFingerprinter(),
		random: rand.Float64, stopping: make(chan struct{}), replyTime: replyTimeout, calls: calls, count: counters.Count}
	s.pages = metrics.NewPages(counters, s.moment)
	return s, nil
}

// StopQueue answers every waiting request and starts no new calls. Calls that
// are already running go on.
func (s *Server) StopQueue() {
	s.stopOnce.Do(func() { close(s.stopping) }) // wakes those between two tries
	s.queue.Stop()
}

// Close closes the unused connections to the provider.
func (s *Server) Close() { s.transport.CloseIdleConnections() }

// result is what happened to a request. It becomes the log line.
type result struct {
	try           // the first one, or the second if there was one
	request       Request
	reason        string
	status        int           // sent to the app; 0 if it left
	waited        time.Duration // in the queue
	deadline      time.Time
	slowBody      bool          // the request did not arrive in time
	reserved      int           // tokens
	need          runguard.Need // the same, as input and answer
	runsForgotten int
	identical     int    // tool calls in a row, counted up to the limit
	unread        bool   // the loop check or the added limit could not read the body
	addedLimit    int    // the answer limit that AEGIS added; 0 if none
	cutOff        bool   // the reply could not be written completely
	crashedAt     string // function and line, if AEGIS crashed

	repeat    bool   // a retry by the app, of a request that was sent before
	body      []byte // until it is known whether the request was ever sent
	edit      edit   // what AEGIS changed in it
	everSent  bool
	tries     int // that may have reached the provider
	pass      *retry.Pass
	second    string // why there was a second try, or why not
	retryWait time.Duration

	// Of the first try, if a second one followed.
	firstStatus    int
	firstErrorCode int    // of an error in a 200
	firstFailure   string // of the connection
	firstTook      time.Duration
}

// try is what happened to one try. A second try starts with a new one.
type try struct {
	providerStatus int               // 0 if there was no answer
	call           string            // what happened to the provider call
	turn           scheduler.Turn    // why it went next; empty if it never did
	pushedOut      bool              // of a full line, for another tenant
	blocked        scheduler.Blocked // what it waited for, if it had a turn
	run            *runguard.Reservation
	runState       runguard.State
	used           int           // as the provider reported
	settled        string        // what happened to the reservation
	usageCut       bool          // the usage was too large to believe or to pay back
	sent           bool          // the call may have reached the provider
	pause          time.Duration // that the provider asked for
	errorIn200     bool          // the provider sent an error with status 200
	errorCode      int           // of that error; 0 if it has no usable one
	failure        string        // of the connection; empty if AEGIS or the client ended the call
	reused         bool          // the connection had served an earlier call
	idle           time.Duration // how long it had been unused before
	took           time.Duration // the call, whatever came of it
}

// ServeHTTP handles one request. Go runs it in a new goroutine each time.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.pages.Has(r.URL.Path) { // not from an app, so it is neither logged nor counted
		s.pages.ServeHTTP(w, r)
		return
	}
	start := time.Now()
	reply := &trackedWriter{ResponseWriter: w}
	res := result{try: try{call: "not_sent"}, deadline: start}
	// This runs when handle ends, and also when it crashes. recover stops the
	// crash here, so Go's own server never prints its text, which could hold a
	// key or part of a prompt.
	defer func() {
		crash := recover()
		tooLate := reply.started // before afterCrash writes its own reply
		if crash != nil {
			s.afterCrash(reply, &res, crashSite())
		}
		s.logResult(&res, start)
		if crash != nil && tooLate {
			// An error reply is no longer possible. This value tells Go's server to
			// close the connection without printing anything.
			panic(http.ErrAbortHandler)
		}
	}()
	s.handle(reply, r, &res)
}

func (s *Server) logResult(res *result, start time.Time) {
	level := slog.LevelInfo
	switch {
	case res.reason == reasonSafety || res.crashedAt != "":
		level = slog.LevelError
	case res.usageCut || res.settled == settledUnreadable || res.unread:
		level = slog.LevelWarn
	}
	rec := recordOf(res, time.Since(start)) // the counters get exactly what the log says
	defer s.countSafely(rec)
	// Only checked labels are logged. Never the path, headers or error texts:
	// they could hold a key or part of a prompt.
	s.log.LogAttrs(context.Background(), level, "request",
		slog.String("reason", rec.Reason),
		slog.Int("status", rec.Status),
		slog.Int64("time_ms", rec.TimeMs),
		slog.Int64("wait_ms", rec.WaitMs),
		slog.Int64("wait_for_place_ms", res.blocked.Place.Milliseconds()),
		slog.Int64("wait_for_tokens_ms", res.blocked.Tokens.Milliseconds()),
		slog.Int64("wait_for_pause_ms", res.blocked.Pause.Milliseconds()),
		slog.Int64("wait_for_breaker_ms", res.blocked.Breaker.Milliseconds()),
		slog.Int("tokens_reserved", rec.Reserved),
		slog.Int("tokens_used", rec.Used),
		slog.String("reservation", rec.Reservation),
		slog.Bool("usage_cut", res.usageCut),
		slog.Int64("provider_pause_ms", res.pause.Milliseconds()),
		slog.String("turn", string(res.turn)),
		slog.Bool("pushed_out", res.pushedOut),
		slog.String("tenant", rec.Tenant),
		slog.String("priority", rec.Priority),
		slog.Bool("no_priority_label", rec.NoLabel),
		slog.String("run_id", res.request.RunID),
		slog.String("run_limit", string(res.runState.Limit)),
		slog.Int("run_calls", res.runState.Calls),
		slog.Int("run_tokens_used", res.runState.Tokens),
		slog.Int("run_tokens_held", res.runState.Held),
		slog.Int("run_tokens_reserved", res.runState.Reserved),
		slog.Int("runs_forgotten", res.runsForgotten),
		slog.Int("identical_tool_calls", res.identical),
		slog.Bool("body_not_understood", res.unread),
		slog.Int("max_tokens_added", res.addedLimit),
		slog.Int64("deadline_ms", res.request.Deadline.Milliseconds()),
		slog.String("provider_call", res.call),
		slog.Int("provider_status", rec.CallStatus),
		slog.Int64("provider_ms", rec.CallMs),
		slog.Bool("error_in_200", rec.ErrorIn200),
		slog.Int("error_code_in_200", res.errorCode),
		slog.String("connection_failure", rec.Failure),
		slog.Bool("connection_reused", res.reused),
		slog.Int64("connection_idle_ms", res.idle.Milliseconds()),
		slog.Bool("repeat", rec.Repeat),
		slog.Int("tries", rec.Tries),
		slog.String("second_try", rec.SecondTry),
		slog.Int("first_status", rec.FirstStatus),
		slog.Int64("first_provider_ms", rec.FirstMs),
		slog.Int("first_error_code_in_200", rec.FirstCode),
		slog.String("first_connection_failure", rec.FirstFailure),
		slog.Int64("retry_wait_ms", res.retryWait.Milliseconds()),
		slog.Bool("reply_cut_off", rec.CutOff),
		slog.String("crashed_at", res.crashedAt),
	)
}

// handle answers one request and fills in res as it goes, so that a crash
// still leaves something to log.
func (s *Server) handle(w *trackedWriter, r *http.Request, res *result) {
	refuse := func(no refusal) {
		s.remember(res)
		res.reason, res.status = no.reason, no.status
		s.limitReply(w)
		res.cutOff = no.write(w) != nil
	}

	pathTenant, ok := route(r.URL.Path)
	if !ok || r.Method != http.MethodPost {
		refuse(refusal{status: http.StatusNotFound, reason: reasonPath, message: "AEGIS supports POST /v1/chat/completions"})
		return
	}

	// The safety stop. It counts until this function returns, which includes
	// waiting, and calls that are still running after their client left.
	defer s.atOnce.Add(-1)
	if s.atOnce.Add(1) > int64(s.cfg.MaxRequestsAtOnce) {
		refuse(refusal{status: http.StatusServiceUnavailable, reason: reasonSafety,
			message: "AEGIS is handling as many requests as its safety limit allows", retry: true})
		return
	}

	labels, err := readLabels(r.Header, pathTenant, s.cfg)
	if err != nil {
		refuse(refusal{status: http.StatusBadRequest, reason: reasonBadRequest, message: err.Error()})
		return
	}
	res.request = labels
	res.deadline = res.deadline.Add(labels.Deadline) // it held the time of arrival

	if labels.RunID != "" {
		res.runsForgotten = s.runs.Seen(labels.Tenant, labels.RunID)
	}

	body, no := s.readBody(w, r, res)
	if r.Context().Err() != nil && !res.slowBody {
		res.reason = reasonClientLeft
		return
	}
	if no != nil {
		refuse(*no)
		return
	}
	s.recognise(r.Header, body, res)
	if no := s.guardRun(body, res); no != nil {
		refuse(*no)
		return
	}

	got, no := s.forward(r, body, res)
	switch {
	case no != nil && no.reason == reasonStopping:
		refuse(*no)
	case r.Context().Err() != nil:
		s.remember(res)
		res.reason = reasonClientLeft
	case no != nil:
		refuse(*no)
	default:
		s.remember(res)
		res.reason, res.status = reasonForwarded, got.status
		s.limitReply(w)
		res.cutOff = got.write(w) != nil
	}
}

// limitReply starts the time limit for writing one reply. Without it, an app
// that never reads its answer would keep it in memory for good. Go clears the
// limit again before the next request on the same connection.
func (s *Server) limitReply(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.replyTime))
}

var classes = map[config.Priority]scheduler.Class{
	config.Interactive: scheduler.Interactive,
	config.Agent:       scheduler.Agent,
	config.Batch:       scheduler.Batch,
}

// admit gets a place, as AdmitBefore and AdmitAgain of the scheduler do.
type admit func(ctx context.Context, q scheduler.Request, deadline time.Time) (*scheduler.Ticket, time.Duration, error)

// waitAndCall waits for a turn and makes the call. The place is given back
// when this function ends, however it ends, and before the app gets its reply.
// It runs starting when the request has its turn.
func (s *Server) waitAndCall(r *http.Request, body []byte, res *result, getPlace admit, starting func()) (*answer, *refusal) {
	var got *answer
	defer s.logBreaker()
	defer res.pass.Return()                  // unless it was sent
	defer func() { s.settleRun(got, res) }() // also after a crash; the place is given back first
	// Waiting always follows the client's own signal, even when the setting
	// for cancelling calls is off.
	ticket, waited, err := getPlace(r.Context(), scheduler.Request{
		Class: classes[res.request.Priority], Tenant: res.request.Tenant, Tokens: res.reserved}, res.deadline)
	res.waited += waited
	res.pushedOut = errors.Is(err, scheduler.ErrPushedOut)
	switch {
	case errors.Is(err, scheduler.ErrOpen):
		return nil, s.circuitOpen()
	case errors.Is(err, scheduler.ErrFull):
		return nil, &refusal{status: http.StatusServiceUnavailable, reason: reasonQueueFull,
			message: "too many requests of this priority are waiting", retry: true, after: s.queue.RetryAfter()}
	case errors.Is(err, scheduler.ErrStopped):
		return nil, stopping()
	case errors.Is(err, scheduler.ErrDeadline):
		return nil, deadlinePassed()
	case err != nil:
		return nil, clientLeft()
	}
	ending := scheduler.ClientStayed
	defer func() { s.finish(ticket, got, res, ending) }() // also after a crash
	starting()
	res.turn, res.blocked = ticket.Turn(), ticket.Blocked()
	res.call = "crashed" // replaced below, unless the call crashes
	var no *refusal
	sending := time.Now()
	got, no, res.call = s.call(r, body, res)
	res.took = time.Since(sending)
	if got != nil {
		res.providerStatus = got.status
		res.errorIn200, res.errorCode = got.errorIn200, got.errorCode
	}
	if r.Context().Err() != nil {
		ending = endingWithoutClient(got, res.call, !time.Now().Before(res.deadline))
	}
	return got, no
}

// logBreaker writes one line for each thing the breaker has done.
func (s *Server) logBreaker() {
	for _, e := range s.queue.BreakerEvents() {
		level := slog.LevelInfo
		if e.What == "opened" {
			level = slog.LevelWarn
		}
		s.log.LogAttrs(context.Background(), level, "breaker", slog.String("event", e.What), slog.Time("at", e.At),
			slog.Int("failed", e.Failed), slog.Int("results", e.Results))
	}
}

// endingWithoutClient tells the scheduler whether the provider was all right
// when a call ended after its client had left. If it was not, AEGIS must not
// push harder. A call that ran into its own deadline gives no early turn either.
func endingWithoutClient(got *answer, call string, late bool) scheduler.Ending {
	switch {
	case late:
		return scheduler.ClientLeftAndFailed
	case call == "cancelled": // by the client leaving, or AEGIS stops anyway
		return scheduler.ClientLeft
	case got != nil && got.means() != http.StatusTooManyRequests && got.means() < 500:
		return scheduler.ClientLeft
	}
	return scheduler.ClientLeftAndFailed
}

func stopping() *refusal {
	return &refusal{status: http.StatusServiceUnavailable, reason: reasonStopping, message: "AEGIS is stopping", retry: true}
}

func clientLeft() *refusal {
	return &refusal{status: http.StatusBadGateway, reason: reasonClientLeft, message: "the client left"}
}

func (s *Server) readBody(w *trackedWriter, r *http.Request, res *result) ([]byte, *refusal) {
	// The time limit covers reading the request and no more. If it stayed on,
	// Go would treat it running out as the client leaving.
	rc := http.NewResponseController(w)
	limit := time.Now().Add(bodyTimeout)
	if res.deadline.Before(limit) {
		limit = res.deadline
	}
	_ = rc.SetReadDeadline(limit)
	// It needs Go's own writer, to close the connection of a body too large.
	limited := http.MaxBytesReader(w.ResponseWriter, r.Body, s.cfg.MaxBodyBytes)
	body, err := readAll(limited, r.ContentLength, s.cfg.MaxBodyBytes)
	_ = rc.SetReadDeadline(time.Time{})
	// Go also cancels the client's signal when this limit is reached, although
	// the client is still there and should get an answer.
	res.slowBody = errors.Is(err, os.ErrDeadlineExceeded)

	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, &refusal{status: http.StatusRequestEntityTooLarge, reason: reasonTooLarge, message: "the request is larger than the limit"}
	}
	if err != nil && !time.Now().Before(res.deadline) {
		return nil, deadlinePassed()
	}
	if err != nil {
		return nil, &refusal{status: http.StatusBadRequest, reason: reasonBadRequest, message: "the request could not be read"}
	}
	if err := checkBody(body); err != nil {
		reason := reasonBadRequest
		if errors.Is(err, errStreaming) {
			reason = reasonStreaming
		}
		return nil, &refusal{status: http.StatusBadRequest, reason: reason, message: err.Error()}
	}
	if res.request.RunID != "" {
		body = s.addLimit(w, body, res)
	}
	res.need.Input, res.need.Answer, err = estimateParts(body, s.cfg.DefaultAnswerTokens)
	if err != nil {
		return nil, &refusal{status: http.StatusBadRequest, reason: reasonBadRequest, message: err.Error()}
	}
	res.need.Answer = max(res.need.Answer, res.addedLimit)
	res.reserved = min(res.need.Input+res.need.Answer, mostTokens)
	return body, s.tooManyTokens(res)
}

// tooManyTokens refuses a request that could never fit. It would only wait for
// its deadline, and hold up the others meanwhile.
func (s *Server) tooManyTokens(res *result) *refusal {
	keep := s.cfg.TokensKeptForChat
	if res.request.Priority == config.Interactive {
		keep = 0
	}
	most := s.budget.Largest(keep)
	if res.reserved <= most {
		return nil
	}
	return &refusal{status: http.StatusRequestEntityTooLarge, reason: reasonTokenLimit, message: fmt.Sprintf(
		"the request may need %d tokens and at most %d can be free at once; shorten the input or lower max_tokens", res.reserved, most)}
}

func deadlinePassed() *refusal {
	return &refusal{status: http.StatusGatewayTimeout, reason: reasonDeadline, message: "the deadline of the request passed"}
}

// readAll reads the whole body. When the app says how long it is, that much
// memory is taken once. Growing step by step would need more on the way.
func readAll(from io.Reader, length, limit int64) ([]byte, error) {
	switch {
	case length > limit:
		_, err := io.Copy(io.Discard, from) // ends with the "too large" error
		return nil, err
	case length < 0: // the app did not say
		return io.ReadAll(from)
	}
	body := make([]byte, length)
	_, err := io.ReadFull(from, body)
	return body, err
}

// call sends the request and returns the answer, or a refusal if there is none.
// The text says what happened to the call, for the log.
func (s *Server) call(r *http.Request, body []byte, res *result) (*answer, *refusal, string) {
	// The call gets its own stop signal, which fires by itself at the provider
	// time limit or the request's deadline, whichever comes sooner.
	// It is not tied to the client yet.
	end, byDeadline := time.Now().Add(time.Duration(s.cfg.ProviderTimeout)), false
	if !res.deadline.After(end) {
		end, byDeadline = res.deadline, true
	}
	ctx, cancel := context.WithDeadline(s.calls, end)
	defer cancel()
	if s.cfg.CancelWhenClientLeaves {
		// When the client's signal fires, run cancel.
		unlink := context.AfterFunc(r.Context(), cancel)
		defer unlink()
	}

	got, err := s.send(ctx, r, body, res)
	switch {
	case err == nil:
		return got, nil, "finished"
	case s.calls.Err() != nil:
		return nil, stopping(), "cancelled"
	case errors.Is(err, errAnswerTooLarge):
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonAnswerTooBig, message: "the provider's answer is larger than the limit"}, "answer_too_large"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && byDeadline:
		return nil, deadlinePassed(), "deadline"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, &refusal{status: http.StatusGatewayTimeout, reason: reasonTimeout, message: "the provider did not answer within the time limit"}, "timed_out"
	case ctx.Err() != nil:
		return nil, clientLeft(), "cancelled"
	default:
		// Nobody ended the call on purpose, so the connection itself failed.
		res.failure = connectionFailure(err)
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonUnreachable, message: "the provider could not be reached, or dropped the connection", retry: true}, "failed"
	}
}

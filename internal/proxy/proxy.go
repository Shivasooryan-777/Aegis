// Package proxy receives requests from apps and passes them to the provider.
//
// Requests wait in a bounded queue for their turn, by priority and tenant.
// There are no budgets, run guard, retries or breaker yet.
package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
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
	replyTime time.Duration
	calls     context.Context // cancelled when AEGIS stops
	atOnce    atomic.Int64
}

// New prepares a Server. Cancelling calls ends every provider call.
func New(calls context.Context, cfg config.Config, log *slog.Logger) (*Server, error) {
	target, err := targetURL(cfg)
	if err != nil {
		return nil, err
	}
	queue, err := scheduler.New(scheduler.Settings{
		Places:     cfg.MaxCallsAtOnce,
		KeptPlaces: cfg.PlacesKeptForChat,
		Lines:      [3]int{cfg.QueueLengths.Interactive, cfg.QueueLengths.Agent, cfg.QueueLengths.Batch},
		Overdue:    time.Duration(cfg.OverdueAfter),
		AgentShare: cfg.AgentStartsPerBatch,
		KeptTokens: cfg.TokensKeptForChat,
		Tokens:     scheduler.Unlimited{}, // until the token budget exists
	}, time.Now)
	if err != nil {
		return nil, err
	}
	transport := newTransport(cfg)
	return &Server{cfg: cfg, log: log, target: target, transport: transport, sender: transport,
		queue: queue, replyTime: replyTimeout, calls: calls}, nil
}

// StopQueue answers every waiting request and starts no new calls. Calls that
// are already running go on.
func (s *Server) StopQueue() { s.queue.Stop() }

// Close closes the unused connections to the provider.
func (s *Server) Close() { s.transport.CloseIdleConnections() }

// result is what happened to a request. It becomes the log line.
type result struct {
	request        Request
	reason         string
	status         int            // sent to the app; 0 if it left
	providerStatus int            // 0 if there was no answer
	call           string         // what happened to the provider call
	waited         time.Duration  // in the queue
	turn           scheduler.Turn // why it went next; empty if it never did
	pushedOut      bool           // of a full line, for another tenant
	cutOff         bool           // the reply could not be written completely
	crashedAt      string         // function and line, if AEGIS crashed
}

// ServeHTTP handles one request. Go runs it in a new goroutine each time.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reply := &trackedWriter{ResponseWriter: w}
	res := result{call: "not_sent"}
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
	if res.reason == reasonSafety || res.crashedAt != "" {
		level = slog.LevelError
	}
	// Requests refused before their labels were read are not "unlabelled".
	labelsRead := res.request.Tenant != ""
	// Only checked labels are logged. Never the path, headers or error texts:
	// they could hold a key or part of a prompt.
	s.log.LogAttrs(context.Background(), level, "request",
		slog.String("reason", res.reason),
		slog.Int("status", res.status),
		slog.Int64("time_ms", time.Since(start).Milliseconds()),
		slog.Int64("wait_ms", res.waited.Milliseconds()),
		slog.String("turn", string(res.turn)),
		slog.Bool("pushed_out", res.pushedOut),
		slog.String("tenant", res.request.Tenant),
		slog.String("priority", string(res.request.Priority)),
		slog.Bool("no_priority_label", labelsRead && !res.request.Labelled),
		slog.String("run_id", res.request.RunID),
		slog.Int64("deadline_ms", res.request.Deadline.Milliseconds()),
		slog.String("provider_call", res.call),
		slog.Int("provider_status", res.providerStatus),
		slog.Bool("reply_cut_off", res.cutOff),
		slog.String("crashed_at", res.crashedAt),
	)
}

// handle answers one request and fills in res as it goes, so that a crash
// still leaves something to log.
func (s *Server) handle(w *trackedWriter, r *http.Request, res *result) {
	refuse := func(no refusal) {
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

	body, no := s.readBody(w, r)
	if r.Context().Err() != nil {
		res.reason = reasonClientLeft
		return
	}
	if no != nil {
		refuse(*no)
		return
	}

	got, no := s.waitAndCall(r, body, res)
	if got != nil {
		res.providerStatus = got.status
	}
	switch {
	case no != nil && no.reason == reasonStopping:
		refuse(*no)
	case r.Context().Err() != nil:
		res.reason = reasonClientLeft
	case no != nil:
		refuse(*no)
	default:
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

// waitAndCall waits for a turn and makes the call. The place is given back
// when this function ends, however it ends, and before the app gets its reply.
func (s *Server) waitAndCall(r *http.Request, body []byte, res *result) (*answer, *refusal) {
	// Waiting always follows the client's own signal, even when the setting
	// for cancelling calls is off.
	ticket, waited, err := s.queue.Admit(r.Context(), scheduler.Request{
		Class: classes[res.request.Priority], Tenant: res.request.Tenant})
	res.waited, res.pushedOut = waited, errors.Is(err, scheduler.ErrPushedOut)
	switch {
	case errors.Is(err, scheduler.ErrFull):
		return nil, &refusal{status: http.StatusServiceUnavailable, reason: reasonQueueFull,
			message: "too many requests of this priority are waiting", retry: true, after: s.queue.RetryAfter()}
	case errors.Is(err, scheduler.ErrStopped):
		return nil, stopping()
	case err != nil:
		return nil, clientLeft()
	}
	ending := scheduler.ClientStayed
	defer func() { ticket.End(ending) }() // also after a crash
	res.turn = ticket.Turn()
	res.call = "crashed" // replaced below, unless the call crashes
	got, no, call := s.call(r, body)
	res.call = call
	if r.Context().Err() != nil {
		ending = endingWithoutClient(got, call)
	}
	return got, no
}

// endingWithoutClient tells the scheduler whether the provider was all right
// when a call ended after its client had left. If it was not, AEGIS must not
// push harder.
func endingWithoutClient(got *answer, call string) scheduler.Ending {
	switch {
	case call == "cancelled": // by the client leaving, or AEGIS stops anyway
		return scheduler.ClientLeft
	case got != nil && got.status != http.StatusTooManyRequests && got.status < 500:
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

func (s *Server) readBody(w *trackedWriter, r *http.Request) ([]byte, *refusal) {
	// The time limit covers reading the request and no more. If it stayed on,
	// Go would treat it running out as the client leaving.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyTimeout))
	// It needs Go's own writer, to close the connection of a body too large.
	limited := http.MaxBytesReader(w.ResponseWriter, r.Body, s.cfg.MaxBodyBytes)
	body, err := readAll(limited, r.ContentLength, s.cfg.MaxBodyBytes)
	_ = rc.SetReadDeadline(time.Time{})

	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, &refusal{status: http.StatusRequestEntityTooLarge, reason: reasonTooLarge, message: "the request is larger than the limit"}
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
	return body, nil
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
func (s *Server) call(r *http.Request, body []byte) (*answer, *refusal, string) {
	// The call gets its own stop signal, with the provider time limit on it.
	// It is not tied to the client yet.
	ctx, cancel := context.WithTimeout(s.calls, time.Duration(s.cfg.ProviderTimeout))
	defer cancel()
	if s.cfg.CancelWhenClientLeaves {
		// When the client's signal fires, run cancel.
		unlink := context.AfterFunc(r.Context(), cancel)
		defer unlink()
	}

	got, err := s.send(ctx, r, body)
	switch {
	case err == nil:
		return got, nil, "finished"
	case s.calls.Err() != nil:
		return nil, stopping(), "cancelled"
	case errors.Is(err, errAnswerTooLarge):
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonAnswerTooBig, message: "the provider's answer is larger than the limit"}, "answer_too_large"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, &refusal{status: http.StatusGatewayTimeout, reason: reasonTimeout, message: "the provider did not answer within the time limit"}, "timed_out"
	case ctx.Err() != nil:
		return nil, clientLeft(), "cancelled"
	default:
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonUnreachable, message: "the provider could not be reached, or dropped the connection", retry: true}, "failed"
	}
}

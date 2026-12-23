// Package proxy receives requests from apps and passes them to the provider.
//
// It has no controls yet: no queue, budgets, run guard, retries or breaker.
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
)

const bodyTimeout = 30 * time.Second // for reading a request from the app

// Server handles the app's requests.
type Server struct {
	cfg       config.Config
	log       *slog.Logger
	target    *url.URL
	transport *http.Transport
	calls     context.Context // cancelled when AEGIS stops
	atOnce    atomic.Int64
}

// New prepares a Server. Cancelling calls ends every provider call.
func New(calls context.Context, cfg config.Config, log *slog.Logger) (*Server, error) {
	target, err := targetURL(cfg)
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, log: log, target: target, transport: newTransport(cfg), calls: calls}, nil
}

// Close closes the unused connections to the provider.
func (s *Server) Close() { s.transport.CloseIdleConnections() }

// result is what happened to a request. It becomes the log line.
type result struct {
	request        Request
	reason         string
	status         int    // sent to the app; 0 if it left
	providerStatus int    // 0 if there was no answer
	call           string // what happened to the provider call
}

// ServeHTTP handles one request. Go runs it in a new goroutine each time.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	res := s.handle(w, r)

	level := slog.LevelInfo
	if res.reason == reasonSafety {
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
		slog.String("tenant", res.request.Tenant),
		slog.String("priority", string(res.request.Priority)),
		slog.Bool("no_priority_label", labelsRead && !res.request.Labelled),
		slog.String("run_id", res.request.RunID),
		slog.Int64("deadline_ms", res.request.Deadline.Milliseconds()),
		slog.String("provider_call", res.call),
		slog.Int("provider_status", res.providerStatus),
	)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) result {
	res := result{call: "not_sent"}
	refuse := func(no refusal) result {
		no.write(w)
		res.reason, res.status = no.reason, no.status
		return res
	}

	pathTenant, ok := route(r.URL.Path)
	if !ok || r.Method != http.MethodPost {
		return refuse(refusal{status: http.StatusNotFound, reason: reasonPath, message: "AEGIS supports POST /v1/chat/completions"})
	}

	// The safety stop. It counts until this function returns, which includes
	// calls that are still running after their client left.
	defer s.atOnce.Add(-1)
	if s.atOnce.Add(1) > int64(s.cfg.MaxRequestsAtOnce) {
		return refuse(refusal{status: http.StatusServiceUnavailable, reason: reasonSafety,
			message: "AEGIS is handling as many requests as its safety limit allows", retry: true})
	}

	labels, err := readLabels(r.Header, pathTenant, s.cfg)
	if err != nil {
		return refuse(refusal{status: http.StatusBadRequest, reason: reasonBadRequest, message: err.Error()})
	}
	res.request = labels

	body, no := s.readBody(w, r)
	if r.Context().Err() != nil {
		res.reason = reasonClientLeft
		return res
	}
	if no != nil {
		return refuse(*no)
	}

	got, no, call := s.call(r, body)
	res.call = call
	if got != nil {
		res.providerStatus = got.status
	}
	switch {
	case no != nil && no.reason == reasonStopping:
		return refuse(*no)
	case r.Context().Err() != nil:
		res.reason = reasonClientLeft
		return res
	case no != nil:
		return refuse(*no)
	}
	got.write(w)
	res.reason, res.status = reasonForwarded, got.status
	return res
}

func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *refusal) {
	// The time limit covers reading the request and no more. If it stayed on,
	// Go would treat it running out as the client leaving.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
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
		return nil, &refusal{status: http.StatusServiceUnavailable, reason: reasonStopping, message: "AEGIS is stopping", retry: true}, "cancelled"
	case errors.Is(err, errAnswerTooLarge):
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonAnswerTooBig, message: "the provider's answer is larger than the limit"}, "answer_too_large"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, &refusal{status: http.StatusGatewayTimeout, reason: reasonTimeout, message: "the provider did not answer within the time limit"}, "timed_out"
	case ctx.Err() != nil:
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonClientLeft, message: "the client left"}, "cancelled"
	default:
		return nil, &refusal{status: http.StatusBadGateway, reason: reasonUnreachable, message: "the provider could not be reached, or dropped the connection", retry: true}, "failed"
	}
}

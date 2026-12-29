package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

var errAnswerTooLarge = errors.New("the provider's answer is too large")

type proxy struct {
	provider    string
	line        *line
	longestCall time.Duration
	transport   *http.Transport
	log         *slog.Logger
}

func newProxy(provider string, l *line, longestCall time.Duration, log *slog.Logger) http.Handler {
	p := &proxy{provider: provider, line: l, longestCall: longestCall, log: log, transport: &http.Transport{
		Proxy:               nil,  // a proxy named in the system's settings would see the keys
		DisableCompression:  true, // Go would otherwise ask for compressed answers
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		MaxIdleConns:        idleConnections,
		MaxIdleConnsPerHost: idleConnections, // Go keeps only 2, and opening new ones is slow
		IdleConnTimeout:     30 * time.Second,
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", p.chat)
	return mux
}

// answer is the provider's whole answer.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// refusal is an answer that comes from this program and not from the provider.
type refusal struct {
	status  int
	reason  string
	message string
}

var (
	clientLeft     = &refusal{0, "client_left", ""} // nobody reads it
	badRequest     = &refusal{http.StatusBadRequest, "bad_request", "the request could not be read"}
	tooLarge       = &refusal{http.StatusRequestEntityTooLarge, "too_large", "the request is larger than the limit"}
	lineFull       = &refusal{http.StatusServiceUnavailable, "queue_full", "too many requests are waiting"}
	unreachable    = &refusal{http.StatusBadGateway, "provider_unreachable", "the provider could not be reached, or dropped the connection"}
	answerTooLarge = &refusal{http.StatusBadGateway, "provider_answer_too_large", "the provider's answer is larger than the limit"}
	timedOut       = &refusal{http.StatusGatewayTimeout, "provider_timeout", "the provider did not answer within the time limit"}
)

// entry is what the log says about a request. It has the names that AEGIS uses,
// so that the same check works for both logs. Prompts, answers and keys are
// never in it.
type entry struct {
	waited time.Duration
	call   string // how the call to the provider ended; empty if there was none
	tries  int
}

func (p *proxy) chat(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	var e entry
	a, no := p.forward(w, r, &e)

	reason, status, fromProvider := "forwarded", 0, 0
	switch {
	case a != nil:
		status, fromProvider = a.status, a.status
		a.write(w)
	case no == clientLeft:
		reason = no.reason
	default:
		reason, status = no.reason, no.status
		no.write(w)
	}
	p.log.Info("request", "reason", reason, "status", status, "time_ms", time.Since(began).Milliseconds(),
		"wait_for_place_ms", e.waited.Milliseconds(), "tenant", r.Header.Get("X-Aegis-Tenant"),
		"priority", r.Header.Get("X-Aegis-Priority"), "run_id", r.Header.Get("X-Aegis-Run-Id"),
		"provider_call", e.call, "provider_status", fromProvider, "tries", e.tries)
}

// forward reads the request, waits for a place and makes the call.
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, e *entry) (*answer, *refusal) {
	// The whole body is read before the wait. Until then Go does not notice
	// that a client has left.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mostBody))
	var over *http.MaxBytesError
	if errors.As(err, &over) {
		return nil, tooLarge
	}
	if err != nil {
		return nil, badRequest
	}

	began := time.Now()
	err = p.line.wait(r.Context(), isChat(r.Header))
	e.waited = time.Since(began)
	if errors.Is(err, errFull) {
		return nil, lineFull
	}
	if err != nil {
		return nil, clientLeft
	}
	e.tries = 1
	a, no, how := p.call(r, body)
	e.call = how
	return a, no
}

// isChat reads the label. As in AEGIS, a request without one counts as chat.
func isChat(h http.Header) bool {
	priority := h.Get("X-Aegis-Priority")
	return priority == "" || priority == "interactive"
}

// call makes the call and gives the place back, however the call ends. The text
// says how it ended.
func (p *proxy) call(r *http.Request, body []byte) (*answer, *refusal, string) {
	defer p.line.done()
	// The client's own context ends when the client leaves. The call hangs on
	// it, so it then ends too.
	ctx, cancel := context.WithTimeout(r.Context(), p.longestCall)
	defer cancel()

	a, err := p.send(ctx, r, body)
	switch {
	case err == nil:
		return a, nil, "finished"
	case errors.Is(err, errAnswerTooLarge):
		return nil, answerTooLarge, "answer_too_large"
	case r.Context().Err() != nil:
		return nil, clientLeft, "cancelled"
	case ctx.Err() != nil:
		return nil, timedOut, "timed_out"
	}
	return nil, unreachable, "failed"
}

// send passes the request on and reads the whole answer.
func (p *proxy) send(ctx context.Context, r *http.Request, body []byte) (*answer, error) {
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, p.provider+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	out.Header = forMessage(r.Header)
	in, err := p.transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	defer in.Body.Close()
	data, err := io.ReadAll(io.LimitReader(in.Body, mostAnswer+1))
	if err != nil {
		return nil, err
	}
	if len(data) > mostAnswer {
		return nil, errAnswerTooLarge
	}
	return &answer{in.StatusCode, forMessage(in.Header), data}, nil
}

// forMessage leaves out the headers that describe one connection, not the message.
func forMessage(h http.Header) http.Header {
	h = h.Clone()
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(name)
	}
	return h
}

// write passes the answer on as it came, with its status and its Retry-After.
func (a *answer) write(w http.ResponseWriter) {
	for name, values := range a.header {
		w.Header()[name] = values
	}
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body) // fails if the client has left, and then nobody minds
}

func (no *refusal) write(w http.ResponseWriter) {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": no.reason, "message": no.message}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(no.status)
	_, _ = w.Write(body)
}

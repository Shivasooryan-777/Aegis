package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	headerKind      = "X-Mock-Kind"
	headerRunID     = "X-Mock-Run-Id"
	headerRequestID = "X-Mock-Request-Id"
	headerAttempt   = "X-Mock-Attempt"
	headerAnswer    = "X-Mock-Answer-Tokens"

	maxLabelBytes = 128
	bodyTimeout   = 10 * time.Second
	maxTokenLimit = 1_000_000_000 // keeps the sums far away from overflow
)

type server struct {
	provider *Provider
	cfg      Config
	log      *slog.Logger
}

func newHandler(p *Provider, cfg Config, log *slog.Logger) http.Handler {
	s := &server{provider: p, cfg: cfg, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("GET /mock/config", func(w http.ResponseWriter, _ *http.Request) {
		s.reply(w, http.StatusOK, cfg.Settings)
	})
	mux.HandleFunc("GET /mock/totals", func(w http.ResponseWriter, _ *http.Request) {
		s.reply(w, http.StatusOK, p.Totals())
	})
	mux.HandleFunc("GET /mock/records", func(w http.ResponseWriter, _ *http.Request) {
		s.reply(w, http.StatusOK, p.Records())
	})
	mux.HandleFunc("POST /mock/reset", s.reset)
	return mux
}

func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	labels, labelErr := readLabels(r.Header)
	a, no := s.provider.arrive(labels)
	if no != nil {
		s.refuse(w, no)
		return
	}
	q, model, err := s.readAsk(w, r)
	if err = errors.Join(labelErr, err); err != nil {
		no := &refusal{Status: http.StatusBadRequest, Outcome: outcomeInvalid, Message: err.Error()}
		s.provider.refuse(a, no)
		s.refuse(w, no)
		return
	}
	if no := s.provider.start(a, q); no != nil {
		s.provider.refuse(a, no)
		s.refuse(w, no)
		return
	}

	// Wait for whichever comes soonest: the work is finished, or the client left.
	select {
	case <-a.job.done:
	case <-r.Context().Done():
	}
	left := r.Context().Err() != nil
	record := s.provider.end(a, left)
	switch {
	case left:
	case a.fails:
		s.fail(w, http.StatusInternalServerError, outcomeFailed, "simulated provider error")
	default:
		s.reply(w, http.StatusOK, completion(model, record, a.limit))
	}
}

// readLabels copies the X-Mock headers. No other header is looked at, so a key
// in the Authorization header is never kept.
func readLabels(h http.Header) (Labels, error) {
	var tooLong error
	get := func(name string) string {
		v := h.Get(name)
		if len(v) > maxLabelBytes {
			tooLong = fmt.Errorf("%s is longer than %d bytes", name, maxLabelBytes)
			return ""
		}
		return strings.Clone(v)
	}
	l := Labels{Kind: get(headerKind), RunID: get(headerRunID), RequestID: get(headerRequestID), SenderAttempt: get(headerAttempt)}
	return l, tooLong
}

// readAsk reads the request and returns sizes, not text, so the prompt can be
// freed before the wait begins.
func (s *server) readAsk(w http.ResponseWriter, r *http.Request) (ask, string, error) {
	// The time limit is for reading the body alone. If it stayed on, Go would
	// treat it running out during a long answer as the client leaving.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyTimeout)) // not supported by test recorders
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		return ask{}, "", fmt.Errorf("reading the body: %w", err)
	}
	q, model, err := parseBody(body, s.cfg.BytesPerToken)
	if err != nil {
		return ask{}, "", err
	}
	if v := r.Header.Get(headerAnswer); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxAnswerTokens {
			return ask{}, "", fmt.Errorf("%s must be from 1 to %d", headerAnswer, maxAnswerTokens)
		}
		q.AnswerTokens = n
	}
	return q, model, nil
}

func parseBody(body []byte, bytesPerToken float64) (ask, string, error) {
	var in struct {
		Model               string          `json:"model"`
		Messages            json.RawMessage `json:"messages"`
		Tools               json.RawMessage `json:"tools"`
		MaxTokens           *int            `json:"max_tokens"`
		MaxCompletionTokens *int            `json:"max_completion_tokens"`
		Stream              bool            `json:"stream"`
	}
	// The error from the JSON package could quote the body, so it is not passed on.
	if json.Unmarshal(body, &in) != nil {
		return ask{}, "", errors.New("the body is not a valid chat request")
	}
	var messages []json.RawMessage
	if json.Unmarshal(in.Messages, &messages) != nil || len(messages) == 0 {
		return ask{}, "", errors.New("messages must be a list with at least one message")
	}
	if in.Stream {
		return ask{}, "", errors.New("streaming is not supported")
	}
	limit := in.MaxCompletionTokens
	if limit == nil {
		limit = in.MaxTokens
	}
	q := ask{InputTokens: int(math.Ceil(float64(len(in.Messages)+len(in.Tools)) / bytesPerToken))}
	if limit != nil {
		if *limit < 1 || *limit > maxTokenLimit {
			return ask{}, "", errors.New("max_tokens is out of range")
		}
		q.MaxTokens = *limit
	}
	return q, in.Model, nil
}

func completion(model string, r Record, limit int) any {
	reason := "stop"
	if limit > 0 && r.OutputTokens == limit {
		reason = "length"
	}
	return map[string]any{
		"id":     "chatcmpl-mock",
		"object": "chat.completion",
		"model":  model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": strings.TrimSpace(strings.Repeat("word ", r.OutputTokens))},
			"finish_reason": reason,
		}},
		"usage": map[string]int{
			"prompt_tokens":     r.InputTokens,
			"completion_tokens": r.OutputTokens,
			"total_tokens":      r.InputTokens + r.OutputTokens,
		},
	}
}

func (s *server) reset(w http.ResponseWriter, r *http.Request) {
	seed := s.provider.currentSeed()
	if v := r.URL.Query().Get("seed"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			s.fail(w, http.StatusBadRequest, outcomeInvalid, "seed must be a whole number, 0 or more")
			return
		}
		seed = n
	}
	if err := s.provider.Reset(seed); err != nil {
		s.fail(w, http.StatusConflict, "busy", err.Error())
		return
	}
	s.reply(w, http.StatusOK, s.provider.Totals())
}

func (s *server) refuse(w http.ResponseWriter, r *refusal) {
	if r.RetryAfter > 0 {
		// The header holds whole seconds. Rounding down would be too early.
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(r.RetryAfter.Seconds()))))
	}
	if r.Outcome == outcomeSafetyCap {
		w.Header().Set("X-Should-Retry", "false")
	}
	s.fail(w, r.Status, r.Outcome, r.Message)
}

func (s *server) fail(w http.ResponseWriter, status int, code, message string) {
	s.reply(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (s *server) reply(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		s.log.Error("could not write an answer as JSON", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n')) // an error here means the client left
}

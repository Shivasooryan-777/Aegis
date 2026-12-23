package proxy

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// Reasons, as listed in docs/DESIGN.md section 4.
const (
	reasonForwarded     = "forwarded" // the app got the provider's answer
	reasonClientLeft    = "client_left"
	reasonBadRequest    = "bad_request"
	reasonStreaming     = "streaming_not_supported"
	reasonPath          = "unsupported_path"
	reasonTooLarge      = "too_large"
	reasonSafety        = "safety_limit"
	reasonUnreachable   = "provider_unreachable"
	reasonAnswerTooBig  = "provider_answer_too_large"
	reasonTimeout       = "provider_timeout"
	reasonStopping      = "stopping"
	retryAfterSeconds   = 1
	refusalErrorType    = "aegis"
	headerShouldRetry   = "X-Should-Retry"
	contentTypeJSON     = "application/json"
	headerContentType   = "Content-Type"
	headerContentLength = "Content-Length"
)

// refusal is an answer that comes from AEGIS and not from the provider.
type refusal struct {
	status  int
	reason  string
	message string
	retry   bool // whether trying again can help
}

func (r *refusal) write(w http.ResponseWriter) {
	// These are plain strings, which JSON can always hold.
	body, _ := json.Marshal(map[string]any{
		"reason": r.reason,
		"error":  map[string]string{"type": refusalErrorType, "code": r.reason, "message": r.message},
	})
	h := w.Header()
	h.Set(headerContentType, contentTypeJSON)
	if r.retry {
		h.Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	} else {
		h.Set(headerShouldRetry, "false")
	}
	w.WriteHeader(r.status)
	_, _ = w.Write(body) // an error here means the client left
}

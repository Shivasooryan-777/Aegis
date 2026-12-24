package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

const (
	headerTenant   = "X-Aegis-Tenant"
	headerPriority = "X-Aegis-Priority"
	headerRunID    = "X-Aegis-Run-Id"
	headerDeadline = "X-Aegis-Deadline-Ms"

	defaultTenant = "default"
	maxRunIDBytes = 128
	maxDeadlineMs = 3_600_000 // one hour
)

// Request is what AEGIS knows about a request, apart from its content.
type Request struct {
	Tenant   string
	Priority config.Priority
	Labelled bool // the app or the settings gave a priority
	RunID    string
	Deadline time.Duration // counted from the moment AEGIS begins to handle the request
}

// route finds the tenant in the path. The app may use /v1/... or /t/<tenant>/v1/...
func route(path string) (tenant string, ok bool) {
	const call = "/v1/chat/completions"
	if path == call {
		return "", true
	}
	rest, found := strings.CutPrefix(path, "/t/")
	if !found {
		return "", false
	}
	tenant, found = strings.CutSuffix(rest, call)
	return tenant, found && tenant != "" && !strings.Contains(tenant, "/")
}

// readLabels works out who is calling and how urgent it is. Errors never quote
// the value, because errors are sent back and a value could hold anything.
func readLabels(h http.Header, pathTenant string, cfg config.Config) (Request, error) {
	q := Request{Tenant: defaultTenant, Priority: cfg.DefaultPriority}

	if pathTenant != "" {
		q.Tenant = pathTenant
	}
	if v := h.Get(headerTenant); v != "" { // a header wins over the path
		q.Tenant = v
	}
	if !config.ValidTenant(q.Tenant) {
		return Request{}, errors.New("the tenant name is not valid: " + config.TenantRule)
	}

	if t, known := cfg.Tenants[q.Tenant]; known {
		q.Priority, q.Labelled = t.Priority, true
	}
	if v := h.Get(headerPriority); v != "" { // a header wins over the settings
		q.Priority, q.Labelled = config.Priority(v), true
	}
	if !q.Priority.Valid() {
		return Request{}, fmt.Errorf("%s must be interactive, agent or batch", headerPriority)
	}

	q.RunID = h.Get(headerRunID)
	if len(q.RunID) > maxRunIDBytes || strings.ContainsFunc(q.RunID, notPlain) {
		return Request{}, fmt.Errorf("%s must be at most %d plain characters without spaces", headerRunID, maxRunIDBytes)
	}

	q.Deadline = cfg.Deadlines.For(q.Priority)
	if v := h.Get(headerDeadline); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms < 1 || ms > maxDeadlineMs {
			return Request{}, fmt.Errorf("%s must be a whole number from 1 to %d", headerDeadline, maxDeadlineMs)
		}
		q.Deadline = time.Duration(ms) * time.Millisecond
	}
	return q, nil
}

func notPlain(r rune) bool { return r <= ' ' || r > '~' }

var errStreaming = errors.New("streaming is not supported yet; send the request without \"stream\": true")

// messageList is true for a JSON list with at least one item. It only looks:
// building the list could take many times the memory of the body itself.
type messageList bool

// UnmarshalJSON is called by the JSON package with this part of the body, once
// it knows that the whole body is valid JSON.
func (m *messageList) UnmarshalJSON(part []byte) error {
	inside, isList := bytes.CutPrefix(bytes.TrimSpace(part), []byte("["))
	*m = messageList(isList && !bytes.HasPrefix(bytes.TrimSpace(inside), []byte("]")))
	return nil
}

// checkBody looks at the parts of the body AEGIS needs. The provider checks
// the rest. Errors never quote the body.
func checkBody(body []byte) error {
	var in struct {
		Messages messageList `json:"messages"`
		Stream   bool        `json:"stream"`
	}
	if json.Unmarshal(body, &in) != nil {
		return errors.New("the body is not a valid chat request in JSON")
	}
	if !in.Messages {
		return errors.New("messages must be a list with at least one message")
	}
	if in.Stream {
		return errStreaming
	}
	return nil
}

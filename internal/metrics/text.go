package metrics

import (
	"bytes"
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// textType is the content type of the Prometheus text format.
const textType = "text/plain; version=0.0.4; charset=utf-8"

// text collects the lines of the Prometheus format: two lines that explain a
// metric, then one row for each combination of labels.
type text struct{ bytes.Buffer }

func (t *text) head(name, kind, help string) {
	fmt.Fprintf(t, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// row writes one number. The labels come as name, value, name, value.
func (t *text) row(name string, n float64, labels ...string) {
	t.WriteString(name)
	for i := 0; i < len(labels); i += 2 {
		if i == 0 {
			t.WriteByte('{')
		} else {
			t.WriteByte(',')
		}
		t.WriteString(labels[i] + `="` + escape(labels[i+1]) + `"`)
	}
	if len(labels) > 0 {
		t.WriteByte('}')
	}
	t.WriteString(" " + plain(n) + "\n")
}

func (t *text) one(name, kind, help string, n float64) {
	t.head(name, kind, help)
	t.row(name, n)
}

func plain(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

// escape is needed for three characters. None of them can be in a tenant name,
// but this file should not have to rely on that.
func escape(label string) string { return escapes.Replace(label) }

var escapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// times writes a histogram. Each step counts everything up to its edge, so the
// numbers only grow, and the last step holds them all.
func (t *text) times(name, help string, list [realPriorities]histogram) {
	t.head(name, "histogram", help)
	for p, h := range list {
		var sum int64
		for i, box := range h.boxes {
			sum += box
			edge := "+Inf"
			if i < len(steps) {
				edge = plain(float64(steps[i]) / 1000)
			}
			t.row(name+"_bucket", float64(sum), "priority", priorities[p], "le", edge)
		}
		t.row(name+"_sum", float64(h.sumMs)/1000, "priority", priorities[p])
		t.row(name+"_count", float64(sum), "priority", priorities[p])
	}
}

// Text gives every counter in the Prometheus text format.
func (r *Registry) Text(now Now) []byte {
	c, _, _ := r.copyAll()
	t := &text{}
	t.one("aegis_start_time_seconds", "gauge", "When AEGIS was started, in seconds since 1970. All counters began at zero then.",
		float64(r.started.UnixMilli())/1000)
	t.requests(&c)
	t.provider(&c)
	t.byTenant(&c, r.tenantNames())
	t.moment(now)
	return t.Bytes()
}

func (t *text) requests(c *counts) {
	const requests, answered, left = "aegis_requests_total", "aegis_replies_total", "aegis_clients_left_total"
	t.head(requests, "counter", "Requests that have ended, by the reason in the log. Priority unknown: refused before the labels were read.")
	for p, list := range c.requests {
		for i, n := range list {
			t.row(requests, float64(n), "priority", priorities[p], "reason", reasons[i])
		}
	}
	t.head(answered, "counter", "Replies to apps by status. error_in_200: the provider sent an error with status 200. none: the client had left.")
	for p, list := range c.replies {
		for i, n := range list {
			t.row(answered, float64(n), "priority", priorities[p], "status", replies[i])
		}
	}
	t.times("aegis_wait_seconds", "Time in the queue, also of requests that gave up waiting.", c.times[timeWaiting])
	t.times("aegis_provider_call_seconds", "Time of each provider call that got an answer, second tries included.", c.times[timeProvider])
	t.times("aegis_answer_seconds", "Time from arrival to the end of the reply, of requests that were answered with status 2xx.", c.times[timeTotal])
	t.head(left, "counter", "Clients that left before their reply, before or after the request was sent to the provider.")
	for p, list := range c.left {
		for i, n := range list {
			t.row(left, float64(n), "priority", priorities[p], "when", leftWhen[i])
		}
	}
	t.head("aegis_repeats_total", "counter", "Requests that an app sent again.")
	for p, n := range c.repeats {
		t.row("aegis_repeats_total", float64(n), "priority", priorities[p])
	}
}

func (t *text) provider(c *counts) {
	const calls, tokens = "aegis_provider_calls_total", "aegis_tokens_total"
	t.head(calls, "counter", "Calls sent to the provider, second tries included, by its answer.")
	for p, list := range c.calls {
		for i, n := range list {
			t.row(calls, float64(n), "priority", priorities[p], "result", callResults[i])
		}
	}
	t.head(tokens, "counter", "Tokens. reported: by the provider. kept: reserved for calls whose use is not known.")
	for p, list := range c.tokens {
		for i, n := range list {
			t.row(tokens, float64(n), "priority", priorities[p], "kind", tokenKinds[i])
		}
	}
	t.head("aegis_second_tries_total", "counter", "Failed first calls that another could help, by what AEGIS did about them.")
	for i, n := range c.seconds {
		t.row("aegis_second_tries_total", float64(n), "outcome", seconds[i])
	}
	t.head("aegis_connection_failures_total", "counter", "Provider calls that failed because of the connection.")
	for i, n := range c.failures {
		t.row("aegis_connection_failures_total", float64(n), "kind", failures[i])
	}
}

func (t *text) byTenant(c *counts, names []string) {
	const requests, unlabelled = "aegis_tenant_requests_total", "aegis_unlabelled_requests_total"
	t.head(requests, "counter", "Requests by tenant. Only tenants named in the settings have their own rows.")
	for i, name := range names {
		for o, n := range c.tenants[i] {
			t.row(requests, float64(n), "tenant", name, "outcome", outcomes[o])
		}
	}
	t.head(unlabelled, "counter", "Requests without a priority label.")
	for i, name := range names {
		t.row(unlabelled, float64(c.unlabelled[i]), "tenant", name)
	}
}

func (t *text) moment(now Now) {
	byPriority := func(name, help string, value func(p int) float64) {
		t.head(name, "gauge", help)
		for p := range realPriorities {
			t.row(name, value(p), "priority", priorities[p])
		}
	}
	byPriority("aegis_queue_waiting", "Requests waiting in the queue now.", func(p int) float64 { return float64(now.Waiting[p]) })
	byPriority("aegis_queue_longest_wait_seconds", "How long the oldest waiting request has waited.", func(p int) float64 { return inSeconds(now.Longest[p]) })
	byPriority("aegis_calls_in_progress", "Provider calls in progress now.", func(p int) float64 { return float64(now.Running[p]) })
	t.one("aegis_places", "gauge", "The most provider calls at once.", float64(now.Places))
	t.one("aegis_places_kept_for_chat", "gauge", "Of those places, how many are kept for chat.", float64(now.Kept))
	t.one("aegis_requests_in_progress", "gauge", "Requests that AEGIS is handling now, waiting ones included.", float64(now.Requests))
	t.one("aegis_requests_in_progress_limit", "gauge", "The safety limit for them.", float64(now.MostAtOnce))
	t.one("aegis_tokens_in_stock", "gauge", "Tokens that may be used now. Below zero after estimates that were too low.", float64(now.Tokens))
	t.one("aegis_token_stock_size", "gauge", "The most tokens that can be saved up. 0 if the token budget is off.", float64(now.TokenStock))
	t.one("aegis_pause_seconds", "gauge", "The rest of a pause after the provider said there were too many requests.", inSeconds(now.Pause))
	t.head("aegis_breaker_state", "gauge", "1 for the state that the circuit breaker is in.")
	for _, state := range states {
		n := 0.0
		if state == cmp.Or(now.Breaker, "off") {
			n = 1
		}
		t.row("aegis_breaker_state", n, "state", state)
	}
	t.one("aegis_not_counted_total", "counter", "Requests that are missing in these numbers because counting them failed. They are in the log.", float64(now.NotCounted))
}

func inSeconds(d time.Duration) float64 { return float64(d.Milliseconds()) / 1000 }

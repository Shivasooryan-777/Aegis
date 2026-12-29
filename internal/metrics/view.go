package metrics

import (
	"cmp"
	"fmt"
	"math"
	"time"
)

// view is what the page shows, as JSON. The page only puts it on the screen; all
// the work with the numbers is done here, where it can be tested.
type view struct {
	Started  string    `json:"started"`
	Running  string    `json:"running"`
	Covers   int       `json:"minute_covers_s"` // how much time "last minute" means just now
	Groups   []group   `json:"groups"`          // chat, agents, batch
	Refusals []refusal `json:"refusals"`        // only reasons that have happened
	Provider provider  `json:"provider"`
	Tenants  []tenant  `json:"tenants"`
	Missing  int64     `json:"not_counted"`
}

type group struct {
	Waiting int    `json:"waiting"`
	Longest string `json:"longest_wait"`
	Calls   int    `json:"calls"`
	Minute  period `json:"minute"`
	Total   period `json:"total"`
	Used    int64  `json:"tokens_used"`
	Kept    int64  `json:"tokens_kept"`
	Repeats int64  `json:"repeats"`
	Before  int64  `json:"left_before_sending"`
	After   int64  `json:"left_after_sending"`
}

// period is one group in the last minute, or since the start.
type period struct {
	Requests int64    `json:"requests"`
	Answered int64    `json:"answered"`
	Errors   int64    `json:"errors"` // passed on, but not a complete good answer
	Refused  int64    `json:"refused"`
	Left     int64    `json:"left"`
	Answer   estimate `json:"answer"`
	Wait     estimate `json:"wait"`
	Provider estimate `json:"provider"`
}

// estimate is made from a histogram, so it is only about right.
type estimate struct {
	Half string `json:"half"` // of the values are not above this
	Most string `json:"most"` // the same for 95% of them
}

type refusal struct {
	Reason string `json:"reason"`
	Words  string `json:"words"`
	Minute int64  `json:"minute"`
	Total  int64  `json:"total"`
	Chat   int64  `json:"chat"` // of the total
}

type provider struct {
	Calls      int     `json:"calls_now"`
	Places     int     `json:"places"`
	Kept       int     `json:"places_kept"`
	Requests   int     `json:"requests"`
	MostAtOnce int     `json:"most_requests"`
	Tokens     int     `json:"tokens"`
	TokenStock int     `json:"token_stock"`
	Pause      string  `json:"pause"` // empty if there is none
	Breaker    string  `json:"breaker"`
	Results    []entry `json:"results"`
	Seconds    []entry `json:"second_tries"`
	Failures   []entry `json:"failures"`
}

type entry struct {
	Words  string `json:"words"`
	Minute int64  `json:"minute"`
	Total  int64  `json:"total"`
}

type tenant struct {
	Name     string `json:"name"`
	PassedOn int64  `json:"passed_on"`
	Refused  int64  `json:"refused"`
	Left     int64  `json:"left"`
	NoLabel  int64  `json:"no_label"`
}

// In plain words, for people. Every word of the fixed lists that can be shown
// must be here; a test checks that.
var reasonWords = map[string]string{
	"bad_request":               "The request was not valid",
	"streaming_not_supported":   "The app asked for streaming, which AEGIS does not support",
	"unsupported_path":          "The address is not one that AEGIS serves",
	"too_large":                 "The request was too large",
	"safety_limit":              "AEGIS was already handling as many requests as it allows",
	"provider_unreachable":      "The provider could not be reached, or the connection broke",
	"provider_answer_too_large": "The provider's answer was too large",
	"provider_timeout":          "The provider took too long",
	"stopping":                  "AEGIS was being stopped",
	"queue_full":                "Too many requests of this priority were waiting",
	"internal_error":            "AEGIS itself failed",
	"deadline":                  "The time that the caller would wait was over",
	"exceeds_token_limit":       "It needed more tokens than can ever be free",
	"loop_detected":             "An agent repeated the same tool call",
	"run_budget":                "The agent run had used up its budget",
	"run_budget_reserved":       "Open calls held the rest of the run's budget",
	"too_many_runs":             "AEGIS was following as many agent runs as it can",
	"circuit_open":              "The breaker was open because the provider was failing",
	"retry_limit":               "A retry, and retries had used up their share",
	"other":                     "Another reason (see the log)",
}

var resultWords = map[string]string{
	"2xx": "Good answers", "error_in_200": "Errors sent as if they were good answers", "3xx": "Redirects (3xx)",
	"4xx": "Request not accepted (4xx, without 429)", "429": "Too many requests (429)", "5xx": "The provider failed (5xx)",
	"no_answer": "No complete answer",
}

var secondWords = map[string]string{
	"sent": "Tried once more", "switched_off": "Not tried: switched off", "is_a_repeat": "Not tried: the app is already retrying",
	"client_left": "Not tried: the client left", "stopping": "Not tried: AEGIS was being stopped",
	"too_close_to_deadline": "Not tried: too little time left", "deadline": "Not tried: the time ran out in the queue",
	"circuit_open": "Not tried: the breaker was open", "too_many_waiting": "Not tried: too many others were about to be",
	"no_allowance": "Not tried: retries had used up their share", "run_budget": "Not tried: the run's budget was used up",
	"queue_full": "Not tried: the queue was full", "other": "Not tried: another reason",
}

var failureWords = map[string]string{
	"timeout": "Connecting took too long", "reset": "The connection was reset", "aborted": "The connection was aborted",
	"refused": "The connection was refused", "name_lookup": "The provider's name was not found",
	"certificate": "The certificate was not accepted", "closed_early": "The connection was closed early", "other": "Another failure",
}

// view works out what the page shows.
func (r *Registry) view(now Now) view {
	total, recent, at := r.copyAll()
	running := at.Sub(r.started)
	minute, covers := lastMinute(recent, running)
	v := view{Started: r.started.Format(time.RFC3339), Running: roughly(running), Covers: int(covers.Seconds()), Missing: now.NotCounted,
		Refusals: []refusal{}, Provider: providerView(&minute, &total, now)}
	for p := range realPriorities {
		v.Groups = append(v.Groups, group{Waiting: now.Waiting[p], Longest: secondsText(now.Longest[p].Milliseconds()), Calls: now.Running[p],
			Minute: minute.period(p), Total: total.period(p), Used: total.tokens[p][tokensReported], Kept: total.tokens[p][tokensKept],
			Repeats: total.repeats[p], Before: total.left[p][leftBefore], After: total.left[p][leftAfter]})
	}
	for i, reason := range reasons {
		no := refusal{Reason: reason, Words: reasonWords[reason], Chat: total.requests[0][i]}
		for p := range priorities {
			no.Minute += minute.requests[p][i]
			no.Total += total.requests[p][i]
		}
		if no.Words != "" && no.Total > 0 {
			v.Refusals = append(v.Refusals, no)
		}
	}
	for i, name := range r.tenantNames() {
		n := total.tenants[i]
		v.Tenants = append(v.Tenants, tenant{name, n[outcomePassedOn], n[outcomeRefused], n[outcomeLeft], total.unlabelled[i]})
	}
	return v
}

func providerView(minute *core, total *counts, now Now) provider {
	v := provider{Places: now.Places, Kept: now.Kept, Requests: now.Requests, MostAtOnce: now.MostAtOnce,
		Tokens: now.Tokens, TokenStock: now.TokenStock, Breaker: cmp.Or(now.Breaker, "off"),
		Results: []entry{}, Seconds: []entry{}, Failures: []entry{}}
	if now.Pause > 0 {
		v.Pause = secondsText(now.Pause.Milliseconds())
	}
	for _, n := range now.Running {
		v.Calls += n
	}
	for i, result := range callResults {
		e := entry{Words: resultWords[result]}
		for p := range realPriorities {
			e.Minute += minute.calls[p][i]
			e.Total += total.calls[p][i]
		}
		v.Results = append(v.Results, e)
	}
	for i, n := range total.seconds {
		if n > 0 {
			v.Seconds = append(v.Seconds, entry{Words: secondWords[seconds[i]], Total: n})
		}
	}
	for i, n := range total.failures {
		if n > 0 {
			v.Failures = append(v.Failures, entry{Words: failureWords[failures[i]], Total: n})
		}
	}
	return v
}

func (c *core) period(p int) period {
	v := period{Answered: c.times[timeTotal][p].count(), Answer: c.times[timeTotal][p].estimate(),
		Wait: c.times[timeWaiting][p].estimate(), Provider: c.times[timeProvider][p].estimate()}
	for i, n := range c.requests[p] {
		v.Requests += n
		switch tenantOutcome(reasons[i]) {
		case outcomePassedOn:
			v.Errors = n - v.Answered
		case outcomeLeft:
			v.Left = n
		default:
			v.Refused += n
		}
	}
	return v
}

func (h *histogram) estimate() estimate { return estimate{h.below(0.5), h.below(0.95)} }

// below estimates the time that this share of the values does not exceed. The
// histogram only knows the step of each value, so this assumes that the values
// lie evenly between the edges of a step.
func (h *histogram) below(share float64) string {
	all := h.count()
	if all == 0 {
		return ""
	}
	rank, before := share*float64(all), 0.0
	for i, edge := range steps {
		box := float64(h.boxes[i])
		if box > 0 && before+box >= rank {
			low := int64(0)
			if i > 0 {
				low = steps[i-1]
			}
			return "about " + secondsText(low+int64(math.Round(float64(edge-low)*(rank-before)/box)))
		}
		before += box
	}
	return "more than " + secondsText(steps[len(steps)-1])
}

func secondsText(ms int64) string {
	if ms < 10_000 {
		return fmt.Sprintf("%.2f s", float64(ms)/1000)
	}
	return fmt.Sprintf("%d s", ms/1000)
}

// roughly is a length of time for people.
func roughly(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
}

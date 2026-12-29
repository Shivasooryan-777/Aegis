// Package metrics counts what happens to requests and shows it at /metrics and
// on a page for people. It decides nothing.
//
// Every label comes from a list that is fixed at the start, so the number of
// rows cannot grow, whatever callers send.
package metrics

import (
	"slices"
	"sync"
	"time"
)

// Record is what one request did. The proxy fills it in once, when the request
// has ended, and makes both the log line and the counters from it. The names in
// quotes are the names in the log.
type Record struct {
	Reason       string `json:"reason"`
	Status       int    `json:"status"` // sent to the app; 0 if it left
	TimeMs       int64  `json:"time_ms"`
	WaitMs       int64  `json:"wait_ms"`
	Reserved     int    `json:"tokens_reserved"`
	Used         int    `json:"tokens_used"`
	Reservation  string `json:"reservation"` // what happened to it
	Tenant       string `json:"tenant"`      // empty if the labels were never read
	Priority     string `json:"priority"`    // the same
	NoLabel      bool   `json:"no_priority_label"`
	CallStatus   int    `json:"provider_status"` // 0 if there was no answer
	ErrorIn200   bool   `json:"error_in_200"`
	Failure      string `json:"connection_failure"`
	CallMs       int64  `json:"provider_ms"`
	Repeat       bool   `json:"repeat"`
	Tries        int    `json:"tries"`
	SecondTry    string `json:"second_try"`
	FirstStatus  int    `json:"first_status"`
	FirstCode    int    `json:"first_error_code_in_200"`
	FirstFailure string `json:"first_connection_failure"`
	FirstMs      int64  `json:"first_provider_ms"`
	CutOff       bool   `json:"reply_cut_off"`
}

// Words that the proxy uses and that change how a request is counted.
const (
	reasonForwarded  = "forwarded"
	reasonClientLeft = "client_left"
	settledUsed      = "used"
	settledReturned  = "returned"
	settledNotSent   = "not_sent"
)

// The fixed lists. The last word of a list stands for everything that is not in
// it, so an unexpected word can never add a row.
var (
	priorities = []string{"interactive", "agent", "batch", "unknown"}
	reasons    = []string{reasonForwarded, reasonClientLeft, "bad_request", "streaming_not_supported", "unsupported_path",
		"too_large", "safety_limit", "provider_unreachable", "provider_answer_too_large", "provider_timeout", "stopping",
		"queue_full", "internal_error", "deadline", "exceeds_token_limit", "loop_detected", "run_budget",
		"run_budget_reserved", "too_many_runs", "circuit_open", "retry_limit", "other"}
	replies     = []string{"2xx", "error_in_200", "3xx", "4xx", "5xx", "none"}
	callResults = []string{"2xx", "error_in_200", "3xx", "4xx", "429", "5xx", "no_answer"}
	outcomes    = []string{"passed_on", "refused", "client_left"}
	failures    = []string{"timeout", "reset", "aborted", "refused", "name_lookup", "certificate", "closed_early", "other"}
	seconds     = []string{"sent", "switched_off", "is_a_repeat", "client_left", "stopping", "too_close_to_deadline", "deadline",
		"circuit_open", "too_many_waiting", "no_allowance", "run_budget", "queue_full", "other"}
	leftWhen   = []string{"before_sending", "after_sending"}
	tokenKinds = []string{"reported", "kept"}
	states     = []string{"off", "closed", "open", "testing"}
)

// Positions in the lists above that the code needs by name.
const (
	unknownPriority = 3
	realPriorities  = 3 // interactive, agent and batch; an unknown one never gets as far as waiting

	reply2xx, replyErrorIn200, reply3xx, reply4xx, reply5xx, replyNone        = 0, 1, 2, 3, 4, 5
	call2xx, callErrorIn200, call3xx, call4xx, call429, call5xx, callNoAnswer = 0, 1, 2, 3, 4, 5, 6
	outcomePassedOn, outcomeRefused, outcomeLeft                              = 0, 1, 2
	leftBefore, leftAfter                                                     = 0, 1
	tokensReported, tokensKept                                                = 0, 1
)

// Tenants get a row only if the settings name them. Brackets cannot be part of a
// tenant name, so nobody can call themselves one of these two.
const (
	MostTenants = 50 // that get a row of their own
	noName      = "(no name)"
	otherTenant = "(other)"
)

// steps are the upper edges of the histograms, in milliseconds. They are fine
// where chat lives and also stand at AEGIS's own limits.
var steps = [...]int64{10, 50, 100, 250, 500, 750, 1000, 1500, 2000, 2500, 3000, 4000, 5000, 7500,
	10_000, 15_000, 20_000, 30_000, 60_000, 120_000, 300_000}

// histogram counts how many values fell into each step. The last box is for
// everything above the highest step.
type histogram struct {
	boxes [len(steps) + 1]int64
	sumMs int64
}

func (h *histogram) add(ms int64) {
	box, _ := slices.BinarySearch(steps[:], ms) // the lowest step that is not below ms
	h.boxes[box]++
	h.sumMs += ms
}

func (h *histogram) count() (n int64) {
	for _, box := range h.boxes {
		n += box
	}
	return n
}

// The three things that are timed.
const (
	timeWaiting = iota
	timeProvider
	timeTotal // of requests that were answered
	timings
)

// core is what is also kept for the last minute.
type core struct {
	requests [4][22]int64
	replies  [4][6]int64
	calls    [realPriorities][7]int64
	times    [timings][realPriorities]histogram
}

// counts is every counter since the start. It holds numbers in fixed places and
// no pointers, so one assignment copies all of it.
type counts struct {
	core
	tenants    [MostTenants + 2][3]int64
	unlabelled [MostTenants + 2]int64
	failures   [8]int64
	left       [realPriorities][2]int64
	tokens     [realPriorities][2]int64
	seconds    [13]int64
	repeats    [realPriorities]int64
}

// The last minute is kept in slots of 10 s. The slot in use is not full yet, so
// all of them together cover between 60 and 70 s.
const (
	slotLength = 10 * time.Second
	slotCount  = 7
)

// slot is what ended within one stretch of 10 s.
type slot struct {
	number int64 // of the stretch, counted from the start; it says whether the slot is old
	core   core
}

// Now is what the proxy looks like at this moment. The lists are in the order
// chat, agents, batch.
type Now struct {
	Waiting    [realPriorities]int
	Longest    [realPriorities]time.Duration // that a waiting request has waited
	Running    [realPriorities]int           // calls in progress
	Places     int                           // most calls at once
	Kept       int                           // of those, kept for chat
	Requests   int                           // being handled
	MostAtOnce int                           // the safety limit for them
	Tokens     int                           // in stock
	TokenStock int                           // the most that fits; 0 if the budget is off
	Pause      time.Duration                 // the rest of a pause after a 429
	Breaker    string                        // empty if it is off
	NotCounted int64                         // requests that are in the log only, because counting crashed
}

// Registry holds the counters. One lock guards all of them, because a request
// changes many at once and a reader must see all of that or nothing.
type Registry struct {
	now     func() time.Time
	started time.Time
	named   []string       // tenants with a row; fixed at the start
	row     map[string]int // the same, by name; never written after New

	mu     sync.Mutex
	total  counts
	recent [slotCount]slot
}

// New prepares a Registry with a row for each named tenant, up to MostTenants.
// The others count together.
func New(named []string, now func() time.Time) *Registry {
	named = slices.Compact(slices.Sorted(slices.Values(named)))
	named = named[:min(len(named), MostTenants)]
	r := &Registry{now: now, started: now(), named: named, row: map[string]int{}}
	for i, name := range named {
		r.row[name] = i
	}
	return r
}

// tenantNames are the labels of the tenant rows, in order.
func (r *Registry) tenantNames() []string {
	return append(slices.Clone(r.named), noName, otherTenant)
}

func (r *Registry) tenantRow(name string) int {
	if i, known := r.row[name]; known {
		return i
	}
	if name == "default" { // what the proxy calls an app that gives no name
		return len(r.named)
	}
	return len(r.named) + 1
}

// position finds a word in a fixed list. An unknown one gets the last position.
func position(list []string, word string) int {
	if i := slices.Index(list, word); i >= 0 {
		return i
	}
	return len(list) - 1
}

// Count adds one request that has ended.
func (r *Registry) Count(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock() // also if this crashes
	number := int64(r.now().Sub(r.started) / slotLength)
	r.total.add(rec, r.tenantRow(rec.Tenant))
	s := &r.recent[number%slotCount]
	if s.number != number {
		*s = slot{number: number} // it was used a minute or more ago
	}
	s.core.add(rec)
}

func (c *core) add(rec Record) {
	p := position(priorities, rec.Priority)
	reply := replyGroup(rec)
	c.requests[p][position(reasons, rec.Reason)]++
	c.replies[p][reply]++
	if p >= realPriorities {
		return
	}
	calls, n := callsOf(rec)
	for _, call := range calls[:n] {
		c.calls[p][callGroup(call.status, call.errorIn200)]++
		if call.status > 0 {
			c.times[timeProvider][p].add(call.ms)
		}
	}
	// Those who gave up waiting count too. Without them, waiting would look
	// shorter than it is.
	if rec.Tries > 0 || rec.WaitMs > 0 {
		c.times[timeWaiting][p].add(rec.WaitMs)
	}
	if rec.Reason == reasonForwarded && reply == reply2xx && !rec.CutOff {
		c.times[timeTotal][p].add(rec.TimeMs)
	}
}

func (c *counts) add(rec Record, tenant int) {
	c.core.add(rec)
	if rec.SecondTry != "" {
		c.seconds[position(seconds, rec.SecondTry)]++
	}
	if rec.Tenant != "" {
		c.tenants[tenant][tenantOutcome(rec.Reason)]++
	}
	if rec.NoLabel {
		c.unlabelled[tenant]++
	}
	p := position(priorities, rec.Priority)
	if p >= realPriorities {
		return
	}
	calls, n := callsOf(rec)
	for _, call := range calls[:n] {
		if call.failure != "" {
			c.failures[position(failures, call.failure)]++
		}
		c.tokens[p][tokensReported] += int64(call.used)
		c.tokens[p][tokensKept] += int64(call.kept)
	}
	if rec.Reason == reasonClientLeft {
		when := leftBefore
		if rec.Tries > 0 {
			when = leftAfter
		}
		c.left[p][when]++
	}
	if rec.Repeat {
		c.repeats[p]++
	}
}

func tenantOutcome(reason string) int {
	switch reason {
	case reasonForwarded:
		return outcomePassedOn
	case reasonClientLeft:
		return outcomeLeft
	}
	return outcomeRefused
}

// call is one try that may have reached the provider.
type call struct {
	status     int
	errorIn200 bool
	failure    string
	ms         int64
	used, kept int // tokens
}

// callsOf takes a request apart into its tries. There are n of them, which is
// what Tries says. The main fields of a record belong to the last try, unless that
// one was never sent.
func callsOf(rec Record) (list [2]call, n int) {
	mainSent := rec.Reservation != "" && rec.Reservation != settledNotSent
	first := rec.Tries
	if mainSent {
		first--
	}
	if first > 0 {
		c := call{status: rec.FirstStatus, errorIn200: rec.FirstCode > 0, failure: rec.FirstFailure, ms: rec.FirstMs}
		if c.status == 0 { // nobody knows what the provider did, so the reservation stayed
			c.kept = rec.Reserved
		}
		list[n] = c
		n++
	}
	if mainSent {
		c := call{status: rec.CallStatus, errorIn200: rec.ErrorIn200, failure: rec.Failure, ms: rec.CallMs}
		switch rec.Reservation {
		case settledUsed:
			c.used = rec.Used
		case settledReturned:
		default:
			c.kept = rec.Reserved
		}
		list[n] = c
		n++
	}
	return list, n
}

func callGroup(status int, errorIn200 bool) int {
	switch {
	case errorIn200:
		return callErrorIn200
	case status == 429:
		return call429
	case status >= 500:
		return call5xx
	case status >= 400:
		return call4xx
	case status >= 300:
		return call3xx
	case status > 0:
		return call2xx
	}
	return callNoAnswer
}

func replyGroup(rec Record) int {
	switch {
	case rec.Status == 0:
		return replyNone
	case rec.Reason == reasonForwarded && rec.ErrorIn200:
		return replyErrorIn200
	case rec.Status >= 500:
		return reply5xx
	case rec.Status >= 400:
		return reply4xx
	case rec.Status >= 300:
		return reply3xx
	}
	return reply2xx
}

// copyAll takes a copy of everything under the lock. All work with the numbers
// is done afterwards, so a reader never holds up a request for long.
func (r *Registry) copyAll() (total counts, recent [slotCount]slot, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total, r.recent, r.now()
}

// lastMinute adds up the slots that are not too old, and says how much time they
// cover.
func lastMinute(recent [slotCount]slot, running time.Duration) (sum core, covers time.Duration) {
	current := int64(running / slotLength)
	for _, s := range recent {
		if s.number > current-slotCount && s.number <= current {
			sum.join(&s.core)
		}
	}
	oldest := max(current-slotCount+1, 0)
	return sum, running - time.Duration(oldest)*slotLength
}

func (c *core) join(other *core) {
	for p := range c.requests {
		for i := range c.requests[p] {
			c.requests[p][i] += other.requests[p][i]
		}
		for i := range c.replies[p] {
			c.replies[p][i] += other.replies[p][i]
		}
	}
	for p := range c.calls {
		for i := range c.calls[p] {
			c.calls[p][i] += other.calls[p][i]
		}
	}
	for t := range c.times {
		for p := range c.times[t] {
			c.times[t][p].sumMs += other.times[t][p].sumMs
			for i := range c.times[t][p].boxes {
				c.times[t][p].boxes[i] += other.times[t][p].boxes[i]
			}
		}
	}
}

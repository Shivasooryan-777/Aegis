// Package runguard keeps each agent run within its budget and notices an agent
// that repeats itself. It knows nothing about HTTP and is given its clock.
package runguard

import (
	"container/list"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// MaxNumber is the largest number of calls or tokens that can be set.
const MaxNumber = 1_000_000_000

const (
	// The worst of this many answers decides how much an estimate is raised.
	answersKept = 5
	// Smaller inputs count as this many tokens when an answer is compared with
	// its estimate. Every request has a few tokens of its own, and they would
	// make a tiny message look badly underestimated.
	smallestInput = 256

	longestWait = time.Minute
)

// Budget is what one run may use.
type Budget struct {
	Calls  int
	Tokens int
	Time   time.Duration
}

// Rule gives some runs of a tenant their own budget. An empty Prefix means all
// of them. A number of 0 is taken from the next wider rule.
type Rule struct {
	Tenant string
	Prefix string // what the run ID starts with
	Budget Budget
}

// Settings are fixed when the guard is made.
type Settings struct {
	Default Budget
	Rules   []Rule
	Idle    time.Duration // a run is forgotten after this long without a call
	MaxRuns int
}

// For finds the budget of a run: the longest matching rule, then the tenant's
// rule, then the default.
func (s Settings) For(tenant, id string) Budget {
	b, best := s.Default, -1
	for _, r := range s.Rules {
		if r.Tenant == tenant && r.Prefix == "" {
			b, best = r.Budget.or(s.Default), 0
		}
	}
	wider := b
	for _, r := range s.Rules {
		if r.Tenant == tenant && len(r.Prefix) > max(best, 0) && strings.HasPrefix(id, r.Prefix) {
			b, best = r.Budget.or(wider), len(r.Prefix)
		}
	}
	return b
}

func (b Budget) or(wider Budget) Budget {
	if b.Calls == 0 {
		b.Calls = wider.Calls
	}
	if b.Tokens == 0 {
		b.Tokens = wider.Tokens
	}
	if b.Time == 0 {
		b.Time = wider.Time
	}
	return b
}

func (b Budget) check() error {
	if b.Calls < 1 || b.Calls > MaxNumber || b.Tokens < 1 || b.Tokens > MaxNumber || b.Time <= 0 {
		return fmt.Errorf("a run needs calls and tokens from 1 to %d and a time above 0", MaxNumber)
	}
	return nil
}

// Why a call was refused.
var (
	ErrBudget   = errors.New("the budget of the run is used up")                 // final
	ErrReserved = errors.New("the rest of the budget is held by other calls")    // may change
	ErrTooMany  = errors.New("the guard cannot keep track of any more runs yet") // may change
)

// Limit names the part of the budget that a call ran into.
type Limit string

const (
	LimitCalls  Limit = "calls"
	LimitTokens Limit = "tokens"
	LimitTime   Limit = "time"
)

// Need is what a call may use, in tokens.
type Need struct {
	Input  int // an estimate, which can be too low
	Answer int // a real ceiling, because the provider enforces it
}

// State is what a run had used when the guard decided. It is for the log.
type State struct {
	Limit    Limit         // empty if the call was accepted
	Calls    int           // sent, or waiting to be sent
	Tokens   int           // really used
	Held     int           // held by calls that have not ended
	Reserved int           // for this call
	Wait     time.Duration // after ErrTooMany: when to try again
}

type key struct{ tenant, id string }

// learned compares the input that the provider counted with the estimate.
type learned struct{ real, estimate int64 }

type run struct {
	key     key
	budget  Budget
	started time.Time
	last    time.Time
	idle    *list.Element // its place among the idle runs; nil while a call is open

	sent    int // calls that reached the provider
	waiting int // accepted but not sent yet
	open    int // accepted and not settled; includes the waiting ones
	used    int64
	input   int64 // estimates of the open calls
	answer  int64
	answers [answersKept]learned
	next    int
}

// Guard keeps the budgets of all runs. One lock guards everything, so checking
// and reserving are one step and two calls cannot get the same last place.
type Guard struct {
	set Settings
	now func() time.Time

	mu   sync.Mutex
	runs map[key]*run
	idle *list.List // runs without an open call; the one silent for longest is first
}

// New prepares a Guard.
func New(set Settings, now func() time.Time) (*Guard, error) {
	if set.Idle <= 0 || set.MaxRuns < 1 {
		return nil, errors.New("the idle time and the number of runs must be above 0")
	}
	if err := set.Default.check(); err != nil {
		return nil, err
	}
	for _, r := range set.Rules {
		if err := r.Budget.or(set.Default).check(); err != nil {
			return nil, err
		}
	}
	return &Guard{set: set, now: now, runs: map[key]*run{}, idle: list.New()}, nil
}

// Seen notes that a run is still calling, whatever becomes of this call. So a
// run that keeps calling after its budget is used up is not forgotten and
// cannot get a new one. It returns how many silent runs were forgotten.
func (g *Guard) Seen(tenant, id string) (forgotten int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	forgotten = g.forget(now)
	if r := g.runs[key{tenant, id}]; r != nil {
		g.touch(r, now)
	}
	return forgotten
}

// forget drops the runs that have been silent for too long. Runs with an open
// call are not in the list of idle ones.
func (g *Guard) forget(now time.Time) (n int) {
	for e := g.idle.Front(); e != nil; e = g.idle.Front() {
		r := e.Value.(*run)
		if now.Sub(r.last) < g.set.Idle {
			break // the others were seen later
		}
		g.idle.Remove(e)
		delete(g.runs, r.key)
		n++
	}
	return n
}

func (g *Guard) touch(r *run, now time.Time) {
	r.last = now
	switch {
	case r.open > 0 && r.idle != nil:
		g.idle.Remove(r.idle)
		r.idle = nil
	case r.open == 0 && r.idle == nil:
		r.idle = g.idle.PushBack(r)
	case r.idle != nil:
		g.idle.MoveToBack(r.idle)
	}
}

// Reserve accepts one call and holds its place in the budget, or says why not.
// A retry by AEGIS uses it too: it settles the first try and then asks for one
// more call.
func (g *Guard) Reserve(tenant, id string, need Need) (*Reservation, State, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.forget(now)
	r, known := g.runs[key{tenant, id}]
	if !known {
		r = &run{budget: g.set.For(tenant, id), started: now}
	}
	tokens, limit, err := r.check(need, now)
	if known {
		g.touch(r, now) // also after a refusal
	}
	if err == nil && !known && len(g.runs) >= g.set.MaxRuns {
		err = ErrTooMany
	}
	state := r.state(limit)
	if err != nil {
		if err == ErrTooMany {
			state.Wait = g.untilRoom(now)
		}
		return nil, state, err
	}
	if !known {
		// Copies, or the run would keep the whole request header in memory.
		r.key = key{strings.Clone(tenant), strings.Clone(id)}
		g.runs[r.key] = r
	}
	r.open++
	r.waiting++
	r.input += int64(need.Input)
	r.answer += int64(need.Answer)
	g.touch(r, now)
	state = r.state("")
	state.Reserved = int(tokens)
	return &Reservation{g: g, run: r, need: need, tokens: tokens}, state, nil
}

// check decides about one more call and says how many tokens to hold for it.
//
// A refusal is final only if nothing can change it: time is up, enough calls
// have been sent, or the tokens really used leave no room for this request.
// Calls that wait may never be sent, and open calls may use less than they
// hold, so those refusals are temporary.
func (r *run) check(need Need, now time.Time) (tokens int64, limit Limit, err error) {
	most := int64(r.budget.Tokens)
	plain := int64(need.Input) + int64(need.Answer)
	raised := r.raise(int64(need.Input)) + int64(need.Answer)
	switch {
	case now.Sub(r.started) >= r.budget.Time:
		return 0, LimitTime, ErrBudget
	case r.sent >= r.budget.Calls:
		return 0, LimitCalls, ErrBudget
	case r.used+plain > most:
		return 0, LimitTokens, ErrBudget
	case r.sent+r.waiting >= r.budget.Calls:
		return 0, LimitCalls, ErrReserved
	case r.used+r.held()+raised <= most:
		return raised, "", nil
	case r.open == 0:
		// Only the raised estimate does not fit. A run must not be stuck because
		// of one odd answer, and without a new answer the estimate would never
		// come down. So one call may go by itself. It cannot take the run over
		// its budget by more than its own size.
		return plain, "", nil
	}
	return 0, LimitTokens, ErrReserved
}

// raise corrects an input estimate by the worst of the last few answers. It
// never lowers it. Both factors are at most about a billion, so this fits.
func (r *run) raise(input int64) int64 {
	most := input
	for _, a := range r.answers {
		if a.estimate > 0 {
			most = max(most, (input*a.real+a.estimate-1)/a.estimate)
		}
	}
	return most
}

func (r *run) held() int64 { return r.raise(r.input) + r.answer }

func (r *run) state(limit Limit) State {
	return State{Limit: limit, Calls: r.sent + r.waiting, Tokens: int(r.used), Held: int(r.held())}
}

// untilRoom is when the first idle run will be forgotten, up to a minute.
func (g *Guard) untilRoom(now time.Time) time.Duration {
	e := g.idle.Front()
	if e == nil {
		return longestWait
	}
	return min(max(g.set.Idle-now.Sub(e.Value.(*run).last), time.Second), longestWait)
}

// Reservation is one accepted call. All methods accept nil, which is a call
// that belongs to no run.
type Reservation struct {
	g       *Guard
	run     *run
	need    Need
	tokens  int64
	sent    bool
	settled bool
}

// Sent notes that the call is now going to the provider, so its place in the
// budget can no longer come back.
func (v *Reservation) Sent() {
	if v == nil {
		return
	}
	v.g.mu.Lock()
	defer v.g.mu.Unlock()
	if !v.sent && !v.settled {
		v.sent = true
		v.run.waiting--
		v.run.sent++
	}
}

// Ending says what a call used.
type Ending struct {
	Refused bool // the provider did no work: a 429, a 5xx or another error
	Known   bool // Used is what the provider counted; otherwise the reservation is kept
	Used    int
	Input   int // the input the provider counted; 0 if it did not say
}

// Settle ends a reservation. A call that was never sent gives everything back,
// whatever the ending says. Settling twice changes nothing.
func (v *Reservation) Settle(e Ending) {
	if v == nil {
		return
	}
	g, r := v.g, v.run
	g.mu.Lock()
	defer g.mu.Unlock()
	if v.settled {
		return
	}
	v.settled = true
	r.open--
	r.input -= int64(v.need.Input)
	r.answer -= int64(v.need.Answer)
	switch {
	case !v.sent:
		r.waiting--
	case e.Refused:
	case e.Known:
		r.used += int64(e.Used)
		if e.Input > 0 {
			r.answers[r.next] = learned{int64(e.Input), max(int64(v.need.Input), smallestInput)}
			r.next = (r.next + 1) % answersKept
		}
	default:
		r.used += v.tokens
	}
	g.touch(r, g.now())
}

package retry

import (
	"errors"
	"time"
)

// BreakerSettings are fixed when the breaker is made.
type BreakerSettings struct {
	Results    int           // how many results it looks at
	MinResults int           // with fewer it never opens
	Percent    int           // it opens when this share of them failed
	Expire     time.Duration // older results do not count
	OpenFor    time.Duration
	Successes  int           // tests in a row that close it
	HandOver   time.Duration // a test that takes longer lets the next one start
	TestTime   time.Duration // what a refused request is told to wait on top of OpenFor
}

// State is what the breaker lets through.
type State string

const (
	Closed  State = "closed"  // everything
	Open    State = "open"    // nothing
	Testing State = "testing" // one call at a time
)

// Outcome is how a call ended, as the breaker sees it.
type Outcome int

const (
	Neither Outcome = iota // it says nothing about the provider's health
	Good
	Bad
)

// Call is one call that the breaker let through. It belongs to the period in
// which it started: every change of state begins a new one.
type Call struct {
	period int
	test   bool
	ended  bool
}

// IsTest tells whether the call was a test.
func (c *Call) IsTest() bool { return c != nil && c.test }

// Event is something for the log.
type Event struct {
	At      time.Time
	What    string // opened, test_started, test_handed_over, test_ended or closed
	Failed  int    // for opened from closed: how many of the results failed
	Results int
}

type outcomeAt struct {
	at     time.Time
	failed bool
}

// Breaker stops calls to a provider that is failing. It has no lock of its own:
// the scheduler uses it under the scheduler's lock, together with the places.
type Breaker struct {
	set       BreakerSettings
	state     State
	period    int
	results   []outcomeAt // while closed; the oldest is first
	opened    time.Time
	successes int
	test      *Call // the one test, or nil
	testSince time.Time
	events    []Event
}

// mostEvents keeps the list short if nobody collects it.
const mostEvents = 100

// NewBreaker prepares a closed Breaker.
func NewBreaker(set BreakerSettings) (*Breaker, error) {
	if set.Results < 1 || set.MinResults < 1 || set.MinResults > set.Results || set.Percent < 1 || set.Percent > 100 || set.Successes < 1 {
		return nil, errors.New("the breaker needs numbers above 0, a percentage up to 100 and no more needed results than it looks at")
	}
	if set.Expire <= 0 || set.OpenFor <= 0 || set.HandOver <= 0 || set.TestTime < 0 {
		return nil, errors.New("the breaker's times must be above 0")
	}
	return &Breaker{set: set, state: Closed}, nil
}

// State works out the state at this moment. Time alone can end the open state,
// and can take the role of the test away from a call that hangs.
func (b *Breaker) State(now time.Time) State {
	if b.state == Open && now.Sub(b.opened) >= b.set.OpenFor {
		b.change(Testing)
	}
	if b.test != nil && now.Sub(b.testSince) >= b.set.HandOver {
		// Only its role ends. The call goes on, and its result still counts:
		// cutting it off would keep the breaker shut for a provider that is
		// healthy but slow.
		b.test = nil
		b.note(now, Event{What: "test_handed_over"})
	}
	return b.state
}

// Peek is State for someone who only looks: it says what State would say, and
// changes nothing.
func (b *Breaker) Peek(now time.Time) State {
	if b.state == Open && now.Sub(b.opened) >= b.set.OpenFor {
		return Testing
	}
	return b.state
}

// MayStart tells whether a call may start now. If not, wait is when that could
// change by itself.
func (b *Breaker) MayStart(now time.Time) (ok bool, wait time.Duration) {
	switch state := b.State(now); {
	case state == Open:
		return false, b.set.OpenFor - now.Sub(b.opened)
	case state == Testing && b.test != nil:
		return false, b.set.HandOver - now.Sub(b.testSince)
	}
	return true, 0
}

// Start notes a call that MayStart allowed.
func (b *Breaker) Start(now time.Time) *Call {
	state := b.State(now) // before the period is read: it can begin a new one
	c := &Call{period: b.period}
	if state == Testing {
		c.test = true
		b.test, b.testSince = c, now
		b.note(now, Event{What: "test_started"})
	}
	return c
}

// End takes the result of a call. Every call must come here once, whatever
// happened to it, or a test would keep its role until it is handed over. A
// second time does nothing.
func (b *Breaker) End(now time.Time, c *Call, how Outcome) {
	if c == nil || c.ended {
		return
	}
	c.ended = true
	b.State(now)
	if b.test == c {
		b.test = nil
	}
	// A call from an earlier period says how the provider was then. It must not
	// close the breaker, open it again or count as a test.
	if c.period != b.period {
		return
	}
	if c.test {
		b.endTest(now, how)
		return
	}
	if how == Neither {
		return
	}
	b.results = append(b.results, outcomeAt{now, how == Bad})
	if failed, all := b.count(now); all >= b.set.MinResults && failed*100 >= all*b.set.Percent {
		b.open(now, failed, all)
	}
}

func (b *Breaker) endTest(now time.Time, how Outcome) {
	switch how {
	case Neither:
		b.note(now, Event{What: "test_ended"})
	case Bad:
		b.open(now, 1, 1)
	case Good:
		if b.successes++; b.successes >= b.set.Successes {
			b.change(Closed)
			b.note(now, Event{What: "closed"})
			return
		}
		b.note(now, Event{What: "test_ended"})
	}
}

// count drops results that are too many or too old and adds up the rest.
func (b *Breaker) count(now time.Time) (failed, all int) {
	drop := max(len(b.results)-b.set.Results, 0)
	for drop < len(b.results) && now.Sub(b.results[drop].at) >= b.set.Expire {
		drop++
	}
	b.results = append(b.results[:0], b.results[drop:]...)
	for _, r := range b.results {
		if r.failed {
			failed++
		}
	}
	return failed, len(b.results)
}

func (b *Breaker) open(now time.Time, failed, all int) {
	b.change(Open)
	b.opened = now
	b.note(now, Event{What: "opened", Failed: failed, Results: all})
}

func (b *Breaker) change(to State) {
	b.state, b.test, b.successes, b.results = to, nil, 0, b.results[:0]
	b.period++
}

// RetryAfter is what a refused request is told, in whole seconds: the rest of
// the open time and some time for the tests.
func (b *Breaker) RetryAfter(now time.Time) time.Duration {
	wait := b.set.TestTime
	if b.State(now) == Open {
		wait += b.set.OpenFor - now.Sub(b.opened)
	}
	return max((wait + time.Second - 1).Truncate(time.Second), time.Second)
}

func (b *Breaker) note(now time.Time, e Event) {
	if e.At = now; len(b.events) < mostEvents {
		b.events = append(b.events, e)
	}
}

// Events hands over what has happened since the last time.
func (b *Breaker) Events() []Event {
	list := b.events
	b.events = nil
	return list
}

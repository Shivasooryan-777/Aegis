// Package scheduler decides which waiting request goes next.
//
// Overdue work goes first, then chat, then agents and batch in fixed shares.
// Within a class, tenants take turns. The package knows nothing about HTTP and
// is given its clock and its tokens.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Class is the kind of a request. Each class has its own waiting line.
type Class int

const (
	Interactive Class = iota // live chat
	Agent
	Batch
	classes // how many there are
)

// Tokens is the stock of tokens that calls use up. The scheduler calls it while
// holding its lock, so it must answer at once and never call the scheduler.
type Tokens interface {
	// Take takes n tokens if at least keep are left afterwards. Otherwise it
	// takes nothing and says how long it will be until there are enough. It is
	// never asked for more than the stock can hold: such requests must be
	// refused before they get in line.
	Take(now time.Time, n, keep int) (ok bool, wait time.Duration)
	// Return gives back the tokens of a request that was never sent.
	Return(n int)
}

// Unlimited always has enough. It stands in until the real budget exists.
type Unlimited struct{}

func (Unlimited) Take(time.Time, int, int) (bool, time.Duration) { return true, 0 }
func (Unlimited) Return(int)                                     {}

// Settings are fixed when the scheduler is made.
type Settings struct {
	Places     int           // calls that may run at once
	KeptPlaces int           // of those, how many agents and batch must leave for chat
	Lines      [classes]int  // how many requests may wait, for each class
	Overdue    time.Duration // when agents or batch go ahead of chat; 0 means never
	AgentShare int           // agent starts for each batch start
	KeptTokens int           // tokens that agents and batch must leave for chat
	Tokens     Tokens        // nil means Unlimited

	// After runs a function once, later, and returns a way to stop it. nil
	// means Go's own timers. Tests use a clock that they move by hand.
	After func(d time.Duration, f func()) (stop func() bool)
}

// Request is what the scheduler needs to know about a request.
type Request struct {
	Class  Class
	Tenant string
	Tokens int
}

// Why a request did not get a place.
var (
	ErrFull      = errors.New("the waiting line is full")
	ErrPushedOut = fmt.Errorf("pushed out for a tenant with fewer requests: %w", ErrFull)
	ErrLeft      = errors.New("the client left before its call started")
	ErrStopped   = errors.New("the scheduler has stopped")
)

// Turn says why a request went next.
type Turn string

const (
	TurnOverdue Turn = "overdue"
	TurnChat    Turn = "chat"
	TurnShare   Turn = "share"
)

type state int

const (
	waiting state = iota // in line
	granted              // holds a place, but its goroutine has not confirmed yet
	running              // holds a place, and its call may be sent
	done                 // holds nothing
)

// Ticket is one request. While it is granted or running it holds a place.
type Ticket struct {
	Request
	s       *Scheduler
	arrived time.Time
	ready   chan struct{} // closed when the waiting is over
	state   state
	pushed  bool // out of the line, for another tenant
	turn    Turn
	started time.Time
	before  memory    // what to go back to if the turn is never used
	early   time.Time // the early turn it used up, if any
}

// Turn says why this request went next.
func (t *Ticket) Turn() Turn { return t.turn }

// memory is what the scheduler remembers about earlier starts.
type memory struct {
	latest      *Ticket            // the last request to get a turn
	latestOf    [classes]*Ticket   // the same for each class
	lastStart   [classes]time.Time // zero if there was none
	agentStarts int                // since the last batch start, while batch waited
	overdueUsed [classes]bool      // had an overdue turn since chat last started
}

// Scheduler hands out the places. One lock guards everything that changes, so
// starting, leaving, giving back and stopping happen one at a time.
type Scheduler struct {
	set Settings
	now func() time.Time

	mu        sync.Mutex
	stopped   bool
	inUse     int                // places held by granted and running tickets
	lowInUse  int                // of those, held by agents and batch
	lines     [classes][]*Ticket // in order of arrival
	tenants   [classes][]string  // those with a request in line; the first is next
	memory    memory
	early     [classes]time.Time // when a class was given an early turn; zero if it has none
	earlyUsed [classes]bool      // no other early turn until a client stays to the end
	stopAlarm func() bool
	ended     bool          // whether average has a value yet
	average   time.Duration // how long places have been held lately
}

// New prepares a Scheduler.
func New(set Settings, now func() time.Time) (*Scheduler, error) {
	if set.Places < 1 {
		return nil, fmt.Errorf("%d places: at least 1 is needed", set.Places)
	}
	if set.KeptPlaces < 0 || set.KeptPlaces >= set.Places {
		return nil, fmt.Errorf("%d places kept for chat: it must be from 0 to %d, below the number of places", set.KeptPlaces, set.Places-1)
	}
	if set.Overdue < 0 || set.AgentShare < 0 || set.KeptTokens < 0 {
		return nil, errors.New("the overdue time, the agent share and the kept tokens must not be below 0")
	}
	for class, length := range set.Lines {
		if length < 0 {
			return nil, fmt.Errorf("line %d has a length below 0", class)
		}
	}
	if set.Tokens == nil {
		set.Tokens = Unlimited{}
	}
	if set.After == nil {
		set.After = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	return &Scheduler{set: set, now: now, stopAlarm: func() bool { return false }}, nil
}

// Admit waits for a place. On success the caller must Release the ticket when
// its call has ended. ctx is the client's: once it is cancelled the request is
// taken out of its line. The time spent waiting is returned in every case.
func (s *Scheduler) Admit(ctx context.Context, q Request) (*Ticket, time.Duration, error) {
	begun := s.now()
	t, err := s.add(q)
	if err != nil {
		return nil, 0, err
	}
	// Wait for whichever comes sooner. If both have happened, Go picks one at
	// random, so confirm does not trust the choice and looks for itself.
	select {
	case <-t.ready:
	case <-ctx.Done():
	}
	err = s.confirm(ctx, t)
	waited := s.now().Sub(begun)
	if err != nil {
		return nil, waited, err
	}
	return t, waited, nil
}

// add puts a new request in line. It gets a place at once if it may start.
func (s *Scheduler) add(q Request) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, ErrStopped
	}
	t := &Ticket{Request: q, s: s, arrived: s.now(), ready: make(chan struct{})}
	s.lines[q.Class] = append(s.lines[q.Class], t)
	if !slices.Contains(s.tenants[q.Class], q.Tenant) {
		s.tenants[q.Class] = append(s.tenants[q.Class], q.Tenant)
	}
	s.startNext()
	if t.state != waiting || len(s.lines[q.Class]) <= s.set.Lines[q.Class] {
		return t, nil
	}
	// It has to wait and there is no room.
	if other := s.toPushOut(t); other != nil {
		s.remove(other)
		other.state, other.pushed = done, true
		close(other.ready)
		return t, nil
	}
	s.remove(t)
	t.state = done
	return nil, ErrFull
}

// toPushOut finds the newest request of the tenant with the most in line. The
// new request's tenant must have at least 2 fewer, or two nearly equal tenants
// could keep pushing each other out. Only waiting requests are in a line, so
// one that has been given its turn is never chosen.
func (s *Scheduler) toPushOut(t *Ticket) *Ticket {
	line := s.lines[t.Class]
	count := map[string]int{}
	for _, other := range line {
		count[other.Tenant]++
	}
	count[t.Tenant]-- // not counting the new request itself
	var newest *Ticket
	for _, other := range line { // from old to new, so the last match is the newest
		if newest == nil || count[other.Tenant] >= count[newest.Tenant] {
			newest = other
		}
	}
	if count[newest.Tenant]-count[t.Tenant] < 2 {
		return nil
	}
	return newest
}

// remove takes a request out of its line, and forgets its tenant if that was
// the tenant's only one.
func (s *Scheduler) remove(t *Ticket) {
	line := s.lines[t.Class]
	i := slices.Index(line, t)
	line = slices.Delete(line, i, i+1)
	s.lines[t.Class] = line
	if !slices.ContainsFunc(line, func(other *Ticket) bool { return other.Tenant == t.Tenant }) {
		i := slices.Index(s.tenants[t.Class], t.Tenant)
		s.tenants[t.Class] = slices.Delete(s.tenants[t.Class], i, i+1)
	}
}

// confirm is the last step before a call is sent. It holds the same lock as
// Stop, so after Stop has begun no request gets past this point.
func (s *Scheduler) confirm(ctx context.Context, t *Ticket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	switch {
	case ctx.Err() != nil:
		err = ErrLeft
	case t.pushed:
		err = ErrPushedOut
	case s.stopped:
		err = ErrStopped
	default:
		t.state = running // the wait ended, and not for another reason: it has a place
		t.before = memory{}
		return nil
	}
	switch t.state {
	case waiting:
		s.remove(t)
	case granted: // it never used its turn, so its time says nothing about calls
		s.free(t)
		s.set.Tokens.Return(t.Tokens)
		s.forgetTurn(t)
	}
	t.state = done
	s.startNext() // others may have been waiting behind it
	return err
}

// forgetTurn undoes what a turn that was never used changed in the memory. If
// others have started since, only the class's own clock can still go back.
func (s *Scheduler) forgetTurn(t *Ticket) {
	switch {
	case s.memory.latest == t:
		s.memory = t.before
	case s.memory.latestOf[t.Class] == t:
		s.memory.lastStart[t.Class] = t.before.lastStart[t.Class]
	}
	if s.early[t.Class].IsZero() {
		s.early[t.Class] = t.early
	}
	t.before = memory{}
}

func (s *Scheduler) free(t *Ticket) {
	s.inUse--
	if t.Class != Interactive {
		s.lowInUse--
	}
}

// Ending says how a call ended.
type Ending int

const (
	ClientStayed        Ending = iota // whatever the provider answered
	ClientLeft                        // and the provider did nothing wrong
	ClientLeftAndFailed               // the provider failed too, or refused the call
)

// Release gives the place back after a call whose client stayed.
func (t *Ticket) Release() { t.End(ClientStayed) }

// End gives the place back and starts the next request. Calling it again does
// nothing.
//
// A call whose client left finished nothing, but its start has set back the
// clock of its class. So the class gets an early turn: its next request counts
// as overdue at once. That happens once in a row, and never when the provider
// is struggling.
func (t *Ticket) End(how Ending) {
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.state != running {
		return
	}
	t.state = done
	s.free(t)
	now := s.now()
	switch {
	case how == ClientStayed:
		s.earlyUsed[t.Class] = false
	case how == ClientLeft && t.Class != Interactive && !s.earlyUsed[t.Class]:
		s.early[t.Class], s.earlyUsed[t.Class] = now, true
	}
	held := now.Sub(t.started)
	if s.ended {
		held = s.average + (held-s.average)/5 // newer calls weigh more
	}
	s.average, s.ended = held, true
	s.startNext()
}

// startNext starts every request that may start now, and sets the alarm for the
// next moment at which that could change by itself. The caller holds the lock.
// It decides from the current state alone, so calling it once too often, or
// late, does no harm.
func (s *Scheduler) startNext() {
	s.stopAlarm()
	if s.stopped {
		return
	}
	now := s.now()
	tokenWait := time.Duration(-1) // nobody is waiting for tokens
	for s.inUse < s.set.Places {
		t, turn := s.choose(now)
		if t == nil {
			break
		}
		keep := 0
		if turn == TurnShare {
			keep = s.set.KeptTokens
		}
		// The place is known to be free, so tokens and place go together.
		ok, wait := s.set.Tokens.Take(now, t.Tokens, keep)
		if !ok {
			tokenWait = max(wait, 0) // its turn is held: nothing lower may start
			break
		}
		s.grant(t, turn, now)
	}
	s.setAlarm(now, tokenWait)
}

// choose picks the request whose turn it is, or none.
func (s *Scheduler) choose(now time.Time) (*Ticket, Turn) {
	if class, found := s.overdue(now); found {
		return s.head(class), TurnOverdue
	}
	if len(s.lines[Interactive]) > 0 {
		return s.head(Interactive), TurnChat
	}
	if s.lowInUse >= s.set.Places-s.set.KeptPlaces {
		return nil, ""
	}
	agents, batch := len(s.lines[Agent]) > 0, len(s.lines[Batch]) > 0
	switch {
	case batch && (!agents || s.memory.agentStarts >= s.set.AgentShare):
		return s.head(Batch), TurnShare
	case agents:
		return s.head(Agent), TurnShare
	}
	return nil, ""
}

// head is the oldest request of the tenant whose turn it is.
func (s *Scheduler) head(class Class) *Ticket {
	line := s.lines[class]
	return line[slices.IndexFunc(line, func(t *Ticket) bool { return t.Tenant == s.tenants[class][0] })]
}

// overdue finds the class that has waited longest past the limit.
func (s *Scheduler) overdue(now time.Time) (Class, bool) {
	best, found := Agent, false
	for _, class := range []Class{Agent, Batch} {
		since, counts := s.waitingSince(class)
		if counts && now.Sub(since) >= s.set.Overdue {
			if other, _ := s.waitingSince(best); !found || since.Before(other) {
				best, found = class, true
			}
		}
	}
	return best, found
}

// waitingSince is the later of the class's last start and the arrival of its
// oldest waiting request, or sooner if it has an early turn. counts is false if the class cannot become overdue
// now: nothing waits, or chat waits and is owed a start before this class goes
// ahead of it again. Without that rule, slow calls could make both classes
// overdue all the time, and chat would never get a place.
func (s *Scheduler) waitingSince(class Class) (since time.Time, counts bool) {
	line := s.lines[class]
	if len(line) == 0 || s.set.Overdue == 0 {
		return time.Time{}, false
	}
	since = line[0].arrived
	if last := s.memory.lastStart[class]; last.After(since) {
		since = last
	}
	// An early turn is for a request that is waiting already or arrives within
	// the overdue time. It makes the class overdue from that moment on.
	if early := s.early[class]; !early.IsZero() && !line[0].arrived.After(early.Add(s.set.Overdue)) {
		if from := early.Add(-s.set.Overdue); from.Before(since) {
			since = from
		}
	}
	return since, !(s.memory.overdueUsed[class] && len(s.lines[Interactive]) > 0)
}

// grant gives a request its place and remembers the start.
func (s *Scheduler) grant(t *Ticket, turn Turn, now time.Time) {
	t.before = s.memory
	t.before.latest, t.before.latestOf = nil, [classes]*Ticket{} // or old tickets would never be freed
	t.early, s.early[t.Class] = s.early[t.Class], time.Time{}
	s.remove(t)
	// If the tenant has more in line, it goes to the back of the row.
	if row := s.tenants[t.Class]; len(row) > 0 && row[0] == t.Tenant {
		s.tenants[t.Class] = append(slices.Delete(row, 0, 1), t.Tenant)
	}
	t.state, t.turn, t.started = granted, turn, now
	s.inUse++
	m := &s.memory
	m.latest, m.latestOf[t.Class], m.lastStart[t.Class] = t, t, now
	switch t.Class {
	case Interactive:
		m.overdueUsed = [classes]bool{}
	case Agent:
		s.lowInUse++
		if len(s.lines[Batch]) > 0 {
			m.agentStarts++
		}
	case Batch:
		s.lowInUse++
		m.agentStarts = 0
	}
	if turn == TurnOverdue && len(s.lines[Interactive]) > 0 {
		m.overdueUsed[t.Class] = true
	}
	close(t.ready) // "your turn"
}

// setAlarm makes the scheduler look again when there will be enough tokens or
// when a class becomes overdue, whichever comes sooner. Without a free place
// there is nothing to wake up for: the end of a call starts the next one.
func (s *Scheduler) setAlarm(now time.Time, tokenWait time.Duration) {
	if s.inUse >= s.set.Places {
		return
	}
	next := tokenWait
	for _, class := range []Class{Agent, Batch} {
		since, counts := s.waitingSince(class)
		if left := s.set.Overdue - now.Sub(since); counts && left > 0 && (next < 0 || left < next) {
			next = left
		}
	}
	if next < 0 {
		return
	}
	// Rounded up, and never 0: an alarm that rings a little early finds a small
	// rest and waits for that, and cannot ring again and again without a pause.
	next = max((next + time.Millisecond - 1).Truncate(time.Millisecond), time.Millisecond)
	s.stopAlarm = s.set.After(next, s.ring)
}

// ring runs in a goroutine of its own when the alarm goes off.
func (s *Scheduler) ring() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startNext()
}

// Stop ends the waiting of every request in line and starts nothing new. A
// request that has a place but is not confirmed yet does not start either.
// Running calls are left alone.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.stopAlarm()
	for class, line := range s.lines {
		for _, t := range line {
			t.state = done
			close(t.ready)
		}
		s.lines[class], s.tenants[class] = nil, nil
	}
}

const (
	firstRetryAfter = 2 * time.Second // before any call has ended
	minRetryAfter   = time.Second
	maxRetryAfter   = time.Minute
)

// RetryAfter suggests, in whole seconds, when to try again after ErrFull. It is
// the time a call has held its place lately: about one full set of places comes
// free in that time, so the line should have moved.
func (s *Scheduler) RetryAfter() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		return firstRetryAfter
	}
	up := (s.average + time.Second - 1).Truncate(time.Second)
	return min(max(up, minRetryAfter), maxRetryAfter)
}

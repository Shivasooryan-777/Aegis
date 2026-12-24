// Package scheduler decides which waiting request goes next.
//
// It knows nothing about HTTP and is given its clock. For now requests start
// in the order they arrived, whatever their class.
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
	Interactive Class = iota
	Agent
	Batch
	classes // how many there are
)

// Settings are fixed when the scheduler is made.
type Settings struct {
	Places int          // calls that may run at once
	Lines  [classes]int // how many requests may wait, for each class
}

// Why a request did not get a place.
var (
	ErrFull    = errors.New("the waiting line is full")
	ErrLeft    = errors.New("the client left before its call started")
	ErrStopped = errors.New("the scheduler has stopped")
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
	s       *Scheduler
	class   Class
	number  uint64        // order of arrival
	ready   chan struct{} // closed when the waiting is over
	state   state
	started time.Time
}

// Scheduler hands out the places. One lock guards everything that changes, so
// starting, leaving, giving back and stopping happen one at a time.
type Scheduler struct {
	set Settings
	now func() time.Time

	mu      sync.Mutex
	stopped bool
	inUse   int // places held by granted and running tickets
	arrived uint64
	lines   [classes][]*Ticket
	ended   bool          // whether average has a value yet
	average time.Duration // how long places have been held lately
}

// New prepares a Scheduler.
func New(set Settings, now func() time.Time) (*Scheduler, error) {
	if set.Places < 1 {
		return nil, fmt.Errorf("%d places: at least 1 is needed", set.Places)
	}
	for class, length := range set.Lines {
		if length < 0 {
			return nil, fmt.Errorf("line %d has a length below 0", class)
		}
	}
	return &Scheduler{set: set, now: now}, nil
}

// Enter waits for a place. On success the caller must Release the ticket when
// its call has ended. ctx is the client's: once it is cancelled the request is
// taken out of its line. The time spent waiting is returned in every case.
func (s *Scheduler) Enter(ctx context.Context, class Class) (*Ticket, time.Duration, error) {
	begun := s.now()
	t, err := s.join(class)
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

// join puts a new request in line. It gets a place at once if one is free.
func (s *Scheduler) join(class Class) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, ErrStopped
	}
	// Nobody waits while a place is free, so a free place means no line.
	if s.inUse >= s.set.Places && len(s.lines[class]) >= s.set.Lines[class] {
		return nil, ErrFull
	}
	s.arrived++
	t := &Ticket{s: s, class: class, number: s.arrived, ready: make(chan struct{})}
	s.lines[class] = append(s.lines[class], t)
	s.startNext()
	return t, nil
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
	case s.stopped:
		err = ErrStopped
	default:
		t.state = running // the wait ended, and not for another reason: it has a place
		return nil
	}
	switch t.state {
	case waiting:
		line := s.lines[t.class]
		i := slices.Index(line, t)
		s.lines[t.class] = slices.Delete(line, i, i+1)
	case granted: // it never used its place, so its time says nothing about calls
		s.inUse--
		s.startNext()
	}
	t.state = done
	return err
}

// Release gives the place back and starts the next request. Calling it again
// does nothing.
func (t *Ticket) Release() {
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.state != running {
		return
	}
	t.state = done
	s.inUse--
	held := s.now().Sub(t.started)
	if s.ended {
		held = s.average + (held-s.average)/5 // newer calls weigh more
	}
	s.average, s.ended = held, true
	s.startNext()
}

// startNext hands out free places. The caller holds the lock.
func (s *Scheduler) startNext() {
	for !s.stopped && s.inUse < s.set.Places {
		class, found := s.oldest()
		if !found {
			return
		}
		t := s.lines[class][0]
		s.lines[class] = slices.Delete(s.lines[class], 0, 1)
		t.state, t.started = granted, s.now()
		s.inUse++
		close(t.ready) // "your turn"
	}
}

// oldest finds the class whose first request arrived earliest.
func (s *Scheduler) oldest() (Class, bool) {
	best, found := Class(0), false
	for class, line := range s.lines {
		if len(line) > 0 && (!found || line[0].number < s.lines[best][0].number) {
			best, found = Class(class), true
		}
	}
	return best, found
}

// Stop ends the waiting of every request in line and starts nothing new. A
// request that has a place but is not confirmed yet does not start either.
// Running calls are left alone.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for class, line := range s.lines {
		for _, t := range line {
			t.state = done
			close(t.ready)
		}
		s.lines[class] = nil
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

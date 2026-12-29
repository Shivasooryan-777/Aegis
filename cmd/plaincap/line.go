package main

import (
	"context"
	"errors"
	"slices"
	"sync"
)

var errFull = errors.New("too many requests are waiting")

// line lets a fixed number of calls run at once. Everyone else waits.
//
// Each waiting request has a channel of its own. Closing that channel tells the
// request that it is its turn. If a place is free, nobody is waiting.
type line struct {
	chatFirst bool
	room      int // how many may wait

	mu    sync.Mutex // whoever holds it may read and change what is below
	free  int
	first []chan struct{} // chat, but only with chatFirst
	rest  []chan struct{} // everyone else, in the order of arrival
}

func newLine(places, room int, chatFirst bool) *line {
	return &line{free: places, room: room, chatFirst: chatFirst}
}

// wait returns nil when the request has a place. Its owner must then call done.
// It returns an error, and gives no place, if the client leaves or if too many
// are waiting.
func (l *line) wait(ctx context.Context, chat bool) error {
	l.mu.Lock()
	if l.free > 0 {
		l.free--
		l.mu.Unlock()
		return nil
	}
	if len(l.first)+len(l.rest) >= l.room {
		l.mu.Unlock()
		return errFull
	}
	mine, turn := &l.rest, make(chan struct{})
	if chat && l.chatFirst {
		mine = &l.first
	}
	*mine = append(*mine, turn)
	l.mu.Unlock()

	// Wait for whichever comes sooner: the turn, or the client leaving.
	select {
	case <-turn:
		if ctx.Err() == nil {
			return nil
		}
	case <-ctx.Done():
	}

	// The client left. If its turn came at the same moment, the place goes on
	// to the next one.
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(*mine, turn); i >= 0 {
		*mine = slices.Delete(*mine, i, i+1)
	} else {
		l.next()
	}
	return ctx.Err()
}

// done gives a place back.
func (l *line) done() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next()
}

// next gives one place to whoever has waited longest, chat before the others if
// it has a line of its own. The caller holds the lock.
func (l *line) next() {
	for _, waiting := range []*[]chan struct{}{&l.first, &l.rest} {
		if len(*waiting) > 0 {
			close((*waiting)[0])
			*waiting = slices.Delete(*waiting, 0, 1)
			return
		}
	}
	l.free++
}

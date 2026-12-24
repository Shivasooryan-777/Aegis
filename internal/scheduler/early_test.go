package scheduler

import (
	"fmt"
	"testing"
	"time"
)

// busy gives a table where 3 batch requests use every place that is not kept
// for chat, so another one starts only when batch is overdue.
func busy(t *testing.T) (b *table, calls []*Ticket) {
	b = newTable(t, 9500, nil)
	for i := range 3 {
		calls = append(calls, b.add(fmt.Sprint("call", i), batch(10)))
	}
	b.want("before", "call0 call1 call2")
	b.clock.advance(time.Second)
	return b, calls
}

func (b *table) wantTurn(name string, turn Turn) {
	b.t.Helper()
	for ticket, n := range b.names {
		if n == name && ticket.turn != turn {
			b.t.Errorf("%s had the turn %q, want %q", name, ticket.turn, turn)
		}
	}
}

// hold keeps every place for chat from now on. The places of calls that end
// would otherwise let the next request start by the normal share, and the test
// could not tell the difference.
func hold(b *table) { b.s.set.KeptPlaces = b.s.set.Places }

func TestEarlyTurn(t *testing.T) {
	t.Run("the next request goes at once when the call ends", func(t *testing.T) {
		b, calls := busy(t)
		hold(b)
		b.add("next", batch(10))
		b.want("the client has left, but its call still runs", "")
		b.clock.advance(time.Second)
		b.want("still running", "")
		calls[0].End(ClientLeft)
		b.want("the call has ended", "next")
		b.wantTurn("next", TurnOverdue)
	})
	t.Run("it is for one request", func(t *testing.T) {
		b, calls := busy(t)
		hold(b)
		b.add("one", batch(10))
		b.add("two", batch(10))
		calls[0].End(ClientLeft)
		b.want("one early turn", "one")
		b.clock.advance(4999 * time.Millisecond)
		b.want("the normal 5 s again", "")
		b.clock.advance(time.Millisecond)
		b.want("overdue", "two")
	})
	for _, tt := range []struct {
		after time.Duration
		early bool
	}{{0, true}, {4999 * time.Millisecond, true}, {5001 * time.Millisecond, false}, {time.Minute, false}} {
		t.Run(fmt.Sprint("a request that arrives after ", tt.after), func(t *testing.T) {
			b, calls := busy(t)
			hold(b)
			calls[0].End(ClientLeft)
			b.clock.advance(tt.after)
			b.add("late", batch(10))
			if tt.early {
				b.want("in time", "late")
				return
			}
			b.want("too late for the early turn", "")
			b.clock.advance(4999 * time.Millisecond)
			b.want("its own 5 s", "")
			b.clock.advance(time.Millisecond)
			b.want("overdue", "late")
		})
	}
	t.Run("once in a row", func(t *testing.T) {
		b, calls := busy(t)
		hold(b)
		calls[0].End(ClientLeft)
		second := b.add("second", batch(10))
		b.want("the first early turn", "second")
		second.End(ClientLeft)
		b.add("third", batch(10))
		b.want("no second one in a row", "")
		calls[1].End(ClientStayed)
		b.want("a client that stays gives nothing by itself", "")
		calls[2].End(ClientLeft)
		b.want("but the next early turn is possible again", "third")
	})
	t.Run("chat is still owed a start", func(t *testing.T) {
		b := newTable(t, 9500, func(s *Settings) { s.Places, s.KeptPlaces = 2, 1 })
		b.add("chat0", chat(10))
		batch0 := b.add("batch0", batch(10))
		b.want("both places", "chat0 batch0")
		b.add("batch1", batch(10))
		b.add("batch2", batch(10))
		b.add("chat1", chat(10))
		b.add("chat2", chat(10))
		b.clock.advance(5 * time.Second)
		b.order[0].Release()
		b.want("batch is overdue", "batch1")
		batch0.End(ClientLeft)
		b.want("an early turn, but chat comes first", "chat1")
		b.order[4].Release()
		b.want("then the early turn", "batch2")
		b.wantTurn("batch2", TurnOverdue)
	})
	t.Run("not when the provider failed", func(t *testing.T) {
		b, calls := busy(t)
		hold(b)
		b.add("next", batch(10))
		calls[0].End(ClientLeftAndFailed)
		b.want("no early turn", "")
		calls[1].End(ClientStayed) // here the provider's answer does not matter
		b.want("the client stayed", "")
		b.clock.advance(5 * time.Second)
		b.want("the normal 5 s", "next")
	})
	t.Run("an early turn that is not used comes back", func(t *testing.T) {
		b, calls := busy(t)
		hold(b)
		gone := b.add("gone", batch(10))
		b.add("next", batch(10))
		calls[0].End(ClientLeft)
		if gone.state != granted {
			t.Fatal("not granted")
		}
		b.leave(gone)
		b.want("the next one uses it", "next")
	})
	t.Run("chat clients that leave change nothing", func(t *testing.T) {
		b := newTable(t, 9500, nil)
		first := b.add("chat", chat(10))
		b.started()
		first.End(ClientLeft)
		if !b.s.early[Interactive].IsZero() || b.s.inUse != 0 {
			t.Error("chat was given an early turn")
		}
	})
}

// Batch and agent clients always leave, with chat that never stops coming.
func TestClientsThatAlwaysLeaveDoNotStarveChat(t *testing.T) {
	b := newTable(t, 0, func(s *Settings) { s.Places, s.KeptPlaces = 1, 0 })
	starts := map[string]int{}
	inARow, most := 0, 0
	for range 6000 { // 10 minutes in steps of 0.1 s
		for range 3 - len(b.s.lines[Interactive]) {
			b.add("chat", chat(400))
		}
		for range 3 - len(b.s.lines[Agent]) {
			b.add("agent", agent(10))
		}
		for range 3 - len(b.s.lines[Batch]) {
			b.add("batch", batch(10))
		}
		b.clock.advance(100 * time.Millisecond)
		name := b.started()
		if name != "" {
			starts[name]++
			inARow++
			if name == "chat" {
				inARow = 0
			}
			most = max(most, inARow)
		}
		for _, ticket := range b.order {
			if ticket.state == running && b.clock.now.Sub(ticket.started) >= 2*time.Second {
				if ticket.Class == Interactive {
					ticket.Release()
				} else {
					ticket.End(ClientLeft)
				}
			}
		}
		b.order = notDone(b.order)
	}
	t.Logf("starts in 10 minutes: %v, at most %d in a row without chat", starts, most)
	if starts["chat"] < 90 || most > 2 {
		t.Error("chat was starved")
	}
}

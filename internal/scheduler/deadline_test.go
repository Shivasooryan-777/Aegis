package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
)

// realTable uses the real budget with the starting values of docs/DESIGN.md.
func realTable(t *testing.T, startPercent int, change func(*Settings)) (*table, *budget.Budget) {
	t.Helper()
	b := newTable(t, 0, change)
	limits, err := budget.New(budget.Settings{TokensPerMinute: 120_000, TokenStock: 10_000, MarginPercent: 5, StartPercent: startPercent}, b.clock.now)
	if err != nil {
		t.Fatal(err)
	}
	b.s.set.Tokens = limits
	return b, limits
}

func (b *table) addUntil(name string, q Request, wait time.Duration) *Ticket {
	b.t.Helper()
	ticket, err := b.s.addBefore(q, b.clock.now.Add(wait))
	if err != nil {
		b.t.Fatal(err)
	}
	b.names[ticket] = name
	b.order = append(b.order, ticket)
	return ticket
}

func TestDeadlineInLine(t *testing.T) {
	t.Run("the alarm takes it out, and the next one goes", func(t *testing.T) {
		b, limits := realTable(t, 0, nil)
		big := b.addUntil("big", chat(9000), 2*time.Second)
		b.add("small", chat(4000)) // there at 2.1 s, behind big
		b.clock.advance(1999 * time.Millisecond)
		if big.expired {
			t.Error("too early")
		}
		b.clock.advance(time.Millisecond)
		if err := b.s.confirm(t.Context(), big); !errors.Is(err, ErrDeadline) {
			t.Errorf("got %v", err)
		}
		b.want("not enough yet", "")
		b.clock.advance(106 * time.Millisecond)
		b.want("the next one", "small")
		if left := limits.Level(b.clock.now); left > 5 {
			t.Errorf("%d tokens left", left)
		}
	})
	t.Run("with every place taken", func(t *testing.T) {
		b, _ := realTable(t, 100, single)
		b.add("first", chat(10))
		b.started()
		late := b.addUntil("late", batch(10), time.Second)
		b.clock.advance(time.Second)
		if !late.expired || len(b.s.lines[Batch]) != 0 || len(b.s.tenants[Batch]) != 0 {
			t.Error("still in line")
		}
	})
	t.Run("already passed on arrival", func(t *testing.T) {
		b, limits := realTable(t, 100, nil)
		late := b.addUntil("late", chat(10), 0)
		if err := b.s.confirm(t.Context(), late); !errors.Is(err, ErrDeadline) || limits.Level(b.clock.now) != 9500 || b.s.inUse != 0 {
			t.Errorf("got %v, %d places", err, b.s.inUse)
		}
	})
}

// Client left, stopping, deadline, turn: the order when all come together.
func TestSameMoment(t *testing.T) {
	gone := func() context.Context { return cancelled(t) }
	for _, tt := range []struct {
		name       string
		ctx        func() context.Context
		stop, late bool
		want       error
	}{
		{"all", gone, true, true, ErrLeft},
		{"left and deadline", gone, false, true, ErrLeft},
		{"stopping and deadline", t.Context, true, true, ErrStopped},
		{"deadline and turn", t.Context, false, true, ErrDeadline},
		{"turn", t.Context, false, false, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, limits := realTable(t, 100, nil)
			ticket := b.addUntil("a", batch(1000), time.Second)
			if ticket.state != granted {
				t.Fatal("it should have its turn")
			}
			if tt.stop {
				b.s.Stop()
			}
			if tt.late {
				b.clock.now = b.clock.now.Add(time.Second)
			}
			err := b.s.confirm(tt.ctx(), ticket)
			level, places := limits.Level(b.clock.now), b.s.inUse
			if !errors.Is(err, tt.want) || (err == nil) != (tt.want == nil) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if err != nil && (level != 9500 || places != 0) {
				t.Errorf("never sent, but %d tokens and %d places in use", level, places)
			}
		})
	}
}

func TestPause(t *testing.T) {
	b, _ := realTable(t, 100, nil)
	first, second := b.add("first", chat(10)), b.add("second", chat(10))
	b.started()
	b.add("overdue", batch(10)) // starts at once: a place is free
	b.want("before the pause", "overdue")
	first.Finish(Result{Settled: true, Pause: 8 * time.Second})
	b.add("chat", chat(10))
	b.add("batch", batch(10))
	b.want("nothing starts, though places and tokens are free", "")
	b.clock.advance(3 * time.Second)
	second.Finish(Result{Settled: true, Pause: time.Second})
	b.clock.advance(4999 * time.Millisecond)
	b.want("a shorter pause does not end the longer one, and overdue work waits", "")
	b.clock.advance(time.Millisecond)
	b.want("over", "chat batch")
	if turn := b.order[4].Turn(); turn != TurnOverdue {
		t.Errorf("batch had the turn %q", turn)
	}
	if got := b.order[3].Blocked(); got != (Blocked{Pause: 8 * time.Second}) {
		t.Errorf("chat waited for %+v", got)
	}
	// It gets longer, but not shorter.
	b.order[3].Finish(Result{Pause: time.Second})
	b.order[4].Finish(Result{Pause: 3 * time.Second})
	b.add("last", chat(10))
	b.clock.advance(2999 * time.Millisecond)
	b.want("the longer one counts", "")
	b.clock.advance(time.Millisecond)
	b.want("over", "last")
}

// Every way a call can end, seen from the scheduler. Twice changes nothing.
func TestSettledOnce(t *testing.T) {
	for _, tt := range []struct {
		name string
		r    Result
		left int
	}{
		{"kept", Result{}, 8000},
		{"client left", Result{Ending: ClientLeft}, 8000},
		{"used less", Result{Settled: true, Used: 400}, 9100},
		{"used more", Result{Settled: true, Used: 3000}, 6500},
		{"refused", Result{Settled: true}, 9500},
		{"never sent", Result{NotSent: true}, 9500},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, limits := realTable(t, 100, nil)
			ticket := b.add("a", chat(1500))
			b.started()
			for range 3 {
				ticket.Finish(tt.r)
			}
			ticket.Release()
			if got := limits.Level(b.clock.now); got != tt.left || b.s.inUse != 0 {
				t.Errorf("%d tokens, want %d; %d places in use", got, tt.left, b.s.inUse)
			}
		})
	}
}

// Tokens that come back let the next request go at once.
func TestSettlingWakesTheNext(t *testing.T) {
	b, _ := realTable(t, 100, nil)
	first := b.add("first", chat(9000))
	b.started()
	b.add("next", chat(5000))
	b.want("only 500 left", "")
	first.Finish(Result{Settled: true, Used: 1000})
	b.want("8,000 came back", "next")
}

func TestWhatItWaitedFor(t *testing.T) {
	b, _ := realTable(t, 0, single)
	b.add("a", chat(1900)) // 1 s of tokens
	b.add("b", chat(0))
	b.clock.advance(time.Second)
	b.want("tokens", "a")
	b.clock.advance(2 * time.Second)
	b.order[0].Release()
	b.want("place", "b")
	if got := b.order[1].Blocked(); got != (Blocked{Tokens: time.Second, Place: 2 * time.Second}) {
		t.Errorf("b waited for %+v", got)
	}
}

package scheduler

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
)

func watchedTable(t *testing.T) *table {
	t.Helper()
	b := newTable(t, 0, nil)
	limits, err := budget.New(budget.Settings{TokensPerMinute: 120_000, TokenStock: 10_000, MarginPercent: 5, StartPercent: 100,
		Debt: 20 * time.Second}, b.clock.now)
	if err != nil {
		t.Fatal(err)
	}
	b.s.set.Tokens = limits
	b.s.set.Breaker = testBreaker(t)
	return b
}

func TestSnapshot(t *testing.T) {
	b := watchedTable(t)
	b.s.set.Breaker = nil
	for i := range 4 {
		b.add(fmt.Sprint("batch", i), batch(1000))
	}
	b.add("chat", chat(500))
	b.started()
	b.clock.advance(1200 * time.Millisecond)
	b.add("late", batch(1000))
	want := Snapshot{Waiting: [classes]int{0, 0, 2}, Longest: [classes]time.Duration{0, 0, 1200 * time.Millisecond},
		Running: [classes]int{1, 0, 3}, Tokens: 9500 - 3500 + 1900*12/10}
	if got := b.s.Snapshot(); got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	b.order[0].Finish(Result{Pause: 3 * time.Second})
	b.clock.advance(time.Second)
	if got := b.s.Snapshot(); got.Pause != 2*time.Second || got.Running[Batch] != 2 {
		t.Errorf("got %+v", got)
	}
}

// The same long and mixed day twice: in one of them somebody looks before and
// after every step. Every start, every alarm and the tokens must be the same.
func TestLookingChangesNothing(t *testing.T) {
	day := func(seed uint64, looking bool) (starts []string, end Snapshot) {
		chance := rand.New(rand.NewPCG(seed, 1))
		b := watchedTable(t)
		look := func() {
			if looking {
				b.s.Snapshot()
			}
		}
		var open []*Ticket
		for i := range 600 {
			look()
			b.clock.advance(time.Duration(chance.IntN(400)) * time.Millisecond)
			look()
			q := []Request{chat(400), agent(700), batch(1200), {Batch, "other", 900}}[chance.IntN(4)]
			q.Tokens += chance.IntN(300)
			if ticket, err := b.s.add(q); err != nil {
				starts = append(starts, fmt.Sprint(i, " refused: ", err))
			} else {
				b.names[ticket] = fmt.Sprint(i)
				b.order = append(b.order, ticket)
			}
			look()
			for _, ticket := range b.order {
				if ticket.state == granted {
					if err := b.s.confirm(t.Context(), ticket); err != nil {
						t.Fatal(err)
					}
					open = append(open, ticket)
					starts = append(starts, fmt.Sprint(b.names[ticket], " ", ticket.Turn(), " at ", b.clock.now.UnixMilli(), " after ", ticket.Blocked()))
				}
			}
			b.order = slices.DeleteFunc(b.order, func(ticket *Ticket) bool { return ticket.state != waiting })
			look()
			if n := chance.IntN(3); len(open) > n {
				r := Result{Settled: true, Used: chance.IntN(1500), Health: retry.Good}
				switch chance.IntN(8) {
				case 0, 1, 2:
					r.Health = retry.Bad
				case 3:
					r.Pause, r.Health = time.Second, retry.Neither
				}
				open[n].Finish(r)
				open = slices.Delete(open, n, n+1)
			}
		}
		starts = append(starts, fmt.Sprint(b.clock.set, " alarms"))
		return starts, b.s.Snapshot()
	}
	breaker := false
	for seed := range uint64(10) {
		alone, end := day(seed, false)
		watched, endWatched := day(seed, true)
		if !reflect.DeepEqual(alone, watched) || end != endWatched {
			t.Fatalf("seed %d: looking changed something\n%v\n%v", seed, end, endWatched)
		}
		breaker = breaker || end.Breaker != retry.Closed
		if len(alone) < 100 {
			t.Errorf("seed %d: only %d starts", seed, len(alone))
		}
	}
	if !breaker {
		t.Error("the breaker never opened, so this proves too little")
	}
}

// fullLines has every place taken and every line full: 50, 50 and 100 waiting.
func fullLines(tb testing.TB) *Scheduler {
	tb.Helper()
	s, err := New(Settings{Places: 7, KeptPlaces: 3, Lines: [classes]int{50, 50, 100}, Overdue: time.Hour, AgentShare: 2}, time.Now)
	if err != nil {
		tb.Fatal(err)
	}
	for class, n := range []int{50, 50, 100} {
		for i := 0; len(s.lines[class]) < n; i++ {
			if _, err := s.add(Request{Class: Class(class), Tenant: fmt.Sprint(i % 20)}); err != nil {
				tb.Fatal(err)
			}
		}
	}
	// Looking at the tokens and the breaker is part of the work too.
	if s.set.Tokens, err = budget.New(budget.Settings{TokensPerMinute: 120_000, TokenStock: 10_000}, time.Now()); err != nil {
		tb.Fatal(err)
	}
	if s.set.Breaker, err = retry.NewBreaker(retry.BreakerSettings{Results: 20, MinResults: 10, Percent: 50, Expire: time.Minute,
		OpenFor: 3 * time.Second, Successes: 2, HandOver: 10 * time.Second, TestTime: 3 * time.Second}); err != nil {
		tb.Fatal(err)
	}
	return s
}

func TestSnapshotWithFullLines(t *testing.T) {
	s := fullLines(t)
	if got := s.Snapshot(); got.Waiting != [classes]int{50, 50, 100} {
		t.Fatalf("%+v", got)
	}
	// It does the same work for 200 waiting requests as for none, and takes no
	// memory. Time is only printed: a busy computer must not fail the test.
	if n := testing.AllocsPerRun(100, func() { s.Snapshot() }); n != 0 {
		t.Errorf("%v pieces of memory", n)
	}
}

func BenchmarkSnapshot(b *testing.B) {
	empty, err := New(Settings{Places: 7, Lines: [classes]int{50, 50, 100}}, time.Now)
	if err != nil {
		b.Fatal(err)
	}
	for name, s := range map[string]*Scheduler{"nobody waits": empty, "200 wait": fullLines(b)} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				s.Snapshot()
			}
		})
	}
}

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/retry"
)

func testBreaker(t *testing.T) *retry.Breaker {
	t.Helper()
	b, err := retry.NewBreaker(retry.BreakerSettings{Results: 20, MinResults: 10, Percent: 50, Expire: time.Minute, OpenFor: 3 * time.Second,
		Successes: 2, HandOver: 10 * time.Second, TestTime: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// breakerTable has a breaker and tokens for everything.
func breakerTable(t *testing.T, change func(*Settings)) *table {
	t.Helper()
	return newTable(t, 9500, func(s *Settings) {
		s.Breaker = testBreaker(t)
		if change != nil {
			change(s)
		}
	})
}

func end(t *Ticket, how retry.Outcome) { t.Finish(Result{Health: how}) }

// trip opens the breaker with ten failed chat calls.
func (b *table) trip() {
	b.t.Helper()
	for range 10 {
		ticket, err := b.s.add(chat(0))
		if err != nil {
			b.t.Fatal(err)
		}
		if err := b.s.confirm(b.t.Context(), ticket); err != nil {
			b.t.Fatal(err)
		}
		end(ticket, retry.Bad)
	}
	if b.s.BreakerClosed() {
		b.t.Fatal("the breaker is still closed")
	}
}

func (b *table) refused(when string, q Request) {
	b.t.Helper()
	if _, err := b.s.add(q); !errors.Is(err, ErrOpen) {
		b.t.Errorf("%s: %v, want ErrOpen", when, err)
	}
}

// While it is not closed, one request of each priority may wait for the test.
func TestSeatForTheNextTest(t *testing.T) {
	b := breakerTable(t, nil)
	b.trip()
	batch1 := b.add("batch1", batch(0))
	b.refused("a second batch", batch(0))
	b.add("agent1", agent(0))
	b.refused("a second agent", agent(0))
	b.add("chat1", chat(0))
	b.refused("a second chat", chat(0))
	b.leave(batch1)
	b.refused("batch behind an agent and a chat", batch(0))
	b.want("nothing starts while it is open", "")
}

func TestSecondTryIsNeverATest(t *testing.T) {
	b := breakerTable(t, nil)
	b.trip()
	if _, _, err := b.s.AdmitAgain(t.Context(), chat(0), time.Time{}); !errors.Is(err, ErrOpen) {
		t.Errorf("got %v, want ErrOpen", err)
	}
}

// The alarm must ring at the end of the open time, without any new request.
func TestTestsOneAtATime(t *testing.T) {
	b := breakerTable(t, nil)
	for i := range 7 { // these wait before it opens, so they stay in line
		b.add(fmt.Sprint("hold", i), chat(0))
	}
	b.started()
	batch1, agent1 := b.add("batch1", batch(0)), b.add("agent1", agent(0))
	chat1, chat2 := b.add("chat1", chat(0)), b.add("chat2", chat(0))
	for range 9 { // nine earlier failures
		now := b.clock.now
		b.s.set.Breaker.End(now, b.s.set.Breaker.Start(now), retry.Bad)
	}
	for _, hold := range b.order[:7] {
		end(hold, retry.Bad)
	}
	b.want("it is open, and 7 places are free", "")
	b.clock.advance(3*time.Second - time.Millisecond)
	b.want("just before 3 s", "")
	b.clock.advance(time.Millisecond)
	b.want("one chat test", "chat1")
	if chat1.Turn() != TurnTest || chat1.Blocked().Breaker != 3*time.Second {
		t.Errorf("turn %q, blocked %+v", chat1.Turn(), chat1.Blocked())
	}
	b.clock.advance(time.Second)
	b.want("the others wait for its result", "")
	end(chat1, retry.Neither)
	b.want("it said nothing, so the next one tests", "chat2")
	end(chat2, retry.Good)
	b.want("one success: an agent is next, before batch", "agent1")
	end(agent1, retry.Good)
	b.want("closed", "batch1")
	if batch1.Turn() != TurnShare {
		t.Errorf("batch had the turn %q", batch1.Turn())
	}
}

// Overdue work may normally go ahead of chat, and its turn is held while it
// waits for tokens. When the breaker opens that must end, or a large batch
// request could keep the chat test from starting.
func TestHeldOverdueTurnIsDropped(t *testing.T) {
	b := breakerTable(t, nil)
	b.stock.level, b.stock.perSecond = 0, 100
	running := b.add("running", chat(0))
	b.started()
	b.add("batch", batch(5000))
	b.add("agent", agent(5000))
	b.clock.advance(6 * time.Second) // 600 tokens
	b.add("chat", chat(300))
	b.want("an overdue turn is held", "")
	if _, found := b.s.overdue(b.clock.now); !found || b.s.blocker != byTokens {
		t.Fatal("nothing is overdue, so this test shows nothing")
	}
	for range 9 {
		now := b.clock.now
		b.s.set.Breaker.End(now, b.s.set.Breaker.Start(now), retry.Bad)
	}
	end(running, retry.Bad)
	b.want("open", "")
	b.clock.advance(3 * time.Second)
	b.want("the test is chat", "chat")
	test := b.order[len(b.order)-1]
	if test.Turn() != TurnTest {
		t.Errorf("turn %q", test.Turn())
	}
	// The next in turn are an agent and a batch that must not count as overdue.
	b.stock.level = 9500
	end(test, retry.Neither)
	b.want("now an agent tests, before batch", "agent")
}

func TestHungTestIsHandedOver(t *testing.T) {
	b := breakerTable(t, nil)
	b.trip()
	hangs := b.add("hangs", chat(0))
	b.clock.advance(3 * time.Second)
	b.want("the test", "hangs")
	next := b.add("next", chat(0))
	b.refused("a third", chat(0))
	b.clock.advance(10*time.Second - time.Millisecond)
	b.want("just before 10 s", "")
	b.clock.advance(time.Millisecond) // nothing else happens: only the alarm
	b.want("the next one takes over", "next")
	if b.s.inUse != 2 {
		t.Errorf("%d places in use; the call that hangs still has its own", b.s.inUse)
	}
	end(next, retry.Good)
	if end(hangs, retry.Good); !b.s.BreakerClosed() || b.s.inUse != 0 {
		t.Error("both succeeded, so it must be closed")
	}
}

func TestDeadlineWhileOpen(t *testing.T) {
	b := breakerTable(t, nil)
	b.trip()
	waits := b.addUntil("chat", chat(0), 2*time.Second)
	b.clock.advance(2 * time.Second)
	if err := b.s.confirm(t.Context(), waits); !errors.Is(err, ErrDeadline) {
		t.Errorf("got %v", err)
	}
	b.add("another", chat(0)) // the seat is free again
}

// Both a pause and the breaker must allow a start.
func TestPauseAndBreaker(t *testing.T) {
	for _, pause := range []time.Duration{time.Second, 5 * time.Second} {
		b := breakerTable(t, nil)
		running := b.add("running", chat(0))
		b.started()
		b.trip()
		b.add("test", chat(0))
		running.Finish(Result{Health: retry.Neither, Settled: true, Pause: pause})
		wait := max(pause, 3*time.Second)
		b.clock.advance(wait - time.Millisecond)
		b.want("too early", "")
		b.clock.advance(time.Millisecond)
		b.want("both are over", "test")
	}
}

// Nothing but tests can start while the breaker is not closed, so agents and
// batch have waited long. That must not send them ahead of chat afterwards.
func TestOverdueClocksStartAgainWhenItCloses(t *testing.T) {
	b := breakerTable(t, func(s *Settings) { s.Places, s.KeptPlaces = 1, 0 })
	b.trip()
	b.add("batch", batch(0))
	b.add("chat1", chat(0))
	b.clock.advance(4 * time.Second)
	b.want("the first test", "chat1")
	b.add("chat2", chat(0))
	b.clock.advance(4 * time.Second) // batch has waited 8 s
	end(b.order[1], retry.Good)
	b.want("the second test", "chat2")
	b.add("chat3", chat(0))
	end(b.order[2], retry.Good)
	b.want("chat goes ahead of batch", "chat3")
	b.add("chat4", chat(0))
	b.clock.advance(5 * time.Second)
	end(b.order[3], retry.Good)
	b.want("5 s after it closed batch is overdue", "batch")
}

func TestEarlyTurnsAndTheBreaker(t *testing.T) {
	left := func(b *table, name string) {
		b.t.Helper()
		b.want(name, name)
		b.order[len(b.order)-1].Finish(Result{Ending: ClientLeft})
	}
	b := breakerTable(t, nil)
	b.add("batch", batch(0))
	left(b, "batch")
	if b.s.early[Batch].IsZero() {
		t.Fatal("no early turn, so this test shows nothing")
	}
	b.trip()
	if !b.s.early[Batch].IsZero() {
		t.Error("the early turn is still there")
	}
	b.add("test", agent(0))
	b.clock.advance(3 * time.Second)
	left(b, "test")
	if !b.s.early[Agent].IsZero() {
		t.Error("a test gave an early turn")
	}
	// Nor does the test that closes the breaker, if its client left but the
	// answer still came because cancellation is off.
	b.add("test1", agent(0))
	b.want("test1", "test1")
	end(b.order[len(b.order)-1], retry.Good)
	b.add("test2", agent(0))
	b.want("test2", "test2")
	b.order[len(b.order)-1].Finish(Result{Ending: ClientLeft, Health: retry.Good})
	if !b.s.BreakerClosed() || !b.s.early[Agent].IsZero() {
		t.Error("the last test gave an early turn, or did not close the breaker")
	}
}

// A test that ends before it is sent must pass its role on at once.
func TestTestThatIsNeverSent(t *testing.T) {
	b := breakerTable(t, nil)
	b.trip()
	gone := b.add("gone", chat(0))
	b.clock.advance(3 * time.Second) // it has its turn, but is not confirmed
	b.add("next", chat(0))
	b.leave(gone)
	b.want("the next one tests", "next")
	if b.s.inUse != 1 {
		t.Errorf("%d places in use", b.s.inUse)
	}
}

// Many requests at once, with clients that leave: never two tests at a time,
// and no place or test is ever lost. Fake time makes this quick.
func TestOnlyOneTestAtATime(t *testing.T) {
	for seed := range uint64(30) {
		synctest.Test(t, func(t *testing.T) {
			set := Settings{Places: 7, KeptPlaces: 3, Lines: [classes]int{50, 50, 100}, Overdue: 5 * time.Second, AgentShare: 2, Breaker: testBreaker(t)}
			s, err := New(set, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex // guards the three below
			tests, most, seen := 0, 0, 0
			begun := time.Now()
			var all sync.WaitGroup
			for i := range 600 {
				r := rand.New(rand.NewPCG(seed, uint64(i)))
				all.Go(func() {
					time.Sleep(time.Duration(r.IntN(60_000)) * time.Millisecond)
					ctx, cancel := context.WithTimeout(t.Context(), time.Duration(r.IntN(8000))*time.Millisecond)
					defer cancel()
					ticket, _, err := s.Admit(ctx, Request{Class(r.IntN(3)), "t", 0})
					if err != nil {
						return
					}
					bad := time.Since(begun) < 40*time.Second && r.IntN(10) < 8
					if ticket.call.IsTest() {
						mu.Lock()
						tests++
						seen++
						most = max(most, tests)
						mu.Unlock()
					}
					time.Sleep(time.Duration(100+r.IntN(3000)) * time.Millisecond) // shorter than the hand-over
					if ticket.call.IsTest() {
						mu.Lock()
						tests--
						mu.Unlock()
					}
					health := retry.Good
					switch {
					case ctx.Err() != nil:
						health = retry.Neither
					case bad:
						health = retry.Bad
					}
					ticket.Finish(Result{Health: health})
				})
			}
			all.Wait()
			if most != 1 || seen < 3 {
				t.Errorf("seed %d: %d tests, %d at once", seed, seen, most)
			}
			if s.inUse != 0 || s.lowInUse != 0 || len(s.lines[0])+len(s.lines[1])+len(s.lines[2]) != 0 {
				t.Errorf("seed %d: %d places still in use", seed, s.inUse)
			}
		})
	}
}

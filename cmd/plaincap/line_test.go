package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// These tests run in a bubble with fake time (testing/synctest).
// synctest.Wait returns when every goroutine in the bubble is waiting for
// something, so no test has to guess how long anything takes.

// crowd is a line whose requests write down when their turn comes.
type crowd struct {
	*line
	mu    sync.Mutex
	turns []string
	left  []string
}

func newCrowd(places, room int, chatFirst bool) *crowd {
	return &crowd{line: newLine(places, room, chatFirst)}
}

// arrive lets a request join and returns what makes its client leave.
func (c *crowd) arrive(name string, chat bool) (leave context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		err := c.wait(ctx, chat)
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			c.left = append(c.left, name)
		} else {
			c.turns = append(c.turns, name)
		}
	}()
	synctest.Wait() // it has its place or stands in line
	return cancel
}

// giveBack gives n places back, one after the other.
func (c *crowd) giveBack(n int) {
	for range n {
		c.done()
		synctest.Wait()
	}
}

func (c *crowd) expect(t *testing.T, what string, want ...string) {
	t.Helper()
	if !slices.Equal(c.turns, want) {
		t.Errorf("%s: the turns were %v, want %v", what, c.turns, want)
	}
}

// expectEmpty checks that nobody waits and that every place is free again.
func (l *line) expectEmpty(t *testing.T, places int) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.free != places || len(l.first)+len(l.rest) != 0 {
		t.Errorf("%d of %d places are free, %d + %d are waiting", l.free, places, len(l.first), len(l.rest))
	}
}

func inBothModes(t *testing.T, test func(t *testing.T, chatFirst bool)) {
	for _, chatFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("chat first %v", chatFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, chatFirst) })
		})
	}
}

func TestTheEighthCallWaits(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		c := newCrowd(places, mostWaiting, chatFirst)
		for i := 1; i <= 8; i++ {
			c.arrive(fmt.Sprint(i), true)
		}
		time.Sleep(time.Hour) // only a place that is given back helps
		synctest.Wait()
		c.expect(t, "before a place is free", "1", "2", "3", "4", "5", "6", "7")
		c.giveBack(1)
		c.expect(t, "after it", "1", "2", "3", "4", "5", "6", "7", "8")
		c.giveBack(7)
		c.expectEmpty(t, places)
	})
}

func TestOrder(t *testing.T) {
	arrivals := []string{"batch 1", "chat 1", "agent 1", "batch 2", "chat 2", "agent 2", "chat 3"}
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		c := newCrowd(1, mostWaiting, chatFirst)
		c.arrive("running", false)
		for _, name := range arrivals {
			c.arrive(name, name[:4] == "chat")
		}
		c.giveBack(len(arrivals))
		want := arrivals
		if chatFirst {
			want = []string{"chat 1", "chat 2", "chat 3", "batch 1", "agent 1", "batch 2", "agent 2"}
		}
		c.expect(t, "all", append([]string{"running"}, want...)...)
		c.giveBack(1)
		c.expectEmpty(t, 1)
	})
}

// The one difference between the two modes.
func TestChatPassesTwentyOthersOnlyWithTheSwitch(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		c := newCrowd(1, mostWaiting, chatFirst)
		c.arrive("running", false)
		for i := range 20 {
			c.arrive(fmt.Sprint("other ", i), false)
		}
		c.arrive("chat", true)
		c.giveBack(21)
		if at, want := slices.Index(c.turns, "chat"), map[bool]int{false: 21, true: 1}[chatFirst]; at != want {
			t.Errorf("chat had turn number %d, want %d: %v", at, want, c.turns)
		}
	})
}

// With -chat-first the others wait for as long as chat is waiting. That is on
// purpose: this program has no rule against it.
func TestChatFirstHasNoRuleForTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCrowd(1, mostWaiting, true)
		c.arrive("running", false)
		c.arrive("batch", false)
		c.arrive("chat 0", true)
		for i := 1; i <= 100; i++ {
			c.arrive(fmt.Sprint("chat ", i), true)
			time.Sleep(time.Minute)
			c.giveBack(1)
		}
		if slices.Contains(c.turns, "batch") {
			t.Error("batch had a turn while chat was waiting")
		}
		c.giveBack(2)
		if c.turns[len(c.turns)-1] != "batch" {
			t.Errorf("batch was not next after chat: %v", c.turns[len(c.turns)-2:])
		}
	})
}

func TestLeavingWhileWaitingTakesNoPlace(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		c := newCrowd(1, mostWaiting, chatFirst)
		c.arrive("running", false)
		c.arrive("batch 1", false)
		leaveBatch := c.arrive("batch 2", false)
		c.arrive("chat 1", true)
		leaveChat := c.arrive("chat 2", true)
		c.arrive("batch 3", false)
		c.arrive("chat 3", true)
		leaveBatch()
		leaveChat()
		synctest.Wait()
		if slices.Sort(c.left); !slices.Equal(c.left, []string{"batch 2", "chat 2"}) {
			t.Errorf("these left: %v", c.left)
		}
		c.expect(t, "after they left", "running")
		c.giveBack(4)
		want := []string{"running", "batch 1", "chat 1", "batch 3", "chat 3"}
		if chatFirst {
			want = []string{"running", "chat 1", "chat 3", "batch 1", "batch 3"}
		}
		c.expect(t, "all", want...)
		c.giveBack(1)
		c.expectEmpty(t, 1)
	})
}

// The client leaves at the very moment its turn comes. The place must go on to
// the next one, and must not be lost or given out twice.
func TestLeavingAtTheMomentOfItsTurn(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		for range 200 { // Go picks by chance which of the two signals is seen
			c := newCrowd(1, mostWaiting, chatFirst)
			c.arrive("running", true)
			leave := c.arrive("leaves", true)
			c.arrive("next", true)
			// With the lock held, both happen before the request can react.
			c.line.mu.Lock()
			leave()
			c.next()
			c.line.mu.Unlock()
			synctest.Wait()
			c.expect(t, "the place went on", "running", "next")
			c.giveBack(1)
			c.expectEmpty(t, 1)
		}
	})
}

// goneUnseen is a client that has left, but whose signal is not seen yet.
type goneUnseen struct{ context.Context }

func (goneUnseen) Err() error { return context.Canceled }

// Go may see the turn although the client has left already. That is no turn.
func TestTheTurnOfAClientThatHasLeft(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		c := newCrowd(1, mostWaiting, chatFirst)
		c.arrive("running", true)
		var err error
		go func() { err = c.wait(goneUnseen{context.Background()}, true) }()
		synctest.Wait()
		c.arrive("next", true)
		c.giveBack(1)
		if err == nil {
			t.Error("a client that has left took a place")
		}
		c.expect(t, "the place went on", "running", "next")
		c.giveBack(1)
		c.expectEmpty(t, 1)
	})
}

// The same without the lock. Now the request may start for an instant before
// its client leaves. Its cancelled call then gives the place back.
func TestLeavingJustAfterItsTurn(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		for range 200 {
			c := newCrowd(1, mostWaiting, chatFirst)
			c.arrive("running", true)
			leave := c.arrive("leaves", true)
			c.arrive("next", true)
			c.done()
			leave()
			synctest.Wait()
			if slices.Contains(c.turns, "leaves") {
				c.expect(t, "it had started", "running", "leaves")
				c.giveBack(1)
			}
			if last := c.turns[len(c.turns)-1]; last != "next" {
				t.Fatalf("the place was lost: %v", c.turns)
			}
			c.giveBack(1)
			c.expectEmpty(t, 1)
		}
	})
}

func TestFullLine(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		l := newLine(1, 2, chatFirst)
		for i := range 3 { // one runs and two wait
			go func() { _ = l.wait(context.Background(), i == 1) }()
			synctest.Wait()
		}
		if err := l.wait(context.Background(), true); !errors.Is(err, errFull) {
			t.Errorf("got %v, want a full line", err)
		}
		for range 3 {
			l.done()
			synctest.Wait()
		}
		l.expectEmpty(t, 1)
	})
}

// Hundreds at once, and a third of them leave after a random time. On GitHub
// this also runs with Go's race detector.
func TestManyAtOnce(t *testing.T) {
	inBothModes(t, func(t *testing.T, chatFirst bool) {
		l := newLine(places, mostWaiting, chatFirst)
		var running, most, finished, left atomic.Int64
		var all sync.WaitGroup // counts goroutines, so that we know when all have ended
		for i := range 600 {
			all.Go(func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if i%3 == 0 {
					ctx, cancel = context.WithTimeout(ctx, time.Duration(rand.IntN(400))*time.Millisecond)
					defer cancel()
				}
				time.Sleep(time.Duration(rand.IntN(50)) * time.Millisecond)
				if l.wait(ctx, i%2 == 0) != nil {
					left.Add(1)
					return
				}
				defer l.done()
				now := running.Add(1)
				defer running.Add(-1)
				for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
				}
				time.Sleep(time.Duration(1+rand.IntN(10)) * time.Millisecond)
				finished.Add(1)
			})
		}
		all.Wait()
		if most.Load() != places || finished.Load()+left.Load() != 600 || left.Load() == 0 {
			t.Errorf("at most %d at once, %d finished, %d left", most.Load(), finished.Load(), left.Load())
		}
		l.expectEmpty(t, places)
	})
}

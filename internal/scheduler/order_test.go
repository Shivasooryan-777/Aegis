package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// handClock only moves when a test moves it. Alarms ring on the way.
type handClock struct {
	now    time.Time
	alarms []*alarm
	set    int // alarms ever set
}

type alarm struct {
	at time.Time
	f  func()
}

func (c *handClock) Now() time.Time { return c.now }

func (c *handClock) After(d time.Duration, f func()) func() bool {
	a := &alarm{c.now.Add(d), f}
	c.alarms = append(c.alarms, a)
	c.set++
	return func() bool {
		i := slices.Index(c.alarms, a)
		if i >= 0 {
			c.alarms = slices.Delete(c.alarms, i, i+1)
		}
		return i >= 0
	}
}

// next rings the next alarm if it is due by the given time.
func (c *handClock) next(until time.Time) bool {
	if len(c.alarms) == 0 {
		return false
	}
	a := slices.MinFunc(c.alarms, func(a, b *alarm) int { return a.at.Compare(b.at) })
	if a.at.After(until) {
		return false
	}
	c.alarms = slices.DeleteFunc(c.alarms, func(b *alarm) bool { return a == b })
	if a.at.After(c.now) {
		c.now = a.at
	}
	a.f()
	return true
}

func (c *handClock) advance(d time.Duration) {
	until := c.now.Add(d)
	for c.next(until) {
	}
	c.now = until
}

// stock is a tank of tokens that refills steadily.
type stock struct {
	level, most, perSecond float64
	last                   time.Time
	taken                  int
}

func (k *stock) Take(now time.Time, n, keep int) (bool, time.Duration) {
	k.level = min(k.most, k.level+now.Sub(k.last).Seconds()*k.perSecond)
	k.last = now
	missing := float64(n+keep) - k.level
	if missing > 1e-6 {
		return false, time.Duration(missing / k.perSecond * float64(time.Second))
	}
	k.level -= float64(n)
	k.taken += n
	return true, 0
}

func (k *stock) Return(n int) { k.level = min(k.most, k.level+float64(n)); k.taken -= n }

// designSettings are the starting values of docs/DESIGN.md.
func designSettings(c *handClock, tokens Tokens) Settings {
	return Settings{Places: 7, KeptPlaces: 4, Lines: [classes]int{50, 50, 100}, Overdue: 5 * time.Second,
		AgentShare: 2, KeptTokens: 4000, Tokens: tokens, After: c.After}
}

// table runs a scheduler by hand, without goroutines.
type table struct {
	t      *testing.T
	s      *Scheduler
	clock  *handClock
	stock  *stock
	names  map[*Ticket]string
	order  []*Ticket // in order of arrival
	starts []string
}

func newTable(t *testing.T, level float64, change func(*Settings)) *table {
	t.Helper()
	c := &handClock{now: time.Unix(1000, 0)}
	k := &stock{level: level, most: 9500, perSecond: 1900, last: c.now}
	set := designSettings(c, k)
	if change != nil {
		change(&set)
	}
	s, err := New(set, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	return &table{t: t, s: s, clock: c, stock: k, names: map[*Ticket]string{}}
}

func (b *table) add(name string, q Request) *Ticket {
	b.t.Helper()
	ticket, err := b.s.add(q)
	if err != nil {
		b.t.Fatalf("%s: %v", name, err)
	}
	b.names[ticket] = name
	b.order = append(b.order, ticket)
	return ticket
}

// started confirms every request that got its turn and gives their names.
func (b *table) started() string {
	b.t.Helper()
	var list []string
	for _, ticket := range b.order {
		if ticket.state == granted {
			if err := b.s.confirm(b.t.Context(), ticket); err != nil {
				b.t.Fatal(err)
			}
			list = append(list, b.names[ticket])
		}
	}
	return strings.Join(list, " ")
}

func (b *table) want(when, names string) {
	b.t.Helper()
	if got := b.started(); got != names {
		b.t.Errorf("%s: started %q, want %q", when, got, names)
	}
}

func chat(tokens int) Request  { return Request{Interactive, "chat", tokens} }
func agent(tokens int) Request { return Request{Agent, "agents", tokens} }
func batch(tokens int) Request { return Request{Batch, "batch", tokens} }

// The example in docs/DESIGN.md section 3.2.
func TestExampleOfScheduling(t *testing.T) {
	b := newTable(t, 9500, nil)
	b.stock.perSecond = 0.001 // the example does not count the refill
	b.add("chat1", chat(0))
	b.add("chat2", chat(0))
	b.add("agent1", agent(0))
	batch1 := b.add("batch1", batch(0))
	b.add("batch2", batch(0))
	b.want("before", "chat1 chat2 agent1 batch1 batch2")
	b.stock.level = 6000

	b.add("agent", agent(700))
	b.add("batch", batch(1200))
	b.want("agents and batch use their 3 places", "")
	b.add("chat", chat(400))
	b.want("chat starts", "chat")
	if b.stock.level != 5600 {
		t.Errorf("stock %v, want 5600", b.stock.level)
	}
	batch1.Release()
	b.want("a batch request finishes", "agent")
	if b.stock.level != 4900 {
		t.Errorf("stock %v, want 4900", b.stock.level)
	}
}

// The example in docs/DESIGN.md section 3.3.
func TestExampleOfKeptPlaces(t *testing.T) {
	b := newTable(t, 9500, nil)
	for _, name := range []string{"b1", "b2", "b3"} {
		b.add(name, batch(100))
	}
	b.want("three batch requests", "b1 b2 b3")
	b.add("b4", batch(100))
	b.want("the fourth waits, though 4 places are free", "")
	b.add("chat", chat(100))
	b.want("chat starts at once", "chat")
	b.clock.advance(4999 * time.Millisecond)
	b.want("not overdue yet", "")
	b.clock.advance(time.Millisecond)
	b.want("overdue work may take any free place", "b4")
	if turn := b.order[3].Turn(); turn != TurnOverdue {
		t.Errorf("its turn was %q", turn)
	}
}

func TestOverdueClock(t *testing.T) {
	full := func(b *table) { // batch uses every place that is not kept
		for i := range 3 {
			b.add(fmt.Sprint("b", i), batch(10))
		}
		b.started()
	}
	t.Run("a quiet minute does not count", func(t *testing.T) {
		b := newTable(t, 9500, nil)
		full(b)
		b.clock.advance(time.Minute)
		b.add("late", batch(10))
		b.want("on arrival", "")
		b.clock.advance(4999 * time.Millisecond)
		b.want("after 4.999 s", "")
		b.clock.advance(time.Millisecond)
		b.want("after 5 s", "late")
	})
	t.Run("a request that left does not count for the next", func(t *testing.T) {
		b := newTable(t, 9500, nil)
		full(b)
		b.clock.advance(time.Minute)
		old := b.add("old", batch(10))
		b.clock.advance(4 * time.Second)
		b.add("new", batch(10))
		b.leave(old)
		b.clock.advance(4999 * time.Millisecond)
		b.want("old would be overdue, new is not", "")
		b.clock.advance(time.Millisecond)
		b.want("new after its own 5 s", "new")
	})
	t.Run("a start sets it back", func(t *testing.T) {
		b := newTable(t, 9500, nil)
		full(b)
		b.add("x", batch(10))
		b.add("y", batch(10))
		b.clock.advance(5 * time.Second)
		b.want("one is overdue", "x")
		b.clock.advance(4999 * time.Millisecond)
		b.want("the class waits 5 s again", "")
		b.clock.advance(time.Millisecond)
		b.want("then the next", "y")
	})
	t.Run("an unused turn does not set it back", func(t *testing.T) {
		b := newTable(t, 9500, nil)
		full(b)
		gone := b.add("gone", batch(3000))
		b.add("next", batch(10))
		b.clock.advance(5 * time.Second)
		if gone.state != granted {
			t.Fatal("not granted")
		}
		level := b.stock.level
		b.leave(gone)
		b.want("the next goes at once", "next")
		if got := b.stock.level; got != level+3000-10 {
			t.Errorf("stock %v, want its tokens back: %v", got, level+3000-10)
		}
	})
	t.Run("the one waiting longest goes first", func(t *testing.T) {
		b := newTable(t, 9500, func(s *Settings) { s.Places, s.KeptPlaces = 1, 0 })
		first := b.add("first", chat(10))
		b.started()
		b.add("batch", batch(10))
		b.clock.advance(time.Second)
		b.add("agent", agent(10))
		b.add("chat", chat(10))
		b.clock.advance(time.Minute)
		first.Release()
		b.want("both overdue", "batch")
	})
}

// leave plays a client that leaves while its request waits or has its turn.
func (b *table) leave(ticket *Ticket) {
	b.t.Helper()
	if err := b.s.confirm(cancelled(b.t), ticket); !errors.Is(err, ErrLeft) {
		b.t.Fatal(err)
	}
}

// A request that does not fit the tokens holds its turn against lower ones.
func TestNobodySlipsPast(t *testing.T) {
	b := newTable(t, 1000, nil)
	b.add("big chat", chat(3000))
	b.add("small agent", agent(1))
	b.add("small batch", batch(1))
	b.want("not enough tokens", "")
	if b.stock.taken != 0 || b.s.inUse != 0 {
		t.Errorf("%d tokens and %d places taken by a waiting request", b.stock.taken, b.s.inUse)
	}
	b.clock.advance(1052 * time.Millisecond) // 2,000 tokens at 1,900 a second is 1,052.6 ms
	b.want("a moment too early", "")
	b.clock.advance(time.Millisecond)
	b.want("the alarm rings", "big chat")

	// Agents and batch must leave 4,000. The stock is about 0 now.
	b.clock.advance(3 * time.Second)
	b.want("chat has 4,000 kept for it, and 1 more is there", "small agent small batch")

	b = newTable(t, 4500, nil)
	b.add("agent", agent(700))
	b.add("tiny batch", batch(1))
	b.want("4,500 - 700 is below 4,000", "")
	b.add("chat", chat(400))
	b.want("chat may pass work that is not overdue", "chat")
	b.clock.advance(320 * time.Millisecond) // from 4,100 to 4,708
	b.want("the agent keeps its turn, tiny batch follows", "agent tiny batch")
}

// When the request at the front leaves, the ones behind it must not wait on.
func TestLeavingLetsTheNextGo(t *testing.T) {
	b := newTable(t, 1000, nil)
	big := b.add("big", chat(9000))
	b.add("small", chat(500))
	b.want("held", "")
	b.leave(big)
	b.want("small fits", "small")
}

// one place, always taken by hand: shows the order of starts.
func (b *table) orderOfStarts(n int) string {
	b.t.Helper()
	var list []string
	for range n {
		for _, ticket := range b.order {
			if ticket.state == running {
				ticket.Release()
			}
		}
		list = append(list, b.started())
	}
	return strings.Join(list, " ")
}

func single(s *Settings) { s.Places, s.KeptPlaces, s.KeptTokens = 1, 0, 0 }

func TestShare(t *testing.T) {
	t.Run("two agents for each batch", func(t *testing.T) {
		b := newTable(t, 9500, single)
		b.add("first", chat(0))
		b.started()
		for range 6 {
			b.add("A", agent(0))
			b.add("B", batch(0))
		}
		if got := b.orderOfStarts(9); got != "A A B A A B A A B" {
			t.Error(got)
		}
	})
	t.Run("the agent line empties between starts", func(t *testing.T) {
		b := newTable(t, 9500, single)
		running := b.add("first", chat(0))
		b.started()
		for range 10 {
			b.add("B", batch(0))
		}
		var got []string
		for range 9 {
			next := b.add("A", agent(0)) // the only agent request
			running.Release()
			got = append(got, b.started())
			for _, ticket := range b.order {
				if ticket.state == running_ {
					running = ticket
				}
			}
			if next.state == waiting {
				b.leave(next) // the line is empty again
			}
		}
		if order := strings.Join(got, " "); order != "A A B A A B A A B" {
			t.Error(order)
		}
	})
	t.Run("alone, a class goes on without saving credit", func(t *testing.T) {
		b := newTable(t, 9500, single)
		b.add("first", chat(0))
		b.started()
		for range 8 {
			b.add("A", agent(0))
		}
		if got := b.orderOfStarts(5); got != "A A A A A" {
			t.Error(got)
		}
		for range 5 {
			b.add("B", batch(0))
		}
		if got := b.orderOfStarts(7); got != "A A B A B B B" {
			t.Error(got) // 3 agents were left: 2, a batch, 1, and then batch alone
		}
		b.add("A", agent(0))
		b.add("A", agent(0))
		b.add("A", agent(0))
		if got := b.orderOfStarts(4); got != "A A B A" {
			t.Error(got)
		}
	})
	t.Run("overdue starts count", func(t *testing.T) {
		b := newTable(t, 9500, single)
		b.add("first", chat(0))
		b.started()
		for range 4 {
			b.add("A", agent(0))
		}
		b.clock.advance(time.Second)
		b.add("B", batch(0))
		b.add("B", batch(0))
		b.clock.advance(4 * time.Second) // agents are overdue, batch is not
		if got := b.orderOfStarts(5); got != "A A B A A" {
			t.Error(got)
		}
		if b.order[1].Turn() != TurnOverdue || b.order[2].Turn() != TurnShare {
			t.Errorf("turns %q and %q", b.order[1].Turn(), b.order[2].Turn())
		}
	})
}

// running_ avoids a clash with a variable of the same name above.
const running_ = running

// When calls are slow, places free up less often than classes become overdue.
// Without a rule, agents and batch would then take every place in turn and
// chat would never start. Large token needs alone do not do this: after each
// start its class waits 5 s, and chat uses that gap.
func TestOverdueWorkDoesNotStarveChat(t *testing.T) {
	tests := []struct {
		name               string
		places, kept       int
		shortest, longest  time.Duration // of the calls
		tokens             int
		chats, agents, low int // the fewest starts in 10 minutes
	}{
		{"one place", 1, 0, 6 * time.Second, 6 * time.Second, 10, 30, 30, 30},
		{"seven places, slow calls", 7, 4, 40 * time.Second, 60 * time.Second, 10, 20, 20, 20},
		{"large requests", 7, 4, 100 * time.Millisecond, 100 * time.Millisecond, 5500, 400, 60, 60},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTable(t, 0, func(s *Settings) { s.Places, s.KeptPlaces = tt.places, tt.kept })
			random := rand.New(rand.NewPCG(1, 1))
			ends := map[*Ticket]time.Time{}
			starts := map[string]int{}
			for range 6000 { // 10 minutes in steps of 0.1 s
				for range 3 - len(b.s.lines[Interactive]) {
					b.add("chat", chat(400))
				}
				if len(b.s.lines[Agent]) == 0 {
					b.add("agent", agent(tt.tokens))
				}
				if len(b.s.lines[Batch]) == 0 {
					b.add("batch", batch(tt.tokens))
				}
				b.clock.advance(100 * time.Millisecond)
				for name := range strings.FieldsSeq(b.started()) {
					starts[name]++
				}
				for _, ticket := range b.order {
					if ticket.state != running {
						continue
					}
					if ends[ticket].IsZero() {
						ends[ticket] = b.clock.now.Add(tt.shortest + time.Duration(random.Float64()*float64(tt.longest-tt.shortest)))
					}
					if !b.clock.now.Before(ends[ticket]) {
						ticket.Release()
					}
				}
				b.order = notDone(b.order)
			}
			t.Logf("starts in 10 minutes: %v", starts)
			if starts["chat"] < tt.chats || starts["agent"] < tt.agents || starts["batch"] < tt.low {
				t.Error("someone was starved")
			}
		})
	}
}

func TestTenantsTakeTurns(t *testing.T) {
	b := newTable(t, 9500, single)
	b.add("first", chat(0))
	b.started()
	for i := range 5 {
		b.add(fmt.Sprint("a", i), Request{Batch, "a", 0})
	}
	b.add("b0", Request{Batch, "b", 0})
	b.add("c0", Request{Batch, "c", 0})
	b.add("c1", Request{Batch, "c", 0})
	if got := b.orderOfStarts(8); got != "a0 b0 c0 a1 c1 a2 a3 a4" {
		t.Error(got)
	}
	if n := len(b.s.tenants[Batch]); n != 0 {
		t.Errorf("%d tenants remembered with an empty line", n)
	}
}

// Whatever tenants arrive, leave or are refused, only those in line are kept.
func TestTenantsAreForgotten(t *testing.T) {
	b := newTable(t, 9500, func(s *Settings) { single(s); s.Overdue = time.Hour })
	b.add("first", chat(0))
	b.started()
	var last *Ticket
	for i := range 5000 {
		ticket, err := b.s.add(Request{Agent, fmt.Sprint("tenant-", i), 0})
		if err == nil {
			last = ticket
		}
		if i%3 == 0 && last != nil && last.state == waiting {
			b.leave(last)
		}
		line := map[string]bool{}
		for _, other := range b.s.lines[Agent] {
			line[other.Tenant] = true
		}
		if len(b.s.tenants[Agent]) != len(line) || len(line) > 50 || len(b.clock.alarms) > 1 {
			t.Fatalf("%d tenants kept, %d in line, %d alarms", len(b.s.tenants[Agent]), len(line), len(b.clock.alarms))
		}
	}
}

func TestPushOut(t *testing.T) {
	fill := func(t *testing.T, a, others int) *table {
		b := newTable(t, 9500, func(s *Settings) { single(s); s.Lines[Batch] = a + others })
		b.add("first", chat(0))
		b.started()
		for i := range a {
			b.add(fmt.Sprint("a", i), Request{Batch, "a", 0})
		}
		for i := range others {
			b.add(fmt.Sprint("b", i), Request{Batch, "b", 0})
		}
		return b
	}
	t.Run("a new tenant gets in", func(t *testing.T) {
		b := fill(t, 5, 0)
		b.clock.advance(3 * time.Second)
		b.add("c", Request{Batch, "c", 0})
		newest := b.order[5]
		if err := b.s.confirm(t.Context(), newest); !errors.Is(err, ErrPushedOut) || !errors.Is(err, ErrFull) {
			t.Errorf("a4 got %v", err)
		}
		if got := b.orderOfStarts(5); got != "a0 c a1 a2 a3" {
			t.Error(got)
		}
	})
	t.Run("the same tenant is refused", func(t *testing.T) {
		b := fill(t, 5, 0)
		if _, err := b.s.add(Request{Batch, "a", 0}); !errors.Is(err, ErrFull) || errors.Is(err, ErrPushedOut) {
			t.Errorf("got %v", err)
		}
		if _, inLine := look(b.s); inLine[Batch] != 5 {
			t.Errorf("%d in line", inLine[Batch])
		}
	})
	for _, tt := range []struct{ a, b, bGets int }{{3, 3, 0}, {4, 3, 0}, {5, 3, 1}, {6, 2, 2}, {1, 0, 0}, {2, 0, 1}} {
		t.Run(fmt.Sprintf("%d against %d", tt.a, tt.b), func(t *testing.T) {
			b := fill(t, tt.a, tt.b)
			got := 0
			// Both keep trying. It must settle and stay settled.
			for range 20 {
				if _, err := b.s.add(Request{Batch, "b", 0}); err == nil {
					got++
				}
				if _, err := b.s.add(Request{Batch, "a", 0}); err == nil {
					t.Fatal("a got one back: they push each other out in turns")
				}
			}
			if _, inLine := look(b.s); got != tt.bGets || inLine[Batch] != tt.a+tt.b {
				t.Errorf("b got %d more, want %d; %d in line", got, tt.bGets, inLine[Batch])
			}
		})
	}
	t.Run("never one that has its turn", func(t *testing.T) {
		b := fill(t, 3, 0)
		b.order[0].Release() // a0 has its turn, but has not confirmed
		b.add("a3", Request{Batch, "a", 0})
		b.add("c", Request{Batch, "c", 0})
		b.want("a0 goes on", "a0")
		if !b.order[4].pushed || b.order[1].pushed {
			t.Error("the wrong request was pushed out")
		}
	})
}

func TestAlarm(t *testing.T) {
	t.Run("rings a little early", func(t *testing.T) {
		b := newTable(t, 0, nil)
		b.add("chat", chat(1900)) // needs 1 s
		early := b.clock.alarms[0]
		b.clock.now = early.at.Add(-300 * time.Microsecond)
		before := b.clock.set
		early.f()
		b.want("early", "")
		if rest := b.clock.alarms[len(b.clock.alarms)-1].at.Sub(b.clock.now); rest != time.Millisecond || b.clock.set != before+1 {
			t.Errorf("the next alarm is in %v, after %d more", rest, b.clock.set-before)
		}
		b.clock.advance(time.Millisecond)
		b.want("on time", "chat")
		if len(b.clock.alarms) != 0 {
			t.Errorf("%d alarms left with nobody waiting", len(b.clock.alarms))
		}
	})
	t.Run("rings late", func(t *testing.T) {
		b := newTable(t, 0, nil)
		gone := b.add("gone", chat(1900))
		late := b.clock.alarms[0]
		b.leave(gone)
		b.clock.advance(time.Second)
		late.f() // it was on its way when it was stopped
		b.want("nobody waits", "")
		b.add("chat", chat(100))
		late.f()
		b.want("started once", "chat")
		if b.s.inUse != 1 || b.stock.taken != 100 {
			t.Errorf("%d places and %d tokens taken", b.s.inUse, b.stock.taken)
		}
	})
	t.Run("rings after stopping", func(t *testing.T) {
		b := newTable(t, 0, nil)
		ticket := b.add("chat", chat(1900))
		late := b.clock.alarms[0]
		b.s.Stop()
		b.clock.advance(time.Minute)
		late.f()
		if err := b.s.confirm(t.Context(), ticket); !errors.Is(err, ErrStopped) || b.s.inUse != 0 || b.stock.taken != 0 || len(b.clock.alarms) != 0 {
			t.Errorf("%v, %d places, %d tokens, %d alarms", err, b.s.inUse, b.stock.taken, len(b.clock.alarms))
		}
	})
	t.Run("no alarm in vain", func(t *testing.T) {
		b := newTable(t, 9500, single)
		b.add("first", chat(0))
		b.started()
		b.add("batch", batch(0))
		if len(b.clock.alarms) != 0 {
			t.Error("an alarm is set although no place is free")
		}
	})
}

// Everyone who waits gets a turn, with chat that never stops coming.
func TestNobodyWaitsForever(t *testing.T) {
	b := newTable(t, 0, nil)
	watched := map[*Ticket]bool{}
	for i := range 40 {
		watched[b.add("agent", Request{Agent, fmt.Sprint("t", i%7), 700})] = true
		watched[b.add("batch", Request{Batch, fmt.Sprint("t", i%7), 1200})] = true
	}
	for i := range 10 {
		watched[b.add("chat", Request{Interactive, fmt.Sprint("t", i), 400})] = true
	}
	begun := b.clock.now
	for step := 0; len(watched) > 0; step++ {
		if step > 20_000 {
			t.Fatalf("%d still wait after %v", len(watched), b.clock.now.Sub(begun))
		}
		for range 10 - len(b.s.lines[Interactive]) {
			b.add("more chat", Request{Interactive, fmt.Sprint("new", step%30), 400})
		}
		b.clock.advance(100 * time.Millisecond)
		b.started()
		for _, ticket := range b.order {
			if ticket.state == running && b.clock.now.Sub(ticket.started) >= 1500*time.Millisecond {
				delete(watched, ticket)
				ticket.Release()
			}
		}
		b.order = slices.DeleteFunc(b.order, func(t *Ticket) bool { return t.state == done })
	}
	t.Logf("the last of 90 requests had its turn after %v", b.clock.now.Sub(begun))
}

// Real goroutines and timers: requests of many tenants arrive, get turns, are
// pushed out and leave at the same moments. GitHub also runs this with the
// race detector.
func TestManyTenantsAtOnce(t *testing.T) {
	k := &stock{level: 500, most: 500, perSecond: 200_000, last: time.Now()}
	s, err := New(Settings{Places: 3, KeptPlaces: 1, Lines: [classes]int{4, 4, 4}, Overdue: 5 * time.Millisecond,
		AgentShare: 2, KeptTokens: 100, Tokens: k}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	var inUse, tokens, started, pushed, refused, left atomic.Int64
	var all sync.WaitGroup
	for i := range 40 {
		all.Go(func() {
			random := rand.New(rand.NewPCG(uint64(i), 7))
			for range 100 {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(random.IntN(4000))*time.Microsecond)
				q := Request{Class(random.IntN(3)), fmt.Sprint("t", random.IntN(1+random.IntN(6))), 1 + random.IntN(300)}
				ticket, _, err := s.Admit(ctx, q)
				switch {
				case err == nil:
					started.Add(1)
					tokens.Add(int64(q.Tokens))
					if n := inUse.Add(1); n > 3 {
						t.Errorf("%d at once", n)
					}
					time.Sleep(time.Duration(random.IntN(300)) * time.Microsecond)
					inUse.Add(-1)
					ticket.Release()
				case errors.Is(err, ErrPushedOut):
					pushed.Add(1)
				case errors.Is(err, ErrFull):
					refused.Add(1)
					time.Sleep(time.Millisecond) // or most requests would be refused
				case errors.Is(err, ErrLeft):
					left.Add(1)
				default:
					t.Error(err)
				}
				cancel()
			}
		})
	}
	all.Wait()
	t.Logf("%d started, %d pushed out, %d refused, %d left", started.Load(), pushed.Load(), refused.Load(), left.Load())
	if n := started.Load() + pushed.Load() + refused.Load() + left.Load(); n != 4000 || pushed.Load() == 0 {
		t.Errorf("%d answers for 4000 requests, %d pushed out", n, pushed.Load())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse != 0 || s.lowInUse != 0 || int64(k.taken) != tokens.Load() {
		t.Errorf("%d places still taken, %d by agents and batch; %d tokens taken, %d used", s.inUse, s.lowInUse, k.taken, tokens.Load())
	}
	for class := range s.lines {
		if len(s.lines[class]) != 0 || len(s.tenants[class]) != 0 {
			t.Errorf("class %d: %d in line, %d tenants", class, len(s.lines[class]), len(s.tenants[class]))
		}
	}
}

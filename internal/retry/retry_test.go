package retry

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock only moves when a test moves it.
type clock struct{ now time.Time }

func newClock() *clock                   { return &clock{time.Unix(1000, 0)} }
func (c *clock) Now() time.Time          { return c.now }
func (c *clock) advance(d time.Duration) { c.now = c.now.Add(d) }

func newAllowance(t *testing.T, change func(*AllowanceSettings)) *Allowance {
	t.Helper()
	set := AllowanceSettings{On: true, Percent: 10, Max: 20, KeptForChat: 10}
	if change != nil {
		change(&set)
	}
	a, err := NewAllowance(set)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *Allowance) sendOriginals(n int) {
	for range n {
		a.Original().Sent()
	}
}

func TestAllowance(t *testing.T) {
	a := newAllowance(t, nil)
	if a.Repeat(true) != nil {
		t.Error("it must start empty")
	}
	a.sendOriginals(9)
	if a.Repeat(true) != nil {
		t.Error("9 originals do not pay for a repeat")
	}
	a.sendOriginals(1) // exactly 1.0: ten times 0.1 in fractions would not reach it
	p := a.Repeat(true)
	if p == nil || a.Level() != 0 {
		t.Fatal("10 originals pay for exactly one repeat")
	}
	if p.Sent(); a.Level() != 0 {
		t.Error("a repeat that is sent earns nothing")
	}
	a.sendOriginals(1000)
	if a.Level() != 20*one {
		t.Errorf("saved up %d, want the maximum of 20 repeats", a.Level())
	}
}

func TestAllowanceKeptForChat(t *testing.T) {
	a := newAllowance(t, nil)
	a.sendOriginals(109) // 10.9 repeats
	if a.Repeat(false) != nil {
		t.Error("an agent took a repeat that is kept for chat")
	}
	a.sendOriginals(1)
	if a.Repeat(false) == nil || a.Repeat(false) != nil {
		t.Error("with 11 saved, agents and batch may use exactly 1")
	}
	for i := range 10 {
		if a.Repeat(true) == nil {
			t.Errorf("chat could not use repeat %d of the 10 kept for it", i+1)
		}
	}
}

func TestPassCountsOnce(t *testing.T) {
	for _, tt := range []struct {
		name string
		do   func(*Pass)
		want int // after a level of 500, for an original and a repeat
		rep  int
	}{
		{"sent", func(p *Pass) { p.Sent() }, 510, 400},
		{"returned", func(p *Pass) { p.Return() }, 500, 500},
		{"returned twice", func(p *Pass) { p.Return(); p.Return() }, 500, 500},
		{"sent, then returned", func(p *Pass) { p.Sent(); p.Return() }, 510, 400},
		{"sent twice", func(p *Pass) { p.Sent(); p.Sent() }, 510, 400},
		{"returned, then sent", func(p *Pass) { p.Return(); p.Sent() }, 500, 500},
	} {
		a := newAllowance(t, nil)
		a.sendOriginals(50)
		if tt.do(a.Original()); a.Level() != tt.want {
			t.Errorf("original %s: %d, want %d", tt.name, a.Level(), tt.want)
		}
		a = newAllowance(t, nil)
		a.sendOriginals(50)
		if tt.do(a.Repeat(true)); a.Level() != tt.rep {
			t.Errorf("repeat %s: %d, want %d", tt.name, a.Level(), tt.rep)
		}
	}
	var none *Pass
	none.Sent()
	none.Return()
}

func TestAllowanceOff(t *testing.T) {
	a := newAllowance(t, func(s *AllowanceSettings) { *s = AllowanceSettings{} })
	for range 100 {
		p := a.Repeat(false)
		if p == nil {
			t.Fatal("refused although it is off")
		}
		p.Return()
	}
	if a.Level() != 0 {
		t.Error("it counts although it is off")
	}
}

// Many requests at the same moment never spend more than there is.
func TestAllowanceAtTheSameMoment(t *testing.T) {
	a := newAllowance(t, nil)
	a.sendOriginals(70)
	begin := make(chan struct{})
	var got atomic.Int64
	var all sync.WaitGroup
	for range 500 {
		all.Go(func() {
			<-begin
			if p := a.Repeat(true); p != nil {
				got.Add(1)
				p.Sent()
			}
		})
	}
	close(begin)
	all.Wait()
	if got.Load() != 7 || a.Level() != 0 {
		t.Errorf("%d repeats from an allowance of 7, %d left", got.Load(), a.Level())
	}
}

// Whatever happens in whatever order, repeats that were sent stay at or below
// 10% of the originals that were sent.
func TestNeverMoreThanTenPercent(t *testing.T) {
	for seed := range uint64(200) {
		r := rand.New(rand.NewPCG(seed, 1))
		a := newAllowance(t, nil)
		var open []*Pass
		originals, repeats := 0, 0
		for range 2000 {
			var p *Pass
			if r.IntN(3) == 0 {
				p = a.Repeat(r.IntN(2) == 0)
			} else {
				p = a.Original()
			}
			if p != nil {
				open = append(open, p)
			}
			if len(open) > r.IntN(20) {
				i := r.IntN(len(open))
				p = open[i]
				open = slices.Delete(open, i, i+1)
				if r.IntN(4) == 0 {
					p.Return()
					continue
				}
				if p.Sent(); p.repeat {
					repeats++
				} else {
					originals++
				}
			}
			if repeats*10 > originals {
				t.Fatalf("seed %d: %d repeats for %d originals", seed, repeats, originals)
			}
		}
	}
}

func TestWait(t *testing.T) {
	const most = 500 * time.Millisecond
	for _, tt := range []struct {
		told   time.Duration
		random float64
		want   time.Duration
	}{{2 * time.Second, 0.9, 2 * time.Second}, {0, 0, 0}, {0, 0.5, most / 2}, {-1, 0.5, most / 2}} {
		if got := Wait(tt.told, most, tt.random); got != tt.want {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
}

func TestSpread(t *testing.T) {
	for _, tt := range []struct {
		most   time.Duration
		random float64
		want   time.Duration
	}{{0, 0.999, 0}, {3 * time.Second, 0, 0}, {3 * time.Second, 0.249, 0}, {3 * time.Second, 0.25, time.Second},
		{3 * time.Second, 0.5, 2 * time.Second}, {3 * time.Second, 0.75, 3 * time.Second}, {3 * time.Second, 0.999999, 3 * time.Second}} {
		if got := Spread(tt.most, tt.random); got != tt.want {
			t.Errorf("%+v: got %v", tt, got)
		}
	}
}

func newUnsent(t *testing.T, most int) (*Unsent, *clock) {
	t.Helper()
	c := newClock()
	u, err := NewUnsent(2*time.Minute, most, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	return u, c
}

func TestUnsent(t *testing.T) {
	a, b, c := Hash{1}, Hash{2}, Hash{3}
	t.Run("refused, then retried", func(t *testing.T) {
		u, _ := newUnsent(t, 10)
		if !u.Empty() || u.Take(a) {
			t.Error("it must start empty")
		}
		u.Add(a)
		if u.Empty() || u.Take(b) || !u.Take(a) || u.Take(a) || !u.Empty() {
			t.Error("one entry allows exactly one retry, of the same request")
		}
	})
	t.Run("two the same, both refused", func(t *testing.T) {
		u, _ := newUnsent(t, 10)
		u.Add(a)
		u.Add(a)
		if !u.Take(a) || !u.Take(a) || u.Take(a) {
			t.Error("the count is wrong")
		}
	})
	t.Run("expired", func(t *testing.T) {
		u, clock := newUnsent(t, 10)
		u.Add(a)
		clock.advance(time.Minute)
		u.Add(b)
		clock.advance(time.Minute - 1)
		if u.Empty() || !u.Take(a) {
			t.Error("a was forgotten too early")
		}
		u.Add(c)
		clock.advance(time.Minute + 1)
		if u.Take(b) || !u.Take(c) {
			t.Error("b is 2 minutes old, c is not")
		}
		u.Add(c)
		if clock.advance(2 * time.Minute); !u.Empty() || len(u.byHash) != 0 || u.byAge.Len() != 0 {
			t.Error("old entries stay in memory")
		}
	})
	t.Run("full", func(t *testing.T) {
		u, _ := newUnsent(t, 2)
		u.Add(a)
		u.Add(b)
		u.Add(a) // a is the newer one now
		u.Add(c)
		if len(u.byHash) != 2 || u.byAge.Len() != 2 || u.Take(b) || !u.Take(a) || !u.Take(a) || !u.Take(c) {
			t.Error("the oldest entry must go, and no other")
		}
	})
}

func newBreaker(t *testing.T) (*Breaker, *clock) {
	t.Helper()
	b, err := NewBreaker(BreakerSettings{Results: 20, MinResults: 10, Percent: 50, Expire: time.Minute, OpenFor: 3 * time.Second,
		Successes: 2, HandOver: 10 * time.Second, TestTime: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return b, newClock()
}

// results lets calls through and ends them: x failed, . succeeded, - neither.
func (b *Breaker) play(c *clock, text string) {
	for _, r := range text {
		how := map[rune]Outcome{'x': Bad, '.': Good, '-': Neither}[r]
		b.End(c.now, b.Start(c.now), how)
	}
}

func opened(t *testing.T) (*Breaker, *clock) {
	t.Helper()
	b, c := newBreaker(t)
	b.play(c, "xxxxxxxxxx")
	if b.State(c.now) != Open {
		t.Fatal("ten failures did not open it")
	}
	return b, c
}

func TestWhenItOpens(t *testing.T) {
	x, good := strings.Repeat("x", 100), strings.Repeat(".", 100)
	for _, tt := range []struct {
		name, results string
		want          State
	}{
		{"nothing yet", "", Closed},
		{"9 failures are too few to judge", x[:9], Closed},
		{"10 failures", x[:10], Open},
		{"4 of 10", good[:6] + x[:4], Closed},
		{"5 of 10", good[:5] + x[:5], Open},
		{"only the last 20 count: 9 of them failed", good + x[:9], Closed},
		{"only the last 20 count: 10 of them failed", good + x[:10], Open},
		{"those that say nothing do not count", x[:9] + strings.Repeat("-", 50), Closed},
		{"nor do they push out others", good[:10] + x[:9] + strings.Repeat("-", 50) + "x", Open},
	} {
		b, c := newBreaker(t)
		if b.play(c, tt.results); b.State(c.now) != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, b.State(c.now), tt.want)
		}
	}
}

func TestOldResultsExpire(t *testing.T) {
	b, c := newBreaker(t)
	b.play(c, "xxxxxxxxx")
	c.advance(time.Minute)
	if b.play(c, "x"); b.State(c.now) != Closed || len(b.results) != 1 {
		t.Errorf("%s with %d results; the nine from a minute ago must not count", b.State(c.now), len(b.results))
	}
}

func TestTheWayBack(t *testing.T) {
	b, c := opened(t)
	c.advance(3*time.Second - 1)
	if ok, wait := b.MayStart(c.now); ok || wait != 1 {
		t.Errorf("just before 3 s: %v, %v", ok, wait)
	}
	c.advance(1)
	if ok, _ := b.MayStart(c.now); !ok || b.State(c.now) != Testing {
		t.Fatal("after 3 s a test may start")
	}
	first := b.Start(c.now)
	if ok, wait := b.MayStart(c.now); ok || wait != 10*time.Second || !first.IsTest() {
		t.Error("only one test at a time")
	}
	b.End(c.now, first, Good)
	if b.State(c.now) != Testing {
		t.Error("one success is not enough")
	}
	b.play(c, "-") // cancelled: neither success nor failure
	if b.State(c.now) != Testing || b.successes != 1 {
		t.Error("a cancelled test must change nothing")
	}
	b.play(c, ".")
	if b.State(c.now) != Closed {
		t.Fatal("two successes close it")
	}
	if b.play(c, "xxxxxxxxx"); b.State(c.now) != Closed {
		t.Error("the failures from before must be forgotten")
	}
}

func TestOneFailureOpensAgain(t *testing.T) {
	b, c := opened(t)
	c.advance(3 * time.Second)
	b.play(c, ".x")
	if b.State(c.now) != Open {
		t.Fatal("a failed test must open it")
	}
	c.advance(3 * time.Second)
	b.play(c, ".")
	if b.State(c.now) != Testing {
		t.Error("the success from before the failure must not count")
	}
}

// A result says how the provider was when the call started.
func TestLateResults(t *testing.T) {
	b, c := newBreaker(t)
	var old []*Call
	for range 30 {
		old = append(old, b.Start(c.now))
	}
	b.play(c, "xxxxxxxxxx")
	for i, call := range old[:10] {
		b.End(c.now, call, []Outcome{Good, Bad}[i%2])
	}
	if c.advance(3 * time.Second); b.State(c.now) != Testing {
		t.Fatal("late results changed the open state")
	}
	test := b.Start(c.now)
	b.End(c.now, old[10], Bad)
	b.End(c.now, old[11], Good)
	b.End(c.now, old[12], Good)
	if ok, _ := b.MayStart(c.now); ok || b.State(c.now) != Testing || b.successes != 0 {
		t.Error("late results counted as tests")
	}
	b.End(c.now, test, Good)
	b.play(c, ".")
	for _, call := range old[13:] {
		b.End(c.now, call, Bad)
	}
	if b.State(c.now) != Closed || len(b.results) != 0 {
		t.Error("17 late failures counted after it had closed")
	}
}

func TestHandOver(t *testing.T) {
	start := func(t *testing.T) (*Breaker, *clock, *Call, *Call) {
		b, c := opened(t)
		c.advance(3 * time.Second)
		slow := b.Start(c.now)
		c.advance(10*time.Second - 1)
		if ok, wait := b.MayStart(c.now); ok || wait != 1 {
			t.Fatalf("just before 10 s: %v, %v", ok, wait)
		}
		c.advance(1)
		if ok, _ := b.MayStart(c.now); !ok {
			t.Fatal("after 10 s the next one may start")
		}
		return b, c, slow, b.Start(c.now)
	}
	t.Run("the slow one still counts", func(t *testing.T) {
		b, c, slow, next := start(t)
		b.End(c.now, slow, Good)
		if ok, _ := b.MayStart(c.now); ok {
			t.Error("the slow one's end gave away the place of the new test")
		}
		if b.End(c.now, next, Good); b.State(c.now) != Closed {
			t.Error("both succeeded, so it must close")
		}
	})
	t.Run("also when it fails", func(t *testing.T) {
		b, c, slow, next := start(t)
		if b.End(c.now, slow, Bad); b.State(c.now) != Open {
			t.Error("it must open")
		}
		c.advance(3 * time.Second)
		if b.End(c.now, next, Bad); b.State(c.now) != Testing {
			t.Error("the other one belongs to the period before")
		}
	})
}

func TestEndCountsOnce(t *testing.T) {
	b, c := opened(t)
	c.advance(3 * time.Second)
	call := b.Start(c.now)
	b.End(c.now, call, Good)
	b.End(c.now, call, Good)
	b.End(c.now, nil, Good)
	if b.State(c.now) != Testing {
		t.Error("one test counted twice")
	}
}

func TestBreakerRetryAfter(t *testing.T) {
	b, c := opened(t)
	for _, tt := range []struct {
		after time.Duration
		want  int
	}{{0, 6}, {time.Millisecond, 6}, {time.Second, 5}, {2500 * time.Millisecond, 4}, {2999 * time.Millisecond, 4}, {3 * time.Second, 3}, {time.Minute, 3}} {
		if got := b.RetryAfter(c.now.Add(tt.after)); got != time.Duration(tt.want)*time.Second {
			t.Errorf("after %v: %v, want %d s", tt.after, got, tt.want)
		}
	}
}

func TestEvents(t *testing.T) {
	b, c := opened(t)
	c.advance(3 * time.Second)
	b.play(c, "x")
	c.advance(3 * time.Second)
	b.Start(c.now)
	c.advance(10 * time.Second)
	b.play(c, "-..")
	var got []string
	for _, e := range b.Events() {
		got = append(got, fmt.Sprintf("%g %s", e.At.Sub(time.Unix(1000, 0)).Seconds(), e.What))
	}
	want := "0 opened, 3 test_started, 3 opened, 6 test_started, 16 test_handed_over, 16 test_started, 16 test_ended, " +
		"16 test_started, 16 test_ended, 16 test_started, 16 closed"
	if strings.Join(got, ", ") != want || len(b.Events()) != 0 {
		t.Errorf("got  %s\nwant %s", strings.Join(got, ", "), want)
	}
	for range 10_000 {
		b.note(c.now, Event{What: "x"})
	}
	if len(b.Events()) != mostEvents {
		t.Error("the list of events can grow without end")
	}
}

func TestSettingsAreChecked(t *testing.T) {
	for i, set := range []AllowanceSettings{{On: true, Max: 1}, {On: true, Percent: 101, Max: 1}, {On: true, Percent: 1},
		{On: true, Percent: 1, Max: 2, KeptForChat: 2}, {On: true, Percent: 1, Max: 2, KeptForChat: -1}} {
		if _, err := NewAllowance(set); err == nil {
			t.Errorf("allowance %d was accepted", i)
		}
	}
	if _, err := NewUnsent(0, 1, time.Now); err == nil {
		t.Error("no time was accepted")
	}
	if _, err := NewUnsent(1, 0, time.Now); err == nil {
		t.Error("no room was accepted")
	}
	for i, change := range []func(*BreakerSettings){
		func(s *BreakerSettings) { s.Results = 0 }, func(s *BreakerSettings) { s.MinResults = 0 }, func(s *BreakerSettings) { s.MinResults = 21 },
		func(s *BreakerSettings) { s.Percent = 0 }, func(s *BreakerSettings) { s.Percent = 101 }, func(s *BreakerSettings) { s.Successes = 0 },
		func(s *BreakerSettings) { s.Expire = 0 }, func(s *BreakerSettings) { s.OpenFor = 0 }, func(s *BreakerSettings) { s.HandOver = 0 },
		func(s *BreakerSettings) { s.TestTime = -1 },
	} {
		b, _ := newBreaker(t)
		set := b.set
		change(&set)
		if _, err := NewBreaker(set); err == nil {
			t.Errorf("breaker %d was accepted", i)
		}
	}
}

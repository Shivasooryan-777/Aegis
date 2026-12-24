package budget

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

var zero = time.Unix(1000, 0)

// design are the starting values of docs/DESIGN.md.
var design = Settings{TokensPerMinute: 120_000, TokenStock: 10_000, RequestStock: 10, MarginPercent: 5, StartPercent: 100}

func newBudget(t *testing.T, change func(*Settings)) *Budget {
	t.Helper()
	set := design
	if change != nil {
		change(&set)
	}
	b, err := New(set, zero)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func after(d time.Duration) time.Time { return zero.Add(d) }

func (b *Budget) want(t *testing.T, when string, now time.Time, level int) {
	t.Helper()
	if got := b.Level(now); got != level {
		t.Errorf("%s: %d tokens, want %d", when, got, level)
	}
}

func take(t *testing.T, b *Budget, now time.Time, n, keep int) {
	t.Helper()
	if ok, wait := b.Take(now, n, keep); !ok {
		t.Fatalf("%d tokens refused, wait %v", n, wait)
	}
}

func TestDesignExamples(t *testing.T) {
	b := newBudget(t, nil)
	b.want(t, "at the start", zero, 9500)
	b.want(t, "never above its size", after(time.Hour), 9500)
	if b.Largest(0) != 9500 || b.Largest(4000) != 5500 {
		t.Errorf("largest %d and %d", b.Largest(0), b.Largest(4000))
	}
	now := after(time.Hour)
	take(t, b, now, 1200, 4000)
	b.Settle(now, 1200, 1040)
	b.want(t, "160 go back", now, 9500-1040)
	now = now.Add(time.Second)
	b.want(t, "1,900 a second, up to the top", now, 9500)

	take(t, b, now, 1324, 0)
	b.Settle(now, 1324, 400)
	b.want(t, "short answer", now, 9100)

	b = newBudget(t, func(s *Settings) { s.StartPercent = 0 })
	b.want(t, "empty", zero, 0)
	now = after(time.Second) // 1,900
	take(t, b, now, 1324, 0)
	b.Settle(now, 1324, 3300)
	b.want(t, "1,976 more, below zero", now, 1900-3300)

	// What came in before the call ended counts before the settlement, and what
	// did not fit is lost.
	b = newBudget(t, nil)
	take(t, b, zero, 1000, 0)
	b.Settle(after(time.Second), 1000, 2000)
	b.want(t, "full, and then 1,000 more", after(time.Second), 8500)
}

func TestFloorAndTop(t *testing.T) {
	b := newBudget(t, nil)
	take(t, b, zero, 1000, 0)
	if b.Settle(zero, 1000, 19_000) { // to -9,500 exactly
		t.Error("cut although it just fits")
	}
	b.want(t, "the lowest level", zero, -9500)
	if !b.Settle(zero, 0, 1) {
		t.Error("not cut below the lowest level")
	}
	b.want(t, "no lower", zero, -9500)
	if !b.Settle(zero, 0, MaxNumber+1) {
		t.Error("an absurd number was not cut")
	}
	b.want(t, "no lower", zero, -9500)
	b.want(t, "full again after 10 s", after(10*time.Second), 9500)
	for range 5 {
		b.Return(9000)
	}
	b.want(t, "returned tokens never lift it above its size", after(10*time.Second), 9500)
}

// Many tiny refills give exactly the same as one large one.
func TestTinyRefillsLoseNothing(t *testing.T) {
	for _, perMinute := range []int{1, 7, 119_999, 120_000, 1_000_003, MaxNumber} {
		change := func(s *Settings) {
			s.TokensPerMinute, s.TokenStock, s.StartPercent = perMinute, MaxNumber, 0
		}
		small, large := newBudget(t, change), newBudget(t, change)
		random := rand.New(rand.NewPCG(1, uint64(perMinute)))
		now := zero
		for range 200_000 {
			now = now.Add(time.Duration(1 + random.IntN(50_000)))
			small.Level(now)
		}
		large.Level(now)
		if *small.tokens != *large.tokens {
			t.Errorf("%d a minute: small steps %+v, one step %+v", perMinute, *small.tokens, *large.tokens)
		}
	}
	b := newBudget(t, func(s *Settings) { s.StartPercent = 0 })
	for i := range 1000 { // 1 ns at a time a token never comes: about 526 µs each
		b.Level(after(time.Duration(i)))
	}
	b.want(t, "after 5 s", after(5*time.Second), 9500)
	b = newBudget(t, func(s *Settings) { s.StartPercent = 0 })
	b.Level(after(time.Second))
	b.want(t, "a clock that goes back", zero, 1900)
	b.want(t, "and on again", after(2*time.Second), 3800)
}

// The wait is exact: at that moment there are enough, 1 ns before there are not.
func TestWaitIsExact(t *testing.T) {
	random := rand.New(rand.NewPCG(2, 2))
	for range 20_000 {
		b := newBudget(t, func(s *Settings) {
			s.TokensPerMinute, s.TokenStock, s.StartPercent = 1+random.IntN(MaxNumber), 1+random.IntN(MaxNumber)/2+2, random.IntN(100)
		})
		now := after(time.Duration(random.IntN(1000)))
		n := 1 + random.IntN(b.Largest(0))
		ok, wait := b.Take(now, n, 0)
		if ok {
			continue
		}
		if early, _ := b.Take(now.Add(wait-1), n, 0); early {
			t.Fatalf("%d tokens were there 1 ns before %v", n, wait)
		}
		if ok, more := b.Take(now.Add(wait), n, 0); !ok {
			t.Fatalf("%d tokens were not there after %v: %v more", n, wait, more)
		}
		if b.tokens.level < 0 {
			t.Fatalf("%d tokens were given out, but only %d were there", n, int64(n)+b.tokens.level)
		}
	}
	slow := newBudget(t, func(s *Settings) { s.TokensPerMinute, s.TokenStock, s.StartPercent = 1, MaxNumber, 0 })
	if ok, wait := slow.Take(zero, MaxNumber/2, 0); ok || wait <= 0 {
		t.Errorf("a wait of centuries: %v %v", ok, wait)
	}
	if ok, wait := slow.Take(zero, math.MaxInt32, 0); ok || wait <= 0 {
		t.Errorf("a wait of centuries: %v %v", ok, wait)
	}
}

func TestRequestsPerMinute(t *testing.T) {
	b := newBudget(t, func(s *Settings) { s.RequestsPerMinute = 60 }) // 0.95 a second, 9 saved up
	for range 9 {
		take(t, b, zero, 1, 0)
	}
	ok, wait := b.Take(zero, 1, 0)
	if ok || wait < 1052*time.Millisecond || wait > 1053*time.Millisecond {
		t.Errorf("the tenth: %v, wait %v", ok, wait)
	}
	b.want(t, "nothing is taken without a request", zero, 9500-9)
	b.Settle(zero, 1, 0)
	if ok, _ := b.Take(zero, 1, 0); ok {
		t.Error("a refused call gave its request back")
	}
	b.Return(1) // never sent
	if ok, _ := b.Take(zero, 1, 0); !ok {
		t.Error("a request that was never sent did not come back")
	}

	off := newBudget(t, func(s *Settings) { s.TokensPerMinute = 0 })
	for range 1000 {
		take(t, off, zero, MaxNumber, 0)
	}
	if off.Largest(4000) < MaxNumber {
		t.Error("a budget that is off refuses requests")
	}
}

func TestBadSettings(t *testing.T) {
	for name, change := range map[string]func(*Settings){
		"no stock":           func(s *Settings) { s.TokenStock = 0 },
		"stock below 1":      func(s *Settings) { s.TokenStock = 1 },
		"too large":          func(s *Settings) { s.TokensPerMinute = MaxNumber + 1 },
		"below 0":            func(s *Settings) { s.TokensPerMinute = -1 },
		"margin":             func(s *Settings) { s.MarginPercent = 91 },
		"start":              func(s *Settings) { s.StartPercent = 101 },
		"no saved requests":  func(s *Settings) { s.RequestsPerMinute, s.RequestStock = 60, 0 },
		"requests below one": func(s *Settings) { s.RequestsPerMinute, s.RequestStock = 60, 1 },
	} {
		set := design
		change(&set)
		if _, err := New(set, zero); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

package budget

import (
	"testing"
	"time"
)

func deep(d time.Duration) func(*Settings) {
	return func(s *Settings) { s.Debt, s.CallDebtPercent = d, 100 }
}

func TestDeeperDebt(t *testing.T) {
	b := newBudget(t, deep(20*time.Second))
	b.Settle(zero, 0, 9500)
	b.want(t, "one full tank", zero, 0)
	if !b.Settle(zero, 0, MaxNumber+1) { // one absurd number costs one tank, 5 s
		t.Error("an absurd number was not cut")
	}
	b.want(t, "after an absurd number", zero, -9500)
	b.want(t, "5 s later", after(5*time.Second), 0)

	b = newBudget(t, deep(20*time.Second))
	for i := range 5 { // from 9,500 down to -38,000 exactly
		if b.Settle(zero, 1000, 10_500) {
			t.Errorf("call %d was cut", i)
		}
	}
	b.want(t, "the lowest level", zero, -38_000)
	if !b.Settle(zero, 0, 1) {
		t.Error("not cut below the lowest level")
	}
	b.want(t, "no lower", zero, -38_000)
	b.want(t, "20 s later", after(20*time.Second), 0)

	slow := newBudget(t, func(s *Settings) { s.TokensPerMinute, s.Debt = 60, 20*time.Second })
	slow.Settle(zero, 0, MaxNumber)
	slow.want(t, "never less than one full tank", zero, -9500)
}

func TestLongestDebt(t *testing.T) {
	set := design
	set.Debt = 20 * time.Second
	if got := set.LongestDebt(); got != 20*time.Second {
		t.Errorf("got %v", got)
	}
	set.TokensPerMinute = 6000 // 95 a second, so one full tank takes longer
	if got := set.LongestDebt(); got != 100*time.Second {
		t.Errorf("a slow refill: %v", got)
	}
	set.TokensPerMinute = 0
	if got := set.LongestDebt(); got != 0 {
		t.Errorf("no token budget: %v", got)
	}
	for _, change := range []func(*Settings){
		func(s *Settings) { s.Debt = -1 }, func(s *Settings) { s.Debt = 2 * time.Hour }, func(s *Settings) { s.CallDebtPercent = -1 },
	} {
		set := design
		change(&set)
		if _, err := New(set, zero); err == nil {
			t.Errorf("accepted: %+v", set)
		}
	}
}

// busiestMinute keeps 7 calls going for 5 minutes. Each really uses ratio times
// its estimate. It returns the most tokens of calls started within one minute.
func busiestMinute(t *testing.T, set func(*Settings), estimate int, ratio float64, length time.Duration) int {
	b := newBudget(t, set)
	type start struct {
		at   time.Time
		used int
	}
	var ends []time.Time // in order, because all calls take the same time
	var starts []start
	used := int(ratio * float64(estimate))
	for now := zero; now.Before(after(5 * time.Minute)); {
		var wait time.Duration = -1
		for len(ends) < 7 {
			ok, w := b.Take(now, estimate, 0)
			if !ok {
				wait = w
				break
			}
			ends, starts = append(ends, now.Add(length)), append(starts, start{now, used})
		}
		now = nextMoment(ends, now.Add(wait), wait >= 0)
		for len(ends) > 0 && !ends[0].After(now) {
			b.Settle(now, estimate, used)
			ends = ends[1:]
		}
	}
	most, sum, first := 0, 0, 0
	for _, s := range starts {
		for sum += s.used; s.at.Sub(starts[first].at) >= time.Minute; first++ {
			sum -= starts[first].used
		}
		most = max(most, sum)
	}
	return most
}

// nextMoment is the next moment at which something happens.
func nextMoment(ends []time.Time, enough time.Time, waits bool) time.Time {
	if len(ends) == 0 || (waits && enough.Before(ends[0])) {
		return enough
	}
	return ends[0]
}

// How far AEGIS goes over the provider's limit if real use is above the
// estimates. The pause after a provider 429 is left out, so this is the worst.
func TestTokensOverTheProviderLimit(t *testing.T) {
	const allowed = 120_000 + 10_000 // one minute of refill, and a full stock
	t.Logf("7 calls at once, real size up to 10,000. Most tokens in one minute; the provider allows %d", allowed)
	t.Logf("%-6s %14s %14s %14s", "ratio", "floor as before", "20 s, chosen", "30 s")
	for _, ratio := range []float64{1, 1.33, 2, 4} {
		var most [3]int
		for i, set := range []func(*Settings){nil, deep(20 * time.Second), deep(30 * time.Second)} {
			for estimate := 300; float64(estimate)*ratio <= 10_000 && estimate <= 9500; estimate += 100 {
				for length := time.Second; length <= 15*time.Second; length += 500 * time.Millisecond {
					most[i] = max(most[i], busiestMinute(t, set, estimate, ratio, length))
				}
			}
		}
		t.Logf("%-6.2f %14d %14d %14d", ratio, most[0], most[1], most[2])
		if ratio == 1 && most[1] > allowed {
			t.Error("over the limit although every estimate was right")
		}
		if most[1] > most[0] || most[1] > most[2]*21/20 {
			t.Errorf("ratio %.2f: the chosen floor is worse", ratio)
		}
	}
}

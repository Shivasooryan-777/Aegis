package runguard

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// clock is moved by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var design = Settings{Default: Budget{100, 200_000, 30 * time.Minute}, Idle: 30 * time.Minute, MaxRuns: 10_000}

func newGuard(t testing.TB, change func(*Settings)) (*Guard, *clock) {
	t.Helper()
	set, c := design, &clock{t: time.Unix(1000, 0)}
	if change != nil {
		change(&set)
	}
	g, err := New(set, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return g, c
}

func calls(n int) func(*Settings)  { return func(s *Settings) { s.Default.Calls = n } }
func tokens(n int) func(*Settings) { return func(s *Settings) { s.Default.Tokens = n } }

var need = Need{Input: 1100, Answer: 100}

func (g *Guard) ok(t testing.TB, id string, n Need) *Reservation {
	t.Helper()
	v, state, err := g.Reserve("a", id, n)
	if err != nil {
		t.Fatalf("refused: %v %+v", err, state)
	}
	return v
}

func (g *Guard) refused(t testing.TB, id string, n Need, want error, limit Limit) State {
	t.Helper()
	v, state, err := g.Reserve("a", id, n)
	if !errors.Is(err, want) || state.Limit != limit || v != nil {
		t.Fatalf("got %v %+v, want %v (%s)", err, state, want, limit)
	}
	return state
}

func used(n int) Ending { return Ending{Known: true, Used: n} }

func (g *Guard) spend(t testing.TB, id string, n int) {
	t.Helper()
	v := g.ok(t, id, Need{Answer: 1})
	v.Sent()
	v.Settle(used(n))
}

// The example with calls in DESIGN.md 3.5, at its three moments.
func TestLastCalls(t *testing.T) {
	g, _ := newGuard(t, calls(30))
	for range 27 {
		g.spend(t, "r", 10)
	}
	a, b, c := g.ok(t, "r", need), g.ok(t, "r", need), g.ok(t, "r", need)
	g.refused(t, "r", need, ErrReserved, LimitCalls) // all three still wait
	a.Sent()
	b.Sent()
	g.refused(t, "r", need, ErrReserved, LimitCalls) // one still waits
	c.Settle(Ending{})                               // and its client leaves
	d := g.ok(t, "r", need)
	d.Sent()
	g.refused(t, "r", need, ErrBudget, LimitCalls) // all are sent
	a.Settle(Ending{Refused: true})
	g.refused(t, "r", need, ErrBudget, LimitCalls) // a failed call counts too
	g.ok(t, "other", need)
	if _, _, err := g.Reserve("b", "r", need); err != nil {
		t.Errorf("the same ID of another tenant: %v", err)
	}
}

// The example with tokens in DESIGN.md 3.5.
func TestLastTokens(t *testing.T) {
	g, _ := newGuard(t, tokens(20_000))
	g.spend(t, "r", 17_000)
	a, b := g.ok(t, "r", need), g.ok(t, "r", need)
	a.Sent()
	b.Sent()
	if s := g.refused(t, "r", need, ErrReserved, LimitTokens); s.Tokens != 17_000 || s.Held != 2400 {
		t.Errorf("%+v", s)
	}
	a.Settle(used(500))
	b.Settle(used(600))
	g.ok(t, "r", need).Settle(Ending{})

	g, _ = newGuard(t, tokens(20_000))
	g.spend(t, "r", 19_000)
	g.refused(t, "r", need, ErrBudget, LimitTokens)
	g.ok(t, "r", Need{Input: 900, Answer: 100}) // exactly the rest
	g.refused(t, "new", Need{Input: 20_000, Answer: 1}, ErrBudget, LimitTokens)
	if len(g.runs) != 1 {
		t.Error("a refused call made a run")
	}
}

func TestHealthyRun(t *testing.T) {
	g, c := newGuard(t, calls(30))
	for i := range 30 { // 28 turns and 2 retries
		v := g.ok(t, "r", need)
		v.Sent()
		c.move(3 * time.Second)
		v.Settle(Ending{Refused: i == 7 || i == 15, Known: true, Used: 900, Input: 850})
		c.move(3 * time.Second)
	}
	g.refused(t, "r", need, ErrBudget, LimitCalls)
}

func TestEndings(t *testing.T) {
	for _, tt := range []struct {
		name          string
		sent          bool
		ending        Ending
		calls, tokens int
	}{
		{"never sent", false, Ending{}, 0, 0},
		{"never sent, whatever it says", false, used(500), 0, 0},
		{"refused by the provider", true, Ending{Refused: true}, 1, 0},
		{"answered", true, used(700), 1, 700},
		{"answered with more", true, used(5000), 1, 5000},
		{"unknown", true, Ending{}, 1, 1200},
	} {
		g, _ := newGuard(t, nil)
		v := g.ok(t, "r", need)
		if tt.sent {
			v.Sent()
			v.Sent()
		}
		for range 3 { // settled once, however often it is tried
			v.Settle(tt.ending)
			v.Sent()
		}
		_, s, _ := g.Reserve("a", "r", Need{})
		if s.Calls-1 != tt.calls || s.Tokens != tt.tokens || s.Held != 0 {
			t.Errorf("%s: %+v", tt.name, s)
		}
	}
	var none *Reservation // a call outside a run
	none.Sent()
	none.Settle(Ending{})
}

func TestTimeOfARun(t *testing.T) {
	g, c := newGuard(t, nil)
	v := g.ok(t, "r", need) // the clock starts here, also while it waits
	c.move(30*time.Minute - 1)
	w := g.ok(t, "r", need)
	c.move(1)
	g.refused(t, "r", need, ErrBudget, LimitTime)
	v.Sent()
	v.Settle(used(1000)) // calls that were accepted may finish
	w.Settle(Ending{})
	if _, s, _ := g.Reserve("a", "r", Need{}); s.Tokens != 1000 {
		t.Errorf("%+v", s)
	}
}

func TestForgetting(t *testing.T) {
	g, c := newGuard(t, calls(1))
	g.spend(t, "r", 1)
	for range 10 { // it keeps calling, so it never gets a fresh budget
		c.move(29 * time.Minute)
		g.Seen("a", "r") // even if the call is refused for its size
		c.move(29 * time.Minute)
		if _, _, err := g.Reserve("a", "r", need); !errors.Is(err, ErrBudget) {
			t.Fatal(err)
		}
	}
	c.move(30 * time.Minute)
	if n := g.Seen("a", "r"); n != 1 {
		t.Errorf("%d forgotten", n)
	}
	open := g.ok(t, "r", need) // a silent run starts again
	c.move(5 * time.Hour)
	if n := g.Seen("a", "x"); n != 0 || len(g.runs) != 1 {
		t.Error("a run with a call waiting was forgotten")
	}
	open.Sent()
	c.move(5 * time.Hour)
	g.Seen("a", "x")
	open.Settle(used(1))
	c.move(30*time.Minute - 1) // counted from the end of the call
	if g.Seen("a", "x") != 0 {
		t.Error("forgotten too soon")
	}
	c.move(1)
	if g.Seen("a", "x") != 1 || g.idle.Len() != 0 {
		t.Error("not forgotten")
	}
}

func TestTooManyRuns(t *testing.T) {
	g, c := newGuard(t, func(s *Settings) { s.MaxRuns = 2 })
	open := g.ok(t, "1", need)
	g.ok(t, "2", need).Settle(Ending{})
	c.move(29*time.Minute + 50*time.Second)
	if s := g.refused(t, "3", need, ErrTooMany, ""); s.Wait != 10*time.Second {
		t.Errorf("wait %v", s.Wait)
	}
	g.ok(t, "1", need).Settle(Ending{}) // known runs go on
	c.move(10 * time.Second)
	g.ok(t, "3", need)
	if s := g.refused(t, "4", need, ErrTooMany, ""); s.Wait != time.Minute { // both have open calls
		t.Errorf("wait %v", s.Wait)
	}
	open.Settle(Ending{})
}

func TestRules(t *testing.T) {
	set := Settings{Default: Budget{100, 1000, time.Hour}, Rules: []Rule{
		{"a", "res-long", Budget{Calls: 5}},
		{"a", "res", Budget{Calls: 7, Tokens: 70}},
		{"a", "", Budget{Calls: 50, Time: time.Minute}},
		{"b", "res", Budget{Tokens: 9}},
	}}
	for _, tt := range []struct {
		tenant, id string
		want       Budget
	}{
		{"a", "res-long-1", Budget{5, 1000, time.Minute}},
		{"a", "res-1", Budget{7, 70, time.Minute}},
		{"a", "res", Budget{7, 70, time.Minute}},
		{"a", "re", Budget{50, 1000, time.Minute}},
		{"a", "my-res", Budget{50, 1000, time.Minute}},
		{"b", "res-long", Budget{100, 9, time.Hour}},
		{"b", "x", Budget{100, 1000, time.Hour}},
		{"c", "res", Budget{100, 1000, time.Hour}},
	} {
		if got := set.For(tt.tenant, tt.id); got != tt.want {
			t.Errorf("%s %s: %+v, want %+v", tt.tenant, tt.id, got, tt.want)
		}
	}
}

// Many calls at the same moment, with every way to end. The race detector on
// GitHub Actions also watches this one.
func TestSameMomentInTheGuard(t *testing.T) {
	g, _ := newGuard(t, func(s *Settings) { s.Default = Budget{300, 1_000_000, time.Hour} })
	var all sync.WaitGroup
	var mu sync.Mutex
	sent, spent := 0, 0
	for i := range 50 {
		all.Go(func() {
			random := rand.New(rand.NewPCG(uint64(i), 1))
			for range 100 {
				v, _, err := g.Reserve("a", "r", Need{Input: 10, Answer: 10})
				if err != nil {
					continue
				}
				runtime.Gosched()
				if random.IntN(3) == 0 {
					v.Settle(Ending{})
					continue
				}
				v.Sent()
				n := random.IntN(30)
				mu.Lock()
				sent, spent = sent+1, spent+n
				mu.Unlock()
				v.Settle(used(n))
			}
		})
	}
	all.Wait()
	r := g.runs[key{"a", "r"}]
	if sent != 300 || r.sent != 300 || r.used != int64(spent) || r.waiting+r.open != 0 || r.held() != 0 {
		t.Errorf("%d sent, %d tokens, run %+v", sent, spent, r)
	}
}

// One odd answer raises the estimates for the next few calls and no longer.
func TestOneOddAnswer(t *testing.T) {
	g, _ := newGuard(t, nil)
	n := Need{Input: 1000, Answer: 100}
	estimate := func() int {
		v, s, err := g.Reserve("a", "r", n)
		if err != nil {
			t.Fatal(err)
		}
		v.Settle(Ending{})
		return s.Reserved
	}
	answer := func(input int) {
		v := g.ok(t, "r", n)
		v.Sent()
		v.Settle(Ending{Known: true, Used: input + 50, Input: input})
	}
	answer(1000)
	if got := estimate(); got != 1100 {
		t.Errorf("a normal answer: %d", got)
	}
	answer(6000)
	for i := range 5 {
		if got := estimate(); got != 6100 {
			t.Errorf("%d normal answers later: %d", i, got)
		}
		answer(1000)
	}
	if got := estimate(); got != 1100 {
		t.Errorf("after 5 normal answers: %d", got)
	}
	answer(300)
	if got := estimate(); got != 1100 {
		t.Errorf("an estimate that was too high lowered the next: %d", got)
	}
	// Without the provider's input count there is nothing to learn.
	v := g.ok(t, "r", n)
	v.Sent()
	v.Settle(used(9000))
	if got := estimate(); got != 1100 {
		t.Errorf("learned from a total alone: %d", got)
	}
	// A tiny message with the usual few extra tokens teaches nothing either.
	v = g.ok(t, "r", Need{Input: 8, Answer: 100})
	v.Sent()
	v.Settle(Ending{Known: true, Used: 90, Input: 80})
	if got := estimate(); got != 1100 {
		t.Errorf("learned from a tiny message: %d", got)
	}
}

// If only the raised estimate does not fit, one call at a time may go. If the
// run were refused, no new answer could ever bring the estimate down again.
func TestOddAnswerCannotBlockARun(t *testing.T) {
	g, _ := newGuard(t, tokens(20_000))
	n := Need{Input: 2000, Answer: 100}
	v := g.ok(t, "r", n)
	v.Sent()
	v.Settle(Ending{Known: true, Used: 12_000, Input: 12_000})
	for i := range 3 { // raised: 12,100, and 8,000 are left
		v = g.ok(t, "r", n)
		g.refused(t, "r", n, ErrReserved, LimitTokens)
		v.Sent()
		v.Settle(Ending{Known: true, Used: 2000, Input: 2000})
		if i == 2 {
			g.refused(t, "r", n, ErrBudget, LimitTokens)
		}
	}
}

// While other calls are open, a raised estimate that does not fit is never a
// final refusal, however little is left: a final one ends a healthy agent.
func TestRaisedEstimateIsNeverFinal(t *testing.T) {
	n := Need{Input: 1000, Answer: 100} // plain 1,100 and raised 6,100
	for _, tt := range []struct {
		left int
		want error
	}{{12_200, nil}, {12_199, ErrReserved}, {2200, ErrReserved}, {1101, ErrReserved}, {1100, ErrReserved}, {1099, ErrBudget}} {
		for _, sent := range []bool{false, true} { // the other call waits, or is in progress
			g, _ := newGuard(t, tokens(6050+tt.left))
			odd := g.ok(t, "r", n)
			odd.Sent()
			odd.Settle(Ending{Known: true, Used: 6050, Input: 6000})
			other, _, err := g.Reserve("a", "r", n) // alone, so it goes unless the plain one does not fit
			if tt.want == ErrBudget {
				if !errors.Is(err, ErrBudget) {
					t.Errorf("%d left: %v", tt.left, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%d left: %v", tt.left, err)
			}
			if sent {
				other.Sent()
			}
			_, state, err := g.Reserve("a", "r", n)
			if !errors.Is(err, tt.want) || (err != nil && state.Limit != LimitTokens) {
				t.Errorf("%d left, sent %v: %v %+v, want %v", tt.left, sent, err, state, tt.want)
			}
			if err != nil { // and once the other call is gone, it may go
				other.Settle(Ending{Refused: true})
				g.ok(t, "r", n)
			}
		}
	}
}

// overshoot plays a run that sends 4 calls at once until it is refused for
// good, and returns the tokens over its budget and its largest request. ratio
// gives the real input of each call as a multiple of the estimate.
func overshoot(t *testing.T, budget int, learn bool, ratio func(call int) float64) (over, largest int) {
	g, _ := newGuard(t, func(s *Settings) { s.Default = Budget{MaxNumber, budget, time.Hour} })
	n := Need{Input: 1000, Answer: 100}
	type open struct {
		v    *Reservation
		real int
	}
	var line []open
	total := 0
	for call := 0; ; {
		refused := false
		if len(line) < 4 {
			v, _, err := g.Reserve("a", "r", n)
			if errors.Is(err, ErrBudget) && len(line) == 0 {
				return max(0, total-budget), largest
			}
			if refused = err != nil; !refused {
				v.Sent()
				line = append(line, open{v, int(ratio(call) * 1000)})
				call++
			}
		}
		if refused || len(line) == 4 {
			o := line[0]
			line = line[1:]
			e := Ending{Known: true, Used: o.real + 100}
			if learn {
				e.Input = o.real
			}
			o.v.Settle(e)
			total += e.Used
			largest = max(largest, e.Used)
		}
	}
}

// Target 4 for tokens: at most one request over. Input that is far too low can
// miss it, and this test shows where.
func TestTokensOverTheRunBudget(t *testing.T) {
	worst := func(learn bool, budgets []int, ratioFor func(budget int) []func(int) float64) (float64, int, int) {
		most, atOver, atLargest := 0.0, 0, 0
		for _, b := range budgets {
			for _, ratio := range ratioFor(b) {
				over, largest := overshoot(t, b, learn, ratio)
				if share := float64(over) / float64(max(largest, 1)); share >= most {
					most, atOver, atLargest = share, over, largest
				}
			}
		}
		return most, atOver, atLargest
	}
	var many []int
	for b := 40_000; b < 46_000; b += 100 {
		many = append(many, b)
	}
	t.Log("4 calls at once, estimate 1,000 in and 100 out. Worst case found: tokens over the budget (largest request)")
	t.Logf("%-6s %-26s %-26s %-26s %-26s", "ratio", "estimate as it is", "raised, steady text", "raised, first 4 use it up", "raised, text changes late")
	for _, r := range []float64{1, 1.33, 2, 4} {
		steady := func(int) []func(int) float64 { return []func(int) float64{func(int) float64 { return r }} }
		late := func(int) (list []func(int) float64) {
			for from := 30; from < 45; from++ {
				list = append(list, func(call int) float64 {
					if call < from {
						return 1
					}
					return r
				})
			}
			return list
		}
		row := fmt.Sprintf("%-6.2f", r)
		cell := func(share float64, over, largest int) {
			row += fmt.Sprintf(" %-26s", fmt.Sprintf("%d (%d) = %.2fx", over, largest, share))
		}
		plain, over, largest := worst(false, many, steady)
		cell(plain, over, largest)
		raised, over, largest := worst(true, many, steady)
		cell(raised, over, largest)
		first, over, largest := worst(true, []int{4400}, steady)
		cell(first, over, largest)
		change, over, largest := worst(true, many, late)
		cell(change, over, largest)
		t.Log(row)
		if raised > 1 {
			t.Errorf("ratio %.2f, steady text: %.2f requests over", r, raised)
		}
		if r == 1 && plain+raised+first+change > 0 {
			t.Error("over the budget although every estimate was right")
		}
		if first > 3 || change > 3 {
			t.Errorf("ratio %.2f: worse than docs/DESIGN.md section 8 says: %.2f and %.2f", r, first, change)
		}
	}
}

func TestMemoryOfAllRuns(t *testing.T) {
	g, _ := newGuard(t, nil)
	inUse := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	tenant := strings.Repeat("t", 64)
	before := inUse()
	for i := range 10_000 { // the longest names that are allowed
		v, _, err := g.Reserve(tenant, fmt.Sprintf("%0128d", i), need)
		if err != nil {
			t.Fatal(err)
		}
		v.Settle(Ending{})
	}
	after := inUse()
	each := float64(after-before) / 10_000
	t.Logf("10,000 runs take %.2f MiB, %.0f bytes each", float64(after-before)/(1<<20), each)
	if each > 1024 {
		t.Error("more than 1 KiB each")
	}
	runtime.KeepAlive(g)
}

func TestGuardSettings(t *testing.T) {
	for name, change := range map[string]func(*Settings){
		"no calls":     calls(0),
		"many tokens":  tokens(MaxNumber + 1),
		"no time":      func(s *Settings) { s.Default.Time = 0 },
		"no idle time": func(s *Settings) { s.Idle = 0 },
		"no runs":      func(s *Settings) { s.MaxRuns = 0 },
		"a bad rule":   func(s *Settings) { s.Rules = []Rule{{"a", "", Budget{Calls: -1}}} },
	} {
		set := design
		change(&set)
		if _, err := New(set, time.Now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

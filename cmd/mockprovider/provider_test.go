package main

import (
	"io"
	"log/slog"
	"math"
	"testing"
	"time"
)

// handClock moves when the test says so.
type handClock struct{ t int64 }

func (c *handClock) now() int64         { return c.t }
func (c *handClock) set(second float64) { c.t = seconds(second) }

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig(t *testing.T, change func(*Config)) Config {
	t.Helper()
	cfg, err := parseConfig(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(&cfg)
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func testProvider(t *testing.T, change func(*Config)) (*Provider, *handClock) {
	t.Helper()
	clock := &handClock{}
	p := newProvider(testConfig(t, change), clock.now, quiet())
	p.manual = true
	return p, clock
}

func send(t *testing.T, p *Provider, id string, q ask) (*attempt, *refusal) {
	t.Helper()
	a, no := p.arrive(Labels{Kind: "chat", RunID: "run", RequestID: id})
	if no != nil {
		return nil, no
	}
	if no := p.start(a, q); no != nil {
		p.refuse(a, no)
		return a, no
	}
	return a, nil
}

func TestCharges(t *testing.T) {
	always := func(c *Config) { c.ErrorRate = 1 }
	tests := []struct {
		name        string
		change      func(*Config)
		ask         ask
		leaveAt     float64 // 0 means the client stays
		wantOutcome string
		wantOutput  int
		wantCharge  int
	}{
		{"finished", nil, ask{800, 400, 250}, 0, outcomeFinished, 250, 1050},
		{"answer stops at max_tokens", nil, ask{800, 400, 900}, 0, outcomeFinished, 400, 1200},
		{"no max_tokens", nil, ask{300, 0, 3000}, 0, outcomeFinished, 3000, 3300},
		{"failed", always, ask{800, 400, 250}, 0, outcomeFailed, 0, 0},
		{"left before the answer began", nil, ask{800, 400, 250}, 0.3, outcomeCancelled, 0, 800},
		{"left after 1 s of answer", nil, ask{800, 400, 250}, 1.5, outcomeCancelled, 100, 900},
		{"left, no max_tokens", nil, ask{300, 0, 3000}, 2.5, outcomeCancelled, 200, 500},
		{"left while failing", always, ask{800, 400, 250}, 0.3, outcomeCancelled, 0, 800},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, clock := testProvider(t, func(c *Config) {
				c.TokensPerMinute = 0.001 // almost no refill, so the stock shows the charge
				if tt.change != nil {
					tt.change(c)
				}
			})
			a, no := send(t, p, "a", tt.ask)
			if no != nil {
				t.Fatalf("refused: %+v", no)
			}
			clock.set(60)
			if tt.leaveAt > 0 {
				clock.set(tt.leaveAt)
			}
			r := p.end(a, tt.leaveAt > 0)
			if r.Outcome != tt.wantOutcome || r.OutputTokens != tt.wantOutput || r.TokensCharged != tt.wantCharge {
				t.Errorf("got %s, %d out, %d charged; want %s, %d, %d", r.Outcome, r.OutputTokens, r.TokensCharged, tt.wantOutcome, tt.wantOutput, tt.wantCharge)
			}
			if got := 10_000 - p.Totals().TokenStock; math.Abs(got-float64(tt.wantCharge)) > 0.01 {
				t.Errorf("stock fell by %v, want %d", got, tt.wantCharge)
			}
		})
	}
}

func TestTokenLimit(t *testing.T) {
	p, clock := testProvider(t, nil)
	if _, no := send(t, p, "big", ask{9_000, 1_000, 1}); no != nil {
		t.Fatalf("a request as large as the stock was refused: %+v", no)
	}
	// Empty. 3,000 tokens refill in 1.5 s at 2,000 a second.
	_, no := send(t, p, "next", ask{2_000, 1_000, 1})
	if no == nil || no.Status != 429 || no.RetryAfter != 1500*time.Millisecond {
		t.Fatalf("got %+v, want 429 with a wait of 1.5 s", no)
	}
	if _, no := send(t, p, "never", ask{9_000, 1_001, 1}); no == nil || no.Status != 413 || no.RetryAfter != 0 {
		t.Errorf("got %+v, want 413 without Retry-After", no)
	}
	clock.set(1.5)
	if _, no := send(t, p, "next", ask{2_000, 1_000, 1}); no != nil {
		t.Errorf("still refused after the wait: %+v", no)
	}
}

func TestStockBelowZero(t *testing.T) {
	p, clock := testProvider(t, func(c *Config) { c.TokensPerSecond = 1e6; c.FirstDelay = 0 })
	a, _ := send(t, p, "long", ask{1_000, 0, 20_000}) // 20,000 tokens in 0.02 s
	clock.set(0.02)
	p.end(a, false)
	// 10,000 at the start, less 1,000, plus 40 refilled, less 20,000.
	if stock := p.Totals().TokenStock; math.Abs(stock+10_960) > 1 {
		t.Fatalf("stock %v, want about -10960", stock)
	}
	_, no := send(t, p, "next", ask{40, 0, 1})
	if no == nil || no.Status != 429 || no.RetryAfter.Round(time.Millisecond) != 5500*time.Millisecond {
		t.Fatalf("got %+v, want 429 with a wait of 5.5 s", no)
	}
	clock.set(5.53)
	if _, no := send(t, p, "next", ask{40, 0, 1}); no != nil {
		t.Errorf("not recovered: %+v", no)
	}
}

func TestRequestLimit(t *testing.T) {
	p, clock := testProvider(t, func(c *Config) { c.RequestsPerMinute = 60; c.RequestStock = 1 })
	if _, no := send(t, p, "a", ask{1, 1, 1}); no != nil {
		t.Fatal(no)
	}
	if _, no := send(t, p, "b", ask{1, 1, 1}); no == nil || no.RetryAfter != time.Second {
		t.Errorf("got %+v, want a wait of 1 s", no)
	}
	clock.set(1)
	if _, no := send(t, p, "b", ask{1, 1, 1}); no != nil {
		t.Errorf("still refused: %+v", no)
	}
}

// An earlier 429 for lack of tokens must not change a request's luck.
func TestLuckIgnoresRateLimits(t *testing.T) {
	outcome := func(refusedBefore bool, id string) (fails bool, answer int) {
		p, clock := testProvider(t, func(c *Config) { c.ErrorRate = 0.5 })
		if refusedBefore {
			send(t, p, "filler", ask{9_000, 1_000, 1})
			if _, no := send(t, p, id, ask{100, 200, 0}); no == nil {
				t.Fatal("expected a 429")
			}
			clock.set(10)
		}
		a, no := send(t, p, id, ask{100, 200, 0})
		if no != nil {
			t.Fatal(no)
		}
		wantAttempt := 1
		if refusedBefore {
			wantAttempt = 2
		}
		if a.record.Attempt != wantAttempt || a.record.Accepted != 1 {
			t.Errorf("attempt %d, accepted %d; want %d and 1", a.record.Attempt, a.record.Accepted, wantAttempt)
		}
		return a.fails, a.answer
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		f1, n1 := outcome(false, id)
		f2, n2 := outcome(true, id)
		if f1 != f2 || n1 != n2 {
			t.Errorf("%s: luck changed after a 429: %v/%d and %v/%d", id, f1, n1, f2, n2)
		}
	}
}

func TestBadPeriod(t *testing.T) {
	tests := []struct {
		at   float64
		want bool
	}{{0, false}, {69.9, false}, {70, true}, {89.9, true}, {90, false}}
	for _, tt := range tests {
		p, clock := testProvider(t, func(c *Config) { c.BadRate = 1 })
		clock.set(tt.at)
		a, no := send(t, p, "a", ask{1, 1, 1})
		if no != nil {
			t.Fatal(no)
		}
		if a.fails != tt.want {
			t.Errorf("at %v s: fails=%v, want %v", tt.at, a.fails, tt.want)
		}
	}
}

func TestRandomFaults(t *testing.T) {
	p, _ := testProvider(t, func(c *Config) { c.Random429Rate = 1 })
	a, no := send(t, p, "a", ask{1, 1, 1})
	if no == nil || no.Outcome != outcomeRandom429 || no.RetryAfter == 0 || a.record.Accepted != 1 {
		t.Errorf("got %+v", no)
	}
	p, clock := testProvider(t, func(c *Config) { c.SlowRate = 1; c.SlowFactor = 3 })
	a, _ = send(t, p, "a", ask{1, 100, 100})
	clock.set(4.4)
	p.tick()
	if a.job.finished {
		t.Error("a slow answer finished before 4.5 s")
	}
	clock.set(4.5)
	p.tick()
	if !a.job.finished {
		t.Error("a slow answer had not finished at 4.5 s")
	}
}

func TestOriginalsAndUnlabelled(t *testing.T) {
	p, _ := testProvider(t, nil)
	for _, id := range []string{"a", "a", "b", "", ""} {
		if _, no := send(t, p, id, ask{1, 1, 1}); no != nil {
			t.Fatal(no)
		}
	}
	got := p.Totals()
	if got.All.Originals != 4 || got.All.Repeats != 1 || got.Unlabelled != 2 || !got.Valid {
		t.Errorf("got %+v", got)
	}
}

func TestRecordLimit(t *testing.T) {
	p, clock := testProvider(t, func(c *Config) { c.MaxRecords = 2 })
	for i, id := range []string{"a", "b", "c", "d"} {
		a, no := send(t, p, id, ask{1, 1, 1})
		if no != nil {
			t.Fatal(no)
		}
		clock.set(float64(i+1) * 5)
		p.end(a, false)
	}
	got, records := p.Totals(), p.Records()
	if got.Complete || got.Valid || got.RecordsKept != 2 || got.RecordsDropped != 2 || got.All.Finished != 4 {
		t.Errorf("totals: %+v", got)
	}
	if records.Complete || records.Dropped != 2 || len(records.Records) != 2 || len(p.book.arrivals) != 2 {
		t.Errorf("records: %+v", records)
	}
}

func TestSafetyCap(t *testing.T) {
	p, clock := testProvider(t, func(c *Config) { c.MaxInProgress = 1 })
	a, _ := send(t, p, "a", ask{1, 1, 1})
	_, no := send(t, p, "b", ask{1, 1, 1})
	if no == nil || no.Outcome != outcomeSafetyCap || no.Status != 503 {
		t.Fatalf("got %+v", no)
	}
	if err := p.Reset(1); err == nil {
		t.Error("reset was allowed while a request was in progress")
	}
	clock.set(5)
	p.end(a, false)
	got := p.Totals()
	if got.Valid || got.SafetyCapHits != 1 || got.ByOutcome[outcomeRateLimited] != 0 || p.Records().Valid {
		t.Errorf("got %+v", got)
	}
	if err := p.Reset(9); err != nil {
		t.Fatal(err)
	}
	got = p.Totals()
	if !got.Valid || got.Seed != 9 || got.All.Arrivals != 0 || got.StartedNanos != seconds(5) || got.TokenStock != 10_000 {
		t.Errorf("after reset: %+v", got)
	}
}

func TestRunTotals(t *testing.T) {
	p, clock := testProvider(t, nil)
	a, _ := send(t, p, "a", ask{100, 50, 50})
	b, _ := send(t, p, "b", ask{300, 50, 50})
	clock.set(5)
	p.end(a, false)
	p.end(b, false)
	run := p.Totals().ByRun["run"]
	if most := p.Totals().MostInProgress; most != 2 {
		t.Errorf("most in progress is %d, want 2", most)
	}
	if run.Arrivals != 2 || run.Accepted != 2 || run.TokensCharged != 500 || run.LargestRequest != 350 {
		t.Errorf("got %+v", run)
	}
}

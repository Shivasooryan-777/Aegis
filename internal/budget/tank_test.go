package budget

import (
	"testing"
	"time"
)

// What the log says about the tank must be what the tank really does.
func TestTokenTankDescribesTheRealTank(t *testing.T) {
	for _, set := range []Settings{
		{TokensPerMinute: 120_000, TokenStock: 10_000, RequestStock: 1, MarginPercent: 5, StartPercent: 100, Debt: 20 * time.Second},
		{TokensPerMinute: 6000, TokenStock: 8000, RequestStock: 1, MarginPercent: 10, StartPercent: 100, Debt: time.Second}, // the floor is one full tank
	} {
		now := time.Unix(1000, 0)
		b, err := New(set, now)
		if err != nil {
			t.Fatal(err)
		}
		size, perMinute, floor := set.TokenTank()
		if b.Level(now) != size {
			t.Errorf("%+v: a full tank holds %d, not %d", set, b.Level(now), size)
		}
		b.Settle(now, 0, MaxNumber)
		if int64(b.Level(now)) != floor {
			t.Errorf("%+v: the lowest level is %d, not %d", set, b.Level(now), floor)
		}
		if got := int64(b.Level(now.Add(6*time.Second))) - floor; float64(got) != perMinute/10 {
			t.Errorf("%+v: %d flowed in during 6 s, not %v", set, got, perMinute/10)
		}
	}
}

// Someone who only looks sees what Level would say, and changes nothing.
func TestPeek(t *testing.T) {
	now := time.Unix(1000, 0)
	b, err := New(Settings{TokensPerMinute: 60_000, TokenStock: 10_000, StartPercent: 50}, now)
	if err != nil {
		t.Fatal(err)
	}
	before := *b.tokens
	if got := b.Peek(now.Add(2 * time.Second)); got != 7000 {
		t.Errorf("%d tokens, want 7000", got)
	}
	if *b.tokens != before {
		t.Error("looking changed the stock")
	}
	if got := b.Level(now.Add(2 * time.Second)); got != 7000 {
		t.Errorf("Level says %d", got)
	}
	off, err := New(Settings{}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := off.Peek(now); got != 0 {
		t.Errorf("without a budget: %d", got)
	}
}

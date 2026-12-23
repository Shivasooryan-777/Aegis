package main

import (
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

func seconds(s float64) int64 { return int64(math.Round(s * 1e9)) }

func TestPoolFinishTimes(t *testing.T) {
	type arrival struct{ at, work, finish float64 }
	many := func(n int, a arrival) []arrival {
		var list []arrival
		for range n {
			list = append(list, a)
		}
		return list
	}
	tests := []struct {
		name     string
		arrivals []arrival
	}{
		{"one chat answer alone", []arrival{{0, 1.5, 1.5}}},
		{"seven at once run at full speed", many(7, arrival{0, 1.5, 1.5})},
		{"fourteen at once take twice as long", many(14, arrival{0, 1.5, 3.0})},
		{
			// The example from the plan: 1.0 s alone, then 13 more arrive.
			// Its last 0.5 s of work runs at half speed. The other 13 then share
			// the speed of seven, so their last 1.0 s takes 13/7 s.
			"chat answer joined by 13 others finishes at 2.0 s",
			append([]arrival{{0, 1.5, 2.0}}, many(13, arrival{1.0, 1.5, 3.8571429})...),
		},
		{
			// Eight share the speed of seven until the short one ends at
			// 0.5/(7/8) = 0.5714 s. The other seven then run at full speed.
			"speed goes back up when one finishes",
			append([]arrival{{0, 0.5, 0.5714286}}, many(7, arrival{0, 1.5, 1.5714286})...),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := pool{fullSpeed: 7}
			got := make([]float64, len(tt.arrivals))
			for i, a := range tt.arrivals {
				p.advance(seconds(a.at))
				p.add(time.Duration(seconds(a.work)), func(at int64) { got[i] = float64(at) / 1e9 })
			}
			p.advance(seconds(60))
			for i, a := range tt.arrivals {
				if math.Abs(got[i]-a.finish) > 1e-6 {
					t.Errorf("answer %d finished at %.7f s, want %.7f s", i, got[i], a.finish)
				}
			}
		})
	}
}

func TestPoolSpeedsUpAfterCancel(t *testing.T) {
	p := pool{fullSpeed: 7}
	var finished int64
	stays := p.add(1500*time.Millisecond, func(at int64) { finished = at })
	var others []*job
	for range 13 {
		others = append(others, p.add(10*time.Second, func(int64) {}))
	}
	p.advance(seconds(1)) // half speed: 0.5 s of work done
	for _, j := range others {
		if done := p.remove(j); done != 500*time.Millisecond {
			t.Errorf("work done is %v, want 0.5 s", done)
		}
	}
	p.advance(seconds(10)) // the last 1.0 s of work at full speed
	if !stays.finished || finished != seconds(2) {
		t.Errorf("finished at %d, want 2.0 s", finished)
	}
}

func TestTank(t *testing.T) {
	tests := []struct {
		name      string
		take      float64
		after     float64 // seconds of refilling
		wantStock float64
		need      float64
		wantWait  time.Duration
	}{
		{"starts full", 0, 0, 10_000, 10_000, 0},
		{"never above its size", 0, 60, 10_000, 1, 0},
		{"refills all the time", 5_000, 1, 7_000, 7_000, 0},
		{"wait for the missing tokens", 10_000, 0, 0, 1_200, 600 * time.Millisecond},
		{"below zero waits longer", 11_000, 0, -1_000, 1_000, time.Second},
		{"recovers from below zero", 11_000, 1, 1_000, 1_000, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newTank(10_000, 120_000, 0)
			k.take(tt.take)
			k.refill(seconds(tt.after))
			if math.Abs(k.stock-tt.wantStock) > 1e-6 {
				t.Errorf("stock %v, want %v", k.stock, tt.wantStock)
			}
			if got := k.wait(tt.need); got != tt.wantWait {
				t.Errorf("wait %v, want %v", got, tt.wantWait)
			}
		})
	}
}

func TestLuck(t *testing.T) {
	base := luck(1, "error", "chat-1", 1)
	if again := luck(1, "error", "chat-1", 1); again != base {
		t.Errorf("same inputs gave %v and %v", base, again)
	}
	for name, v := range map[string]float64{
		"seed":     luck(2, "error", "chat-1", 1),
		"purpose":  luck(1, "slow", "chat-1", 1),
		"request":  luck(1, "error", "chat-2", 1),
		"accepted": luck(1, "error", "chat-1", 2),
	} {
		if v == base {
			t.Errorf("changing the %s did not change the luck", name)
		}
	}
	below := 0
	for i := range 10_000 {
		if luck(1, "error", "same", i) < 0.8 {
			below++
		}
	}
	if below < 7_800 || below > 8_200 {
		t.Errorf("%d of 10000 below 0.8, want about 8000", below)
	}
}

func TestConfig(t *testing.T) {
	tests := []struct {
		args string
		ok   bool
	}{
		{"", true},
		{"-seed 7 -bytes-per-token 3 -time-limit 1m", true},
		{"-time-limit 0s", false},
		{"-time-limit 2h", false},
		{"-bad-rate 1.5", false},
		{"-bad-rate NaN", false},
		{"-full-speed 0", false},
		{"-answer-min 10 -answer-max 5", false},
		{"extra", false},
	}
	for _, tt := range tests {
		t.Run(tt.args, func(t *testing.T) {
			_, err := parseConfig(strings.Fields(tt.args), io.Discard)
			if (err == nil) != tt.ok {
				t.Errorf("error is %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

package hiresclock

import (
	"testing"
	"time"
)

func TestTicksToNanos(t *testing.T) {
	tests := []struct {
		name             string
		ticks, perSecond int64
		want             int64
	}{
		{"zero", 0, 10_000_000, 0},
		{"one tick at 10 MHz", 1, 10_000_000, 100},
		{"one and a half seconds", 15_000_000, 10_000_000, 1_500_000_000},
		{"a year of uptime does not overflow", 365 * 86_400 * 10_000_000, 10_000_000, 365 * 86_400 * 1_000_000_000},
		{"frequency that does not divide evenly", 3, 7, 428_571_428},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ticksToNanos(tt.ticks, tt.perSecond); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

// Target 7 needs steps of at most 0.1 ms.
func TestStepsAreSmall(t *testing.T) {
	smallest := time.Hour
	for range 1000 {
		before := Now()
		after := Now()
		for after == before {
			after = Now()
		}
		if after < before {
			t.Fatalf("clock went backwards: %d then %d", before, after)
		}
		smallest = min(smallest, time.Duration(after-before))
	}
	t.Logf("smallest step seen: %v", smallest)
	if smallest > 100*time.Microsecond {
		t.Errorf("smallest step is %v, want at most 0.1 ms", smallest)
	}
}

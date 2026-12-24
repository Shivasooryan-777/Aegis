package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSeeLeaving(t *testing.T) {
	const s = 1_000_000_000
	records := []Record{
		{RequestID: "fast", Start: 1 * s, Stop: 2*s + 300_000},
		{RequestID: "slow", Start: 1 * s, Stop: 4 * s},
		{RequestID: "batch", Start: 1 * s, Stop: 2*s + 100_000},
		{RequestID: "after a failed try", Start: 1 * s, Stop: 1*s + 5},
		{RequestID: "later", Start: 3 * s, Stop: 4 * s},
	}
	l := seeLeaving([]leave{
		{"chat", "fast", 2, 2.001, true}, {"chat", "slow", 2, 2.001, true}, {"batch", "batch", 2, 2.001, true},
		{"batch", "never there", 2, 2.001, true}, {"chat", "after a failed try", 2, 2.001, false},
		{"batch", "later", 2, 2.001, true},
	}, records, 0)
	if l.DuringCall["chat"] != 2 || l.DuringCall["batch"] != 1 || l.Longest != 2000 || l.Shortest != 0.1 || l.Median != 0.3 || l.OverLimit != 1 ||
		l.InLine != 2 || l.ReachedLater != 1 || l.BetweenTries != 1 {
		t.Errorf("got %+v", l)
	}
}

// The runner notes every client that leaves, but not those cut off at the end.
func TestLeavingIsNoted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begun := time.Now()
		hang := func(ctx context.Context, _ Request, _ int) reply { <-ctx.Done(); return reply{} }
		r := newRunner(Scenario{}, 1, hang, func() int64 { return int64(time.Since(begun)) }, 0)
		for _, q := range []Request{{ID: "leaves", Kind: "batch", LeaveIn: 2}, {ID: "cut off", Kind: "batch"}} {
			ctx, stop := context.WithCancelCause(t.Context())
			time.AfterFunc(5*time.Second, func() { stop(errRunOver) })
			own, done := r.untilLeaving(ctx, q, r.at())
			r.do(own, q)
			done()
			stop(errors.New("done"))
		}
		if len(r.left) != 1 || r.left[0].id != "leaves" || !r.left[0].waiting || r.left[0].at != 2 || r.left[0].gone != 2 {
			t.Errorf("noted %+v", r.left)
		}
	})
}

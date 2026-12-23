package main

import (
	"math"
	"time"
)

// tank is a limit that refills all the time, up to a maximum. The stock may go
// below zero when an answer turns out longer than what was taken for it.
type tank struct {
	size      float64
	perSecond float64
	stock     float64
	last      int64
}

func newTank(size, perMinute float64, now int64) tank {
	return tank{size: size, perSecond: perMinute / 60, stock: size, last: now}
}

func (t *tank) refill(now int64) {
	if now <= t.last {
		return
	}
	t.stock = min(t.size, t.stock+t.perSecond*time.Duration(now-t.last).Seconds())
	t.last = now
}

func (t *tank) take(n float64) { t.stock -= n }

func (t *tank) giveBack(n float64) { t.stock = min(t.size, t.stock+n) }

// wait is how long until n are in stock. It is 0 if they are there now.
func (t *tank) wait(n float64) time.Duration {
	if n <= t.stock {
		return 0
	}
	return time.Duration(math.Ceil((n - t.stock) / t.perSecond * float64(time.Second)))
}

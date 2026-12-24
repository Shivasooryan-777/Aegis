package main

import (
	"math"
	"slices"
	"time"
)

// leave is one client that chose to leave.
type leave struct {
	kind, id string
	at       float64 // when it was due to leave; it hangs up at that moment
	gone     float64 // when its request had ended here, a moment later
	waiting  bool    // for an answer, and not between two tries
}

// Leaving is target 3: how soon the provider stops after a client has left.
type Leaving struct {
	DuringCall map[string]int `json:"left_during_a_call"` // by kind of traffic
	Shortest   float64        `json:"shortest_ms"`
	Longest    float64        `json:"longest_ms"`
	Median     float64        `json:"median_ms"`
	OverLimit  int            `json:"over_1_s"`
	// These had not reached the provider when their client left.
	InLine       int `json:"left_in_line"`
	ReachedLater int `json:"left_in_line_but_reached_the_provider"` // must be 0
	BetweenTries int `json:"left_between_tries"`
}

// noteLeaving is called when a request has ended because its client left.
func (r *runner) noteLeaving(q Request, due time.Time, waiting bool) {
	gone := r.at()
	at := gone - time.Since(due).Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.left = append(r.left, leave{q.Kind, q.ID, at, gone, waiting})
}

// seeLeaving compares the moments of leaving with the provider's records. Both
// use the same clock.
func seeLeaving(left []leave, records []Record, zero int64) Leaving {
	l := Leaving{DuringCall: map[string]int{}}
	byID := map[string][]Record{}
	for _, r := range records {
		byID[r.RequestID] = append(byID[r.RequestID], r)
	}
	var gaps []float64
	for _, c := range left {
		during, later := false, false
		for _, r := range byID[c.id] {
			switch begin, end := seconds(r.Start, zero), seconds(r.Stop, zero); {
			case begin > c.gone:
				later = true
			case end > c.at:
				during = true
				gaps = append(gaps, (end-c.at)*1000)
			}
		}
		switch {
		case during:
			l.DuringCall[c.kind]++
		case later:
			l.InLine++
			l.ReachedLater++
		case c.waiting:
			l.InLine++
		default:
			l.BetweenTries++
		}
	}
	slices.Sort(gaps)
	for _, g := range gaps {
		if g > 1000 {
			l.OverLimit++
		}
	}
	if n := len(gaps); n > 0 {
		round := func(ms float64) float64 { return math.Round(ms*100) / 100 }
		l.Shortest, l.Median, l.Longest = round(gaps[0]), round(gaps[(n-1)/2]), round(gaps[n-1])
	}
	return l
}

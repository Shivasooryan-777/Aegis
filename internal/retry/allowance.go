// Package retry decides about repeats and about a provider that is failing. It
// sends nothing itself, never sees a request body, and is given its clock.
package retry

import (
	"errors"
	"sync"
	"time"
)

// AllowanceSettings are fixed when the allowance is made.
type AllowanceSettings struct {
	On          bool // off means that every repeat may go
	Percent     int  // repeats allowed for every 100 originals
	Max         int  // the most repeats that can be saved up
	KeptForChat int  // of those, how many agents and batch must leave
}

// one repeat, in the unit that the allowance counts in. Each original earns
// Percent of these, so all sums are whole numbers and nothing is rounded.
const one = 100

// Allowance limits repeats to a share of the originals. It starts empty.
type Allowance struct {
	set AllowanceSettings

	mu    sync.Mutex // guards level and every Pass
	level int
}

// NewAllowance prepares an Allowance.
func NewAllowance(set AllowanceSettings) (*Allowance, error) {
	if set.On && (set.Percent < 1 || set.Percent > 100 || set.Max < 1 || set.KeptForChat < 0 || set.KeptForChat >= set.Max) {
		return nil, errors.New("the allowance needs a percentage from 1 to 100, a maximum above 0 and a smaller part kept for chat")
	}
	return &Allowance{set: set}, nil
}

// Pass is the right to send one try. Sent and Return both end it, and whichever
// comes first counts, so nothing is earned or given back twice. Both accept nil.
type Pass struct {
	a      *Allowance
	repeat bool
	ended  bool
}

// Original gives the pass of an original. It costs nothing.
func (a *Allowance) Original() *Pass { return &Pass{a: a} }

// Repeat pays for a repeat, or returns nil if there is not enough.
func (a *Allowance) Repeat(chat bool) *Pass {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.set.On {
		keep := a.set.KeptForChat * one
		if chat {
			keep = 0
		}
		if a.level-one < keep {
			return nil
		}
		a.level -= one
	}
	return &Pass{a: a, repeat: true}
}

// Sent notes that the try is going to the provider. An original earns now.
func (p *Pass) Sent() {
	if p != nil {
		p.end(!p.repeat, p.a.set.Percent)
	}
}

// Return notes that the try will never be sent. A repeat gets back what it paid.
func (p *Pass) Return() {
	if p != nil {
		p.end(p.repeat, one)
	}
}

func (p *Pass) end(adds bool, amount int) {
	p.a.mu.Lock()
	defer p.a.mu.Unlock()
	if p.ended {
		return
	}
	p.ended = true
	if adds && p.a.set.On {
		p.a.level = min(p.a.level+amount, p.a.set.Max*one)
	}
}

// Level is what has been saved up, in hundredths of a repeat.
func (a *Allowance) Level() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.level
}

// Wait is the time before a second try: what the provider asked for, or else a
// random part of most, so that requests that failed together do not come back
// together. random is from 0 up to 1.
func Wait(told, most time.Duration, random float64) time.Duration {
	if told > 0 {
		return told
	}
	return time.Duration(random * float64(most))
}

// Spread is a random number of whole seconds from 0 to most, each as likely as
// the others. Refused requests wait this much longer, so that they do not all
// come back at the same time. random is from 0 up to 1.
func Spread(most time.Duration, random float64) time.Duration {
	choices := int64(most/time.Second) + 1
	return time.Duration(int64(random*float64(choices))) * time.Second
}

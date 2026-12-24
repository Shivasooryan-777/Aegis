package scheduler

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func cancelled(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

// gapCase is one situation for the target "a batch request finishes in every
// 15 seconds". Answer times follow the simulated provider: 0.5 s, and 1 s for
// every 100 tokens. No more than 7 run at once, so nothing slows down.
type gapCase struct {
	name         string
	agentTokens  int
	batchWorkers int
	leaves       bool // every other batch client leaves after its request starts
}

// chatKind is the chat that keeps arriving. Large requests use up the tokens,
// small ones the places. Bunched calls start and end together, so that a place
// can take the full 2 s to free up.
type chatKind int

const (
	largeChat chatKind = iota
	smallChat
	bunchedChat
	chatKinds
)

func (c chatKind) String() string { return [...]string{"large chat", "small chat", "bunched chat"}[c] }

type gapResult struct {
	longest       time.Duration
	seed          uint64
	chat          chatKind
	steps         []string // what led to the longest gap
	chats, others int
	chatWaits     []time.Duration
}

const (
	simulated = 5 * time.Minute
	runs      = 70 // with other random numbers, for each kind of chat
)

func (g gapCase) run(t *testing.T, seed uint64, kind chatKind, real bool, kept int) gapResult {
	random := rand.New(rand.NewPCG(seed, 1))
	b := newTable(t, 0, nil) // the tank starts empty
	if real {
		b, _ = realTable(t, 0, func(s *Settings) { s.KeptPlaces = kept })
	}
	zero := b.clock.now
	result := gapResult{seed: seed, chat: kind}
	var steps []string
	lastFinish := zero
	note := func(format string, args ...any) {
		steps = append(steps, fmt.Sprintf("%6.2f s  ", b.clock.now.Sub(zero).Seconds())+fmt.Sprintf(format, args...))
	}
	finished := func() {
		if gap := b.clock.now.Sub(lastFinish); gap > result.longest {
			result.longest, result.steps = gap, append([]string(nil), steps...)
		}
		lastFinish, steps = b.clock.now, nil
		note("the batch request before finishes")
	}
	between := func(low, high float64) time.Duration {
		return time.Duration((low + random.Float64()*(high-low)) * float64(time.Second))
	}
	batchStarts := 0
	addBatch := func() { b.add("batch", batch(1200)) }
	addAgent := func() { b.add("agent", agent(g.agentTokens)) }
	addChat := func() {
		tokens := 500 // 300 in and at most 200 out
		if random.IntN(5) == 0 {
			tokens = 1324 // no max_tokens
		}
		if kind != largeChat {
			tokens = 100
		}
		b.add("chat", chat(tokens))
	}
	for range g.batchWorkers {
		addBatch()
	}
	addAgent()
	addAgent()
	for b.clock.now.Sub(zero) < simulated {
		for len(b.s.lines[Interactive]) < 10 { // chat keeps arriving
			addChat()
		}
		for i := 0; i < len(b.order); i++ {
			ticket := b.order[i]
			if ticket.state != granted {
				continue
			}
			if err := b.s.confirm(t.Context(), ticket); err != nil {
				t.Fatal(err)
			}
			var length time.Duration
			then := func() {}
			end := Result{Settled: true} // Used is what the call really needs
			switch ticket.Class {
			case Interactive:
				length = between(1, 2) // 50 to 150 tokens
				end.Used = min(ticket.Tokens, 300) + int((length-500*time.Millisecond).Seconds()*100)
				if kind != largeChat {
					end.Used = ticket.Tokens
				}
				if kind == bunchedChat {
					length = 2 * time.Second
				}
				result.chats++
				result.chatWaits = append(result.chatWaits, ticket.started.Sub(ticket.arrived))
			case Agent:
				length = between(0.8, 1.3) // 30 to 80 tokens
				end.Used = ticket.Tokens - 100 + int((length-500*time.Millisecond).Seconds()*100)
				then = addAgent
				note("agent request starts (%s)", ticket.turn)
				result.others++
			case Batch:
				batchStarts++
				length = 4500 * time.Millisecond // 400 tokens
				end.Used = ticket.Tokens
				then = func() { note("batch request finishes"); finished(); addBatch() }
				note("batch request starts (%s)", ticket.turn)
				if g.leaves && batchStarts%2 == 0 {
					length = between(0.5, 4)
					end = Result{Ending: ClientLeft} // keeps its reservation
					then = func() { note("its client leaves"); addBatch() }
				}
			}
			b.clock.After(length, func() { ticket.Finish(end); then() })
		}
		b.order = b.order[:copy(b.order, notDone(b.order))]
		if !b.clock.next(b.clock.now.Add(time.Hour)) {
			t.Fatal("nothing is left to happen")
		}
	}
	finished() // the rest of the time counts too
	return result
}

func notDone(all []*Ticket) []*Ticket {
	var list []*Ticket
	for _, ticket := range all {
		if ticket.state != done {
			list = append(list, ticket)
		}
	}
	return list
}

var gapCases = []gapCase{
	{"small agent requests, 1 batch worker", 700, 1, false},
	{"small agent requests, 26 batch workers", 700, 26, false},
	{"agent requests of 1,642 tokens, 1 batch worker", 1642, 1, false},
	{"agent requests of 2,500 tokens, 1 batch worker", 2500, 1, false},
	{"agent requests of 5,500 tokens, 1 batch worker", 5500, 1, false},
	{"agent requests of 5,500 tokens, 26 batch workers", 5500, 26, false},
	{"batch clients leave, small agent requests, 1 batch worker", 700, 1, true},
	{"batch clients leave, small agent requests, 26 batch workers", 700, 26, true},
	{"batch clients leave, agent requests of 5,500 tokens, 1 batch worker", 5500, 1, true},
	{"batch clients leave, agent requests of 5,500 tokens, 26 batch workers", 5500, 26, true},
}

func TestBatchGap(t *testing.T) { testBatchGap(t, false, 4) }

// The same with the real budget, which settles what each call really used.
func TestBatchGapWithBudget(t *testing.T) { testBatchGap(t, true, 4) }

// And with the default of 3 places kept for chat. The figures are the same as
// with 4: chat is always waiting here, so agents and batch start only when they
// are overdue, and overdue work may take a kept place.
func TestBatchGapWithThreeKept(t *testing.T) { testBatchGap(t, true, 3) }

func testBatchGap(t *testing.T, real bool, kept int) {
	for _, g := range gapCases {
		t.Run(g.name, func(t *testing.T) {
			var worst gapResult
			var waits []time.Duration
			for seed := range uint64(runs) {
				for kind := range chatKinds {
					r := g.run(t, seed, kind, real, kept)
					waits = append(waits, r.chatWaits...)
					if r.longest > worst.longest {
						worst = r
					}
				}
			}
			t.Logf("longest gap %.2f s in %d runs of %v (%v, seed %d)\n%s", worst.longest.Seconds(), runs*int(chatKinds), simulated, worst.chat, worst.seed, strings.Join(worst.steps, "\n"))
			slices.Sort(waits)
			t.Logf("chat waited: median %.2f s, p95 %.2f s, longest %.2f s, %d starts", waits[len(waits)/2].Seconds(),
				waits[len(waits)*95/100].Seconds(), waits[len(waits)-1].Seconds(), len(waits))
			if worst.longest > 15*time.Second {
				if !g.leaves || g.batchWorkers > 1 {
					t.Error("over the target of 15 s")
				}
				t.Log("OVER 15 s: a known limit, see docs/DESIGN.md section 6")
			}
		})
	}
}

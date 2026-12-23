package main

import (
	"fmt"
	"io"
)

// planned is how many tokens a second one kind of traffic would use at the
// provider's full speed, averaged over the time that traffic is sent.
type planned struct {
	name     string
	perSec   float64
	requests int
	largest  int // input plus max_tokens
	withStop float64
}

// planTokens works out the token use without sending anything. For agents it
// follows the turns at full speed. withStop is the same with AEGIS stopping the
// loop after five identical calls and the budgeted agent at its budget.
func planTokens(s Scenario, seed uint64) ([]planned, error) {
	delay, err := s.provide("first-delay")
	if err != nil {
		return nil, err
	}
	speed, err := s.provide("tokens-per-second")
	if err != nil {
		return nil, err
	}
	chat := planned{name: kindChat}
	for _, q := range chatPlan(s, seed) {
		out := float64(q.Output)
		if q.LeaveIn > 0 { // charged for what was produced before leaving
			out = min(out, max(0, (q.LeaveIn-delay)*speed))
		}
		chat.perSec += (float64(q.Input) + out) / s.StopSending
		chat.requests++
		chat.largest = max(chat.largest, q.Input+q.MaxTokens)
	}
	chat.withStop = chat.perSec
	list := []planned{chat}

	for _, a := range s.Agents {
		p := planned{name: a.Name}
		free := make([]float64, a.AtOnce) // when each of its connections is free
		for turn := 1; turn <= a.MaxTurns; turn++ {
			next := 0
			for i := range free {
				if free[i] < free[next] {
					next = i
				}
			}
			if free[next] >= s.StopSending {
				break
			}
			q := agentTurn(a, seed, turn, 1)
			tokens := float64(q.Input+q.Output) / s.StopSending
			p.perSec += tokens
			p.requests++
			p.largest = max(p.largest, q.Input+q.MaxTokens)
			if !stoppedByAegis(a, turn) {
				p.withStop += tokens
			}
			free[next] += delay + float64(q.Output)/speed + a.Pause
		}
		list = append(list, p)
	}
	return list, nil
}

// stoppedByAegis reports whether AEGIS should refuse this turn.
func stoppedByAegis(a Agent, turn int) bool {
	loop := a.Calls == callsSame && turn > loopRepeats
	return loop || (a.CallBudget > 0 && turn > a.CallBudget)
}

func printPlan(w io.Writer, s Scenario, seed uint64) error {
	list, err := planTokens(s, seed)
	if err != nil {
		return err
	}
	limit, err := s.provide("tokens-per-minute")
	if err != nil {
		return err
	}
	limit /= 60
	fmt.Fprintf(w, "Planned tokens a second at full speed, seed %d. Nothing is sent.\n\n", seed)
	fmt.Fprintf(w, "%-24s %9s %9s %14s %14s\n", "traffic", "requests", "largest", "without AEGIS", "with AEGIS")
	var without, with float64
	for _, p := range list {
		fmt.Fprintf(w, "%-24s %9d %9d %14.0f %14.0f\n", p.name, p.requests, p.largest, p.perSec, p.withStop)
		without += p.perSec
		with += p.withStop
	}
	fmt.Fprintf(w, "%-24s %9s %9s %14.0f %14.0f\n", "total without batch", "", "", without, with)
	fmt.Fprintf(w, "%-24s %9s %9s %14.0f %14.0f\n", "left for batch", "", "", limit-without, limit-with)
	each := (s.Batch.Input[0]+s.Batch.Input[1])/2 + float64(s.Batch.Output)
	delay, _ := s.provide("first-delay")
	speed, _ := s.provide("tokens-per-second")
	fmt.Fprintf(w, "\nThe provider refills %.0f a second. Batch would use %.0f a second if nothing held it back.\n",
		limit, float64(s.Batch.Workers)*each/(delay+float64(s.Batch.Output)/speed))
	return nil
}

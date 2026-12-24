package main

import (
	"testing"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/runguard"
)

// The trial's rule must match the over-budget agent of the load and no other,
// and the loop check must stop the looping agent and no other.
func TestTheLoadAndTheRunGuard(t *testing.T) {
	s, hash, err := loadScenario("../../scenarios/main.json")
	if err != nil || hash != frozenHash {
		t.Fatal(hash, err)
	}
	cfg, err := config.Load("../../scenarios/aegis-budget-30.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range s.Agents {
		q := agentTurn(a, 101, 1, 1)
		want := 100
		if a.Name == "agent-over-budget" {
			want = 30
		}
		if got := cfg.Runs().For(q.Tenant, q.RunID).Calls; got != want {
			t.Errorf("%s: %d calls, want %d", a.Name, got, want)
		}
		stopped := 0
		for turn := 1; turn <= a.MaxTurns && stopped == 0; turn++ {
			count, err := runguard.Identical(agentTurn(a, 101, turn, 1).Body, loopRepeats, true)
			if err != nil {
				t.Fatal(err)
			}
			if count >= loopRepeats {
				stopped = turn
			}
		}
		want = 0
		if a.Calls == callsSame {
			want = loopRepeats + 1
		}
		if stopped != want {
			t.Errorf("%s: stopped at turn %d, want %d", a.Name, stopped, want)
		}
	}
}

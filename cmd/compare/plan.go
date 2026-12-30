package main

import (
	"fmt"
	"maps"
	"slices"
)

// The kinds of run.
const (
	kindAlone     = "chat"       // chat alone, without AEGIS
	kindWithout   = "without"    // all traffic, without AEGIS
	kindWith      = "with"       // all traffic, with AEGIS
	kindCancelOff = "cancel-off" // the same with cancellation off
	kindBreaker   = "breaker"    // the same with the breaker on
	kindDelay     = "delay"      // target 7
)

const (
	settingsMain   = "aegis-budget-30.json"
	settingsCancel = "aegis-budget-30-cancel-off.json"
	settingsBreak  = "aegis-budget-30-breaker-on.json"
	settingsLarge  = "aegis-delay-large.json"
	trialSeed      = 101
	tryLength      = "10"
	delayLength    = "110"
	largeLength    = "100"
)

// job is one run: what to start and what to send.
type job struct {
	Name     string
	Kind     string
	Seed     uint64
	Part     string // of the delay test
	Settings string // AEGIS's settings file; empty means AEGIS is not used
	Provider []string
	Traffic  []string // for the load generator

	// Only for the plan in metrics.go.
	Old   bool // use the published program, which has no metrics
	Watch bool // read the pages during the run
	Shots bool // say when to take a screenshot

	// Only for the plan in plaincap.go.
	Cap  bool   // the plain cap stands where AEGIS stands in the other runs
	Note string // for the load generator's file, instead of the usual note

	Battery bool // the rule in battery.go instead of "plugged in only"
}

// proxied says whether the traffic goes through AEGIS or the plain cap.
func (j job) proxied() bool { return j.Settings != "" || j.Cap }

func newJob(name, kind string, seed uint64, part string) job {
	j := job{Name: name, Kind: kind, Seed: seed, Part: part, Provider: []string{"-time-limit", "4m"}}
	switch kind {
	case kindWith, kindDelay:
		j.Settings = settingsMain
	case kindCancelOff:
		j.Settings = settingsCancel
	case kindBreaker:
		j.Settings = settingsBreak
	}
	if kind != kindDelay {
		traffic := "all"
		if kind == kindAlone {
			traffic = "chat"
		}
		j.Traffic = []string{"-purpose", "comparison", "-traffic", traffic}
		return j
	}
	length := delayLength
	j.Provider = append(j.Provider, "-bad-length", "0s")
	if part == "large" {
		length, j.Settings = largeLength, settingsLarge
		j.Provider = append(j.Provider, "-tokens-per-minute", "60000000", "-token-stock", "2000000")
	}
	j.Traffic = []string{"-purpose", "delay", "-part", part, "-seconds", length}
	return j
}

// plan is every run of the comparison, in the order fixed before the first one.
func plan() []job {
	var list []job
	delay := func(part string, number int) {
		list = append(list, newJob(fmt.Sprintf("delay-%s-%d", part, number), kindDelay, trialSeed, part))
	}
	delay("short", 1)
	delay("long", 1)
	delay("long", 2)
	for i, kinds := range [][]string{
		{kindAlone, kindWithout, kindWith, kindCancelOff},
		{kindWith, kindAlone, kindCancelOff, kindWithout},
		{kindWithout, kindCancelOff, kindAlone, kindWith},
		{kindBreaker}, {kindBreaker}, {kindBreaker},
	} {
		seed := i%3 + 1
		for _, kind := range kinds {
			list = append(list, newJob(fmt.Sprintf("seed%d-%s", seed, kind), kind, uint64(seed), ""))
		}
	}
	delay("short", 2)
	delay("long", 3)
	delay("long", 4)
	delay("large", 1)
	return list
}

// tries are short runs that check the tools. They use seed 101 and never one of
// the seeds of the comparison.
func tries() []job {
	list := []job{newJob("try-with", kindWith, trialSeed, "")}
	for _, part := range []string{"short", "long", "large"} {
		list = append(list, newJob("try-delay-"+part, kindDelay, trialSeed, part))
	}
	for i := range list {
		t := list[i].Traffic
		if t[1] = "trial"; list[i].Kind == kindDelay { // a trial lasts 10 s
			t[1], t[len(t)-1] = "delay-trial", tryLength
		}
	}
	return list
}

// startUp is what AEGIS must log when it starts with a settings file. Every
// value is written down here, so a changed default is noticed too.
func startUp(settings string) map[string]any {
	want := map[string]any{
		"cancel_when_client_leaves": true, "max_calls_at_once": 7.0, "places_kept_for_chat": 3.0,
		"tokens_per_minute": 120_000.0, "token_tank_size": 9500.0, "token_refill_per_minute": 114_000.0, "token_floor": -38_000.0,
		"tokens_kept_for_chat": 4000.0, "run_max_calls": 100.0, "run_max_tokens": 200_000.0, "run_max_time": "30m0s", "run_rules": 1.0,
		"run_rule_list":        []any{map[string]any{"tenant": "agents", "run_id_starts_with": "agent-over-budget", "max_calls": 30.0}},
		"identical_tool_calls": 5.0, "repeat_limit_on": true, "repeat_limit_percent": 10.0, "repeat_limit_most_saved": 20.0,
		"repeat_limit_kept_for_chat": 10.0, "second_try_on": true, "breaker_on": false, "agent_retry_after": "5s",
		"memory_limit_mib": 512.0,
	}
	maps.Copy(want, map[string]map[string]any{
		settingsCancel: {"cancel_when_client_leaves": false},
		settingsBreak:  {"breaker_on": true},
		settingsLarge: {"tokens_per_minute": 60_000_000.0, "token_tank_size": 1_900_000.0, "token_refill_per_minute": 57_000_000.0,
			"token_floor": -19_000_000.0, "run_max_tokens": 100_000_000.0},
	}[settings])
	return want
}

func find(list []job, name string) (job, int) {
	i := slices.IndexFunc(list, func(j job) bool { return j.Name == name })
	if i < 0 {
		return job{}, i
	}
	return list[i], i
}

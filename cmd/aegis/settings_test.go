package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// The start-up line must show the settings that AEGIS really runs with. The
// second case changes every one of them, so a value that is fixed or mixed up
// with another one is noticed.
func TestStartUpLogShowsTheSettings(t *testing.T) {
	trial, err := config.Load("../../scenarios/aegis-budget-30.json")
	if err != nil {
		t.Fatal(err)
	}
	changed := config.Default()
	changed.CancelWhenClientLeaves, changed.MaxCallsAtOnce, changed.PlacesKeptForChat = false, 9, 2
	changed.TokensPerMinute, changed.TokenStock, changed.LimitMarginPercent = 60_000, 8000, 10
	changed.DeepestTokenDebt, changed.TokensKeptForChat = config.Duration(12*time.Second), 1500
	changed.RunBudget = config.RunBudget{MaxCalls: 11, MaxTokens: 12_000, MaxTime: config.Duration(13 * time.Minute)}
	changed.RunRules = []config.RunRule{
		{Tenant: "a", RunBudget: config.RunBudget{MaxTokens: 14_000}},
		{Tenant: "b", StartsWith: "x", RunBudget: config.RunBudget{MaxCalls: 15, MaxTime: config.Duration(16 * time.Second)}},
	}
	changed.IdenticalToolCalls = 6
	changed.RepeatLimit.On, changed.SecondTry.On, changed.Breaker.On = false, false, true
	changed.RepeatLimit.Percent, changed.RepeatLimit.MostSaved, changed.RepeatLimit.KeptForChat = 17, 18, 7
	changed.RepeatLimit.AgentRetryAfter = config.Duration(8 * time.Second)
	noBudget := trial
	noBudget.TokensPerMinute = 0

	const trialLine = `{"cancel_when_client_leaves": true, "max_calls_at_once": 7, "places_kept_for_chat": 3,
		"tokens_per_minute": 120000, "token_tank_size": 9500, "token_refill_per_minute": 114000, "token_floor": -38000, "tokens_kept_for_chat": 4000,
		"run_max_calls": 100, "run_max_tokens": 200000, "run_max_time": "30m0s", "run_rules": 1,
		"run_rule_list": [{"tenant": "agents", "run_id_starts_with": "agent-over-budget", "max_calls": 30}], "identical_tool_calls": 5,
		"repeat_limit_on": true, "repeat_limit_percent": 10, "repeat_limit_most_saved": 20, "repeat_limit_kept_for_chat": 10,
		"second_try_on": true, "breaker_on": false, "agent_retry_after": "5s"}`
	for _, tt := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"the settings of the trials", trial, trialLine},
		{"everything changed", changed, `{"cancel_when_client_leaves": false, "max_calls_at_once": 9, "places_kept_for_chat": 2,
			"tokens_per_minute": 60000, "token_tank_size": 7200, "token_refill_per_minute": 54000, "token_floor": -10800, "tokens_kept_for_chat": 1500,
			"run_max_calls": 11, "run_max_tokens": 12000, "run_max_time": "13m0s", "run_rules": 2,
			"run_rule_list": [{"tenant": "a", "max_tokens": 14000}, {"tenant": "b", "run_id_starts_with": "x", "max_calls": 15, "max_time": "16s"}], "identical_tool_calls": 6,
			"repeat_limit_on": false, "repeat_limit_percent": 17, "repeat_limit_most_saved": 18, "repeat_limit_kept_for_chat": 7,
			"second_try_on": false, "breaker_on": true, "agent_retry_after": "8s"}`},
		{"no token budget", noBudget, strings.NewReplacer(`"tokens_per_minute": 120000`, `"tokens_per_minute": 0`, `: 9500`, `: 0`, `: 114000`, `: 0`, `: -38000`, `: 0`).Replace(trialLine)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Port, tt.cfg.ProviderURL = 0, "http://127.0.0.1:1/SECRET"
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var logs bytes.Buffer // read after run has ended
			if err := run(ctx, tt.cfg, slog.New(slog.NewJSONHandler(&logs, nil)), time.Second, func(string) { stop() }); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(logs.String(), "SECRET") {
				t.Error("the provider's address was logged")
			}
			var got, want map[string]any
			lines := 0
			for _, text := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var line map[string]any
				if err := json.Unmarshal([]byte(text), &line); err != nil {
					t.Fatal(err)
				}
				if line["msg"] == "aegis started" {
					got = line
					lines++
				}
			}
			if lines != 1 {
				t.Fatalf("%d start-up lines, want 1", lines)
			}
			// Everything else must be in want, so nothing gets into the line unnoticed.
			for _, name := range []string{"time", "level", "msg", "address", "memory_limit_mib"} {
				if _, there := got[name]; !there {
					t.Errorf("%s is missing", name)
				}
				delete(got, name)
			}
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}

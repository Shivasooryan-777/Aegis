package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/runguard"
)

func TestRunSettings(t *testing.T) {
	rule := func(text string) string { return `{"run_rules": [` + text + `]}` }
	tests := []struct{ name, file, problem string }{
		{"a rule for some runs", rule(`{"tenant": "a", "run_id_starts_with": "x", "max_calls": 3}`), ""},
		{"a rule for a tenant", rule(`{"tenant": "a", "max_tokens": 5000, "max_time": "5m"}`), ""},
		{"both", rule(`{"tenant": "a", "max_calls": 3}, {"tenant": "a", "run_id_starts_with": "x", "max_calls": 3}`), ""},
		{"twice the same", rule(`{"tenant": "a", "max_calls": 3}, {"tenant": "a", "max_calls": 4}`), "number 2"},
		{"a rule without a tenant", rule(`{"max_calls": 3}`), "tenant"},
		{"a rule without a budget", rule(`{"tenant": "a"}`), "sets no budget"},
		{"a start with a space", rule(`{"tenant": "a", "run_id_starts_with": "x y", "max_calls": 3}`), "run_id_starts_with"},
		{"a long start", rule(`{"tenant": "a", "run_id_starts_with": "` + strings.Repeat("x", 129) + `", "max_calls": 3}`), "run_id_starts_with"},
		{"calls below 0", rule(`{"tenant": "a", "max_calls": -3}`), "max_calls"},
		{"no room for one answer", rule(`{"tenant": "a", "max_tokens": 1024}`), "max_tokens"},
		{"misspelled", rule(`{"tenant": "a", "max_call": 3}`), "max_call"},
		{"no calls", `{"run_budget": {"max_calls": 0}}`, "max_calls"},
		{"too many tokens", `{"run_budget": {"max_tokens": 1000000001}}`, "max_tokens"},
		{"no time", `{"run_budget": {"max_time": "0s"}}`, "max_time"},
		{"forgotten at once", `{"run_forgotten_after": "0s"}`, "run_forgotten_after"},
		{"no runs", `{"max_runs": 0}`, "max_runs"},
		{"too many runs", `{"max_runs": 100001}`, "max_runs"},
		{"no loop check", `{"identical_tool_calls": 0}`, ""},
		{"1 identical call", `{"identical_tool_calls": 1}`, "identical_tool_calls"},
		{"the other limit field", `{"added_limit_field": "max_completion_tokens"}`, ""},
		{"an unknown limit field", `{"added_limit_field": "max"}`, "added_limit_field"},
		{"no debt", `{"deepest_token_debt": "0s"}`, "deepest_token_debt"},
		{"no debt for one call", `{"call_debt_percent": 0}`, "call_debt_percent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(write(t, tt.file))
			if (err != nil) != (tt.problem != "") || (err != nil && !strings.Contains(err.Error(), tt.problem)) {
				t.Errorf("got %v, want a problem with %q", err, tt.problem)
			}
		})
	}
}

// The settings of the trial are the defaults and one rule, nothing else.
func TestTrialSettings(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "scenarios", "aegis-budget-30.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.RunRules) != 1 || c.RunRules[0] != (RunRule{"agents", "agent-over-budget", RunBudget{MaxCalls: 30}}) {
		t.Errorf("rules %+v", c.RunRules)
	}
	c.RunRules = Default().RunRules
	if !reflect.DeepEqual(c, Default()) {
		t.Errorf("another setting differs: %+v", c)
	}
}

func TestSettingsReachTheGuard(t *testing.T) {
	c, err := Load(write(t, `{"run_budget": {"max_calls": 9}, "run_rules": [{"tenant": "a", "run_id_starts_with": "x", "max_time": "5m"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Runs().For("a", "x1"); got != (runguard.Budget{Calls: 9, Tokens: 200_000, Time: 5 * time.Minute}) {
		t.Errorf("got %+v", got)
	}
}

func TestDebtAndChat(t *testing.T) {
	for _, tt := range []struct {
		file string
		want bool
	}{
		{`{}`, false},
		{`{"deepest_token_debt": "29s"}`, false},
		{`{"deepest_token_debt": "30s"}`, true},
		{`{"deadlines": {"interactive": "20s"}}`, true},
		{`{"tokens_per_minute": 6000}`, true}, // one full tank already takes 100 s
		{`{"tokens_per_minute": 0, "deepest_token_debt": "1h"}`, false},
	} {
		c, err := Load(write(t, tt.file))
		if err != nil {
			t.Fatal(err)
		}
		if refill, got := c.DebtOutlastsChat(); got != tt.want {
			t.Errorf("%s: %v, %v", tt.file, refill, got)
		}
	}
}

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRetrySettings(t *testing.T) {
	for text, wantErr := range map[string]string{
		`{"second_try": {"on": false}, "repeat_limit": {"on": false}, "breaker": {"on": false}}`: "",
		`{"second_try": {"longest_wait": "0s"}}`:                                                 "longest_wait",
		`{"second_try": {"tries": 3}}`:                                                           "tries",
		`{"repeat_limit": {"percent": 0}}`:                                                       "percent",
		`{"repeat_limit": {"percent": 101}}`:                                                     "percent",
		`{"repeat_limit": {"most_saved": 0}}`:                                                    "most_saved",
		`{"repeat_limit": {"kept_for_chat": 20}}`:                                                "kept_for_chat",
		`{"repeat_limit": {"kept_for_chat": -1}}`:                                                "kept_for_chat",
		`{"repeat_limit": {"kept_for_chat": 0}}`:                                                 "",
		`{"repeat_limit": {"unsent_kept_for": "0s"}}`:                                            "unsent_kept_for",
		`{"repeat_limit": {"most_unsent": 0}}`:                                                   "most_unsent",
		`{"breaker": {"results": 0}}`:                                                            "results",
		`{"breaker": {"min_results": 21}}`:                                                       "min_results",
		`{"breaker": {"failure_percent": 0}}`:                                                    "failure_percent",
		`{"breaker": {"results_expire": "0s"}}`:                                                  "results_expire",
		`{"breaker": {"open_for": "2m"}}`:                                                        "open_for",
		`{"breaker": {"tests_to_close": 0}}`:                                                     "tests_to_close",
		`{"breaker": {"test_hand_over": "0s"}}`:                                                  "test_hand_over",
		`{"breaker": {"time_for_tests": "-1s"}}`:                                                 "time_for_tests",
		`{"repeat_limit": {"agent_retry_after": "0s"}}`:                                          "",
		`{"repeat_limit": {"agent_retry_after": "-1s"}}`:                                         "agent_retry_after",
		`{"repeat_limit": {"agent_retry_after": "1500ms"}}`:                                      "agent_retry_after",
		`{"repeat_limit": {"agent_retry_after": "61s"}}`:                                         "agent_retry_after",
		`{"breaker": {"on": true}}`:                                                              "",
		`{"breaker": {"retry_after_spread": "3s"}}`:                                              "",
		`{"breaker": {"retry_after_spread": "-1s"}}`:                                             "retry_after_spread",
		`{"breaker": {"retry_after_spread": "1500ms"}}`:                                          "retry_after_spread",
		`{"breaker": {"retry_after_spread": "61s"}}`:                                             "retry_after_spread",
		// Requests between their two tries need room below the safety stop too.
		`{"repeat_limit": {"most_saved": 23}}`:                              "",
		`{"repeat_limit": {"most_saved": 24}}`:                              "at least 281",
		`{"repeat_limit": {"most_saved": 24}, "max_requests_at_once": 281}`: "",
	} {
		_, err := Load(write(t, text))
		if (err == nil) != (wantErr == "") || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("%s: %v, want %q", text, err, wantErr)
		}
	}
}

// The defaults were chosen with simulations, see docs/DESIGN.md section 3.7. The
// example is read without Load, which would fill in a line that is missing.
func TestRetryDefaults(t *testing.T) {
	c := Default()
	if !c.SecondTry.On || !c.RepeatLimit.On || c.Breaker.On || c.Breaker.RetryAfterSpread != 0 || c.RepeatLimit.AgentRetryAfter != Duration(5*time.Second) {
		t.Errorf("the defaults are %+v, %+v, %+v", c.SecondTry, c.RepeatLimit, c.Breaker)
	}
	text, err := os.ReadFile(filepath.Join("..", "..", "aegis.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var example struct {
		RepeatLimit struct {
			After string `json:"agent_retry_after"`
		} `json:"repeat_limit"`
		Breaker struct {
			On     *bool  `json:"on"` // stays nil if the line is missing
			Spread string `json:"retry_after_spread"`
		} `json:"breaker"`
	}
	if err := json.Unmarshal(text, &example); err != nil {
		t.Fatal(err)
	}
	if b := example.Breaker; example.RepeatLimit.After != "5s" || b.On == nil || *b.On || b.Spread != "0s" {
		t.Errorf("aegis.example.json says %+v", example)
	}
}

// The settings of the trials are the defaults and one rule for one agent.
func TestTrialSettingsAreTheDefaults(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "scenarios", "aegis-budget-30.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.RunRules) != 1 {
		t.Errorf("%d run rules, want 1", len(c.RunRules))
	}
	c.RunRules = Default().RunRules
	if !reflect.DeepEqual(c, Default()) {
		t.Errorf("trial %+v\ndefaults %+v", c, Default())
	}
}

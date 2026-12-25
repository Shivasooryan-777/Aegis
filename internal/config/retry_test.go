package config

import (
	"strings"
	"testing"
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

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLimitSettings(t *testing.T) {
	tests := []struct{ name, file, problem string }{
		{"budgets off", `{"tokens_per_minute": 0, "requests_per_minute": 0}`, ""},
		{"off, so the sizes do not matter", `{"tokens_per_minute": 0, "token_stock": 100}`, ""},
		{"requests on", `{"requests_per_minute": 30}`, ""},
		{"below 0", `{"tokens_per_minute": -1}`, "tokens_per_minute"},
		{"too many", `{"requests_per_minute": 1000000001}`, "requests_per_minute"},
		{"no stock", `{"token_stock": 0}`, "token_stock"},
		{"kept tokens as large as the tank", `{"token_stock": 5000, "tokens_kept_for_chat": 4750}`, "tokens_kept_for_chat"},
		{"kept tokens just below", `{"token_stock": 5000, "tokens_kept_for_chat": 4749}`, ""},
		{"usual answer as large as the tank", `{"default_answer_tokens": 9500}`, "default_answer_tokens"},
		{"no usual answer", `{"default_answer_tokens": 0}`, "default_answer_tokens"},
		{"one saved request", `{"requests_per_minute": 30, "request_stock": 1}`, "request_stock"},
		{"margin", `{"limit_margin_percent": 91}`, "limit_margin_percent"},
		{"start", `{"start_stock_percent": 101}`, "start_stock_percent"},
		{"no pause", `{"pause_without_retry_after": "0s"}`, "pause_without_retry_after"},
		{"longest below usual", `{"longest_provider_pause": "500ms"}`, "longest_provider_pause"},
		{"longest too long", `{"longest_provider_pause": "2h"}`, "longest_provider_pause"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if (err != nil) != (tt.problem != "") || (err != nil && !strings.Contains(err.Error(), tt.problem)) {
				t.Errorf("got %v, want a problem with %q", err, tt.problem)
			}
		})
	}
}

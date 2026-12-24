package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every number that decides the turn order is checked at start-up.
func TestPrioritySettings(t *testing.T) {
	tests := []struct{ name, file, problem string }{
		{"no kept places", `{"places_kept_for_chat": 0}`, ""},
		{"one place left for others", `{"places_kept_for_chat": 6}`, ""},
		{"every place kept", `{"places_kept_for_chat": 7}`, "places_kept_for_chat"},
		{"a cap below the kept places", `{"max_calls_at_once": 3}`, "places_kept_for_chat"},
		{"kept places below 0", `{"places_kept_for_chat": -1}`, "places_kept_for_chat"},
		{"never overdue", `{"overdue_after": "0s"}`, "overdue_after"},
		{"overdue after a day", `{"overdue_after": "24h"}`, "overdue_after"},
		{"no agent share", `{"agent_starts_per_batch_start": 0}`, "agent_starts_per_batch_start"},
		{"huge agent share", `{"agent_starts_per_batch_start": 101}`, "agent_starts_per_batch_start"},
		{"kept tokens below 0", `{"tokens_kept_for_chat": -1}`, "tokens_kept_for_chat"},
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

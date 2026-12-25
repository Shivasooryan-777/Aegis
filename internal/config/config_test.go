package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "aegis.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name, text string
		wantErr    string // empty means it must load
	}{
		{"empty object keeps the defaults", `{}`, ""},
		{"some settings", `{"port": 9000, "provider_timeout": "90s", "deadlines": {"batch": "10m"}}`, ""},
		{"mark added by Windows editors", "\xef\xbb\xbf{}", ""},
		{"https provider", `{"provider_url": "https://api.example.com/v1"}`, ""},
		{"misspelled setting", `{"prot": 9000}`, "prot"},
		{"a key in the file", `{"api_key": "SECRET"}`, "api_key"},
		{"not JSON", `port = 9000`, "invalid"},
		{"extra text", `{} {}`, "extra text"},
		{"bad length of time", `{"provider_timeout": "soon"}`, "soon"},
		{"time as a number", `{"provider_timeout": 60}`, "provider_timeout"},
		{"zero timeout", `{"provider_timeout": "0s"}`, "provider_timeout"},
		{"port too high", `{"port": 70000}`, "port"},
		{"zero answer limit", `{"max_answer_bytes": 0}`, "max_answer_bytes"},
		{"zero safety limit", `{"max_requests_at_once": 0}`, "max_requests_at_once"},
		{"safety limit below the lines", `{"max_requests_at_once": 276}`, "at least 277"},
		{"safety limit just high enough", `{"max_requests_at_once": 277}`, ""},
		{"longer line without more room", `{"queue_lengths": {"batch": 104}}`, "at least 281"},
		{"zero calls", `{"max_calls_at_once": 0}`, "max_calls_at_once"},
		{"too many calls", `{"max_calls_at_once": 101}`, "max_calls_at_once"},
		{"line of 0", `{"queue_lengths": {"agent": 0}}`, "queue_lengths"},
		{"line too long", `{"queue_lengths": {"agent": 1001}}`, "queue_lengths"},
		{"misspelled line", `{"queue_lengths": {"chat": 5}}`, "chat"},
		{"zero idle time", `{"idle_connection_timeout": "0s"}`, "idle_connection_timeout"},
		{"unknown default priority", `{"default_priority": "urgent"}`, "default_priority"},
		{"unknown tenant priority", `{"tenants": {"a": {"priority": "batc"}}}`, `tenant "a"`},
		{"tenant without priority", `{"tenants": {"a": {}}}`, `tenant "a"`},
		{"bad tenant name", `{"tenants": {"a/b": {"priority": "batch"}}}`, "a/b"},
		{"plain http elsewhere", `{"provider_url": "http://api.example.com/v1"}`, "https"},
		{"password in the address", `{"provider_url": "https://me:SECRET@example.com/v1"}`, "password"},
		{"no address", `{"provider_url": "api"}`, "provider_url"},
		{"points at itself", `{"port": 8080, "provider_url": "http://localhost:8080/v1"}`, "itself"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(write(t, tt.text))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v, want it to mention %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error shows a secret: %v", err)
			}
		})
	}
}

func TestLoadKeepsOtherDefaults(t *testing.T) {
	c, err := Load(write(t, `{"deadlines": {"batch": "10m"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Deadlines.For(Batch) != 10*time.Minute || c.Deadlines.For(Agent) != 2*time.Minute || c.Port != 8080 {
		t.Errorf("got %+v", c)
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "none.json")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestSeveralProblemsAtOnce(t *testing.T) {
	_, err := Load(write(t, `{"port": -1, "max_body_bytes": 0}`))
	if err == nil || !strings.Contains(err.Error(), "port") || !strings.Contains(err.Error(), "max_body_bytes") {
		t.Errorf("got %v, want both problems", err)
	}
}

// The example file must stay in step with the real defaults.
func TestExampleShowsTheDefaults(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "aegis.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	c.Tenants = nil // the example adds one tenant to show how
	if !reflect.DeepEqual(c, Default()) {
		t.Errorf("example %+v\ndefaults %+v", c, Default())
	}
}

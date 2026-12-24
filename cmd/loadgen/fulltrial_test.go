package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A full trial has the same conditions as a baseline or comparison run.
func TestFullTrialIsStrict(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer srv.Close()
	frozen := filepath.Join("..", "..", "scenarios", "main.json")
	for _, tt := range []struct{ name, scenario, power, problem string }{
		{"on battery", frozen, "no", "plugged in"},
		{"power unknown", frozen, "unknown", "plugged in"},
		{"another scenario", shortFile(t), "yes", "frozen scenario"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := start(t.Context(), []string{"-scenario", tt.scenario, "-provider", srv.URL, "-purpose", "full-trial",
				"-laptop", "test", "-out", t.TempDir()}, io.Discard, always(tt.power))
			if err == nil || !strings.Contains(err.Error(), tt.problem) || asked.Load() != 0 {
				t.Errorf("%v after %d requests", err, asked.Load())
			}
		})
	}
	r := Result{Purpose: "full-trial", PowerDuring: "no", Through: "AEGIS"}
	if r.judge(nil, Totals{}, 0, 0); r.Valid {
		t.Error("valid although the laptop was unplugged during the run")
	}
}

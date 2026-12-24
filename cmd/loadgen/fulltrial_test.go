package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A full trial uses the frozen scenario, like a baseline or comparison run.
func TestFullTrialNeedsTheFrozenScenario(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer srv.Close()
	err := start(t.Context(), []string{"-scenario", shortFile(t), "-provider", srv.URL, "-purpose", "full-trial",
		"-laptop", "test", "-out", t.TempDir()}, io.Discard, always("yes"))
	if err == nil || !strings.Contains(err.Error(), "frozen scenario") || asked.Load() != 0 {
		t.Errorf("%v after %d requests", err, asked.Load())
	}
	if err := checkFrozen("full-trial", frozenHash); err != nil {
		t.Errorf("the frozen scenario was refused: %v", err)
	}
}

// It may run on battery, with a warning. Baseline and comparison runs may not:
// see power_test.go.
func TestFullTrialOnBattery(t *testing.T) {
	for _, state := range []string{"yes", "no", "unknown"} {
		var out bytes.Buffer
		if err := checkPower("full-trial", state, &out); err != nil {
			t.Errorf("power %q: %v", state, err)
		}
		if warned := strings.Contains(out.String(), "warning"); warned != (state != "yes") {
			t.Errorf("power %q: warned %v", state, warned)
		}
		r := Result{Purpose: "full-trial", PowerDuring: state, Through: "AEGIS"}
		if r.judge(nil, Totals{}, 0, 0); !r.Valid {
			t.Errorf("power %q: not valid: %q", state, r.Problems)
		}
	}
}

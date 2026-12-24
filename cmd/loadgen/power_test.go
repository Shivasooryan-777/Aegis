package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func always(state string) func() string { return func() string { return state } }

func TestWhichRunsNeedPower(t *testing.T) {
	for _, purpose := range []string{"baseline", "comparison", "tuning", "trial"} {
		for _, state := range []string{"yes", "no", "unknown"} {
			strict := purpose == "baseline" || purpose == "comparison"
			var out bytes.Buffer
			err := checkPower(purpose, state, &out)
			if (err != nil) != (strict && state != "yes") {
				t.Errorf("%s with power %q: %v", purpose, state, err)
			}
			if warned := strings.Contains(out.String(), "warning"); warned != (!strict && state != "yes") {
				t.Errorf("%s with power %q: warned %v", purpose, state, warned)
			}
		}
	}
}

// The refusal comes before anything is sent.
func TestNothingIsSentOnBattery(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer srv.Close()
	for _, purpose := range []string{"baseline", "comparison"} {
		for _, state := range []string{"no", "unknown"} {
			err := start(t.Context(), []string{"-scenario", filepath.Join("..", "..", "scenarios", "main.json"), "-provider", srv.URL,
				"-purpose", purpose, "-laptop", "test", "-out", t.TempDir()}, io.Discard, always(state))
			if err == nil || !strings.Contains(err.Error(), "plugged in") || asked.Load() != 0 {
				t.Errorf("%s, power %q: %v after %d requests", purpose, state, err, asked.Load())
			}
		}
	}
}

func TestPowerDuringTheRun(t *testing.T) {
	tests := []struct {
		name string
		at   func(sec float64) string
		want string
	}{
		{"plugged in all the time", func(float64) string { return "yes" }, "yes"},
		{"unplugged for 2 s", func(s float64) string {
			if s >= 30 && s < 32 {
				return "no"
			}
			return "yes"
		}, "no"},
		{"unplugged at the very end", func(s float64) string {
			if s >= 59.5 {
				return "no"
			}
			return "yes"
		}, "no"},
		{"state lost, then unplugged", func(s float64) string {
			switch {
			case s < 10:
				return "yes"
			case s < 20:
				return "unknown"
			}
			return "no"
		}, "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				zero := time.Now()
				stop := watchPower(time.Second, func() string { return tt.at(time.Since(zero).Seconds()) })
				time.Sleep(59600 * time.Millisecond)
				if got := stop(); got != tt.want || stop() != got {
					t.Errorf("got %q, want %q", got, tt.want)
				}
			})
		})
	}
	for _, purpose := range []string{"baseline", "comparison", "tuning", "trial"} {
		for _, state := range []string{"yes", "no", "unknown"} {
			r := Result{Purpose: purpose, PowerDuring: state, Through: "AEGIS"}
			r.judge(nil, Totals{}, 0, 0)
			if want := state == "yes" || purpose == "tuning" || purpose == "trial"; r.Valid != want {
				t.Errorf("%s with power %q during the run: valid %v, %q", purpose, state, r.Valid, r.Problems)
			}
		}
	}
}

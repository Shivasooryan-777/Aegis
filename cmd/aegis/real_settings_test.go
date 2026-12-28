package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// AEGIS starts with each settings file for a real provider, its start-up line
// shows the right values, and a full tank with one minute of refill stays under
// the provider's limit.
func TestRealProviderSettings(t *testing.T) {
	for _, tt := range []struct {
		file, url, field       string
		tank, refill, kept     float64
		requestStock, requests int // what AEGIS can save up, and what it is set to
		tokenLimit             float64
		requestLimit           float64
	}{
		{"groq", "https://api.groq.com/openai/v1", "max_completion_tokens", 2470, 5130, 800, 2, 8, 8000, 10},
		{"openrouter", "https://openrouter.ai/api/v1", "max_tokens", 4275, 9975, 1300, 3, 16, 15000, 20},                       // the token limit is a guess
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/openai/", "max_tokens", 4275, 9975, 1300, 1, 4, 15000, 5}, // both limits are guesses
	} {
		t.Run(tt.file, func(t *testing.T) {
			cfg, err := config.Load("../../scenarios/aegis-real-" + tt.file + ".json")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ProviderURL != tt.url || cfg.AddedLimitField != tt.field || cfg.DefaultAnswerTokens != 64 ||
				time.Duration(cfg.PauseWithoutRetryAfter) != time.Minute || cfg.RequestsPerMinute != tt.requests {
				t.Errorf("wrong settings: %+v", cfg)
			}
			if got := budget.Size(cfg.RequestStock, cfg.LimitMarginPercent); got != tt.requestStock {
				t.Errorf("%d requests can be saved up, want %d", got, tt.requestStock)
			}
			if tt.tank+tt.refill > tt.tokenLimit || float64(tt.requestStock)+float64(tt.requests)*0.95 > tt.requestLimit {
				t.Error("a full tank and one minute of refill go over the provider's limit")
			}

			cfg.Port = 0 // any free one
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var logs bytes.Buffer // read after run has ended
			if err := run(ctx, cfg, slog.New(slog.NewJSONHandler(&logs, nil)), time.Second, func(string) { stop() }); err != nil {
				t.Fatal(err)
			}
			var line map[string]any
			for _, text := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var l map[string]any
				if err := json.Unmarshal([]byte(text), &l); err != nil {
					t.Fatal(err)
				}
				if l["level"] == "WARN" {
					t.Errorf("a warning at the start: %s", text)
				}
				if l["msg"] == "aegis started" {
					line = l
				}
			}
			for name, want := range map[string]any{"token_tank_size": tt.tank, "token_refill_per_minute": tt.refill, "tokens_kept_for_chat": tt.kept,
				"token_floor": -tt.tank, "max_calls_at_once": 2.0, "places_kept_for_chat": 1.0, "second_try_on": false, "breaker_on": false,
				"cancel_when_client_leaves": true, "identical_tool_calls": 5.0} {
				if line[name] != want {
					t.Errorf("%s is %v, want %v", name, line[name], want)
				}
			}
			t.Logf("start-up log: %s", strings.Split(logs.String(), "\n")[0])
		})
	}
}

// Two real calls failed on connections that had been unused for 22 and 31 s. The
// settings for real providers close them long before that. The default stays.
func TestIdleTimeForRealProviders(t *testing.T) {
	for _, name := range []string{"groq", "openrouter", "gemini"} {
		cfg, err := config.Load("../../scenarios/aegis-real-" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if got := time.Duration(cfg.IdleConnectionTimeout); got != 10*time.Second {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := time.Duration(config.Default().IdleConnectionTimeout); got != 30*time.Second {
		t.Errorf("the default is now %s", got)
	}
}

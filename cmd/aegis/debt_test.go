package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

func TestWarnsAboutALongDebt(t *testing.T) {
	for _, tt := range []struct {
		debt time.Duration
		want bool
	}{{20 * time.Second, false}, {30 * time.Second, true}} {
		cfg := config.Default()
		cfg.Port, cfg.DeepestTokenDebt = 0, config.Duration(tt.debt)
		ctx, stop := context.WithCancel(t.Context())
		var logs bytes.Buffer // read after run has ended
		if err := run(ctx, cfg, slog.New(slog.NewTextHandler(&logs, nil)), time.Second, func(string) { stop() }); err != nil {
			t.Fatal(err)
		}
		stop()
		if got := strings.Contains(logs.String(), "level=WARN"); got != tt.want {
			t.Errorf("%v: %s", tt.debt, logs.String())
		}
	}
}

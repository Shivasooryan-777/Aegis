package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Cancelling the context is what Ctrl+C does.
func TestStopsCleanly(t *testing.T) {
	tests := []struct {
		name       string
		answer     bool // whether the provider answers during the grace period
		grace      time.Duration
		wantStatus int
	}{
		{"a running request may finish", true, 5 * time.Second, 200},
		{"a request that takes too long is cut off", false, 50 * time.Millisecond, 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrived, answer := make(chan struct{}), make(chan struct{})
			p := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(arrived)
				select {
				case <-answer:
				case <-r.Context().Done():
				}
			}))
			defer p.Close()
			cfg := config.Default()
			cfg.Port, cfg.ProviderURL = 0, p.URL+"/v1"

			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			address, ended := make(chan string, 1), make(chan error, 1)
			go func() { ended <- run(ctx, cfg, quiet(), tt.grace, func(a string) { address <- a }) }()
			at := <-address
			if !strings.HasPrefix(at, "127.0.0.1:") {
				t.Errorf("listens on %s", at)
			}
			status := make(chan int, 1)
			go func() {
				res, err := http.Post("http://"+at+"/v1/chat/completions", "application/json", strings.NewReader(`{"messages":["hi"]}`))
				if err != nil {
					t.Error(err)
					status <- 0
					return
				}
				res.Body.Close()
				status <- res.StatusCode
			}()
			<-arrived
			stop()
			if tt.answer {
				time.Sleep(20 * time.Millisecond)
				close(answer)
			}
			if got := <-status; got != tt.wantStatus {
				t.Errorf("status %d, want %d", got, tt.wantStatus)
			}
			if err := <-ended; err != nil {
				t.Errorf("run ended with %v", err)
			}
		})
	}
}

func TestPortInUse(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cfg := config.Default()
	cfg.Port = busy.Addr().(*net.TCPAddr).Port
	if err := run(t.Context(), cfg, quiet(), time.Second, func(string) {}); err == nil {
		t.Error("started on a port that is in use")
	}
}

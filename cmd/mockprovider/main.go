// Command mockprovider is a simulated LLM provider for testing AEGIS.
//
// It answers POST /v1/chat/completions with filler text, takes a realistic
// time, enforces limits, fails on purpose, and records every attempt.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err == nil {
		// Ctrl+C cancels this context, which stops the server.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		err = run(ctx, cfg, log, func(string) {})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mockprovider:", err)
		os.Exit(1)
	}
}

// run serves until ctx is cancelled or the time limit passes. It calls ready
// with the address once requests can be sent.
func run(ctx context.Context, cfg Config, log *slog.Logger, ready func(address string)) error {
	// The address is fixed to this machine. Other machines cannot connect.
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listening: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.TimeLimit)
	defer cancel()

	srv := &http.Server{
		Handler:           newHandler(newProvider(cfg, hiresclock.Now, log), cfg, log),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	log.Info("simulated provider started", "address", listener.Addr().String(), "seed", cfg.Seed, "time_limit", cfg.TimeLimit.String())

	// Serve blocks, so it runs in its own goroutine and reports on a channel.
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	ready(listener.Addr().String())

	select {
	case err := <-failed:
		return fmt.Errorf("serving: %w", err)
	case <-ctx.Done():
	}
	reason := "interrupted"
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = "time limit reached"
	}
	log.Info("simulated provider stopping", "reason", reason)

	// Give running requests a moment, then cut them off.
	grace, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	if err := srv.Shutdown(grace); err != nil {
		return srv.Close()
	}
	return nil
}

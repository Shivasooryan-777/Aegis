// Command aegis runs the AEGIS proxy.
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
	"runtime/debug"
	"strconv"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/proxy"
)

// How long requests may finish after Ctrl+C before they are cut off.
const stopGrace = 5 * time.Second

// Go's garbage collector works harder above this. It is a soft limit: AEGIS
// can go over it and is not stopped.
const memoryLimit = 512 << 20

func main() {
	path := flag.String("config", "", "settings file (see aegis.example.json); empty means the defaults")
	flag.Parse()

	limitMemory()
	cfg, err := config.Load(*path)
	if err == nil {
		// Ctrl+C cancels this context instead of ending the program at once.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		context.AfterFunc(ctx, stop) // a second Ctrl+C ends it at once
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		err = run(ctx, cfg, log, stopGrace, func(string) {})
		stop()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "aegis:", err)
		os.Exit(1)
	}
}

func limitMemory() {
	if os.Getenv("GOMEMLIMIT") == "" { // otherwise Go has already used that value
		debug.SetMemoryLimit(memoryLimit)
	}
}

// run serves until ctx is cancelled. It calls ready with the address once
// requests can be sent.
func run(ctx context.Context, cfg config.Config, log *slog.Logger, grace time.Duration, ready func(address string)) error {
	calls, stopCalls := context.WithCancel(context.Background())
	defer stopCalls()
	handler, err := proxy.New(calls, cfg, log)
	if err != nil {
		return err
	}
	defer handler.Close()

	// The address is fixed to this machine. Other machines cannot connect.
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listening: %w", err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	if cfg.TokensPerMinute == 0 {
		log.Warn("the token budget is off: tokens_per_minute is 0")
	}
	if refill, tooLong := cfg.DebtOutlastsChat(); tooLong {
		log.Warn("after many estimates that are too low, live chat could wait longer than its deadline: refilling the token stock from its lowest level takes too long",
			"refill", refill.String(), "interactive_deadline", time.Duration(cfg.Deadlines.Interactive).String())
	}
	log.Info("aegis started", "address", listener.Addr().String(), "cancel_when_client_leaves", cfg.CancelWhenClientLeaves,
		"max_calls_at_once", cfg.MaxCallsAtOnce, "places_kept_for_chat", cfg.PlacesKeptForChat, "tokens_per_minute", cfg.TokensPerMinute,
		"run_max_calls", cfg.RunBudget.MaxCalls, "run_max_tokens", cfg.RunBudget.MaxTokens, "run_rules", len(cfg.RunRules), "identical_tool_calls", cfg.IdenticalToolCalls,
		"memory_limit_mib", debug.SetMemoryLimit(-1)>>20)

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	ready(listener.Addr().String())

	select {
	case err := <-failed:
		return fmt.Errorf("serving: %w", err)
	case <-ctx.Done():
	}
	log.Info("aegis stopping")
	handler.StopQueue() // answers everything that waits
	err = shutdown(srv, grace)
	if errors.Is(err, context.DeadlineExceeded) {
		log.Warn("some requests did not finish in time and are being cut off")
		stopCalls()
		err = shutdown(srv, time.Second)
	}
	if err != nil {
		return srv.Close()
	}
	log.Info("aegis stopped")
	return nil
}

// shutdown refuses new connections and waits for running requests.
func shutdown(srv *http.Server, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return srv.Shutdown(ctx)
}

// Command plaincap is a test program for results/PLAINCAP.md. It is not part of
// AEGIS. It helps to answer one question: how far does a very simple limit get?
//
// At most 7 calls run at once, and everyone else waits in the order of arrival.
// With -chat-first, chat waits in a line of its own, which always goes first.
// There is nothing else: no budgets, no deadlines, no pause after a 429, no
// repeats of its own and no limit on the repeats of the apps.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// Where AEGIS has the same kind of limit, this is AEGIS's default.
const (
	address         = "127.0.0.1:8080"        // this machine only; AEGIS uses it in the other runs
	provider        = "http://127.0.0.1:8090" // the simulated provider
	places          = 7
	mostWaiting     = 1000 // the test load has at most 50 connections
	mostBody        = 1 << 20
	mostAnswer      = 2 << 20
	longestCall     = 60 * time.Second // the waiting before it does not count
	idleConnections = 50
)

func main() {
	chatFirst := flag.Bool("chat-first", false, "chat has a line of its own, which goes first")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	log.Info("plaincap starts", "address", address, "max_calls_at_once", places, "chat_first", *chatFirst)
	srv := &http.Server{
		Addr:              address,
		Handler:           newProxy(provider, newLine(places, mostWaiting, *chatFirst), longestCall, log),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	fmt.Fprintln(os.Stderr, "plaincap:", srv.ListenAndServe())
	os.Exit(1)
}

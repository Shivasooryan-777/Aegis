// Command demo shows AEGIS at work on this computer, without an API key and
// without the internet. It starts the simulated provider and AEGIS, sends the
// same small load without and then with AEGIS, and prints one table.
//
// It is a demo and not a measurement. Measured results are in results/.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

type options struct {
	aegisPort    int
	providerPort int
	folder       string        // for the two programs, AEGIS's settings and the logs
	send         time.Duration // how long each half sends new requests
	chatEnd      time.Duration // after this, chat without an answer is given up
	longest      time.Duration // for everything that comes after the build
	limit        int           // requests in one half, retries included
}

var errByHand = errors.New("stopped by hand")

// Ctrl+C, a polite request to end, and a terminal window that is being closed.
// Windows sends the second one when a window is closed.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

func main() {
	o := options{folder: filepath.Join(".cache", "demo"), send: 40 * time.Second, chatEnd: 55 * time.Second, longest: 165 * time.Second, limit: 1000}
	flag.IntVar(&o.aegisPort, "port", 8080, "port for AEGIS on this computer")
	flag.IntVar(&o.providerPort, "provider-port", 8090, "port for the simulated provider on this computer")
	flag.Parse()

	// These signals cancel the context instead of ending the demo at once, so
	// that it can stop the programs it started.
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	err := run(ctx, o, os.Stdout)
	stop()
	switch {
	case errors.Is(err, errByHand):
		fmt.Println("Stopped by hand, so there is no complete result.")
	case err != nil:
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

// run does everything. When it returns, the programs it started have ended.
func run(ctx context.Context, o options, out io.Writer) error {
	if err := o.check(); err != nil {
		return err
	}
	fmt.Fprintf(out, "This sends the same small load twice, without and with AEGIS. It takes about 2 minutes and at most 3, after building two programs, which can take a minute the first time.\n\n")
	if err := os.MkdirAll(o.folder, 0o755); err != nil {
		return err
	}
	for _, name := range []string{nameProvider, nameAegis} {
		if err := build(ctx, o.folder, name); err != nil {
			return byHandOr(ctx, err)
		}
	}

	// From here on there is a time limit. It works like Ctrl+C.
	limited, cancel := context.WithTimeout(ctx, o.longest)
	defer cancel()
	// Deferred calls run when this function ends, whatever the reason, and the
	// last one goes first: AEGIS stops, then the provider, then this is printed.
	defer fmt.Fprintln(out, "Everything that was started is stopped.")
	provider, err := startProvider(limited, o)
	if err != nil {
		return byHandOr(ctx, err)
	}
	defer provider.stop()
	aegis, err := startAegis(limited, o)
	if err != nil {
		return byHandOr(ctx, err)
	}
	defer aegis.stop()

	var results [2]numbers
	for i, half := range []struct {
		text string
		port int
	}{{"without AEGIS", o.providerPort}, {"with AEGIS", o.aegisPort}} {
		fmt.Fprintf(out, "%d of 2: %s, %.0f s of traffic ...\n", i+1, half.text, o.send.Seconds())
		results[i], err = sendHalf(limited, o, half.port)
		switch {
		case ctx.Err() != nil:
			return errByHand
		case provider.hasEnded() || aegis.hasEnded():
			return fmt.Errorf("a program ended by itself; its log is in %s", filepath.ToSlash(o.folder))
		case err != nil:
			return err
		}
	}
	printTable(out, results[0], results[1])
	showPage(limited, o, aegis, out)
	return nil
}

func (o options) check() error {
	if _, err := os.Stat(filepath.Join("cmd", nameProvider, "main.go")); err != nil {
		return errors.New("start the demo in the project's folder: go run ./cmd/demo")
	}
	if o.aegisPort == o.providerPort {
		return errors.New("-port and -provider-port must be different")
	}
	return errors.Join(checkPort("AEGIS", "-port", o.aegisPort), checkPort("the simulated provider", "-provider-port", o.providerPort))
}

// byHandOr hides errors that only happened because the user stopped the demo.
func byHandOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errByHand
	}
	return err
}

// showPage leaves AEGIS running for the rest of the time, so that its page can
// be looked at.
func showPage(ctx context.Context, o options, aegis *program, out io.Writer) {
	until, _ := ctx.Deadline()
	fmt.Fprintf(out, "Status page:             %s/status\nEvery decision of AEGIS: %s\n\nAEGIS stays up for %.0f s more, so that you can look at the page. Ctrl+C ends it sooner.\n",
		address(o.aegisPort), filepath.ToSlash(filepath.Join(o.folder, nameAegis+".log")), time.Until(until).Seconds())
	select {
	case <-ctx.Done():
	case <-aegis.ended:
	}
}

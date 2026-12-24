package main

import (
	"fmt"
	"io"
	"sync"
	"time"
)

// strict tells whether a run's numbers are reported. Such a run needs the
// frozen scenario and a laptop that is plugged in: on battery Windows may slow
// the processor down.
func strict(purpose string) bool {
	return purpose == "baseline" || purpose == "comparison" || purpose == "full-trial"
}

func checkPower(purpose, power string, out io.Writer) error {
	if power == "yes" {
		return nil
	}
	if strict(purpose) {
		return fmt.Errorf("a %s run needs the laptop to be plugged in (plugged in: %s)", purpose, power)
	}
	fmt.Fprintf(out, "warning: the laptop is not known to be plugged in (plugged in: %s)\n", power)
	return nil
}

// watchPower checks the power again and again until the returned function is
// called. That function gives "yes", or else the first other value seen.
func watchPower(every time.Duration, power func() string) (stop func() string) {
	quit, answer := make(chan struct{}), make(chan string, 1)
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		seen := "yes"
		look := func() {
			if now := power(); seen == "yes" {
				seen = now
			}
		}
		for look(); ; look() {
			select {
			case <-tick.C:
			case <-quit:
				look()
				answer <- seen
				return
			}
		}
	}()
	// OnceValue lets it be called twice: the second call returns the same.
	return sync.OnceValue(func() string {
		close(quit)
		return <-answer
	})
}

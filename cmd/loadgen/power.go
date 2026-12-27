package main

import (
	"fmt"
	"io"
	"sync"
	"time"
)

// needsPower tells whether a run's results are only used if the laptop was
// plugged in. On battery Windows may slow the processor down. A trial may run
// on battery, with a warning, and its result file says so.
func needsPower(purpose string) bool {
	return purpose == "baseline" || purpose == "comparison" || purpose == "delay"
}

// Power is what Windows says about the power supply.
type Power struct {
	PluggedIn string `json:"plugged_in"` // yes, no or unknown
	Charge    int    `json:"charge_percent"`
	Saver     bool   `json:"battery_saver"`
}

// forRun is "yes" only if nothing should slow the laptop down. Windows can
// switch battery saver on while the laptop is plugged in.
func (p Power) forRun() string {
	if p.PluggedIn == "yes" && p.Saver {
		return "yes, but battery saver is on"
	}
	return p.PluggedIn
}

func pluggedIn() string { return readPower().forRun() }

func checkPower(purpose, power string, out io.Writer) error {
	if power == "yes" {
		return nil
	}
	if needsPower(purpose) {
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

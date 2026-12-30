package main

import (
	"errors"
	"fmt"
	"time"
)

// The power rule of the plain cap runs: on battery, battery saver off, and at
// least 40% at the start of each run, repeats included.
//
// The user decided this on 2026-12-30, before the first of these runs, because
// they preferred not to charge the laptop. The published comparison and the
// metrics runs keep their own rule: plugged in only (checkPower).
const leastCharge = 40 // percent

func checkBattery(p power) error {
	switch {
	case p.PluggedIn != "no":
		return fmt.Errorf("a plain cap run must be on battery (plugged in: %s): unplug the charger", p.PluggedIn)
	case p.Saver:
		return errors.New("battery saver is on")
	case p.Charge > 100: // Windows gives 255 if it does not know
		return errors.New("the battery level is not known")
	case p.Charge < leastCharge:
		return fmt.Errorf("the battery is at %d%%: a plain cap run needs at least %d%%", p.Charge, leastCharge)
	}
	return nil
}

// batteryCheck is what was seen of the power during the traffic of one run.
type batteryCheck struct {
	Looks     int `json:"looks"`
	OnBattery int `json:"on_battery"` // and battery saver was off
	Saver     int `json:"battery_saver_on"`
	Lowest    int `json:"lowest_charge_percent"`
}

func (b *batteryCheck) add(p power) {
	if b.Looks == 0 || p.Charge < b.Lowest {
		b.Lowest = p.Charge
	}
	b.Looks++
	if p.Saver {
		b.Saver++
	} else if p.PluggedIn == "no" {
		b.OnBattery++
	}
}

func (b *batteryCheck) problems() (list []string) {
	if b.Saver > 0 {
		list = append(list, "battery saver was on during the run")
	}
	if b.OnBattery+b.Saver < b.Looks {
		list = append(list, "the laptop was not on battery for the whole run")
	}
	return list
}

// watchBattery looks at the power once a second until the function it returns is
// called. The load generator cannot do this: it only notices that a charger is
// taken away, not that one is plugged in. It returns nil for the other plans.
func (r *runner) watchBattery(j job) (stop func() *batteryCheck) {
	if !j.Battery {
		return func() *batteryCheck { return nil }
	}
	seen := &batteryCheck{}
	seen.add(r.lookAtPower())
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(r.everyLook)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				seen.add(r.lookAtPower())
			case <-quit:
				seen.add(r.lookAtPower())
				return
			}
		}
	}()
	return func() *batteryCheck {
		close(quit)
		<-done // from here on nobody else changes seen
		return seen
	}
}

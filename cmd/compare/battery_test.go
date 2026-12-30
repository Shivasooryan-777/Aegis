package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A copy of this test program that plays the load generator finds the charger
// plugged in as soon as a certain file exists. This runs before TestMain.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "loadgen" || !slices.Contains(os.Args, "-power") {
		return
	}
	if flag := os.Getenv("FAKE_CHARGER_IF"); flag != "" && exists(flag) {
		fmt.Println(asJSON(charger))
		os.Exit(0)
	}
}

func asJSON(p power) string { data, _ := json.Marshal(p); return string(data) }

var onBattery = power{PluggedIn: "no", Charge: 80}

// setPower is what the watch sees, look by look. The last state stays.
func setPower(r *runner, states ...power) {
	var n atomic.Int64
	r.everyLook = 5 * time.Millisecond
	r.lookAtPower = func() power { return states[min(int(n.Add(1)), len(states))-1] }
}

func TestBatteryRule(t *testing.T) {
	for _, tt := range []struct {
		p    power
		want string // the reason, or empty if a run may start
	}{
		{power{PluggedIn: "no", Charge: 100}, ""},
		{power{PluggedIn: "no", Charge: 40}, ""},
		{power{PluggedIn: "no", Charge: 39}, "at least 40%"},
		{power{PluggedIn: "no", Charge: 255}, "not known"},
		{power{PluggedIn: "no", Charge: 80, Saver: true}, "battery saver"},
		{power{PluggedIn: "yes", Charge: 80}, "unplug the charger"},
		{power{PluggedIn: "unknown", Charge: 80}, "must be on battery"},
	} {
		if err := checkBattery(tt.p); (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%+v: %v, want %q", tt.p, err, tt.want)
		}
	}
}

// Every planned run has the new rule, also as a repeat. The other plans keep
// theirs, and so does the try.
func TestWhichRunsAreOnBattery(t *testing.T) {
	for _, j := range capPlan() {
		if !j.Battery {
			t.Errorf("%s has the old rule", j.Name)
		}
	}
	for _, j := range slices.Concat(plan(), tries(), metricsPlan(), []job{capTry()}) {
		if j.Battery || j.Traffic[1] == "full-trial" && j.Kind != kindTrial {
			t.Errorf("%s has the new rule", j.Name)
		}
	}
}

// A run that may not start starts no program and leaves no file.
func TestWhereARunIsRefused(t *testing.T) {
	const published, metered, capped = "seed1-with", "delay-old-short", "seed301-plain-cap"
	for _, tt := range []struct {
		run  string
		p    power
		want string
	}{
		{capped, charger, "must be on battery"},
		{capped, power{PluggedIn: "no", Charge: 39}, "at least 40%"},
		{capped, power{PluggedIn: "no", Charge: 80, Saver: true}, "battery saver"},
		{published, onBattery, "needs the laptop to be plugged in"},
		{metered, onBattery, "needs the laptop to be plugged in"},
	} {
		for _, again := range []bool{false, true} {
			j, at := find(slices.Concat(plan(), metricsPlan(), capPlan()), tt.run)
			if at < 0 {
				t.Fatal(tt.run)
			}
			r := capRunner(t, "ok")
			r.env = append(r.env, `FAKE_POWER=`+asJSON(tt.p))
			err := r.do(t.Context(), j, again, false, nil)
			files, _ := os.ReadDir(r.raw)
			records, _ := loadRecords(r.out)
			if err == nil || !strings.Contains(err.Error(), tt.want) || len(files)+len(records) != 0 {
				t.Errorf("%s, %+v, again %v: %v, %d folders, %d records", tt.run, tt.p, again, err, len(files), len(records))
			}
		}
	}
}

func TestPowerDuringAPlainCapRun(t *testing.T) {
	saver := onBattery
	saver.Saver = true
	for _, tt := range []struct {
		name   string
		states []power
		want   string
	}{
		{"on battery all the time", []power{onBattery, {PluggedIn: "no", Charge: 39}}, ""}, // 40% counts at the start alone
		{"charger plugged in", []power{onBattery, onBattery, charger}, "not on battery"},
		{"charger plugged in for a moment", []power{onBattery, charger, onBattery}, "not on battery"},
		{"battery saver for a moment", []power{onBattery, saver, onBattery}, "battery saver was on"},
		{"not known", []power{onBattery, {PluggedIn: "unknown"}}, "not on battery"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := capRunner(t, "ok")
			setPower(r, tt.states...)
			err := r.do(t.Context(), capJob(kindWithout, 9), false, false, nil)
			records, _ := loadRecords(r.out)
			if len(records) != 1 || (err == nil) != (tt.want == "") {
				t.Fatalf("%d records, %v", len(records), err)
			}
			rec := records[0]
			if rec.Valid != (tt.want == "") || !strings.Contains(strings.Join(rec.Problems, "; "), tt.want) {
				t.Errorf("valid %v, %q, want %q", rec.Valid, rec.Problems, tt.want)
			}
			if rec.Before != onBattery || rec.After != onBattery || rec.Battery == nil || rec.Battery.Looks < 2 {
				t.Errorf("before %+v, after %+v, during %+v", rec.Before, rec.After, rec.Battery)
			}
		})
	}
	// The other plans are not watched in this way, and their files say nothing new.
	r := fakeRunner(t, "ok", 1, charger)
	r.lookAtPower = func() power { t.Error("looked"); return charger }
	if err := r.do(t.Context(), newJob("seed9-with", kindWith, 9, ""), false, false, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(r.out, "run-seed9-with.json")); err != nil || strings.Contains(string(data), "power_during") {
		t.Errorf("%v %s", err, data)
	}
}

// The charger comes during the pause before the run.
func TestThePowerIsReadAgainAfterThePause(t *testing.T) {
	r := capRunner(t, "ok")
	flag := filepath.Join(t.TempDir(), "pause is over")
	r.env = append(r.env, "FAKE_CHARGER_IF="+flag)
	r.old = func() []string { // asked before the pause
		if err := os.WriteFile(flag, nil, 0o600); err != nil {
			t.Error(err)
		}
		return nil
	}
	err := r.do(t.Context(), capJob(kindCap, 9), false, false, nil)
	if records, _ := loadRecords(r.out); err == nil || !strings.Contains(err.Error(), "unplug the charger") || len(records) != 0 {
		t.Errorf("%v, %d records", err, len(records))
	}
}

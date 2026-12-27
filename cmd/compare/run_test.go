package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

var charger = power{PluggedIn: "yes", Charge: 90}

// However a run ends, the programs started for it are gone, and only a run that
// went well counts as valid.
func TestProgramsAreStoppedAndTheRunIsMarked(t *testing.T) {
	for _, tt := range []struct {
		mode     string
		arrivals int
		stop     bool   // Ctrl+C in the middle: main turns it into a cancelled context
		want     string // the problem, or empty for a valid run
		noFile   bool   // nothing was sent, so there is no run
	}{
		{mode: "ok", arrivals: 1},
		{mode: "hangs", arrivals: 1, stop: true, want: "stopped by hand"},
		{mode: "fails", arrivals: 1, want: "the load generator failed"},
		{mode: "aegis crashes", arrivals: 1, want: "AEGIS ended by itself"},
		{mode: "not valid", arrivals: 1, want: "the cap on attempts"},
		{mode: "fails", arrivals: 0, want: "nothing was sent", noFile: true},
		{mode: "wrong settings", arrivals: 0, want: "max_calls_at_once is 8, want 7", noFile: true},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			r := fakeRunner(t, tt.mode, tt.arrivals, charger)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			j := newJob("seed9-with", kindWith, 9, "")
			path := filepath.Join(r.out, fileFor(j.Name, false))
			if tt.stop {
				go func() {
					for !portUsed(r.aegis) || !portUsed(r.provider) || !exists(path) {
						time.Sleep(10 * time.Millisecond)
					}
					cancel()
				}()
			}
			began := time.Now()
			err := r.do(ctx, j, false, false, nil)
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if took := time.Since(began); took > 15*time.Second {
				t.Errorf("took %v", took)
			}
			if portUsed(r.aegis) || portUsed(r.provider) {
				t.Error("a program is still running")
			}
			records, err := loadRecords(r.out)
			if err != nil {
				t.Fatal(err)
			}
			if tt.noFile {
				if len(records) != 0 {
					t.Errorf("a run was recorded although nothing was sent: %+v", records)
				}
				return
			}
			if len(records) != 1 || records[0].Valid != (tt.want == "") || !strings.Contains(strings.Join(records[0].Problems, "; "), tt.want) {
				t.Fatalf("records %+v", records)
			}
			if rec := records[0]; rec.Crashed != (tt.mode == "aegis crashes") {
				t.Errorf("AEGIS crashed: %v", rec.Crashed)
			}
		})
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// While a run is going its file already says that it is not valid. So it still
// says so if this program is ended by force.
func TestAnUnfinishedRunIsNotValid(t *testing.T) {
	r := fakeRunner(t, "hangs", 1, charger)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	j := newJob("seed9-with", kindWith, 9, "")
	go func() { done <- r.do(ctx, j, false, false, nil) }()
	path := filepath.Join(r.out, fileFor(j.Name, false))
	for end := time.Now().Add(15 * time.Second); !exists(path); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no file")
		}
	}
	var rec runRecord
	for end := time.Now().Add(5 * time.Second); readJSON(path, &rec) != nil && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond) // it may be in the middle of writing
	}
	if rec.Valid || len(rec.Problems) != 1 || !strings.Contains(rec.Problems[0], "cut off") {
		t.Errorf("%+v", rec)
	}
	cancel()
	<-done
}

func TestPowerRules(t *testing.T) {
	for _, tt := range []struct {
		p        power
		run, try bool
	}{
		{charger, true, true},
		{power{PluggedIn: "yes", Charge: 90, Saver: true}, false, false},
		{power{PluggedIn: "no", Charge: 41}, false, true},
		{power{PluggedIn: "no", Charge: 40}, false, false},
		{power{PluggedIn: "unknown", Charge: 90}, false, true},
	} {
		if got := checkPower(tt.p, false) == nil; got != tt.run {
			t.Errorf("%+v, comparison: allowed %v", tt.p, got)
		}
		if got := checkPower(tt.p, true) == nil; got != tt.try {
			t.Errorf("%+v, try: allowed %v", tt.p, got)
		}
	}
	r := fakeRunner(t, "ok", 1, power{PluggedIn: "no", Charge: 99})
	err := r.do(t.Context(), newJob("seed9-with", kindWith, 9, ""), false, false, nil)
	if files, _ := os.ReadDir(r.raw); err == nil || !strings.Contains(err.Error(), "plugged in") || len(files) != 0 {
		t.Errorf("on battery: %v, %d folders", err, len(files))
	}
}

func TestBeforeStart(t *testing.T) {
	r := fakeRunner(t, "ok", 1, charger)
	now := runRecord{Hashes: map[string]string{"scenario": "a", "aegis": "b", "loadgen": "c", "mockprovider": "d"}}
	old := now
	old.Ended = time.Now()
	r.pause = 300 * time.Millisecond
	began := time.Now()
	if err := r.beforeStart(t.Context(), now, []runRecord{old}); err != nil || time.Since(began) < 250*time.Millisecond {
		t.Errorf("%v after %v, want a pause", err, time.Since(began))
	}
	old.Hashes = map[string]string{"scenario": "a", "aegis": "other", "loadgen": "c", "mockprovider": "d"}
	if err := r.beforeStart(t.Context(), now, []runRecord{old}); err == nil || !strings.Contains(err.Error(), "aegis has changed") {
		t.Errorf("another program: %v", err)
	}
	r.old = func() []string { return []string{"loadgen"} }
	if err := r.beforeStart(t.Context(), now, nil); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("an old program: %v", err)
	}
}

// The order and the rules for repeats were fixed before the first run.
func TestPlanAndRepeats(t *testing.T) {
	var names []string
	for _, j := range plan() {
		names = append(names, j.Name)
	}
	want := strings.Fields(`delay-short-1 delay-long-1 delay-long-2 seed1-chat seed1-without seed1-with seed1-cancel-off
		seed2-with seed2-chat seed2-cancel-off seed2-without seed3-without seed3-cancel-off seed3-chat seed3-with
		seed1-breaker seed2-breaker seed3-breaker delay-short-2 delay-long-3 delay-long-4 delay-large-1`)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("the order is %v", names)
	}
	for _, j := range tries() {
		if j.Seed != trialSeed || !strings.Contains(j.Traffic[1], "trial") {
			t.Errorf("%s: seed %d, %v", j.Name, j.Seed, j.Traffic)
		}
	}
	for _, j := range plan() {
		if usesAegis := j.Kind != kindAlone && j.Kind != kindWithout; (j.Settings != "") != usesAegis {
			t.Errorf("%s: settings %q", j.Name, j.Settings)
		}
	}

	var done []runRecord
	add := func(name string, again, valid bool) {
		done = append(done, runRecord{Name: name, Valid: valid, loadedFor: fileFor(name, again)})
	}
	check := func(name string, again bool, wantErr string) {
		t.Helper()
		j, _ := find(plan(), name)
		err := mayRun(plan(), done, j, again)
		if (err == nil) != (wantErr == "") || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("%s, again %v: %v, want %q", name, again, err, wantErr)
		}
	}
	check("delay-long-1", false, "delay-short-1 comes before")
	add("delay-short-1", false, true)
	check("delay-short-1", true, "never repeated")
	check("delay-short-1", false, "run already")
	add("delay-long-1", false, false)
	check("delay-long-1", true, "")
	add("delay-long-1", true, false)
	check("delay-long-1", true, "repeated already")
	add("delay-long-2", false, true)
	add("seed1-chat", false, false)
	check("seed1-chat", true, "seed1-without comes before the repeat")
	add("seed1-without", false, true)
	add("seed1-with", false, true)
	add("seed1-cancel-off", false, true)
	check("seed1-chat", true, "")
	check("seed2-with", false, "")
}

// Each settings file may differ from the usual one only in what it is for.
func TestSettingsFilesDifferOnlyInTheirPurpose(t *testing.T) {
	load := func(name string) config.Config {
		c, err := config.Load(filepath.Join("..", "..", "scenarios", name))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	usual := load(settingsMain)
	for name, change := range map[string]func(c *config.Config){
		settingsCancel: func(c *config.Config) { c.CancelWhenClientLeaves = false },
		settingsBreak:  func(c *config.Config) { c.Breaker.On = true },
		settingsLarge: func(c *config.Config) {
			c.TokensPerMinute, c.TokenStock, c.RunBudget.MaxTokens = 60_000_000, 2_000_000, 100_000_000
		},
	} {
		want := usual
		if change(&want); !reflect.DeepEqual(load(name), want) {
			t.Errorf("%s differs in something else:\n got %+v\nwant %+v", name, load(name), want)
		}
	}
	want := config.Default()
	want.RunRules = []config.RunRule{{Tenant: "agents", StartsWith: "agent-over-budget", RunBudget: config.RunBudget{MaxCalls: 30}}}
	if !reflect.DeepEqual(usual, want) {
		t.Errorf("%s is not the defaults and one rule: %+v", settingsMain, usual)
	}
}

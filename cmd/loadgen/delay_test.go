package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

func partNamed(t *testing.T, name string) (delayPart, Request) {
	t.Helper()
	i := slices.IndexFunc(delayParts, func(p delayPart) bool { return p.name == name })
	q, err := delayParts[i].request(mainScenario(t), 101)
	if err != nil {
		t.Fatal(err)
	}
	return delayParts[i], q
}

// Both ways get the same requests in equal numbers, neither is always ahead,
// and nothing in the plan can fill the token tank or use up a run.
func TestDelayPlan(t *testing.T) {
	for name, want := range map[string]struct{ each, tokens int }{"short": {220, 300}, "long": {55, 1542}, "large": {55, 0}} {
		part, base := partNamed(t, name)
		plan := delayPlan(part, base, delayLongest)
		count, ahead, runs := map[string]int{}, map[string]int{}, map[string]int{}
		ids := map[string]bool{}
		for i, q := range plan {
			count[q.Kind]++
			if i%2 == 0 {
				ahead[q.Kind]++
				if other := plan[i+1]; other.Kind == q.Kind || !bytes.Equal(q.Body, other.Body) || q.RunID != other.RunID || q.Priority != other.Priority {
					t.Errorf("%s: pair %d is not the same request on both ways", name, i/2)
				}
			}
			if q.Kind == "delay-aegis" {
				runs[q.RunID]++
			}
			if ids[q.ID] {
				t.Errorf("%s: request ID %s is used twice", name, q.ID)
			}
			ids[q.ID] = true
			if q.At > delayLongest || q.Output != delayAnswer {
				t.Errorf("%s: request at %.1f s with %d answer tokens", name, q.At, q.Output)
			}
		}
		if count["delay-direct"] != want.each || count["delay-aegis"] != want.each {
			t.Errorf("%s: %v, want %d each", name, count, want.each)
		}
		if diff := ahead["delay-direct"] - ahead["delay-aegis"]; diff < -1 || diff > 1 {
			t.Errorf("%s: went ahead %v", name, ahead)
		}
		if name == "short" {
			if len(runs) != 1 || runs[""] == 0 {
				t.Errorf("short requests have run IDs: %v", runs)
			}
		} else if most := slices.Max(slices.Collect(maps.Values(runs))); most > delayRunSize || runs[""] > 0 {
			t.Errorf("%s: calls by run: %v", name, runs)
		}
		if want.tokens > 0 {
			if base.Input != want.tokens {
				t.Errorf("%s: %d tokens, want %d", name, base.Input, want.tokens)
			}
			// The provider refills 2,000 a second and AEGIS 1,900.
			perSecond := part.perSecond * float64(base.Input+delayAnswer)
			if perSecond > 2000 || perSecond/2 > 1900 {
				t.Errorf("%s: %.0f tokens a second", name, perSecond)
			}
		}
	}
	if _, q := partNamed(t, "large"); len(q.Body) > 1<<20 || len(q.Body) < 1_000_000 || !json.Valid(q.Body) {
		t.Errorf("the large body has %d bytes", len(q.Body))
	}
}

// Known times go in, so the delays that must come out are known too.
func TestDelayIsClientTimeMinusProviderTime(t *testing.T) {
	var sent []timed
	var records []Record
	for i := range 20 {
		id := string(rune('a' + i))
		path, extra := pathDirect, int64(1_000_000)
		if i%2 == 1 {
			path, extra = pathAegis, int64(i)*1_000_000 // 1, 3 ... 19 ms
		}
		sent = append(sent, timed{id: id, path: path, took: 550_000_000 + extra, status: 200, reused: i > 1})
		records = append(records, Record{RequestID: id, Start: 7_000_000_000, Stop: 7_550_000_000})
	}
	r := DelayResult{Purpose: "delay", PowerDuring: "yes"}
	r.judge(false, sent, records, Totals{})
	a, d := r.Paths[pathAegis], r.Paths[pathDirect]
	if !r.Valid || a.Median != 9 || a.P95 != 19 || a.Slowest != 19 || a.Opened != 1 || a.Reused != 9 || d.P95 != 1 || d.Requests != 10 {
		t.Errorf("valid %v %q, aegis %+v, direct %+v", r.Valid, r.Problems, a, d)
	}

	for name, change := range map[string]func(r *DelayResult, sent []timed, totals *Totals) []Record{
		"unplugged":            func(r *DelayResult, _ []timed, _ *Totals) []Record { r.PowerDuring = "no"; return records },
		"a refusal":            func(_ *DelayResult, s []timed, _ *Totals) []Record { s[3].status = 429; return records },
		"a request was lost":   func(*DelayResult, []timed, *Totals) []Record { return records[1:] },
		"provider's own fault": func(_ *DelayResult, _ []timed, x *Totals) []Record { x.Problems = []string{"x"}; return records },
		"provider still busy":  func(_ *DelayResult, _ []timed, x *Totals) []Record { x.InProgress = 1; return records },
		"battery saver came on": func(r *DelayResult, _ []timed, _ *Totals) []Record {
			r.PowerDuring = "yes, but battery saver is on"
			return records
		},
	} {
		r, list, totals := DelayResult{Purpose: "delay", PowerDuring: "yes"}, slices.Clone(sent), Totals{}
		seen := change(&r, list, &totals)
		if r.judge(false, list, seen, totals); r.Valid {
			t.Errorf("%s: the part counts as valid", name)
		}
	}
}

func TestClockStep(t *testing.T) {
	coarse := func(step int64) func() int64 { // moves on every fifth reading
		n := int64(0)
		return func() int64 { n++; return n / 5 * step }
	}
	if got := clockStep(coarse(2_000_000)); got != 2*time.Millisecond {
		t.Errorf("got %v, want 2 ms", got)
	}
	o := options{purpose: "delay", part: "short", target: "a", provider: "b", seconds: 1}
	_, err := measureDelay(t.Context(), o, mainScenario(t), always("yes"), coarse(2_000_000))
	if err == nil || !strings.Contains(err.Error(), "clock") {
		t.Errorf("a coarse clock gave %v", err)
	}
	if got := clockStep(hiresclock.Now); got > largestStep {
		t.Errorf("the real clock moves in steps of %v", got)
	}
}

// The whole part against a small provider. Both ways end at it here.
func TestDelayWholeProgram(t *testing.T) {
	settings := maps.Clone(mainScenario(t).Provider)
	settings["port"], settings["seed"], settings["time-limit"], settings["bad-length"] = "1", "1", "4m0s", "0s"
	p := &tinyProvider{settings: settings}
	direct, aegis := httptest.NewServer(p), httptest.NewServer(p)
	defer direct.Close()
	defer aegis.Close()
	folder := t.TempDir()
	args := []string{"-scenario", filepath.Join("..", "..", "scenarios", "main.json"), "-purpose", "delay", "-part", "short", "-seconds", "2",
		"-provider", direct.URL, "-target", aegis.URL, "-laptop", "test", "-out", folder}
	var out bytes.Buffer
	if err := start(t.Context(), args, &out, always("yes")); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(folder, "*-delay-short.json"))
	if len(files) != 1 {
		t.Fatalf("%d files", len(files))
	}
	data, _ := os.ReadFile(files[0])
	var r DelayResult
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	for name, path := range r.Paths {
		if path.Requests != 4 || path.Opened != 1 || path.Reused != 3 {
			t.Errorf("%s: %+v, want 4 requests on 1 connection", name, path)
		}
	}
	if !r.Valid || len(r.Paths) != 2 {
		t.Errorf("valid %v %q", r.Valid, r.Problems)
	}

	// The normal settings have a bad period, so they are refused.
	settings["bad-length"] = "20s"
	if err := start(t.Context(), args, io.Discard, always("yes")); err == nil || !strings.Contains(err.Error(), "bad-length") {
		t.Errorf("a provider with a bad period: %v", err)
	}
}

// Results are made plugged in. Only a trial may run on battery.
func TestDelayNeedsPower(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); w.WriteHeader(http.StatusTeapot) }))
	defer srv.Close()
	for _, state := range []string{"no", "unknown", "yes, but battery saver is on"} {
		for purpose, refused := range map[string]bool{"delay": true, "comparison": true, "delay-trial": false} {
			asked.Store(0)
			err := start(t.Context(), []string{"-scenario", filepath.Join("..", "..", "scenarios", "main.json"), "-provider", srv.URL,
				"-target", "http://127.0.0.1:1", "-purpose", purpose, "-part", "short", "-laptop", "test", "-out", t.TempDir()}, io.Discard, always(state))
			if err == nil || strings.Contains(err.Error(), "plugged in") != refused || (asked.Load() == 0) != refused {
				t.Errorf("%s, power %q: %v after %d requests", purpose, state, err, asked.Load())
			}
		}
	}
}

func TestBatterySaverCounts(t *testing.T) {
	for p, want := range map[Power]string{
		{PluggedIn: "yes"}: "yes", {PluggedIn: "no", Saver: true}: "no", {PluggedIn: "unknown"}: "unknown",
		{PluggedIn: "yes", Saver: true}: "yes, but battery saver is on",
	} {
		if got := p.forRun(); got != want {
			t.Errorf("%+v: %q, want %q", p, got, want)
		}
	}
}

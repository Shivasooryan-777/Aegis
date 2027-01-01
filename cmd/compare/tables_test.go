package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var saved = filepath.Join("..", "..", "results", "runs")

// The figures noted in December 2026 for the saved runs with seed 101.
func TestKnownFigures(t *testing.T) {
	var out bytes.Buffer
	if err := checkKnown(&out, saved); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if n := strings.Count(out.String(), "| yes |"); n != 6 {
		t.Errorf("%d figures were checked, want 6", n)
	}
}

func TestVerdictNeedsEverySeed(t *testing.T) {
	seeds := []uint64{1, 2, 3}
	at := func(values map[uint64]float64) row {
		return row{ok: func(n float64) bool { return n <= 2 }, of: func(seed uint64) value {
			n, there := values[seed]
			if !there {
				return value{}
			}
			return number(n, "%.2f")
		}}
	}
	for _, tt := range []struct {
		values map[uint64]float64
		want   string
	}{
		{map[uint64]float64{1: 1, 2: 1.5, 3: 2}, met},
		{map[uint64]float64{1: 1, 2: 1, 3: 2.0001}, missed}, // the average would pass
		{map[uint64]float64{1: 1, 2: 1}, notShown},
		{map[uint64]float64{1: 3, 2: 1}, missed},
		{nil, notShown},
	} {
		r := at(tt.values)
		if got := r.verdict(seeds); got != tt.want {
			t.Errorf("%v: %s, want %s", tt.values, got, tt.want)
		}
		if got := (targetTable{decide: []row{at(map[uint64]float64{1: 1, 2: 1, 3: 1}), r}}).verdict(seeds); got != tt.want {
			t.Errorf("%v in a table: %s, want %s", tt.values, got, tt.want)
		}
	}
	cells := at(map[uint64]float64{1: 1.5, 3: 0.5}).cells(seeds)
	if strings.Join(cells, "|") != "|1.50|no valid run|0.50|0.50 to 1.50|not shown" {
		t.Errorf("cells %q", cells)
	}
}

// Target 2 counts refusals alone, so other failures must be seen beside it.
func TestChatWithoutAnAnswerForAnotherReason(t *testing.T) {
	var r result
	r.Scenario.CountBefore, r.Scenario.BadFrom, r.Scenario.BadTo = 105, 70, 100
	r.Chat = []chatRequest{{1, 1, "answered", 200}, {2, 1, "failed", 500}, {3, 1, "failed", 500}, {4, 1, "failed", 0}, {5, 1, "refused", 503},
		{6, 1, "left", 0}, {75, 1, "failed", 500}, {110, 1, "unfinished", 0}}
	if got := r.otherwise(partCounted); got != "connection failed: 1, status 500: 2" {
		t.Errorf("counted part: %q", got)
	}
	if got := r.otherwise(partLate); got != "cut off at the end of the run: 1" {
		t.Errorf("late part: %q", got)
	}
	if got := refusedOf(one{res: &r}); got.n != 1 {
		t.Errorf("refused: %+v", got)
	}
}

// All tables for a whole comparison, made of saved runs under other seeds. The
// figures mean nothing here. What counts is which run is used, and that a
// missing one, a crash and a slow part are shown.
func TestAllTables(t *testing.T) {
	folder := t.TempDir()
	copyOf := map[string]string{kindAlone: "20261223-153312", kindWithout: "20261223-153512", kindWith: "20261226-062258",
		kindCancelOff: "20261226-062258", kindBreaker: "20261226-062258"}
	write := func(rec runRecord, again bool) {
		if err := writeRecord(filepath.Join(folder, fileFor(rec.Name, again)), rec); err != nil {
			t.Fatal(err)
		}
	}
	for i, j := range plan() {
		rec := runRecord{Name: j.Name, Kind: j.Kind, Seed: j.Seed, Valid: true, Started: time.Unix(int64(i), 0), Result: j.Name + ".json", Log: &logSummary{}}
		var data []byte
		if j.Kind == kindDelay {
			slow := 1.5
			if j.Name == "delay-long-4" {
				slow = 5
			}
			data = fmt.Appendf(nil, `{"what":"x","paths":{"direct":{"requests":3,"p95_ms":0.5},"aegis":{"requests":3,"p95_ms":%v}}}`, slow)
		} else {
			paths, _ := filepath.Glob(filepath.Join(saved, copyOf[j.Kind]+"*"))
			if len(paths) != 1 {
				t.Fatal("a saved run is missing")
			}
			data, _ = os.ReadFile(paths[0])
		}
		if !json.Valid(data) {
			t.Fatal("not JSON")
		}
		if err := os.WriteFile(filepath.Join(folder, rec.Result), data, 0o600); err != nil {
			t.Fatal(err)
		}
		switch j.Name {
		case "seed1-with": // not valid, but its repeat is
			again := rec
			again.Again = true
			write(again, true)
			rec.Valid, rec.Crashed, rec.Problems = false, true, []string{"AEGIS ended by itself"}
		case "seed2-cancel-off", "seed3-breaker":
			rec.Valid = false
		}
		write(rec, false)
	}
	var out bytes.Buffer
	if err := printTables(&out, folder, saved); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"| Against chat alone, with | 1.283x | 1.283x | 1.283x | 1.283x to 1.283x | met |",
		"| Longest until the provider stopped, cancellation on | 1.83 ms | 1.83 ms | 1.83 ms | 1.83 ms to 1.83 ms | met |",
		"| The same, cancellation off | 1.83 ms | no valid run | 1.83 ms |",
		"AEGIS ended by itself in seed1-with, even if a repeat went well",
		"| delay-long-4: x | aegis | 3 | 0.000 ms | 5.000 ms | 0.000 ms | 0 | missed |",
		"| 7 | missed |", "| 8 | met |",
		"| Chat answered, 70 to 100 s, with | 31 of 65 |",
		"| Longest batch gap, on | 5.088 s | 5.088 s | no valid run |",
		"| Chat alone, p95 (within 5%) | 2 | 2.004 s | 1.951 s | yes |",
		"| Target 1: Against chat alone, without | 1 | 4.526x | 3.173x | yes |",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing: %s", want)
		}
	}
	if t.Failed() {
		t.Log(text)
	}
}

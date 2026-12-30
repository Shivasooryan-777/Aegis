package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// A copy of this test program also plays the plain cap. This runs before
// TestMain, which plays the other programs.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != plaincap {
		return
	}
	mode := os.Getenv("FAKE_MODE")
	first := map[string]any{"msg": "plaincap starts", "level": "INFO", "time": "now", "address": "here", "max_calls_at_once": 7, "chat_first": len(os.Args) > 1 && os.Args[1] == "-chat-first"}
	if mode == "forgets its line" {
		first["chat_first"] = false
	}
	line, _ := json.Marshal(first)
	fmt.Fprintf(os.Stderr, "%s\n", line)
	if mode != "logs nothing" {
		fmt.Fprintln(os.Stderr, `{"msg":"request","reason":"forwarded","status":200,"wait_for_place_ms":1500,"tenant":"chat","provider_call":"finished","provider_status":200,"tries":1}`)
	}
	serve(os.Getenv("FAKE_AEGIS"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { os.Exit(2) }))
}

func capRunner(t *testing.T, mode string) *runner {
	t.Helper()
	r := fakeRunner(t, mode, 1, onBattery)
	r.more = []string{plaincap}
	setPower(r, onBattery)
	from, to := "aegis", plaincap
	if runtime.GOOS == "windows" {
		from, to = from+".exe", to+".exe"
	}
	data, err := os.ReadFile(filepath.Join(r.bin, from))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.bin, to), data, 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCapPlan(t *testing.T) {
	var names []string
	for _, j := range capPlan() {
		names = append(names, j.Name)
		isCap := j.Kind == kindCap || j.Kind == kindChatFirst
		if j.Cap != isCap || (j.Settings == settingsMain) != (j.Kind == kindWith) || (j.Settings != "" && j.Settings != settingsMain) {
			t.Errorf("%s: %+v", j.Name, j)
		}
		if strings.Contains(j.Note, "not through AEGIS") != isCap || !strings.Contains(j.Note, j.Name) {
			t.Errorf("%s: note %q", j.Name, j.Note)
		}
		// Exactly the traffic of the published comparison.
		like := newJob("", j.Kind, j.Seed, "")
		if !slices.Equal(j.Traffic[2:], like.Traffic[2:]) || !slices.Equal(j.Provider, like.Provider) || j.Traffic[1] != "full-trial" || !j.Battery {
			t.Errorf("%s: %v %v", j.Name, j.Traffic, j.Provider)
		}
	}
	want := strings.Fields(`seed301-chat-alone seed301-no-proxy seed301-plain-cap seed301-chat-first seed301-aegis
		seed302-aegis seed302-chat-first seed302-plain-cap seed302-chat-alone seed302-no-proxy
		seed303-plain-cap seed303-no-proxy seed303-aegis seed303-chat-first seed303-chat-alone`)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("the order is %v", names)
	}
	if j := capTry(); j.Seed != trialSeed || j.Traffic[1] != "trial" || j.Battery || !j.Cap || j.Kind != kindCap {
		t.Errorf("the try is %+v", j)
	}
	r := newCapRunner(&bytes.Buffer{})
	if strings.Contains(r.out+r.raw, "comparison") || strings.Contains(r.out+r.raw, "metrics") || r.out == "" || !slices.Contains(r.more, plaincap) {
		t.Errorf("folders %s and %s, also checked %v", r.out, r.raw, r.more)
	}
	if want := [][2]string{{kindWith, kindChatFirst}, {kindWith, kindCap}, {kindChatFirst, kindCap}, {kindCap, kindWithout}}; !reflect.DeepEqual(pairs, want) {
		t.Errorf("the pairs are %v", pairs)
	}
	// A repeat comes after the other runs of its seed, and a valid run has none.
	done := []runRecord{{Name: names[0], loadedFor: fileFor(names[0], false)}, {Name: names[1], loadedFor: fileFor(names[1], false), Valid: true}}
	for _, tt := range []struct {
		name  string
		again bool
		ok    bool
	}{{names[0], true, false}, {names[1], true, false}, {names[2], false, true}, {names[3], false, false}} {
		if j, _ := find(capPlan(), tt.name); (mayRun(capPlan(), done, j, tt.again) == nil) != tt.ok {
			t.Errorf("%s, again %v: want %v", tt.name, tt.again, tt.ok)
		}
	}
}

func TestRunsThroughThePlainCap(t *testing.T) {
	for _, tt := range []struct {
		mode, kind string
		want       string // the problem, or empty for a valid run
		noFile     bool
	}{
		{mode: "ok", kind: kindCap},
		{mode: "ok", kind: kindChatFirst},
		{mode: "forgets its line", kind: kindChatFirst, want: "chat_first is false, want true", noFile: true},
		{mode: "logs nothing", kind: kindCap, want: "the provider counted 1 calls and the plain cap logged 0"},
		{mode: "aegis crashes", kind: kindCap, want: "the plain cap ended by itself"}, // the load generator hits it once
	} {
		t.Run(tt.mode+", "+tt.kind, func(t *testing.T) {
			r := capRunner(t, tt.mode)
			err := r.do(t.Context(), capJob(tt.kind, 9), false, false, nil)
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "AEGIS") {
				t.Errorf("AEGIS was not there: %v", err)
			}
			if portUsed(r.aegis) || portUsed(r.provider) {
				t.Error("a program is still running")
			}
			records, _ := loadRecords(r.out)
			if tt.noFile {
				if len(records) != 0 {
					t.Errorf("records %+v", records)
				}
				return
			}
			if len(records) != 1 || records[0].Valid != (tt.want == "") {
				t.Fatalf("records %+v", records)
			}
			rec := records[0]
			if rec.Cap == nil || rec.Calls != nil || rec.Log != nil || rec.Crashed || rec.Settings != "" || rec.Hashes[plaincap] == "" || rec.Hashes["aegis"] == "" {
				t.Fatalf("record %+v", rec)
			}
			if rec.Cap.StartUp["chat_first"] != (tt.kind == kindChatFirst) {
				t.Errorf("start-up log %v", rec.Cap.StartUp)
			}
			if tt.mode == "ok" && (rec.Cap.Calls != capCalls{1, 1, 0} || rec.Cap.ForPlace != waits{1, 1.5} || rec.Cap.Reasons["forwarded"] != 1) {
				t.Errorf("%+v", rec.Cap)
			}
		})
	}
}

// The programs must be the measured ones, and the plain cap must stay the same.
func TestCapProgramsMayNotChange(t *testing.T) {
	r := capRunner(t, "ok")
	aegis, capped := capJob(kindWith, 9), capJob(kindCap, 9)
	hashes, err := r.hashes(aegis)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"aegis", "aegis settings", "loadgen", "mockprovider", "scenario", plaincap} {
		if hashes[name] == "" {
			t.Errorf("no hash of %s", name)
		}
	}
	comparison, page := t.TempDir(), t.TempDir()
	save := func(folder, name, change string) {
		h := maps.Clone(hashes)
		if change != "" {
			h[change] = "other"
		}
		if err := writeRecord(filepath.Join(folder, "run-"+name+".json"), runRecord{Name: name, Valid: true, Hashes: h}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		published, measured, want string
	}{
		{"", "", ""},
		{"aegis", "", ""}, // the published AEGIS had no metrics page
		{"", "aegis", "aegis is not"},
		{"loadgen", "", "loadgen is not"},
		{"mockprovider", "", "mockprovider is not"},
		{"scenario", "", "scenario is not"},
		{"aegis settings", "", "aegis settings is not"},
	} {
		save(comparison, "delay-short-1", tt.published)
		save(page, "trial-seed101", tt.measured)
		if err := r.asMeasured(aegis, comparison, page); (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%+v: %v", tt, err)
		}
	}
	if err := r.asMeasured(capped, comparison, t.TempDir()); err == nil {
		t.Error("no record of the measured AEGIS, and nobody minded")
	}
	now, before := runRecord{Hashes: hashes}, runRecord{Hashes: maps.Clone(hashes)}
	if err := r.beforeStart(t.Context(), now, []runRecord{before}); err != nil {
		t.Error(err)
	}
	before.Hashes[plaincap] = "other"
	if err := r.beforeStart(t.Context(), now, []runRecord{before}); err == nil || !strings.Contains(err.Error(), "plaincap has changed") {
		t.Errorf("another plain cap: %v", err)
	}
}

// "Better" needs every seed, and ranges that do not even touch.
func TestJudge(t *testing.T) {
	less, more := measure{better: -1}, measure{better: 1}
	for _, tt := range []struct {
		name string
		m    measure
		a, b []float64
		want string
	}{
		{"less is better", less, []float64{1, 2, 3}, []float64{4, 5, 6}, "better"},
		{"the other way round", less, []float64{4, 5, 6}, []float64{1, 2, 3}, "worse"},
		{"more is better", more, []float64{4, 5, 6}, []float64{1, 2, 3}, "better"},
		{"better in every seed, but the ranges overlap", less, []float64{1, 2, 5}, []float64{2, 4, 6}, "no clear difference"},
		{"the ranges touch", less, []float64{1, 2, 3}, []float64{3, 4, 5}, "no clear difference"},
		{"the same", less, []float64{0, 0, 0}, []float64{0, 0, 0}, "no clear difference"},
		{"a run is missing", less, []float64{1, 2}, []float64{4, 5, 6}, "a run is missing"},
		{"no value", less, []float64{1, 2, 3}, []float64{4, 5, math.NaN()}, "a run is missing"},
		{"not to be judged", measure{}, []float64{1, 2, 3}, []float64{4, 5, 6}, "not judged"},
	} {
		s := &runSet{seeds: []uint64{301, 302, 303}}
		for i, n := range tt.a {
			s.put("a", s.seeds[i], one{res: &result{LatestStart: n}})
		}
		for i, n := range tt.b {
			s.put("b", s.seeds[i], one{res: &result{LatestStart: n}})
		}
		tt.m.of = func(o one) value { return number(o.res.LatestStart, "%.0f") } // any number will do
		if got := s.judge(tt.m, "a", "b"); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestWhyNoAnswer(t *testing.T) {
	for _, tt := range []struct {
		c    chatRequest
		t    chatTries
		want string
	}{
		{chatRequest{End: "answered", Status: 200}, chatTries{1, nil}, ""},
		{chatRequest{End: "left"}, chatTries{0, nil}, ""},
		{chatRequest{End: "refused", Status: 503}, chatTries{3, []string{"failed", "failed", "retry_limit"}}, "refused with 503 (retry_limit)"},
		{chatRequest{End: "failed", Status: 500}, chatTries{3, []string{"failed", "failed", "failed"}}, "failed with 500"},
		{chatRequest{End: "failed"}, chatTries{3, nil}, "connection failed"},
		{chatRequest{End: "unfinished"}, chatTries{0, nil}, "cut off at 120 s before the app had a free connection"},
		{chatRequest{End: "unfinished"}, chatTries{1, nil}, "cut off at 120 s while waiting for an answer"},
		{chatRequest{End: "unfinished"}, chatTries{2, []string{"failed"}}, "cut off at 120 s while waiting for an answer"},
		{chatRequest{End: "unfinished"}, chatTries{1, []string{"failed"}}, "cut off at 120 s between two tries"},
	} {
		if got := tt.t.whyNoAnswer(tt.c); got != tt.want {
			t.Errorf("%+v %+v: %q, want %q", tt.c, tt.t, got, tt.want)
		}
	}
}

// The new tables, made from the published runs as if they had the new seeds.
// They must give the figures that results/COMPARISON.md reports.
func TestCapTables(t *testing.T) {
	published, folder := filepath.Join("..", "..", "results", "comparison"), t.TempDir()
	records, err := loadRecords(published)
	if err != nil {
		t.Fatal(err)
	}
	from := map[string]string{kindAlone: kindAlone, kindWithout: kindWithout, kindCap: kindWithout, kindChatFirst: kindWith, kindWith: kindWith}
	for _, j := range capPlan() {
		rec := *usable(records, fmt.Sprintf("seed%d-%s", j.Seed-300, from[j.Kind]))
		data, err := os.ReadFile(filepath.Join(published, rec.Result))
		if err != nil {
			t.Fatal(err)
		}
		rec.Name, rec.Kind, rec.Seed = j.Name, j.Kind, j.Seed
		if err := writeRecord(filepath.Join(folder, fileFor(j.Name, false)), rec); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, rec.Result), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := printCapTables(&out, folder, published); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| 1 | Chat p95 against chat alone | - | 3.744x to 5.184x, missed | 3.744x to 5.184x, missed | 1.273x to 1.542x, met | 1.273x to 1.542x, met |",
		"| 2 | Chat refused (429, 503, 504) | 0 | 11 to 15, missed | 11 to 15, missed | 0, met | 0, met |",
		"| 4 | Calls over the budget of 30 | - | 30, missed | 30, missed | 0, met | 0, met |",
		"| 8 | Batch share of the leftover room | - | 75.0% to 93.5%, met | 75.0% to 93.5%, met | 69.9% to 74.9%, met | 69.9% to 74.9%, met |",
		"| 1 | Chat p95 against chat alone | no clear difference | better | better | no clear difference |",
		"| 8 | Batch share of the leftover room | no clear difference | worse | worse | no clear difference |",
		"| Chat alone, p95 (within 5% of the range) | 1.939 s to 2.002 s | 1.939 s to 2.002 s | yes |",
		"| AEGIS, target 6: Repeats divided by originals | 6.8% to 7.0%, met | 6.8% to 7.0%, met | yes |",
		"refused with 503 (retry_limit)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("not in the tables: %s", want)
		}
	}
	if strings.Contains(out.String(), "no valid run") || strings.Contains(out.String(), "unknown") || strings.Contains(out.String(), "| no |") {
		t.Error("a table has a gap")
	}

	// Without one of the runs nothing may look complete.
	if err := os.Remove(filepath.Join(folder, fileFor("seed302-chat-first", false))); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := printCapTables(&out, folder, published); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(a run is missing), not shown", "| 1 | Chat p95 against chat alone | a run is missing | better |"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("not in the tables: %s", want)
		}
	}
}

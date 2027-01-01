package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/metrics"
)

const (
	fakeRequest = `{"msg":"request","reason":"forwarded","status":200,"time_ms":700,"tenant":"chat","priority":"interactive","provider_call":"finished","provider_status":200,"provider_ms":690,"tokens_used":100,"reservation":"used","tries":1,"turn":"chat"}`
	fakeRecord  = `{"kind":"chat","start_ns":0,"stop_ns":1500000000,"outcome":"finished","status":200,"output_tokens":100}`
)

// Copies of this test program also play an AEGIS that has the pages. This runs
// before TestMain, which plays the other programs.
func init() {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	mode := os.Getenv("FAKE_MODE")
	if name != publishedAegis && (name != "aegis" || !strings.HasPrefix(mode, "pages")) {
		return
	}
	first := startUp(filepath.Base(os.Args[2]))
	first["msg"] = "aegis started"
	line, _ := json.Marshal(first)
	fmt.Fprintf(os.Stderr, "%s\n%s\n", line, fakeRequest)
	counters := metrics.New([]string{"agents"}, time.Now)
	var rec metrics.Record
	_ = json.Unmarshal([]byte(fakeRequest), &rec)
	counters.Count(rec)
	if mode == "pages miscount" {
		counters.Count(rec)
	}
	serve(os.Getenv("FAKE_AEGIS"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name == publishedAegis {
			os.Exit(2) // nobody may read pages from the old program
		}
		_, _ = w.Write(counters.Text(metrics.Now{}))
	}))
}

func TestMetricsPlan(t *testing.T) {
	var names []string
	for _, j := range metricsPlan() {
		names = append(names, j.Name)
		if j.Settings != settingsMain || j.Seed != trialSeed || j.Watch == (j.Old || j.Shots) {
			t.Errorf("%+v", j)
		}
	}
	want := strings.Fields(`delay-new-short-1 delay-new-long-1 delay-old-short delay-new-long-2 delay-new-long-3 delay-old-long
		delay-new-long-4 delay-new-short-2 trial-seed101`)
	if !reflect.DeepEqual(names, want) {
		t.Errorf("the order is %v", names)
	}
	// The delay parts send exactly what the published ones sent.
	for _, j := range metricsPlan()[:8] {
		old, _ := find(plan(), "delay-"+j.Part+"-1")
		if !slices.Equal(j.Traffic, old.Traffic) || !slices.Equal(j.Provider, old.Provider) || j.Settings != old.Settings {
			t.Errorf("%s: %v %v, published: %v %v", j.Name, j.Traffic, j.Provider, old.Traffic, old.Provider)
		}
	}
	r := newMetricsRunner(&bytes.Buffer{})
	if r.pause != time.Minute || r.leastLooks != 30 || r.every != 3*time.Second || strings.Contains(r.out+r.raw, "comparison") {
		t.Errorf("%+v", r)
	}
	// One repeat, and only of a part that was not valid.
	done := []runRecord{{Name: want[0], loadedFor: fileFor(want[0], false), Valid: true}, {Name: want[1], loadedFor: fileFor(want[1], false)}}
	for _, tt := range []struct {
		name  string
		again bool
		ok    bool
	}{{want[0], true, false}, {want[1], true, true}, {want[2], false, true}, {want[3], false, false}, {"trial-seed101", false, false}} {
		j, _ := find(metricsPlan(), tt.name)
		if err := mayRun(metricsPlan(), done, j, tt.again); (err == nil) != tt.ok {
			t.Errorf("%s, again %v: %v", tt.name, tt.again, err)
		}
	}
}

func pagesRunner(t *testing.T, mode string) *runner {
	t.Helper()
	r := fakeRunner(t, mode, 1, charger)
	r.every, r.leastLooks, r.openPage = 5*time.Millisecond, 1, 0
	old, self := publishedAegis, "aegis"
	if runtime.GOOS == "windows" {
		old, self = old+".exe", self+".exe"
	}
	data, err := os.ReadFile(filepath.Join(r.bin, self))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.bin, old), data, 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunsWithThePages(t *testing.T) {
	for _, tt := range []struct {
		name, mode, job string
		looks           int
		want            string
		page            bool
	}{
		{"new part", "pages", "delay-new-short-1", 1, "", true},
		{"old part", "pages", "delay-old-short", 1, "", false},
		{"trial", "pages", "trial-seed101", 1, "", true},
		{"read too seldom", "pages", "delay-new-long-1", 100_000, "fewer than 100000", true},
		{"wrong counters", "pages miscount", "delay-new-short-1", 1, "and the log says", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := pagesRunner(t, tt.mode)
			r.leastLooks = tt.looks
			j, at := find(metricsPlan(), tt.job)
			if at < 0 {
				t.Fatal("no such run")
			}
			err := r.do(t.Context(), j, false, false, nil)
			if portUsed(r.aegis) || portUsed(r.provider) {
				t.Error("a program is still running")
			}
			records, _ := loadRecords(r.out)
			if len(records) != 1 {
				t.Fatalf("%d records, %v", len(records), err)
			}
			rec := records[0]
			problems := strings.Join(rec.Problems, "; ")
			if j.Kind == kindDelay {
				// The played provider records no delay test, so a difference with
				// the provider is right here.
				if !strings.Contains(problems, "provider") {
					t.Errorf("problems %q", problems)
				}
			} else if err != nil || !rec.Valid {
				t.Errorf("%v %q", err, problems)
			}
			if tt.want == "" && (strings.Contains(problems, "log says") || strings.Contains(problems, "pages")) || !strings.Contains(problems, tt.want) {
				t.Errorf("problems %q, want %q", problems, tt.want)
			}
			if (rec.Pages != nil) != tt.page || (rec.Program == publishedAegis) != j.Old {
				t.Errorf("pages %+v, program %q", rec.Pages, rec.Program)
			}
			if tt.page && (rec.Pages.Rows != 419 || rec.Pages.Failed != 0 || rec.Pages.Equal != (tt.mode == "pages") || (rec.Pages.Looks > 0) != j.Watch) {
				t.Errorf("pages %+v", rec.Pages)
			}
		})
	}
}

// Old and new take turns, but neither may change on the way.
func TestTwoVersionsOfAegis(t *testing.T) {
	r := fakeRunner(t, "ok", 1, charger)
	of := func(aegis, program string) runRecord {
		return runRecord{Program: program, Hashes: map[string]string{"scenario": "a", "aegis": aegis, "loadgen": "c", "mockprovider": "d"}}
	}
	earlier := []runRecord{of("new", ""), of("old", publishedAegis)}
	for _, tt := range []struct {
		rec runRecord
		ok  bool
	}{{of("new", ""), true}, {of("old", publishedAegis), true}, {of("newer", ""), false}, {of("other", publishedAegis), false}} {
		if err := r.beforeStart(t.Context(), tt.rec, earlier); (err == nil) != tt.ok {
			t.Errorf("%+v: %v", tt.rec, err)
		}
	}
}

func TestAsPublished(t *testing.T) {
	r := pagesRunner(t, "pages")
	folder := t.TempDir()
	newPart, _ := find(metricsPlan(), "delay-new-short-1")
	oldPart, _ := find(metricsPlan(), "delay-old-short")
	hashes, err := r.hashes(newPart)
	if err != nil {
		t.Fatal(err)
	}
	save := func(change string) {
		h := map[string]string{}
		for k, v := range hashes {
			h[k] = v
		}
		if change != "" {
			h[change] = "other"
		}
		if err := writeRecord(filepath.Join(folder, "run-delay-short-1.json"), runRecord{Name: "delay-short-1", Valid: true, Hashes: h}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		change     string
		new1, old1 bool
	}{{"", true, true}, {"aegis", true, false}, {"loadgen", false, false}, {"mockprovider", false, false}, {"scenario", false, false}, {"aegis settings", false, false}} {
		save(tt.change)
		if err := r.asPublished(newPart, folder); (err == nil) != tt.new1 {
			t.Errorf("%q changed, new: %v", tt.change, err)
		}
		if err := r.asPublished(oldPart, folder); (err == nil) != tt.old1 {
			t.Errorf("%q changed, old: %v", tt.change, err)
		}
	}
}

func TestCountersAgainstTheProvider(t *testing.T) {
	text := func(recs ...metrics.Record) []byte {
		c := metrics.New(nil, time.Now)
		for _, rec := range recs {
			c.Count(rec)
		}
		return c.Text(metrics.Now{})
	}
	good := metrics.Record{Reason: "forwarded", Status: 200, Tenant: "chat", Priority: "interactive", CallStatus: 200, Tries: 1, Reservation: "used"}
	left := metrics.Record{Reason: "client_left", Tenant: "chat", Priority: "interactive", Tries: 1, Reservation: "kept"}
	turn := metrics.Record{Reason: "forwarded", Status: 429, Tenant: "agents", Priority: "agent", CallStatus: 429, Tries: 1, Reservation: "returned"}
	ok, gone := providerRecord{Kind: "chat", Status: 200}, providerRecord{Kind: "chat"}
	run := providerRecord{Kind: "agent", RunID: "r", Status: 429}
	for _, tt := range []struct {
		name    string
		text    []byte
		records []providerRecord
		want    string
	}{
		{"equal", text(good, left, turn), []providerRecord{ok, gone, run}, ""},
		{"sent past AEGIS on purpose", text(good), []providerRecord{ok, {Kind: "delay-direct", Status: 200}}, ""},
		{"it never arrived", text(good, left), []providerRecord{ok}, ""},
		{"finished although the client left", text(good, left), []providerRecord{ok, ok}, ""},
		{"counted twice", text(good, good), []providerRecord{ok}, "the counters have 2 calls"},
		{"not counted", text(good), []providerRecord{ok, ok}, "missing in the counters"},
		{"another answer", text(good), []providerRecord{{Kind: "chat", Status: 500}}, "the counters have 1 calls"},
		{"a kind nobody knows", text(good), []providerRecord{ok, {Kind: "x", Status: 200}}, "do not know"},
	} {
		_, problems := againstProvider(tt.text, tt.records)
		if got := strings.Join(problems, "; "); (got == "") != (tt.want == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestAPageThatFails(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n++; n == 3 {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	r := newMetricsRunner(&bytes.Buffer{})
	r.aegis, r.every = strings.TrimPrefix(srv.URL, "http://"), time.Millisecond
	stop := r.beside(t.Context(), job{Watch: true})
	time.Sleep(300 * time.Millisecond)
	if seen := stop(); seen.Failed != 1 || seen.Looks < 3 {
		t.Errorf("%+v", seen)
	}
}

// The limits of 5 ms and of 0.5 ms above the old part, exactly at their edges.
func TestMetricsTables(t *testing.T) {
	folder := t.TempDir()
	write := func(median, p95 float64, without string) string {
		for i, j := range metricsPlan()[:8] {
			if j.Name == without {
				os.Remove(filepath.Join(folder, fileFor(j.Name, false)))
				continue
			}
			m, p := 1.2, 1.6
			if !j.Old {
				m, p = median, p95
			}
			part := fmt.Sprintf(`{"paths":{"direct":{"requests":55,"median_ms":0.6,"p95_ms":0.8},"aegis":{"requests":55,"median_ms":%v,"p95_ms":%v}}}`, m, p)
			file := fmt.Sprintf("part-%d.json", i)
			if err := os.WriteFile(filepath.Join(folder, file), []byte(part), 0o600); err != nil {
				t.Fatal(err)
			}
			rec := runRecord{Name: j.Name, Kind: j.Kind, Valid: true, Result: file, Started: time.Unix(int64(i), 0)}
			if j.Watch {
				rec.Pages = &pageCheck{Looks: 37, Rows: 419, Equal: true}
			}
			if err := writeRecord(filepath.Join(folder, fileFor(j.Name, false)), rec); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		if err := printMetricsTables(&out, folder, saved); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for _, tt := range []struct {
		median, p95 float64
		without     string
		under5      string
		near        string
	}{
		{1.3, 1.7, "", met, met}, {1.7, 4.999, "", met, met}, {1.701, 1.8, "", met, missed}, {1.3, 5, "", missed, met},
		{1.3, 1.7, "delay-new-long-4", notShown, notShown}, {1.3, 1.7, "delay-old-long", met, notShown},
	} {
		text := write(tt.median, tt.p95, tt.without)
		want := fmt.Sprintf("under 5 ms: **%s**. Every new median at most 0.5 ms above the old part: **%s**", tt.under5, tt.near)
		if !strings.Contains(text, want) {
			t.Errorf("%+v: want %q in\n%s", tt, want, text)
		}
	}
	text := write(1.3, 1.7, "")
	for _, want := range []string{"| 2.503 s | no valid run |", "| 1.283x |", "| 7.0% |", "| 67.4% |", "| 5.088 s |"} { // the figures of the trial of 2026-12-26
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
}

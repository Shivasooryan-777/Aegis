package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/metrics"
)

// This plan measures the delay again, now with the metrics page, and checks the
// counters against the log and the provider. It has its own folders and never
// writes into those of the comparison.

const (
	publishedAegis = "aegis-published" // the program of results/COMPARISON.md
	kindTrial      = "full-trial"      // all traffic of the frozen load, seed 101
	medianLimit    = 0.5               // ms that a new median may be above the old one
)

// Fixed before the first run. The old program runs in between, so that both are
// measured on the same day and under the same conditions.
func metricsPlan() []job {
	var list []job
	for _, name := range []string{"new-short-1", "new-long-1", "old-short", "new-long-2", "new-long-3", "old-long", "new-long-4", "new-short-2"} {
		part := "long"
		if strings.Contains(name, "short") {
			part = "short"
		}
		j := newJob("delay-"+name, kindDelay, trialSeed, part)
		j.Old = strings.HasPrefix(name, "old")
		j.Watch = !j.Old
		list = append(list, j)
	}
	trial := newJob("trial-seed101", kindTrial, trialSeed, "")
	trial.Settings, trial.Shots = settingsMain, true
	trial.Traffic[1] = "full-trial"
	return append(list, trial)
}

func newMetricsRunner(out io.Writer) *runner {
	r := newRunner(out)
	r.out, r.raw = filepath.Join("results", "metrics"), filepath.Join(".cache", "compare-metrics")
	return r
}

func metricsCommand(ctx context.Context, args []string, out io.Writer) error {
	r := newMetricsRunner(out)
	published := filepath.Join("results", "comparison")
	switch {
	case len(args) == 1 && args[0] == "list":
		return printPlan(out, metricsPlan(), r.out)
	case len(args) == 2 && args[0] == "run":
		return r.runMetrics(ctx, args[1], false, published)
	case len(args) == 3 && args[0] == "run" && args[2] == "-again":
		return r.runMetrics(ctx, args[1], true, published)
	case len(args) == 1 && args[0] == "tables":
		return printMetricsTables(out, r.out, filepath.Join("results", "runs"))
	}
	return errors.New("usage:\n" + usage)
}

func (r *runner) runMetrics(ctx context.Context, name string, again bool, published string) error {
	j, at := find(metricsPlan(), name)
	if at < 0 {
		return fmt.Errorf("%q is not in the plan; see: compare metrics list", name)
	}
	earlier, err := loadRecords(r.out)
	if err != nil {
		return err
	}
	if err := mayRun(metricsPlan(), earlier, j, again); err != nil {
		return err
	}
	if err := r.asPublished(j, published); err != nil {
		return err
	}
	return r.do(ctx, j, again, false, earlier)
}

// asPublished checks that everything but the new AEGIS is what the published
// comparison used, byte for byte.
func (r *runner) asPublished(j job, folder string) error {
	records, err := loadRecords(folder)
	if err != nil {
		return err
	}
	with, at := find(plan(), "delay-short-1")
	i := slices.IndexFunc(records, func(rec runRecord) bool { return rec.Name == with.Name })
	if at < 0 || i < 0 {
		return errors.New("the published comparison was not found")
	}
	now, err := r.hashes(j)
	if err != nil {
		return err
	}
	for _, what := range slices.Sorted(maps.Keys(now)) {
		if what == "aegis" && !j.Old {
			continue
		}
		if now[what] != records[i].Hashes[what] {
			return fmt.Errorf("%s is not the one of the published comparison", what)
		}
	}
	return nil
}

// pageCheck is what was seen of the pages in one run.
type pageCheck struct {
	Looks    int       `json:"looks_during_the_run"` // each one reads /status/data and /metrics
	Failed   int       `json:"looks_that_failed"`
	Slowest  float64   `json:"slowest_page_ms"`
	Rows     int       `json:"rows"`
	Equal    bool      `json:"counters_equal_the_log"`
	Provider []callRow `json:"calls_by_answer"`
}

// callRow compares one kind of answer with what the provider counted.
type callRow struct {
	Priority string `json:"priority"`
	Answer   string `json:"answer"`
	Counter  int    `json:"aegis_counters"`
	Provider int    `json:"provider"`
}

// beside starts what has to go on during the traffic: reading the pages, or
// saying when to take a screenshot. The function that it returns ends it. It
// returns nil if this run has nothing to do with the pages.
func (r *runner) beside(ctx context.Context, j job) (stop func() *pageCheck) {
	if !j.Watch && !j.Shots {
		return func() *pageCheck { return nil }
	}
	seen := &pageCheck{}
	if j.Shots {
		fmt.Fprintf(r.print, "\nOPEN http://%s/status NOW. The traffic starts in %.0f s.\n\n", r.aegis, r.openPage.Seconds())
		select {
		case <-time.After(r.openPage):
		case <-ctx.Done():
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if j.Watch {
			r.watch(ctx, seen)
			return
		}
		for _, at := range []time.Duration{60 * time.Second, 35 * time.Second} { // 60 and 95 s after the start
			select {
			case <-time.After(at):
				fmt.Fprint(r.print, "\n>>> SCREENSHOT NOW <<<\n\n")
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() *pageCheck {
		cancel()
		<-done
		return seen
	}
}

// watch reads the pages as an open browser tab and a monitoring tool would.
func (r *runner) watch(ctx context.Context, seen *pageCheck) {
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 2500 * time.Millisecond}
	defer client.CloseIdleConnections()
	next := time.NewTicker(r.every)
	defer next.Stop()
	for {
		ok := true
		for _, path := range []string{"/status/data", "/metrics"} {
			began := time.Now()
			_, err := readPage(client, "http://"+r.aegis+path)
			seen.Slowest = max(seen.Slowest, math.Round(float64(time.Since(began).Microseconds())/10)/100)
			ok = ok && err == nil
		}
		if seen.Looks++; !ok {
			seen.Failed++
		}
		select {
		case <-next.C:
		case <-ctx.Done():
			return
		}
	}
}

func readPage(client *http.Client, url string) ([]byte, error) {
	res, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s gave status %d", url, res.StatusCode)
	}
	return io.ReadAll(res.Body)
}

// checkCounters reads /metrics once all traffic has ended. Every counter must
// equal the log, and the calls must equal the provider's own records.
func (r *runner) checkCounters(seen *pageCheck, raw, aegisLog string) []string {
	text, err := readPage(&http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 5 * time.Second}, "http://"+r.aegis+"/metrics")
	if err == nil {
		err = os.WriteFile(filepath.Join(raw, "metrics.txt"), text, 0o644)
	}
	if err != nil {
		return []string{"the counters could not be read at the end"}
	}
	log, err := os.Open(aegisLog)
	if err != nil {
		return []string{"AEGIS's log could not be read"}
	}
	defer log.Close()
	differ, rows, err := againstLog(text, log)
	if err != nil {
		return []string{err.Error()}
	}
	seen.Rows, seen.Equal = rows, len(differ) == 0
	var records struct {
		Records []providerRecord `json:"records"`
	}
	if err := readJSON(filepath.Join(raw, "records.json"), &records); err != nil {
		return append(differ, "the provider's records could not be read")
	}
	calls, problems := againstProvider(text, records.Records)
	seen.Provider = calls
	return append(differ, problems...)
}

// againstLog counts the lines of the log again, in a fresh set of counters, and
// compares every counter that has gone up since the start.
func againstLog(text []byte, log io.Reader) (differ []string, rows int, err error) {
	got, err := metrics.Read(text)
	if err != nil {
		return nil, 0, fmt.Errorf("the counters cannot be read: %w", err)
	}
	var named []string
	for _, row := range got {
		if tenant, is := strings.CutPrefix(row.Labels, `tenant="`); is && row.Name == "aegis_unlabelled_requests_total" && !strings.HasPrefix(tenant, "(") {
			named = append(named, strings.TrimSuffix(tenant, `"`))
		}
	}
	again := metrics.New(named, time.Now)
	lines := bufio.NewScanner(log)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var line struct {
			Msg string `json:"msg"`
			metrics.Record
		}
		if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
			return nil, 0, fmt.Errorf("a line of AEGIS's log cannot be read: %w", err)
		}
		if line.Msg == "request" {
			again.Count(line.Record)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, 0, err
	}
	want := map[string]float64{}
	list, err := metrics.Read(again.Text(metrics.Now{}))
	if err != nil {
		return nil, 0, err
	}
	for _, row := range list {
		want[row.Name+"{"+row.Labels+"}"] = row.Value
	}
	if len(want) != len(got) {
		differ = append(differ, fmt.Sprintf("there are %d rows, want %d", len(got), len(want)))
	}
	for _, row := range got {
		if name := row.Name + "{" + row.Labels + "}"; row.Counter && math.Abs(row.Value-want[name]) > 1e-6 {
			differ = append(differ, fmt.Sprintf("%s is %v, and the log says %v", name, row.Value, want[name]))
		}
	}
	return differ, len(got), nil
}

// answerOf is the name that the counters use for a status.
func answerOf(status int) string {
	switch {
	case status == 0:
		return "no_answer"
	case status == http.StatusTooManyRequests:
		return "429"
	}
	return fmt.Sprintf("%dxx", status/100)
}

// againstProvider compares the calls in the counters with the provider's
// records. They may differ only by calls for which AEGIS got no answer: the
// provider may never have seen one of those, or may have finished it unheard.
func againstProvider(text []byte, records []providerRecord) (list []callRow, problems []string) {
	rows, err := metrics.Read(text)
	if err != nil {
		return nil, []string{"the counters cannot be read"}
	}
	provider := map[[2]string]int{}
	for _, one := range records {
		priority := map[string]string{"chat": "interactive", "delay-aegis": "interactive", "batch": "batch"}[one.Kind]
		if one.RunID != "" {
			priority = "agent"
		}
		if one.Kind == "delay-direct" { // sent past AEGIS on purpose
			continue
		}
		provider[[2]string{priority, answerOf(one.Status)}]++
	}
	unanswered, surplus := map[string]int{}, map[string]int{}
	for _, row := range rows {
		if row.Name != "aegis_provider_calls_total" {
			continue
		}
		var key [2]string
		if _, err := fmt.Sscanf(strings.ReplaceAll(row.Labels, ",", " "), "priority=%q result=%q", &key[0], &key[1]); err != nil {
			return nil, []string{"the counters cannot be read"}
		}
		n, theirs := int(row.Value), provider[key]
		delete(provider, key)
		if n+theirs > 0 {
			list = append(list, callRow{key[0], key[1], n, theirs})
		}
		switch {
		case key[1] == "no_answer":
			unanswered[key[0]] = n
			surplus[key[0]] += theirs
		case n > theirs:
			problems = append(problems, fmt.Sprintf("the counters have %d calls of %s with %s, and the provider %d", n, key[0], key[1], theirs))
		default:
			surplus[key[0]] += theirs - n
		}
	}
	for priority, n := range surplus {
		if n > unanswered[priority] {
			problems = append(problems, fmt.Sprintf("the provider had %d calls of %s that are missing in the counters", n-unanswered[priority], priority))
		}
	}
	for key, n := range provider {
		problems = append(problems, fmt.Sprintf("the provider had %d calls of %q with %s that the counters do not know", n, key[0], key[1]))
	}
	slices.Sort(problems)
	return list, problems
}

// The earlier runs that the new trial is shown beside. The latter was made on
// battery, and both before the metrics page.
const (
	earlierAlone = "20261223-153312-tuning-chat-seed101.json"
	earlierTrial = "20261226-062258-full-trial-all-seed101.json"
)

func printMetricsTables(w io.Writer, folder, earlier string) error {
	records, err := loadRecords(folder)
	if err != nil {
		return err
	}
	writeRuns(w, records)
	if err := writeBoth(w, folder, records); err != nil {
		return err
	}
	writePages(w, records)
	return writeTrial(w, folder, earlier, records)
}

// writeBoth sets the new parts against the old ones and gives both verdicts.
func writeBoth(w io.Writer, folder string, records []runRecord) error {
	parts := map[string]delayPart{}
	writeHead(w, "Delay added by AEGIS", "Part", "Way", "Requests", "Median", "p95", "Slowest", "p95 under 5 ms", "Median at most 0.5 ms above the old part")
	for _, j := range metricsPlan() {
		rec := usable(records, j.Name)
		if j.Kind != kindDelay || rec == nil {
			continue
		}
		var part delayPart
		if err := readJSON(filepath.Join(folder, rec.Result), &part); err != nil {
			return err
		}
		parts[j.Name] = part
	}
	under5, near := met, met
	for _, j := range metricsPlan() {
		if j.Kind != kindDelay {
			continue
		}
		part, there := parts[j.Name]
		old, oldThere := parts["delay-old-"+j.Part]
		if !there {
			writeRow(w, []string{j.Name, "no valid run", "-", "-", "-", "-", notShown, notShown})
		}
		if !j.Old {
			under5 = worse(under5, there, part.Paths["aegis"].P95 < 5)
			near = worse(near, there && oldThere, part.Paths["aegis"].Median <= old.Paths["aegis"].Median+medianLimit)
		}
		for _, way := range []string{"direct", "aegis"} {
			p, first, second := part.Paths[way], "-", "-"
			if !there {
				continue
			}
			if way == "aegis" && !j.Old {
				first = worse(met, true, p.P95 < 5)
				second = fmt.Sprintf("%s (%+.3f ms)", worse(met, oldThere, p.Median <= old.Paths[way].Median+medianLimit), p.Median-old.Paths[way].Median)
			}
			writeRow(w, []string{j.Name, way, fmt.Sprint(p.Requests), fmt.Sprintf("%.3f ms", p.Median), fmt.Sprintf("%.3f ms", p.P95),
				fmt.Sprintf("%.3f ms", p.Slowest), first, second})
		}
	}
	fmt.Fprintf(w, "\nTarget 7, every new part under 5 ms: **%s**. Every new median at most 0.5 ms above the old part: **%s**.\n", under5, near)
	return nil
}

// worse keeps the worst verdict: a miss counts more than a missing part.
func worse(so string, there, ok bool) string {
	switch {
	case so == missed || there && !ok:
		return missed
	case !there:
		return notShown
	}
	return so
}

func writePages(w io.Writer, records []runRecord) {
	writeHead(w, "The pages", "Run", "Looks", "Failed", "Slowest page", "Rows", "Counters equal the log")
	var trial *pageCheck
	for _, rec := range records {
		if p := rec.Pages; p != nil {
			writeRow(w, []string{rec.Name, fmt.Sprint(p.Looks), fmt.Sprint(p.Failed), fmt.Sprintf("%.2f ms", p.Slowest), fmt.Sprint(p.Rows), fmt.Sprint(p.Equal)})
			if rec.Kind == kindTrial {
				trial = p
			}
		}
	}
	if trial == nil {
		return
	}
	writeHead(w, "Calls to the provider in the trial", "Priority", "Answer", "AEGIS's counters", "Provider's records")
	for _, c := range trial.Provider {
		writeRow(w, []string{c.Priority, c.Answer, fmt.Sprint(c.Counter), fmt.Sprint(c.Provider)})
	}
}

// writeTrial shows the trial beside the earlier one. It gives each target's
// limit but no verdict: one run proves nothing new about a target.
func writeTrial(w io.Writer, folder, earlier string, records []runRecord) error {
	alone, err := readResult(filepath.Join(earlier, earlierAlone))
	if err != nil {
		return err
	}
	before, err := readResult(filepath.Join(earlier, earlierTrial))
	if err != nil {
		return err
	}
	var now *result
	if rec := usable(records, "trial-seed101"); rec != nil {
		if now, err = readResult(filepath.Join(folder, rec.Result)); err != nil {
			return err
		}
	}
	ratio := func(o one) value {
		return number(o.res.chatP95(partCounted)/alone.chatP95(partCounted), "%.3fx")
	}
	writeHead(w, "The trial, seed 101", "Target", "What", "Limit", "2026-12-26, on battery", "Now")
	for _, t := range []struct {
		number, what, limit string
		of                  func(o one) value
	}{
		{"1", "Chat p95", "-", p95Of},
		{"1", "Against chat alone, " + fmt.Sprintf("%.3f s", alone.chatP95(partCounted)), "at most 2x", ratio},
		{"2", "Chat refused (429, 503, 504)", "0", refusedOf},
		{"4", "Calls over the budget of 30", "0", overOf},
		{"5", "Requests after 5 identical tool calls", "0", afterLoopOf},
		{"6", "Repeats divided by originals", "at most 10%", repeatsOf},
		{"8", "Batch share of the leftover room", "at least 50%", shareOf},
		{"8", "Longest batch gap", "at most 15 s", gapOf},
	} {
		cell := func(res *result) string {
			if res == nil {
				return "no valid run"
			}
			return t.of(one{res: res}).text
		}
		writeRow(w, []string{t.number, t.what, t.limit, cell(before), cell(now)})
	}
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

// This plan asks how far a very simple limit gets: AEGIS against a plain cap on
// calls (cmd/plaincap), with new seeds. It has its own folders and never writes
// into those of the comparison.

const (
	plaincap      = "plaincap"   // the program
	kindCap       = "plain-cap"  // all traffic through it, in the order of arrival
	kindChatFirst = "chat-first" // the same, but chat has a line of its own
	firstCapSeed  = 301
)

// variants are the five things compared, in the order of the tables.
var variants = []struct{ kind, name, run string }{
	{kindAlone, "Chat alone", "chat-alone"},
	{kindWithout, "No proxy", "no-proxy"},
	{kindCap, "Plain cap", "plain-cap"},
	{kindChatFirst, "Chat first", "chat-first"},
	{kindWith, "AEGIS", "aegis"},
}

// pairs are judged with one rule. The main one comes at the start.
var pairs = [][2]string{{kindWith, kindChatFirst}, {kindWith, kindCap}, {kindChatFirst, kindCap}, {kindCap, kindWithout}}

func nameOf(kind string) string {
	for _, v := range variants {
		if v.kind == kind {
			return v.name
		}
	}
	return kind
}

func capJob(kind string, seed uint64) job {
	name := kind
	for _, v := range variants {
		if v.kind == kind {
			name = v.run
		}
	}
	j := newJob(fmt.Sprintf("seed%d-%s", seed, name), kind, seed, "")
	j.Cap = kind == kindCap || kind == kindChatFirst
	// The load generator refuses "comparison" on battery. A "full-trial" sends the
	// same frozen load at full length and differs in the label and that rule alone.
	j.Battery, j.Traffic[1] = true, "full-trial"
	j.Note = "plain cap session, on battery: " + j.Name
	if j.Cap { // the load generator writes "through: AEGIS" for any proxy
		j.Note += ", through cmd/plaincap and not through AEGIS"
	}
	return j
}

// capPlan was fixed before the first run. The order changes from seed to seed, so
// that no variant always runs last.
func capPlan() []job {
	var list []job
	for i, kinds := range [][]string{
		{kindAlone, kindWithout, kindCap, kindChatFirst, kindWith},
		{kindWith, kindChatFirst, kindCap, kindAlone, kindWithout},
		{kindCap, kindWithout, kindWith, kindChatFirst, kindAlone},
	} {
		for _, kind := range kinds {
			list = append(list, capJob(kind, firstCapSeed+uint64(i)))
		}
	}
	return list
}

func capTry() job {
	j := capJob(kindCap, trialSeed)
	j.Name = "try-plain-cap"
	j.Traffic[1] = "trial" // lasts 10 s
	j.Battery = false      // a try is no result, so the usual rule for tries is enough
	return j
}

func newCapRunner(out io.Writer) *runner {
	r := newRunner(out)
	r.out, r.raw, r.more = filepath.Join("results", plaincap), filepath.Join(".cache", "compare-plaincap"), []string{plaincap}
	return r
}

func capCommand(ctx context.Context, args []string, out io.Writer) error {
	r := newCapRunner(out)
	comparison, page := filepath.Join("results", "comparison"), filepath.Join("results", "metrics")
	switch {
	case len(args) == 1 && args[0] == "list":
		return printPlan(out, capPlan(), r.out)
	case len(args) == 2 && args[0] == "run":
		return r.runCap(ctx, args[1], false, comparison, page)
	case len(args) == 3 && args[0] == "run" && args[2] == "-again":
		return r.runCap(ctx, args[1], true, comparison, page)
	case len(args) == 1 && args[0] == "try":
		if err := r.asMeasured(capTry(), comparison, page); err != nil {
			return err
		}
		r.out = filepath.Join(r.raw, "tries")
		return r.do(ctx, capTry(), false, true, nil)
	case len(args) == 1 && args[0] == "tables":
		return printCapTables(out, r.out, comparison)
	}
	return errors.New("usage:\n" + usage)
}

func (r *runner) runCap(ctx context.Context, name string, again bool, comparison, page string) error {
	j, at := find(capPlan(), name)
	if at < 0 {
		return fmt.Errorf("%q is not in the plan; see: compare plaincap list", name)
	}
	earlier, err := loadRecords(r.out)
	if err != nil {
		return err
	}
	if err := mayRun(capPlan(), earlier, j, again); err != nil {
		return err
	}
	if err := r.asMeasured(j, comparison, page); err != nil {
		return err
	}
	return r.do(ctx, j, again, false, earlier)
}

// asMeasured checks every program and file, byte for byte. AEGIS must be the
// program of results/METRICS.md, and everything else that of
// results/COMPARISON.md. beforeStart checks that the plain cap does not change
// after its first run.
func (r *runner) asMeasured(j job, comparison, page string) error {
	want := map[string]string{}
	for _, from := range []struct{ folder, name string }{{comparison, "delay-short-1"}, {page, "trial-seed101"}} {
		records, err := loadRecords(from.folder)
		if err != nil {
			return err
		}
		rec := usable(records, from.name)
		if rec == nil {
			return fmt.Errorf("the run %s was not found in %s", from.name, from.folder)
		}
		if from.folder == comparison {
			want = maps.Clone(rec.Hashes)
		} else {
			want["aegis"] = rec.Hashes["aegis"]
		}
	}
	now, err := r.hashes(j)
	if err != nil {
		return err
	}
	for _, what := range slices.Sorted(maps.Keys(now)) {
		if what != plaincap && now[what] != want[what] {
			return fmt.Errorf("%s is not the one that was measured before", what)
		}
	}
	return nil
}

// capPart is what the plain cap logged in one run.
type capPart struct {
	StartUp  map[string]any `json:"start_up_log"`
	Calls    capCalls       `json:"calls"`
	Requests int            `json:"requests"`
	ForPlace waits          `json:"waited_for_a_place"`
	Reasons  map[string]int `json:"reasons"`
}

// capCalls has the fields of calls, under names that fit.
type capCalls struct {
	Logged  int `json:"logged_by_the_plain_cap"`
	Counted int `json:"counted_by_provider"`
	Extra   int `json:"logged_but_not_counted"`
}

// named puts the right name into a message that was written for AEGIS.
func (j job) named(text string) string {
	if j.Cap {
		return strings.ReplaceAll(text, "AEGIS", "the plain cap")
	}
	return text
}

func (r *runner) startCap(ctx context.Context, j job, logPath string) (*child, map[string]any, error) {
	var args []string
	if j.Kind == kindChatFirst {
		args = []string{"-chat-first"}
	}
	c, first, err := r.startProxy(ctx, plaincap, logPath, map[string]any{"max_calls_at_once": 7.0, "chat_first": j.Kind == kindChatFirst}, args...)
	if err != nil {
		err = errors.New(j.named(err.Error()))
	}
	return c, first, err
}

// compare checks the log against the provider's records with the rule that is
// used for AEGIS.
func (p *capPart) compare(j job, lines []logLine, records []providerRecord) (problems []string) {
	c, found := compareCalls(lines, records)
	s := summarizeLog(lines)
	p.Calls, p.Requests, p.ForPlace, p.Reasons = capCalls(c), s.Requests, s.ForPlace, s.Reasons
	for _, one := range found {
		problems = append(problems, j.named(one))
	}
	return problems
}

// measure is one row of the tables.
type measure struct {
	target string // of docs/TARGETS.md, or "-"
	name   string
	of     func(o one) value // nil: the p95 divided by that of chat alone
	better int               // 1: more is better, -1: less is better, 0: shown and not judged
	ok     func(float64) bool
	alone  bool // means something for chat alone, too

	// Written down before the first run, on 2026-12-29. They are guesses from a
	// rough model with random numbers of its own, not results.
	guessCap, guessFirst string
}

func measures() []measure {
	upTo := func(limit float64) func(float64) bool { return func(n float64) bool { return n <= limit } }
	from := func(limit float64) func(float64) bool { return func(n float64) bool { return n >= limit } }
	return []measure{
		{"1", "Chat p95 against chat alone", nil, -1, upTo(2), false, "18 to 38x", "1.7 to 2.6x"},
		{"2", "Chat refused (429, 503, 504)", refusedOf, -1, zero, true, "0", "0"},
		{"4", "Calls over the budget of 30", overOf, -1, zero, false, "0 to 2", "0"},
		{"5", "Requests after 5 identical tool calls", afterLoopOf, -1, zero, false, "0 to 2", "0"},
		{"6", "Repeats divided by originals", repeatsOf, -1, upTo(10), false, "25 to 45%", "20 to 35%"},
		{"8", "Batch share of the leftover room", shareOf, 1, from(50), false, "80 to 87%", "78 to 85%"},
		{"8", "Longest batch gap", gapOf, -1, upTo(15), false, "4 to 6 s", "4.5 to 8.5 s"},
		{"-", "Chat answered, 70 to 100 s", inBad("answered"), 1, nil, true, "0", "26 to 47"},
		{"-", "Chat refused, 70 to 100 s", inBad("refused"), -1, nil, true, "0", "0"},
		{"-", "Chat failed, 70 to 100 s", inBad("failed"), -1, nil, true, "0", "8 to 22"},
		{"-", "Chat left, 70 to 100 s", inBad("left"), 0, nil, true, "2 to 13", "3 to 11"},
		{"-", "Batch requests finished", func(o one) value { return count(o.res.Measures.Batch.Finished) }, 1, nil, false, "95 to 105", "64 to 82"},
		{"-", "Healthy agents, turns of 56", func(o one) value { return count(o.res.healthyTurns()) }, 1, nil, false, "8 to 12", "6 to 9"},
		{"-", "Calls that reached the provider", func(o one) value { return count(o.res.Counted) }, 0, nil, true, "350 to 410", "420 to 490"},
		{"-", "429 answers from the provider", func(o one) value { return count(o.res.Outcomes["rate_limited"] + o.res.Outcomes["random_429"]) }, -1, nil, true, "0", "0"},
		{"-", "Chat p95", p95Of, 0, nil, true, "35 to 75 s", "3.3 to 5.1 s"},
		{"-", "Slowest answered chat, counted part", slowest(partCounted), 0, nil, true, "60 to 80 s", "4 to 6.5 s"},
		{"-", "Slowest answered chat, whole run", slowest(partCounted, partBad, partLate), 0, nil, true, "no guess", "no guess"},
		{"-", "Chat without an answer, counted part", noAnswer(partCounted), 0, nil, true, "30 to 85", "0 to 5"},
		{"-", "Chat without an answer, 70 to 100 s", noAnswer(partBad), 0, nil, true, "46 to 63", "8 to 22"},
		{"-", "Chat without an answer, after 105 s", noAnswer(partLate), 0, nil, true, "no guess", "no guess"},
	}
}

func inBad(end string) func(o one) value {
	return func(o one) value { return count(countEnds(o.res.chat(partBad), end)) }
}

func slowest(parts ...chatPart) func(o one) value {
	return func(o one) value {
		most := math.NaN()
		for _, part := range parts {
			for _, c := range o.res.chat(part) {
				if c.End == "answered" && !(c.Seconds <= most) { // also true for the first one
					most = c.Seconds
				}
			}
		}
		return number(most, "%.3f s")
	}
}

// noAnswer counts chat that wanted an answer and got none. Clients that chose to
// leave are not in it.
func noAnswer(part chatPart) func(o one) value {
	return func(o one) value {
		list := o.res.chat(part)
		return count(len(list) - countEnds(list, "answered") - countEnds(list, "left"))
	}
}

func (s *runSet) rowOf(m measure, kind string) row {
	if m.of == nil {
		r := s.ratio(kind, m.name)
		r.ok = m.ok
		return r
	}
	return s.from(kind, m.name, m.of, m.ok)
}

// judge compares two variants. "better" needs the worst seed of the one to beat
// the best seed of the other. Then it is better in every seed too, and the
// ranges do not overlap.
func (s *runSet) judge(m measure, a, b string) string {
	if m.better == 0 {
		return "not judged"
	}
	span := func(kind string) (low, high float64, all bool) {
		low, high, all = math.Inf(1), math.Inf(-1), len(s.seeds) > 0
		for _, seed := range s.seeds {
			v := s.rowOf(m, kind).of(seed)
			if !v.there {
				return 0, 0, false
			}
			n := v.n * float64(m.better) // from here on more is better
			low, high = min(low, n), max(high, n)
		}
		return low, high, all
	}
	lowA, highA, allA := span(a)
	lowB, highB, allB := span(b)
	switch {
	case !allA || !allB:
		return "a run is missing"
	case lowA > highB:
		return "better"
	case highA < lowB:
		return "worse"
	}
	return "no clear difference"
}

func printCapTables(w io.Writer, folder, comparison string) error {
	records, err := loadRecords(folder)
	if err != nil {
		return err
	}
	s, err := loadPlan(folder, records, capPlan(), firstCapSeed, firstCapSeed+1, firstCapSeed+2)
	if err != nil {
		return err
	}
	old, err := loadRecords(comparison)
	if err != nil {
		return err
	}
	published, err := loadSet(comparison, old)
	if err != nil {
		return err
	}
	s.writeVariants(w)
	s.writePairs(w)
	s.writeGuesses(w)
	for _, m := range measures() {
		var rows []row
		for _, v := range variants {
			if v.kind == kindAlone && !m.alone {
				continue
			}
			r := s.rowOf(m, v.kind)
			if r.label = v.name; v.kind == kindAlone {
				r.ok = nil
			}
			rows = append(rows, r)
		}
		title := m.name
		if m.target != "-" {
			title = "Target " + m.target + ": " + title
		}
		s.write(w, title, rows)
	}
	if err := s.writeReasons(w, folder); err != nil {
		return err
	}
	s.writeAgreement(w, published)
	writeRuns(w, records)
	return nil
}

// writeVariants is the one table with everything: lowest to highest.
func (s *runSet) writeVariants(w io.Writer) {
	head := []string{"Target", "Lowest to highest of 3 seeds"}
	for _, v := range variants {
		head = append(head, v.name)
	}
	writeHead(w, "All variants", head...)
	for _, m := range measures() {
		cells := []string{m.target, m.name}
		for _, v := range variants {
			if v.kind == kindAlone && !m.alone {
				cells = append(cells, "-")
				continue
			}
			cells = append(cells, s.spanOf(m, v.kind))
		}
		writeRow(w, cells)
	}
}

// spanOf is the range, and the verdict if there is a target.
func (s *runSet) spanOf(m measure, kind string) string {
	r := s.rowOf(m, kind)
	cells := r.cells(s.seeds)
	text := cells[len(cells)-2]
	if low, high, both := strings.Cut(text, " to "); both && low == high {
		text = low
	}
	if text == "-" {
		return "no valid run"
	}
	if slices.Contains(cells, "no valid run") {
		text += " (a run is missing)"
	}
	if m.ok != nil && kind != kindAlone {
		text += ", " + r.verdict(s.seeds)
	}
	return text
}

func (s *runSet) writePairs(w io.Writer) {
	head := []string{"Target", ""}
	for _, p := range pairs {
		head = append(head, nameOf(p[0])+" against "+nameOf(p[1]))
	}
	writeHead(w, "The pairs, as seen from the one named at the start", head...)
	for _, m := range measures() {
		if m.better == 0 {
			continue
		}
		cells := []string{m.target, m.name}
		for _, p := range pairs {
			cells = append(cells, s.judge(m, p[0], p[1]))
		}
		writeRow(w, cells)
	}
}

func (s *runSet) writeGuesses(w io.Writer) {
	writeHead(w, "Guesses, written down before the first run, and results", "Target", "", "Plain cap, guess", "Plain cap, result", "Chat first, guess", "Chat first, result")
	for _, m := range measures() {
		writeRow(w, []string{m.target, m.name, m.guessCap, s.spanOf(m, kindCap), m.guessFirst, s.spanOf(m, kindChatFirst)})
	}
}

// writeReasons says why chat got no answer, for every run.
func (s *runSet) writeReasons(w io.Writer, folder string) error {
	writeHead(w, "Why chat got no answer", "Variant", "Seed", "Counted part", "70 to 100 s", "After 105 s")
	for _, v := range variants {
		for _, seed := range s.seeds {
			o, there := s.runs[v.kind][seed]
			if !there {
				writeRow(w, []string{v.name, fmt.Sprint(seed), "no valid run", "-", "-"})
				continue
			}
			var file struct {
				Chat []chatTries `json:"chat_requests"`
			}
			if err := readJSON(filepath.Join(folder, o.rec.Result), &file); err != nil {
				return err
			}
			why := [3]map[string]int{{}, {}, {}}
			for i, c := range o.res.Chat { // both lists come from the same file
				if reason := file.Chat[i].whyNoAnswer(c); reason != "" {
					why[o.res.partOf(c)][reason]++
				}
			}
			writeRow(w, []string{v.name, fmt.Sprint(seed), inWords(why[partCounted]), inWords(why[partBad]), inWords(why[partLate])})
		}
	}
	return nil
}

// chatTries is the part of a chat request that only writeReasons needs.
type chatTries struct {
	Attempts int      `json:"attempts"`
	Reasons  []string `json:"refusal_reasons"` // one for each attempt that got an error
}

func (t chatTries) whyNoAnswer(c chatRequest) string {
	last := "unknown"
	if len(t.Reasons) > 0 {
		last = t.Reasons[len(t.Reasons)-1]
	}
	switch {
	case c.End == "refused":
		return fmt.Sprintf("refused with %d (%s)", c.Status, last)
	case c.End == "failed" && c.Status == 0:
		return "connection failed"
	case c.End == "failed":
		return fmt.Sprintf("failed with %d", c.Status)
	case c.End != "unfinished":
		return ""
	case t.Attempts == 0:
		return "cut off at 120 s before the app had a free connection"
	case len(t.Reasons) >= t.Attempts:
		return "cut off at 120 s between two tries"
	}
	return "cut off at 120 s while waiting for an answer"
}

// writeAgreement sets the new seeds against results/COMPARISON.md. They agree if
// every target has the same verdict, and if chat alone is within 5% of the
// published range. This was fixed before the runs.
func (s *runSet) writeAgreement(w io.Writer, published *runSet) {
	writeHead(w, "Against results/COMPARISON.md, which has other seeds", "", "Published, seeds 1 to 3", "Now, seeds 301 to 303", "Agrees")
	alone := measure{of: p95Of}
	low, high := math.Inf(1), math.Inf(-1)
	for _, seed := range published.seeds {
		n := published.rowOf(alone, kindAlone).of(seed).n
		low, high = min(low, n), max(high, n)
	}
	near := s.rowOf(measure{of: p95Of, ok: func(n float64) bool { return n >= low*0.95 && n <= high*1.05 }}, kindAlone)
	agrees := map[string]string{met: "yes", missed: "no", notShown: notShown}[near.verdict(s.seeds)]
	writeRow(w, []string{"Chat alone, p95 (within 5% of the range)", published.spanOf(alone, kindAlone), s.spanOf(alone, kindAlone), agrees})
	for _, kind := range []string{kindWithout, kindWith} {
		for _, m := range measures() {
			if m.ok == nil {
				continue
			}
			before, now, text := published.rowOf(m, kind).verdict(published.seeds), s.rowOf(m, kind).verdict(s.seeds), "no"
			if now == notShown {
				text = notShown
			} else if now == before {
				text = "yes"
			}
			writeRow(w, []string{nameOf(kind) + ", target " + m.target + ": " + m.name, published.spanOf(m, kind), s.spanOf(m, kind), text})
		}
	}
}

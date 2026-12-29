package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// result is the load generator's file about one run. Only what the tables need
// is read. Times and shares are worked out again from the counts, because the
// file holds rounded ones.
type result struct {
	Started  string   `json:"started"`
	Valid    bool     `json:"valid"`
	Problems []string `json:"problems"`
	Scenario struct {
		CountBefore float64 `json:"count_chat_before_s"`
		BadFrom     float64 `json:"bad_report_from_s"`
		BadTo       float64 `json:"bad_report_to_s"`
	} `json:"scenario"`
	Sent        int                       `json:"attempts_sent"`
	Counted     int                       `json:"attempts_counted_by_provider"`
	Outcomes    map[string]int            `json:"provider_outcomes"`
	Ends        map[string]map[string]int `json:"request_ends"`
	LatestStart float64                   `json:"latest_chat_start_s"`
	Chat        []chatRequest             `json:"chat_requests"`
	Measures    struct {
		Chat struct {
			P95 json.RawMessage `json:"p95_answered_s"`
		} `json:"chat"`
		Recovery json.RawMessage `json:"chat_recovery_s"`
		Repeats  repeats         `json:"repeats"`
		Bad      repeats         `json:"repeats_70_100_s"`
		Begun    int             `json:"repeated_agent_turns"`
		Agents   []struct {
			Name      string `json:"name"`
			Budget    int    `json:"call_budget"`
			Over      int    `json:"calls_over_budget"`
			AfterLoop int    `json:"requests_after_5_identical_calls"`
			Ended     string `json:"ended"`
		} `json:"agents"`
		Batch struct {
			Finished int     `json:"finished"`
			Tokens   int     `json:"tokens"`
			Room     int     `json:"leftover_room_tokens"`
			Gap      float64 `json:"longest_gap_s"`
		} `json:"batch"`
		Left *struct {
			During   map[string]int `json:"left_during_a_call"`
			Shortest float64        `json:"shortest_ms"`
			Median   float64        `json:"median_ms"`
			Longest  float64        `json:"longest_ms"`
			Over     int            `json:"over_1_s"`
			InLine   int            `json:"left_in_line"`
			Reached  int            `json:"left_in_line_but_reached_the_provider"`
		} `json:"clients_that_left"`
	} `json:"measures"`
}

type repeats struct {
	Originals int `json:"originals"`
	Repeats   int `json:"repeats"`
	ByAegis   int `json:"repeats_by_aegis"`
}

type chatRequest struct {
	Scheduled float64 `json:"scheduled_s"`
	Seconds   float64 `json:"seconds"`
	End       string  `json:"end"`
	Status    int     `json:"status"`
}

// chatPart says when a chat request was scheduled.
type chatPart int

const (
	partCounted chatPart = iota // for targets 1 and 2
	partBad                     // from 70 to 100 s
	partLate                    // after the counted part
)

func (r *result) chat(part chatPart) []chatRequest {
	var list []chatRequest
	for _, c := range r.Chat {
		if r.partOf(c) == part {
			list = append(list, c)
		}
	}
	return list
}

func (r *result) partOf(c chatRequest) chatPart {
	switch {
	case c.Scheduled >= r.Scenario.BadFrom && c.Scheduled < r.Scenario.BadTo:
		return partBad
	case c.Scheduled < r.Scenario.CountBefore:
		return partCounted
	}
	return partLate
}

func countEnds(list []chatRequest, end string) int {
	n := 0
	for _, c := range list {
		if c.End == end {
			n++
		}
	}
	return n
}

// chatP95 is the time that 95% of the answered requests did not exceed.
func (r *result) chatP95(part chatPart) float64 {
	var times []float64
	for _, c := range r.chat(part) {
		if c.End == "answered" {
			times = append(times, c.Seconds)
		}
	}
	if len(times) == 0 {
		return math.NaN()
	}
	slices.Sort(times)
	return times[int(math.Ceil(0.95*float64(len(times))))-1]
}

// otherwise lists chat that got no answer for another reason than a refusal.
func (r *result) otherwise(part chatPart) string {
	count := map[string]int{}
	for _, c := range r.chat(part) {
		switch {
		case c.End == "unfinished":
			count["cut off at the end of the run"]++
		case c.End == "failed" && c.Status == 0:
			count["connection failed"]++
		case c.End == "failed":
			count[fmt.Sprintf("status %d", c.Status)]++
		}
	}
	return inWords(count)
}

func inWords(count map[string]int) string {
	var list []string
	for _, name := range slices.Sorted(maps.Keys(count)) {
		if count[name] > 0 {
			list = append(list, fmt.Sprintf("%s: %d", name, count[name]))
		}
	}
	if len(list) == 0 {
		return "0"
	}
	return strings.Join(list, ", ")
}

func (r *result) healthyTurns() int {
	n := 0
	for name, ends := range r.Ends {
		if strings.HasPrefix(name, "agent-healthy") {
			n += ends["answered"]
		}
	}
	return n
}

func (r *result) healthyStopped() int {
	n := 0
	for _, a := range r.Measures.Agents {
		if strings.HasPrefix(a.Name, "agent-healthy") && a.Ended != "" {
			n++
		}
	}
	return n
}

func percent(part, whole int) float64 {
	if whole == 0 {
		return math.NaN()
	}
	return float64(part) / float64(whole) * 100
}

// one is a run that may be used, with both of its files.
type one struct {
	rec *runRecord // nil for runs made before this program existed
	res *result
}

// runSet holds the valid runs by kind and seed.
type runSet struct {
	seeds []uint64
	runs  map[string]map[uint64]one
}

func (s *runSet) put(kind string, seed uint64, o one) {
	if s.runs == nil {
		s.runs = map[string]map[uint64]one{}
	}
	if s.runs[kind] == nil {
		s.runs[kind] = map[uint64]one{}
	}
	s.runs[kind][seed] = o
}

// value is one cell. A run that is missing gives no value, never a zero.
type value struct {
	n     float64
	text  string
	there bool
}

func number(n float64, format string) value {
	return value{n: n, text: fmt.Sprintf(format, n), there: !math.IsNaN(n)}
}

func count(n int) value { return number(float64(n), "%.0f") }

func words(text string) value { return value{n: math.NaN(), text: text, there: true} }

type row struct {
	label string
	of    func(seed uint64) value
	ok    func(n float64) bool // nil if there is no target
}

const (
	met      = "met"
	missed   = "missed"
	notShown = "not shown"
)

// verdict needs every seed. One that fails is enough for "missed", and one that
// is missing is enough to prevent "met".
func (r row) verdict(seeds []uint64) string {
	missing := len(seeds) == 0
	for _, seed := range seeds {
		v := r.of(seed)
		if !v.there {
			missing = true
		} else if !r.ok(v.n) {
			return missed
		}
	}
	if missing {
		return notShown
	}
	return met
}

func (r row) cells(seeds []uint64) []string {
	cells := []string{r.label}
	var low, high *value
	for _, seed := range seeds {
		v := r.of(seed)
		if !v.there {
			cells = append(cells, "no valid run")
			continue
		}
		cells = append(cells, v.text)
		if math.IsNaN(v.n) {
			continue
		}
		if low == nil || v.n < low.n {
			low = &v
		}
		if high == nil || v.n > high.n {
			high = &v
		}
	}
	span := "-"
	if low != nil {
		span = low.text + " to " + high.text
	}
	result := "-"
	if r.ok != nil {
		result = r.verdict(seeds)
	}
	return append(cells, span, result)
}

func writeRow(w io.Writer, cells []string) { fmt.Fprintf(w, "| %s |\n", strings.Join(cells, " | ")) }

func writeHead(w io.Writer, title string, cells ...string) {
	fmt.Fprintf(w, "\n### %s\n\n", title)
	writeRow(w, cells)
	writeRow(w, slices.Repeat([]string{"---"}, len(cells)))
}

func (s *runSet) write(w io.Writer, title string, rows []row) {
	head := []string{""}
	for _, seed := range s.seeds {
		head = append(head, fmt.Sprintf("Seed %d", seed))
	}
	writeHead(w, title, append(head, "Lowest to highest", "Target")...)
	for _, r := range rows {
		writeRow(w, r.cells(s.seeds))
	}
}

// from makes a row out of one kind of run.
func (s *runSet) from(kind, label string, of func(o one) value, ok func(float64) bool) row {
	return row{label: label, ok: ok, of: func(seed uint64) value {
		o, there := s.runs[kind][seed]
		if !there {
			return value{}
		}
		return of(o)
	}}
}

// ratio compares chat with chat alone, seed by seed.
func (s *runSet) ratio(kind, label string) row {
	return row{label: label, ok: func(n float64) bool { return n <= 2 }, of: func(seed uint64) value {
		o, there := s.runs[kind][seed]
		alone, also := s.runs[kindAlone][seed]
		if !there || !also {
			return value{}
		}
		return number(o.res.chatP95(partCounted)/alone.res.chatP95(partCounted), "%.3fx")
	}}
}

func zero(n float64) bool { return n == 0 }

func p95Of(o one) value     { return number(o.res.chatP95(partCounted), "%.3f s") }
func refusedOf(o one) value { return count(countEnds(o.res.chat(partCounted), "refused")) }
func repeatsOf(o one) value {
	return number(percent(o.res.Measures.Repeats.Repeats, o.res.Measures.Repeats.Originals), "%.1f%%")
}
func shareOf(o one) value {
	return number(percent(o.res.Measures.Batch.Tokens, o.res.Measures.Batch.Room), "%.1f%%")
}
func gapOf(o one) value { return number(o.res.Measures.Batch.Gap, "%.3f s") }
func overOf(o one) value {
	for _, a := range o.res.Measures.Agents {
		if a.Budget > 0 {
			return count(a.Over)
		}
	}
	return value{}
}
func afterLoopOf(o one) value {
	for _, a := range o.res.Measures.Agents {
		if a.Name == "agent-loop" {
			return count(a.AfterLoop)
		}
	}
	return value{}
}
func badAnswered(o one) value {
	list := o.res.chat(partBad)
	n := countEnds(list, "answered")
	return value{n: float64(n), text: fmt.Sprintf("%d of %d", n, len(list)), there: true}
}

// longestStop is NaN, and so not shown, if no client left during a call.
func longestStop(o one) value {
	l := o.res.Measures.Left
	if l == nil || len(l.During) == 0 {
		return value{}
	}
	return number(l.Longest, "%.2f ms")
}

func leaving(of func(o one) value) func(o one) value {
	return func(o one) value {
		if o.res.Measures.Left == nil {
			return value{}
		}
		return of(o)
	}
}

// targetTable is one target. decide are the rows that decide it.
type targetTable struct {
	number int
	title  string
	rows   []row
	decide []row
}

func (s *runSet) targets() []targetTable {
	least := func(limit float64) func(float64) bool { return func(n float64) bool { return n >= limit } }
	most := func(limit float64) func(float64) bool { return func(n float64) bool { return n <= limit } }
	pair := func(what string, of func(o one) value, ok func(float64) bool) []row {
		return []row{s.from(kindWithout, what+", without", of, ok), s.from(kindWith, what+", with", of, ok)}
	}
	var list []targetTable
	add := func(number int, title string, decide []row, rows ...row) {
		list = append(list, targetTable{number, title, rows, decide})
	}

	without, with := s.ratio(kindWithout, "Against chat alone, without"), s.ratio(kindWith, "Against chat alone, with")
	add(1, "Live chat p95, at most 2x chat alone", []row{with},
		s.from(kindAlone, "p95, chat alone", p95Of, nil), s.from(kindWithout, "p95, without", p95Of, nil), s.from(kindWith, "p95, with", p95Of, nil), without, with)

	refused := pair("Refused (429, 503, 504)", refusedOf, zero)
	rows := slices.Clone(refused)
	for _, kind := range []string{kindAlone, kindWithout, kindWith} {
		label := map[string]string{kindAlone: "chat alone", kindWithout: "without", kindWith: "with"}[kind]
		rows = append(rows, s.from(kind, "Beside it: planned, "+label, func(o one) value { return count(len(o.res.chat(partCounted))) }, nil),
			s.from(kind, "Beside it: no answer for another reason, "+label, func(o one) value { return words(o.res.otherwise(partCounted)) }, nil),
			s.from(kind, "The same after 105 s, "+label, func(o one) value { return words(o.res.otherwise(partLate)) }, nil))
	}
	add(2, "Live chat turned away for lack of room, 0", refused[1:], rows...)

	second := most(1000)
	on, off := s.from(kindWith, "Longest until the provider stopped, cancellation on", longestStop, second), s.from(kindCancelOff, "The same, cancellation off", longestStop, second)
	reached := s.from(kindWith, "Left in line but reached the provider, on", leaving(func(o one) value { return count(o.res.Measures.Left.Reached) }), zero)
	rows = []row{on, off, reached}
	for _, kind := range []string{kindWith, kindCancelOff} {
		label := map[string]string{kindWith: "on", kindCancelOff: "off"}[kind]
		rows = append(rows,
			s.from(kind, "Left during a call, "+label, leaving(func(o one) value { return words(inWords(o.res.Measures.Left.During)) }), nil),
			s.from(kind, "Median, "+label, leaving(func(o one) value { return number(o.res.Measures.Left.Median, "%.2f ms") }), nil),
			s.from(kind, "Over 1 s, "+label, leaving(func(o one) value { return count(o.res.Measures.Left.Over) }), nil),
			s.from(kind, "Left in line, "+label, leaving(func(o one) value { return count(o.res.Measures.Left.InLine) }), nil))
	}
	add(3, "Provider call cancelled within 1 s, cancellation on against off inside AEGIS", []row{on, reached}, rows...)

	over := pair("Calls over the budget of 30", overOf, zero)
	add(4, "Agent over its budget, calls only", over[1:], over...)
	loop := pair("Requests after 5 identical tool calls", afterLoopOf, zero)
	add(5, "Looping agent", loop[1:], loop...)

	repeat := pair("Repeats divided by originals", repeatsOf, most(10))
	rows = slices.Clone(repeat)
	for _, kind := range []string{kindWithout, kindWith} {
		rows = append(rows,
			s.from(kind, "By AEGIS / by apps, "+kind, func(o one) value {
				r := o.res.Measures.Repeats
				return words(fmt.Sprintf("%d / %d", r.ByAegis, r.Repeats-r.ByAegis))
			}, nil),
			s.from(kind, "From 70 to 100 s, "+kind, func(o one) value {
				return number(percent(o.res.Measures.Bad.Repeats, o.res.Measures.Bad.Originals), "%.1f%%")
			}, nil),
			s.from(kind, "Agent turns begun again, "+kind, func(o one) value { return count(o.res.Measures.Begun) }, nil))
	}
	add(6, "Repeats at the provider, at most 10%", repeat[1:], rows...)

	share, gap := pair("Share of the leftover room", shareOf, least(50)), pair("Longest gap", gapOf, most(15))
	add(8, "Batch progress, at least 50% and no gap over 15 s", []row{share[1], gap[1]}, append(share, gap...)...)
	return list
}

func (t targetTable) verdict(seeds []uint64) string {
	result := met
	for _, r := range t.decide {
		switch r.verdict(seeds) {
		case missed:
			return missed
		case notShown:
			result = notShown
		}
	}
	return result
}

func (s *runSet) cost() []row {
	var rows []row
	add := func(label string, of func(o one) value, kinds ...string) {
		for _, kind := range kinds {
			name := kind
			if kind == kindAlone {
				name = "chat alone"
			}
			rows = append(rows, s.from(kind, label+", "+name, of, nil))
		}
	}
	add("Chat answered, 70 to 100 s", badAnswered, kindAlone, kindWithout, kindWith)
	add("Chat p95 there, answered", func(o one) value { return number(o.res.chatP95(partBad), "%.3f s") }, kindAlone, kindWithout, kindWith)
	add("Batch share", shareOf, kindWithout, kindWith)
	add("Batch requests finished", func(o one) value { return count(o.res.Measures.Batch.Finished) }, kindWithout, kindWith)
	add("Healthy agents, turns of 56", func(o one) value { return count(o.res.healthyTurns()) }, kindWithout, kindWith)
	add("Healthy agents told to stop", func(o one) value { return count(o.res.healthyStopped()) }, kindWith)
	add("Attempts sent", func(o one) value { return count(o.res.Sent) }, kindWithout, kindWith)
	add("Attempts that reached the provider", func(o one) value { return count(o.res.Counted) }, kindWithout, kindWith)
	return rows
}

func (s *runSet) work() []row {
	var rows []row
	logged := func(label string, of func(l *logSummary) value) {
		rows = append(rows, s.from(kindWith, label, func(o one) value {
			if o.rec == nil || o.rec.Log == nil {
				return value{}
			}
			return of(o.rec.Log)
		}, nil))
	}
	waited := func(label string, of func(l *logSummary) waits) {
		logged(label, func(l *logSummary) value {
			w := of(l)
			return value{n: w.Seconds, text: fmt.Sprintf("%.1f s (%d requests)", w.Seconds, w.Requests), there: true}
		})
	}
	waited("Waited for a place", func(l *logSummary) waits { return l.ForPlace })
	waited("Waited for tokens", func(l *logSummary) waits { return l.ForTokens })
	waited("Waited for a pause after a 429", func(l *logSummary) waits { return l.ForPause })
	for _, reason := range []string{"exceeds_token_limit", "deadline", "provider_timeout", "queue_full", "retry_limit", "run_budget", "run_budget_reserved", "loop_detected"} {
		logged("Refused: "+reason, func(l *logSummary) value { return count(l.Reasons[reason]) })
	}
	logged("Overdue turns", func(l *logSummary) value { return count(l.Turns["overdue"]) })
	logged("Pushed out of a full line", func(l *logSummary) value { return count(l.PushedOut) })
	logged("Second tries sent", func(l *logSummary) value { return count(l.SecondTries["sent"]) })
	logged("Internal errors", func(l *logSummary) value { return count(l.InternalError) })
	return rows
}

// breaker sets the usual runs against those with the breaker on. It has no
// verdicts: these runs do not belong to the targets.
func (s *runSet) breaker() []row {
	var rows []row
	add := func(label string, of func(o one) value) {
		rows = append(rows, s.from(kindWith, label+", off", of, nil), s.from(kindBreaker, label+", on", of, nil))
	}
	for _, kind := range []string{kindWith, kindBreaker} {
		r := s.ratio(kind, "Chat p95 against chat alone, "+map[string]string{kindWith: "off", kindBreaker: "on"}[kind])
		r.ok = nil
		rows = append(rows, r)
	}
	add("Chat refused, counted part", refusedOf)
	add("Repeats divided by originals", repeatsOf)
	add("Batch share", shareOf)
	add("Longest batch gap", gapOf)
	add("Chat answered, 70 to 100 s", badAnswered)
	add("Healthy agents, turns of 56", func(o one) value { return count(o.res.healthyTurns()) })
	add("Healthy agents told to stop", func(o one) value { return count(o.res.healthyStopped()) })
	add("Calls while the provider failed, 70 to 90 s", func(o one) value {
		if o.rec == nil {
			return value{}
		}
		return count(o.rec.Failing)
	})
	return rows
}

// delayPart is the load generator's file about one part of target 7.
type delayPart struct {
	What  string  `json:"what"`
	Step  float64 `json:"clock_step_ms"`
	Paths map[string]struct {
		Requests int     `json:"requests"`
		Median   float64 `json:"median_ms"`
		P95      float64 `json:"p95_ms"`
		Slowest  float64 `json:"slowest_ms"`
		Opened   int     `json:"connections_opened"`
	} `json:"paths"`
}

// writeDelay shows every part by itself and returns the verdict on target 7.
func writeDelay(w io.Writer, folder string, records []runRecord) (string, error) {
	writeHead(w, "Target 7: delay added by AEGIS, p95 under 5 ms", "Part", "Way", "Requests", "Median", "p95", "Slowest", "Connections opened", "Target")
	verdict := met
	for _, j := range plan() {
		if j.Kind != kindDelay {
			continue
		}
		rec := usable(records, j.Name)
		if rec == nil {
			writeRow(w, []string{j.Name, "no valid run", "-", "-", "-", "-", "-", notShown})
			if j.Part != "large" && verdict == met {
				verdict = notShown
			}
			continue
		}
		var part delayPart
		if err := readJSON(filepath.Join(folder, rec.Result), &part); err != nil {
			return "", err
		}
		for _, way := range []string{"direct", "aegis"} {
			p, target := part.Paths[way], "-"
			if way == "aegis" && j.Part != "large" {
				if target = met; p.P95 >= 5 {
					target, verdict = missed, missed
				}
			}
			writeRow(w, []string{j.Name + ": " + part.What, way, fmt.Sprint(p.Requests), fmt.Sprintf("%.3f ms", p.Median),
				fmt.Sprintf("%.3f ms", p.P95), fmt.Sprintf("%.3f ms", p.Slowest), fmt.Sprint(p.Opened), target})
		}
	}
	return verdict, nil
}

// usable finds the valid run of a name: the run itself or its repeat.
func usable(records []runRecord, name string) *runRecord {
	for i := range records {
		if records[i].Name == name && records[i].Valid {
			return &records[i]
		}
	}
	return nil
}

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func readResult(path string) (*result, error) {
	var r result
	if err := readJSON(path, &r); err != nil {
		return nil, err
	}
	// Two ways to the same figure: from every chat request here, and from the
	// load generator.
	var stored float64
	if json.Unmarshal(r.Measures.Chat.P95, &stored) == nil && math.Abs(stored-r.chatP95(partCounted)) > 0.00051 {
		return nil, fmt.Errorf("%s: chat p95 is %.4f s here and %.3f s in the file", path, r.chatP95(partCounted), stored)
	}
	return &r, nil
}

func loadSet(folder string, records []runRecord) (*runSet, error) {
	return loadPlan(folder, records, plan(), 1, 2, 3)
}

func loadPlan(folder string, records []runRecord, list []job, seeds ...uint64) (*runSet, error) {
	s := &runSet{seeds: seeds}
	for _, j := range list {
		rec := usable(records, j.Name)
		if rec == nil || j.Kind == kindDelay {
			continue
		}
		res, err := readResult(filepath.Join(folder, rec.Result))
		if err != nil {
			return nil, err
		}
		if !res.Valid {
			return nil, fmt.Errorf("%s: the two files about it do not agree on whether it is valid", rec.Name)
		}
		s.put(j.Kind, j.Seed, one{rec, res})
	}
	return s, nil
}

func printTables(w io.Writer, folder, baseline string) error {
	records, err := loadRecords(folder)
	if err != nil {
		return err
	}
	s, err := loadSet(folder, records)
	if err != nil {
		return err
	}
	writeRuns(w, records)
	verdicts := map[int]string{}
	for _, t := range s.targets() {
		s.write(w, fmt.Sprintf("Target %d: %s", t.number, t.title), t.rows)
		verdicts[t.number] = t.verdict(s.seeds)
	}
	if verdicts[7], err = writeDelay(w, folder, records); err != nil {
		return err
	}
	writeHead(w, "All targets, with AEGIS", "Target", "Result")
	for _, number := range slices.Sorted(maps.Keys(verdicts)) {
		writeRow(w, []string{fmt.Sprint(number), verdicts[number]})
	}
	s.write(w, "What got worse, and what it cost", s.cost())
	s.write(w, "What did the work", s.work())
	s.write(w, "The breaker, off against on", s.breaker())
	return s.writeBaseline(w, baseline)
}

func writeRuns(w io.Writer, records []runRecord) {
	writeHead(w, "Every run, in the order they were made", "Run", "Started (UTC)", "Valid", "Problems", "Battery, before and after", "Provider off its rules", "Calls logged / counted / missing")
	for _, rec := range records {
		name, problems, sent := rec.Name, strings.Join(rec.Problems, "; "), "-"
		if rec.Again {
			name += " (repeat)"
		}
		if rec.Crashed {
			problems = "**AEGIS crashed.** " + problems
		}
		if rec.Calls != nil {
			sent = fmt.Sprintf("%d / %d / %d", rec.Calls.Logged, rec.Calls.Counted, rec.Calls.Extra)
		}
		if rec.Cap != nil {
			sent = fmt.Sprintf("%d / %d / %d", rec.Cap.Calls.Logged, rec.Cap.Calls.Counted, rec.Cap.Calls.Extra)
		}
		writeRow(w, []string{name, rec.Started.Format("2006-01-02 15:04:05"), fmt.Sprint(rec.Valid), problems,
			fmt.Sprintf("%d%%, %d%%", rec.Before.Charge, rec.After.Charge), fmt.Sprintf("%.2f to %.2f ms", rec.OffRules.Least, rec.OffRules.Most), sent})
	}
	for _, rec := range records {
		if rec.Crashed {
			fmt.Fprintf(w, "\n**AEGIS ended by itself in %s, even if a repeat went well.**\n", rec.Name)
		}
	}
}

// writeBaseline compares the runs without AEGIS with the first baseline. They
// agree if every target has the same verdict and the p95 of chat alone is
// within 5%. This was fixed before the runs.
func (s *runSet) writeBaseline(w io.Writer, folder string) error {
	old := &runSet{seeds: s.seeds}
	for _, seed := range s.seeds {
		for kind, traffic := range map[string]string{kindAlone: "chat", kindWithout: "all"} {
			paths, err := filepath.Glob(filepath.Join(folder, fmt.Sprintf("*-baseline-%s-seed%d.json", traffic, seed)))
			if err != nil || len(paths) != 1 {
				return fmt.Errorf("%d baseline files for %s, seed %d: %w", len(paths), traffic, seed, err)
			}
			res, err := readResult(paths[0])
			if err != nil {
				return err
			}
			old.put(kind, seed, one{res: res})
		}
	}
	writeHead(w, "Against the first baseline, which ran on battery", "", "Seed", "First baseline", "Now", "Agrees")
	compare := func(label string, before, now row, agree func(a, b value) bool) {
		for _, seed := range s.seeds {
			a, b, text := before.of(seed), now.of(seed), "no"
			if !b.there {
				b.text, text = "no valid run", notShown
			} else if agree(a, b) {
				text = "yes"
			}
			writeRow(w, []string{label, fmt.Sprint(seed), a.text, b.text, text})
		}
	}
	alone := func(set *runSet) row { return set.from(kindAlone, "", p95Of, nil) }
	compare("Chat alone, p95 (within 5%)", alone(old), alone(s), func(a, b value) bool { return math.Abs(b.n/a.n-1) <= 0.05 })
	before, now := old.targets(), s.targets()
	for i, t := range now {
		for k, r := range t.rows {
			if r.ok == nil || !strings.HasSuffix(r.label, "without") {
				continue
			}
			compare(fmt.Sprintf("Target %d: %s", t.number, r.label), before[i].rows[k], r, func(a, b value) bool { return r.ok(a.n) == r.ok(b.n) })
		}
	}
	return nil
}

// The figures reported for the saved runs with seed 101, before this program
// existed. If the tables give anything else, the tables are wrong.
func checkKnown(w io.Writer, folder string) error {
	open := func(start string) (*result, error) {
		paths, err := filepath.Glob(filepath.Join(folder, start+"-*seed101.json"))
		if err != nil || len(paths) != 1 {
			return nil, fmt.Errorf("%d files begin with %s: %w", len(paths), start, err)
		}
		return readResult(paths[0])
	}
	files := map[string]*result{}
	for _, start := range []string{"20261223-153312", "20261223-153512", "20261225-060334", "20261226-062258"} {
		res, err := open(start)
		if err != nil {
			return err
		}
		files[start] = res
	}
	seeds := []uint64{trialSeed}
	session1, trial := &runSet{seeds: seeds}, &runSet{seeds: seeds}
	for _, s := range []*runSet{session1, trial} {
		s.put(kindAlone, trialSeed, one{res: files["20261223-153312"]})
		s.put(kindWithout, trialSeed, one{res: files["20261223-153512"]})
	}
	session1.put(kindWith, trialSeed, one{res: files["20261225-060334"]})
	trial.put(kindWith, trialSeed, one{res: files["20261226-062258"]})

	wrong := 0
	writeHead(w, "Known figures, seed 101", "Figure", "Reported", "Table", "Same")
	for _, known := range []struct {
		set                    *runSet
		target                 int
		label, name, wantValue string
	}{
		{trial, 1, "p95, chat alone", "Chat p95, chat alone", "1.951 s"},
		{trial, 1, "p95, without", "Chat p95, without AEGIS", "6.190 s"},
		{session1, 1, "p95, with", "Chat p95, Phase 4 Session 1", "2.570 s"},
		{trial, 1, "p95, with", "Chat p95, last trial", "2.503 s"},
		{trial, 6, "Repeats divided by originals, with", "Repeats, last trial", "7.0%"},
		{trial, 8, "Share of the leftover room, with", "Batch share, last trial", "67.4%"},
	} {
		got := "not in the table"
		for _, t := range known.set.targets() {
			for _, r := range t.rows {
				if t.number == known.target && r.label == known.label {
					got = r.cells(seeds)[1] // the same text that a table shows
				}
			}
		}
		same := "yes"
		if got != known.wantValue {
			same = "NO"
			wrong++
		}
		writeRow(w, []string{known.name, known.wantValue, got, same})
	}
	for _, t := range trial.targets() {
		if t.number == 1 || t.number == 2 || t.number == 6 || t.number == 8 {
			trial.write(w, fmt.Sprintf("Last trial, target %d: %s", t.number, t.title), t.rows)
		}
	}
	if wrong > 0 {
		return fmt.Errorf("%d known figures differ", wrong)
	}
	return nil
}

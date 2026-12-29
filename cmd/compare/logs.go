package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
)

// logLine is one line of AEGIS's log. Only the fields used here are read.
type logLine struct {
	Msg           string `json:"msg"`
	Reason        string `json:"reason"`
	Status        int    `json:"status"`
	Wait          int    `json:"wait_ms"`
	WaitPlace     int    `json:"wait_for_place_ms"`
	WaitTokens    int    `json:"wait_for_tokens_ms"`
	WaitPause     int    `json:"wait_for_pause_ms"`
	WaitBreaker   int    `json:"wait_for_breaker_ms"`
	ProviderPause int    `json:"provider_pause_ms"`
	Turn          string `json:"turn"`
	PushedOut     bool   `json:"pushed_out"`
	Tenant        string `json:"tenant"`
	Priority      string `json:"priority"`
	RunID         string `json:"run_id"`
	Call          string `json:"provider_call"`
	Provider      int    `json:"provider_status"`
	Tries         int    `json:"tries"`
	SecondTry     string `json:"second_try"`
	FirstStatus   int    `json:"first_status"`
	CrashedAt     string `json:"crashed_at"`
	Event         string `json:"event"` // of the breaker
}

// providerRecord is one call as the simulated provider saw it.
type providerRecord struct {
	Kind    string `json:"kind"`
	RunID   string `json:"run_id"`
	Start   int64  `json:"start_ns"`
	Stop    int64  `json:"stop_ns"`
	Outcome string `json:"outcome"`
	Status  int    `json:"status"`
	Input   int    `json:"input_tokens"`
	Output  int    `json:"output_tokens"`
}

// readLog returns the start-up line and the other lines.
func readLog(from io.Reader) (first map[string]any, lines []logLine, err error) {
	s := bufio.NewScanner(from)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		var l logLine
		if err := json.Unmarshal(s.Bytes(), &l); err != nil {
			return first, lines, fmt.Errorf("a line of AEGIS's log cannot be read: %w", err)
		}
		if l.Msg == "aegis started" || l.Msg == "plaincap starts" {
			first = map[string]any{}
			if err := json.Unmarshal(s.Bytes(), &first); err != nil {
				return nil, nil, err
			}
			continue
		}
		lines = append(lines, l)
	}
	return first, lines, s.Err()
}

// checkStartUp compares the start-up line with what the settings file must give.
func checkStartUp(got map[string]any, settings string) []string {
	return compareStartUp(got, startUp(settings))
}

func compareStartUp(got, want map[string]any) []string {
	if got == nil {
		return []string{"AEGIS did not log its settings"}
	}
	seen := maps.Clone(got)
	for _, name := range []string{"time", "level", "msg", "address"} {
		delete(seen, name)
	}
	var problems []string
	for name, value := range want {
		if !reflect.DeepEqual(seen[name], value) {
			problems = append(problems, fmt.Sprintf("start-up log: %s is %v, want %v", name, seen[name], value))
		}
		delete(seen, name)
	}
	for name := range seen {
		problems = append(problems, "start-up log: "+name+" is not expected")
	}
	slices.Sort(problems)
	return problems
}

// calls compares the calls that AEGIS logged as sent with those the provider
// counted.
type calls struct {
	Logged  int `json:"logged_by_aegis"`
	Counted int `json:"counted_by_provider"`
	Extra   int `json:"logged_but_not_counted"`
}

// compareCalls looks at each agent run, chat and batch by itself, so that one
// cannot hide a difference in another. The provider may have missed a call if
// its client left or its connection failed before it arrived. Nothing else may
// differ.
func compareCalls(lines []logLine, records []providerRecord) (calls, []string) {
	type group struct {
		total, excused     int            // logged; excused: client left or connection failed
		answered, byStatus map[int]int    // answers by status, as logged and as counted
		other              map[string]int // logged calls that ended in any other way
		counted            int
	}
	groups := map[string]*group{}
	get := func(run, kind string) *group {
		name := kind
		if run != "" {
			name = run
		}
		if groups[name] == nil {
			groups[name] = &group{answered: map[int]int{}, other: map[string]int{}, byStatus: map[int]int{}}
		}
		return groups[name]
	}
	for _, l := range lines {
		if l.Msg != "request" || l.Tries == 0 {
			continue
		}
		g := get(l.RunID, l.Tenant)
		g.total += l.Tries
		if l.Tries == 2 { // a second try follows an answer or a failed connection
			if l.FirstStatus > 0 {
				g.answered[l.FirstStatus]++
			} else {
				g.excused++
			}
		}
		switch {
		case l.Call == "finished":
			g.answered[l.Provider]++
		case l.Call == "failed", l.Call == "cancelled" && l.Reason == "client_left":
			g.excused++
		default:
			g.other[l.Call]++
		}
	}
	for _, r := range records {
		g := get(r.RunID, r.Kind)
		g.counted++
		g.byStatus[r.Status]++
	}

	var c calls
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		g := groups[name]
		c.Logged += g.total
		c.Counted += g.counted
		extra := g.total - g.counted
		if extra < 0 {
			problems = append(problems, fmt.Sprintf("%s: the provider counted %d calls and AEGIS logged %d", name, g.counted, g.total))
			continue
		}
		c.Extra += extra
		for _, status := range slices.Sorted(maps.Keys(g.answered)) {
			if n := g.answered[status]; n > g.byStatus[status] {
				problems = append(problems, fmt.Sprintf("%s: AEGIS logged %d answers with status %d and the provider gave %d", name, n, status, g.byStatus[status]))
			}
		}
		// Which call is the extra one cannot be seen, so any call that ended in
		// another way counts against the run.
		if extra > g.excused || (extra > 0 && len(g.other) > 0) {
			problems = append(problems, fmt.Sprintf("%s: %d calls did not reach the provider, and not all can be explained by a client that left or a failed connection", name, extra))
		}
	}
	return c, problems
}

// checkNothingWaited is for the delay test: every request must have been sent
// at once and answered at the first try.
func checkNothingWaited(lines []logLine) []string {
	waited, other := 0, 0
	for _, l := range lines {
		switch {
		case l.Msg != "request":
		case l.WaitPlace+l.WaitTokens+l.WaitPause+l.WaitBreaker > 0:
			waited++
		case l.Status != 200 || l.Tries != 1:
			other++
		}
	}
	var problems []string
	if waited > 0 {
		problems = append(problems, fmt.Sprintf("%d requests waited inside AEGIS", waited))
	}
	if other > 0 {
		problems = append(problems, fmt.Sprintf("%d requests were refused or tried again by AEGIS", other))
	}
	return problems
}

// waits adds up what requests waited for. One request can wait for several
// things, one after the other.
type waits struct {
	Requests int     `json:"requests"`
	Seconds  float64 `json:"seconds"`
}

func (w *waits) add(ms int) {
	if ms > 0 {
		w.Requests++
		w.Seconds = math.Round((w.Seconds+float64(ms)/1000)*1000) / 1000
	}
}

// logSummary is what AEGIS did in one run, by its own log.
type logSummary struct {
	Requests      int            `json:"requests"`
	ForPlace      waits          `json:"waited_for_a_place"`
	ForTokens     waits          `json:"waited_for_tokens"`
	ForPause      waits          `json:"waited_for_a_429_pause"`
	ForBreaker    waits          `json:"waited_for_the_breaker"`
	Pauses        int            `json:"provider_429_pauses"`
	Turns         map[string]int `json:"turns"`
	Reasons       map[string]int `json:"reasons"`
	PushedOut     int            `json:"pushed_out"`
	SecondTries   map[string]int `json:"second_tries"`
	InternalError int            `json:"internal_errors"`
	BreakerEvents map[string]int `json:"breaker_events"`
}

func summarizeLog(lines []logLine) logSummary {
	s := logSummary{Turns: map[string]int{}, Reasons: map[string]int{}, SecondTries: map[string]int{}, BreakerEvents: map[string]int{}}
	for _, l := range lines {
		if l.Msg == "breaker" {
			s.BreakerEvents[l.Event]++
		}
		if l.Msg != "request" {
			continue
		}
		s.Requests++
		s.ForPlace.add(l.WaitPlace)
		s.ForTokens.add(l.WaitTokens)
		s.ForPause.add(l.WaitPause)
		s.ForBreaker.add(l.WaitBreaker)
		s.Reasons[l.Reason]++
		if l.Turn != "" {
			s.Turns[l.Turn]++
		}
		if l.SecondTry != "" {
			s.SecondTries[l.SecondTry]++
		}
		if l.ProviderPause > 0 {
			s.Pauses++
		}
		if l.PushedOut {
			s.PushedOut++
		}
		if l.CrashedAt != "" {
			s.InternalError++
		}
	}
	return s
}

// offRules says how far finished answers were from the time that the provider's
// rules give them, in milliseconds. It shows whether the laptop got slower.
type offRules struct {
	Answers int     `json:"answers"`
	Least   float64 `json:"least_ms"`
	Most    float64 `json:"most_ms"`
}

// checkTiming follows the rules in docs/TARGETS.md: 0.5 s and 1 s for each 100
// tokens, and slower for everyone above 7 answers at once.
func checkTiming(records []providerRecord) offRules {
	type change struct {
		at int64
		by int
	}
	var changes []change
	worked := slices.DeleteFunc(slices.Clone(records), func(r providerRecord) bool {
		return r.Outcome != "finished" && r.Outcome != "failed" && r.Outcome != "cancelled"
	})
	for _, r := range worked {
		changes = append(changes, change{r.Start, 1}, change{r.Stop, -1})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].at < changes[j].at })
	// done is the work that one answer would have got since the start.
	done := map[int64]float64{}
	work, running := 0.0, 0
	for i, c := range changes {
		if i > 0 && running > 0 {
			work += float64(c.at-changes[i-1].at) / 1e6 * min(1, 7/float64(running))
		}
		done[c.at] = work
		running += c.by
	}
	o := offRules{Least: math.Inf(1), Most: math.Inf(-1)}
	for _, r := range worked {
		if r.Outcome != "finished" {
			continue
		}
		o.Answers++
		off := done[r.Stop] - done[r.Start] - (500 + 10*float64(r.Output))
		o.Least, o.Most = min(o.Least, off), max(o.Most, off)
	}
	if o.Answers == 0 {
		return offRules{}
	}
	o.Least, o.Most = math.Round(o.Least*100)/100, math.Round(o.Most*100)/100
	return o
}

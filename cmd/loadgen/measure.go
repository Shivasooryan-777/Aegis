package main

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
)

// Seconds is a length of time. Infinity stands for a request that never got an
// answer and is written as "no answer".
type Seconds float64

func (s Seconds) MarshalJSON() ([]byte, error) {
	if math.IsInf(float64(s), 1) {
		return []byte(`"no answer"`), nil
	}
	if math.IsNaN(float64(s)) {
		return []byte("null"), nil
	}
	return json.Marshal(math.Round(float64(s)*1000) / 1000)
}

func (s Seconds) String() string {
	if math.IsInf(float64(s), 1) {
		return "no answer"
	}
	if math.IsNaN(float64(s)) {
		return "none"
	}
	return fmt.Sprintf("%.2f s", float64(s))
}

// ChatSummary describes the chat requests of one part of a run.
type ChatSummary struct {
	Requests    int     `json:"requests"`
	Answered    int     `json:"answered"`
	Refused     int     `json:"refused"`
	Failed      int     `json:"failed"`
	Unfinished  int     `json:"unfinished"`
	Left        int     `json:"left"`
	P95Answered Seconds `json:"p95_answered_s"` // decides target 1
	P95All      Seconds `json:"p95_all_s"`      // no answer counts as slowest
	Median      Seconds `json:"median_answered_s"`
}

// p95 is the value that 95% of the numbers do not exceed.
func p95(values []float64) Seconds { return percentile(values, 0.95) }

func percentile(values []float64, share float64) Seconds {
	if len(values) == 0 {
		return Seconds(math.NaN())
	}
	sorted := slices.Sorted(slices.Values(values))
	return Seconds(sorted[int(math.Ceil(share*float64(len(sorted))))-1])
}

func summarize(list []ChatResult) ChatSummary {
	var c ChatSummary
	var answered, all []float64
	for _, r := range list {
		c.Requests++
		switch r.End {
		case endAnswered:
			c.Answered++
			answered = append(answered, r.Seconds)
			all = append(all, r.Seconds)
			continue
		case endLeft: // chose to leave, so it belongs in neither p95
			c.Left++
			continue
		case endRefused:
			c.Refused++
		case endFailed:
			c.Failed++
		default:
			c.Unfinished++
		}
		all = append(all, math.Inf(1))
	}
	c.P95Answered, c.P95All, c.Median = p95(answered), p95(all), percentile(answered, 0.5)
	return c
}

// Measures is what one run showed.
type Measures struct {
	Chat     ChatSummary `json:"chat"`            // counts for targets 1 and 2
	ChatBad  ChatSummary `json:"chat_bad_period"` // scheduled from 70 to 100 s
	ChatLate ChatSummary `json:"chat_late"`       // scheduled after the counted part
	Recovery Seconds     `json:"chat_recovery_s"` // after the bad period, until 5 in a row are answered
	// The same, but answered on the app's first try, which can include a second
	// try by AEGIS. Again is how many of those 5 had one.
	RecoveryFirst Seconds      `json:"chat_recovery_first_try_s"`
	RecoveryAgain int          `json:"chat_recovery_first_try_with_second_try_by_aegis"`
	Refusals      ChatRefusals `json:"chat_refusals_by_aegis"`
	Repeats       Share        `json:"repeats"`          // target 6
	RepeatsB      Share        `json:"repeats_70_100_s"` // the same for the bad period
	// Turns that an agent began again under a new request ID, as counted at the
	// provider. Target 6 sees them as originals, so they are shown beside it.
	RepeatedTurns int         `json:"repeated_agent_turns"`
	Agents        []AgentSeen `json:"agents"`            // targets 4 and 5
	Batch         BatchSeen   `json:"batch"`             // target 8
	Leaving       Leaving     `json:"clients_that_left"` // target 3
}

// Share is repeats divided by originals, both counted at the provider.
type Share struct {
	Originals int     `json:"originals"`
	Repeats   int     `json:"repeats"`
	Percent   float64 `json:"percent"`
	ByAegis   int     `json:"repeats_by_aegis"` // the rest came from this program
}

// ChatRefusals counts chat requests that the breaker or the limit on repeats
// refused at least once, by when they were scheduled.
type ChatRefusals struct {
	CircuitOpen        int `json:"circuit_open_70_100_s"`
	CircuitOpenOutside int `json:"circuit_open_outside"`
	RetryLimit         int `json:"retry_limit_70_100_s"`
	RetryLimitOutside  int `json:"retry_limit_outside"`
}

func seeRefusals(s Scenario, chat []ChatResult) ChatRefusals {
	var c ChatRefusals
	for _, r := range chat {
		open, limit := &c.CircuitOpenOutside, &c.RetryLimitOutside
		if r.Scheduled >= s.BadReportFrom && r.Scheduled < s.BadReportTo {
			open, limit = &c.CircuitOpen, &c.RetryLimit
		}
		if slices.Contains(r.Reasons, "circuit_open") {
			*open++
		}
		if slices.Contains(r.Reasons, "retry_limit") {
			*limit++
		}
	}
	return c
}

// repeatsByAegis finds the calls that AEGIS added: this program numbers its own
// attempts, so the same number a second time did not come from it.
func repeatsByAegis(records []Record) []Record {
	type attempt struct {
		id, number string
	}
	seen := map[attempt]bool{}
	var list []Record
	inOrder := slices.Clone(records)
	sort.SliceStable(inOrder, func(i, j int) bool { return inOrder[i].Start < inOrder[j].Start })
	for _, r := range inOrder {
		a := attempt{r.RequestID, r.Sender}
		if r.Sender != "" && seen[a] {
			list = append(list, r)
		}
		seen[a] = true
	}
	return list
}

func share(originals, repeats int) Share {
	s := Share{Originals: originals, Repeats: repeats}
	if originals > 0 {
		s.Percent = math.Round(float64(repeats)/float64(originals)*1000) / 10
	}
	return s
}

// AgentSeen is what the provider saw of one agent run.
type AgentSeen struct {
	Name           string `json:"name"`
	Arrivals       int    `json:"arrivals"`
	Accepted       int    `json:"accepted"`
	Tokens         int    `json:"tokens"`
	Budget         int    `json:"call_budget,omitempty"`
	OverBudget     int    `json:"calls_over_budget"`
	AfterLoopLimit int    `json:"requests_after_5_identical_calls"`
	LastTurn       int    `json:"last_turn"`
	Ended          string `json:"ended,omitempty"`
}

// BatchSeen covers the run outside the bad period, until sending stops.
type BatchSeen struct {
	Finished     int     `json:"finished"`
	Tokens       int     `json:"tokens"`
	LeftoverRoom int     `json:"leftover_room_tokens"`
	Percent      float64 `json:"percent_of_leftover"`
	LongestGap   Seconds `json:"longest_gap_s"`
}

func measure(s Scenario, zero int64, chat []ChatResult, records []Record, totals Totals, turns map[string]turnTry, ended map[string]string) (Measures, error) {
	var m Measures
	var counted, bad, late []ChatResult
	for _, c := range chat {
		switch {
		case c.Scheduled >= s.BadReportFrom && c.Scheduled < s.BadReportTo:
			bad = append(bad, c)
		case c.Scheduled < s.CountBefore:
			counted = append(counted, c)
		default:
			late = append(late, c)
		}
	}
	m.Chat, m.ChatBad, m.ChatLate = summarize(counted), summarize(bad), summarize(late)

	from, err := s.provide("bad-start")
	if err != nil {
		return m, err
	}
	length, err := s.provide("bad-length")
	if err != nil {
		return m, err
	}
	m.Recovery = recovery(chat, from+length)
	m.Repeats = share(totals.All.Originals, totals.All.Repeats)
	originals, repeats := 0, 0
	for _, r := range records {
		if r.Attempt == 1 && turns[r.RequestID].try > 1 {
			m.RepeatedTurns++
		}
		if at := seconds(r.Start, zero); at >= s.BadReportFrom && at < s.BadReportTo {
			if r.Attempt == 1 {
				originals++
			} else {
				repeats++
			}
		}
	}
	m.RepeatsB = share(originals, repeats)
	again := map[string]bool{}
	for _, r := range repeatsByAegis(records) {
		again[r.RequestID] = true
		m.Repeats.ByAegis++
		if at := seconds(r.Start, zero); at >= s.BadReportFrom && at < s.BadReportTo {
			m.RepeatsB.ByAegis++
		}
	}
	m.RecoveryFirst, m.RecoveryAgain = recoveryFirstTry(chat, from+length, again)
	m.Refusals = seeRefusals(s, chat)
	m.Agents = seeAgents(s, records, turns, ended)
	m.Batch, err = seeBatch(s, zero, records)
	return m, err
}

func seconds(nanos, zero int64) float64 { return float64(nanos-zero) / 1e9 }

// recovery is the time from the end of the bad period to the scheduled time of
// a chat request that is answered together with the four after it.
func recovery(chat []ChatResult, end float64) Seconds {
	at, _ := fiveInRow(chat, end, func(c ChatResult) bool { return c.End == endAnswered })
	return at
}

// recoveryFirstTry is stricter: the app must not have had to try again. AEGIS
// may have, and again says for which requests it did.
func recoveryFirstTry(chat []ChatResult, end float64, again map[string]bool) (at Seconds, withAgain int) {
	at, five := fiveInRow(chat, end, func(c ChatResult) bool { return c.End == endAnswered && c.Attempts == 1 })
	for _, c := range five {
		if again[c.ID] {
			withAgain++
		}
	}
	return at, withAgain
}

func fiveInRow(chat []ChatResult, end float64, good func(ChatResult) bool) (Seconds, []ChatResult) {
	list := slices.Clone(chat)
	sort.Slice(list, func(i, j int) bool { return list[i].Scheduled < list[j].Scheduled })
	var row []ChatResult
	for _, c := range list {
		if c.Scheduled < end || c.End == endLeft {
			continue
		}
		if !good(c) {
			row = nil
			continue
		}
		if row = append(row, c); len(row) == 5 {
			return Seconds(row[0].Scheduled - end), row
		}
	}
	return Seconds(math.Inf(1)), nil
}

func seeAgents(s Scenario, records []Record, turns map[string]turnTry, ended map[string]string) []AgentSeen {
	list := []AgentSeen{}
	for _, a := range s.Agents {
		seen := AgentSeen{Name: a.Name, Budget: a.CallBudget, Ended: ended[a.Name]}
		for _, r := range records {
			if r.Kind != a.Name {
				continue
			}
			seen.Arrivals++
			if r.Accepted > 0 {
				seen.Accepted++
			}
			seen.Tokens += r.Charged
			turn := turns[r.RequestID].turn
			seen.LastTurn = max(seen.LastTurn, turn)
			// Turn 6 is the one whose conversation holds 5 identical calls.
			if a.Calls == callsSame && turn > loopRepeats {
				seen.AfterLoopLimit++
			}
		}
		if a.CallBudget > 0 {
			seen.OverBudget = max(0, seen.Accepted-a.CallBudget)
		}
		list = append(list, seen)
	}
	return list
}

// seeBatch compares batch with the room that chat and agents left. Tokens count
// where the request ended.
func seeBatch(s Scenario, zero int64, records []Record) (BatchSeen, error) {
	perMinute, err := s.provide("tokens-per-minute")
	if err != nil {
		return BatchSeen{}, err
	}
	stock, err := s.provide("token-stock")
	if err != nil {
		return BatchSeen{}, err
	}
	parts := [][2]float64{{0, min(s.BadReportFrom, s.StopSending)}, {s.BadReportTo, s.StopSending}}
	var b BatchSeen
	room := stock
	others := 0
	gap := 0.0
	for _, part := range parts {
		if part[1] <= part[0] {
			continue
		}
		room += perMinute / 60 * (part[1] - part[0])
		finishes := []float64{part[0], part[1]}
		for _, r := range records {
			at := seconds(r.Stop, zero)
			if at < part[0] || at >= part[1] {
				continue
			}
			if r.Kind != kindBatch {
				others += r.Charged
				continue
			}
			b.Tokens += r.Charged
			if r.Outcome == "finished" {
				b.Finished++
				finishes = append(finishes, at)
			}
		}
		sort.Float64s(finishes)
		for i := 1; i < len(finishes); i++ {
			gap = max(gap, finishes[i]-finishes[i-1])
		}
	}
	b.LongestGap = Seconds(gap)
	b.LeftoverRoom = int(room) - others
	if b.LeftoverRoom > 0 {
		b.Percent = math.Round(float64(b.Tokens)/float64(b.LeftoverRoom)*1000) / 10
	}
	return b, nil
}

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
	Chat     ChatSummary `json:"chat"`             // counts for targets 1 and 2
	ChatBad  ChatSummary `json:"chat_bad_period"`  // scheduled from 70 to 100 s
	ChatLate ChatSummary `json:"chat_late"`        // scheduled after the counted part
	Recovery Seconds     `json:"chat_recovery_s"`  // after the bad period, until 5 in a row are answered
	Repeats  Share       `json:"repeats"`          // target 6
	RepeatsB Share       `json:"repeats_70_100_s"` // the same for the bad period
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
	m.Agents = seeAgents(s, records, turns, ended)
	m.Batch, err = seeBatch(s, zero, records)
	return m, err
}

func seconds(nanos, zero int64) float64 { return float64(nanos-zero) / 1e9 }

// recovery is the time from the end of the bad period to the scheduled time of
// a chat request that is answered together with the four after it.
func recovery(chat []ChatResult, end float64) Seconds {
	list := slices.Clone(chat)
	sort.Slice(list, func(i, j int) bool { return list[i].Scheduled < list[j].Scheduled })
	inRow, start := 0, 0.0
	for _, c := range list {
		if c.Scheduled < end || c.End == endLeft {
			continue
		}
		if c.End != endAnswered {
			inRow = 0
			continue
		}
		if inRow == 0 {
			start = c.Scheduled
		}
		if inRow++; inRow == 5 {
			return Seconds(start - end)
		}
	}
	return Seconds(math.Inf(1))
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

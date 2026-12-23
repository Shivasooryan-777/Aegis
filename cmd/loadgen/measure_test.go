package main

import (
	"encoding/json"
	"math"
	"testing"
)

func chatList(answered, refused, left int) []ChatResult {
	var list []ChatResult
	for i := range answered {
		list = append(list, ChatResult{End: endAnswered, Seconds: float64(i + 1)})
	}
	for range refused {
		list = append(list, ChatResult{End: endRefused})
	}
	for range left {
		list = append(list, ChatResult{End: endLeft})
	}
	return list
}

func TestP95(t *testing.T) {
	inf := math.Inf(1)
	tests := []struct {
		name                    string
		answered, refused, left int
		wantAnswered, wantAll   float64
	}{
		{"all answered", 100, 0, 0, 95, 95},
		{"exactly 5% got no answer", 95, 5, 0, 91, 95},
		{"more than 5% got no answer", 94, 6, 0, 90, inf},
		{"clients who left do not count", 100, 0, 50, 95, 95},
		{"one answer", 1, 0, 0, 1, 1},
	}
	for _, tt := range tests {
		c := summarize(chatList(tt.answered, tt.refused, tt.left))
		if float64(c.P95Answered) != tt.wantAnswered || float64(c.P95All) != tt.wantAll || c.Left != tt.left || c.Refused != tt.refused {
			t.Errorf("%s: %+v", tt.name, c)
		}
	}
	text, err := json.Marshal([]Seconds{1.23456, Seconds(inf), Seconds(math.NaN())})
	if err != nil || string(text) != `[1.235,"no answer",null]` {
		t.Errorf("%s, %v", text, err)
	}
}

func TestMeasure(t *testing.T) {
	s := mainScenario(t)
	at := func(sec float64) int64 { return int64(sec * 1e9) }
	chat := []ChatResult{
		{Scheduled: 69.9, End: endAnswered, Seconds: 2}, {Scheduled: 70, End: endFailed}, {Scheduled: 99.9, End: endAnswered, Seconds: 9},
		{Scheduled: 100, End: endRefused}, {Scheduled: 104.9, End: endAnswered, Seconds: 1}, {Scheduled: 105, End: endUnfinished},
	}
	records := []Record{
		{Kind: kindBatch, RequestID: "b1", Attempt: 1, Accepted: 1, Start: at(1), Stop: at(5), Outcome: "finished", Charged: 1200},
		{Kind: kindBatch, RequestID: "b2", Attempt: 1, Accepted: 1, Start: at(1), Stop: at(65), Outcome: "finished", Charged: 1200},
		{Kind: kindBatch, RequestID: "b3", Attempt: 1, Accepted: 1, Start: at(71), Stop: at(80), Outcome: "finished", Charged: 9999},
		{Kind: kindBatch, RequestID: "b3", Attempt: 2, Start: at(81), Stop: at(81), Outcome: "rate_limited"},
		{Kind: "agent-loop", RequestID: "l5", Attempt: 1, Accepted: 1, Start: at(2), Stop: at(3), Charged: 500},
		{Kind: "agent-loop", RequestID: "l6", Attempt: 1, Accepted: 1, Start: at(4), Stop: at(5), Charged: 500},
		{Kind: "agent-loop", RequestID: "l6", Attempt: 2, Accepted: 0, Start: at(6), Stop: at(6)},
	}
	for range 33 {
		records = append(records, Record{Kind: "agent-over-budget", Attempt: 1, Accepted: 1, Start: at(10), Stop: at(11), Charged: 100})
	}
	var totals Totals
	totals.All.Originals, totals.All.Repeats = 40, 10
	m, err := measure(s, 0, chat, records, totals, map[string]turnTry{"l5": {5, 1}, "l6": {6, 2}}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if m.Chat.Requests != 3 || m.ChatBad.Requests != 2 || m.ChatLate.Requests != 1 || m.Chat.Refused != 1 {
		t.Errorf("chat parts: %+v %+v %+v", m.Chat, m.ChatBad, m.ChatLate)
	}
	if m.RepeatedTurns != 1 {
		t.Errorf("%d repeated turns, want 1", m.RepeatedTurns)
	}
	if m.Repeats.Percent != 25 || m.RepeatsB.Percent != 100 {
		t.Errorf("repeats: %+v %+v", m.Repeats, m.RepeatsB)
	}
	if loop := m.Agents[0]; loop.AfterLoopLimit != 2 || loop.Accepted != 2 || loop.LastTurn != 6 {
		t.Errorf("loop: %+v", loop)
	}
	if over := m.Agents[1]; over.OverBudget != 3 || over.Tokens != 3300 {
		t.Errorf("over budget: %+v", over)
	}
	// Room: 10,000 saved up + 2,000 a second for 70 + 15 seconds, less 4,300.
	if m.Batch.Finished != 2 || m.Batch.Tokens != 2400 || m.Batch.LeftoverRoom != 175_700 || m.Batch.LongestGap != 60 {
		t.Errorf("batch: %+v", m.Batch)
	}
}

func TestRecovery(t *testing.T) {
	list := []ChatResult{{Scheduled: 91, End: endAnswered}, {Scheduled: 92, End: endFailed}}
	for i := range 5 {
		list = append(list, ChatResult{Scheduled: 93 + float64(i), End: endAnswered}, ChatResult{Scheduled: 93.5 + float64(i), End: endLeft})
	}
	if got := recovery(list, 90); got != 3 {
		t.Errorf("got %v, want 3 s", got)
	}
	if got := recovery(list[:6], 90); !math.IsInf(float64(got), 1) {
		t.Errorf("got %v, want no answer", got)
	}
}

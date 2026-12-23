package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mainScenario(t *testing.T) Scenario {
	t.Helper()
	s, _, err := loadScenario(filepath.Join("..", "..", "scenarios", "main.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// messageTokens is the input size as the provider counts it.
func messageTokens(t *testing.T, body []byte) int {
	t.Helper()
	var in struct{ Messages json.RawMessage }
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	if len(in.Messages)%bytesPerToken != 0 {
		t.Fatalf("%d bytes is not a whole number of tokens", len(in.Messages))
	}
	return len(in.Messages) / bytesPerToken
}

func TestHashIgnoresLineEndings(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", "main.json"))
	if err != nil {
		t.Fatal(err)
	}
	unix := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	hash := func(d []byte) string {
		path := filepath.Join(t.TempDir(), "s.json")
		if err := os.WriteFile(path, d, 0o600); err != nil {
			t.Fatal(err)
		}
		_, h, err := loadScenario(path)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	a, b := hash(unix), hash(bytes.ReplaceAll(unix, []byte("\n"), []byte("\r\n")))
	c := hash(bytes.Replace(unix, []byte(`"workers": 26`), []byte(`"workers": 25`), 1))
	if a != b || a == c {
		t.Errorf("hashes %s, %s and %s", a, b, c)
	}
}

func TestScenarioLimits(t *testing.T) {
	tests := map[string]func(*Scenario){
		"too long":                 func(s *Scenario) { s.Length = 121 },
		"too many connections":     func(s *Scenario) { s.Batch.Workers = 27 },
		"too many retries":         func(s *Scenario) { s.Retry.Max = 3 },
		"counting after the stop":  func(s *Scenario) { s.CountBefore = 116 },
		"rules nobody follows":     func(s *Scenario) { s.AfterFailure.Batch = "stops" },
		"no room for a tool call":  func(s *Scenario) { s.Agents[0].Grow = 20 },
		"two agents with one name": func(s *Scenario) { s.Agents[0].Name = s.Agents[1].Name },
	}
	for name, change := range tests {
		s := mainScenario(t)
		change(&s)
		if s.validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestChatPlanIsFixed(t *testing.T) {
	s := mainScenario(t)
	a := chatPlan(s, 1)
	other := s
	other.Batch.Workers, other.Agents = 0, nil
	if !reflect.DeepEqual(a, chatPlan(other, 1)) {
		t.Error("chat changed when the other traffic changed")
	}
	if reflect.DeepEqual(a, chatPlan(s, 2)) {
		t.Error("another seed gave the same chat")
	}
	noMax, leave := 0, 0
	for i, q := range a {
		if i > 0 && q.At <= a[i-1].At || q.At >= s.StopSending {
			t.Fatalf("request %d is scheduled at %v", i, q.At)
		}
		if got := messageTokens(t, q.Body); got != q.Input {
			t.Errorf("%s has %d tokens, want %d", q.ID, got, q.Input)
		}
		if bytes.Contains(q.Body, []byte("max_tokens")) != (q.MaxTokens > 0) {
			t.Errorf("%s: max_tokens in the body does not match the plan", q.ID)
		}
		if q.MaxTokens == 0 {
			noMax++
		}
		if q.LeaveIn > 0 {
			leave++
		}
	}
	if n := len(a); n < 180 || n > 280 || noMax == 0 || leave == 0 {
		t.Errorf("%d requests, %d without max_tokens, %d leaving", n, noMax, leave)
	}
}

func TestBatchItems(t *testing.T) {
	s := mainScenario(t)
	a, b := batchItem(s, 1, 3, 7), batchItem(s, 1, 3, 7)
	if !reflect.DeepEqual(a, b) || messageTokens(t, a.Body) != a.Input || a.MaxTokens != 400 {
		t.Errorf("got %+v", a)
	}
	if bytes.Equal(a.Body, batchItem(s, 1, 3, 8).Body) || bytes.Equal(a.Body, batchItem(s, 1, 4, 7).Body) {
		t.Error("two batch items have the same body")
	}
}

// calls lists the tool calls in a body, as AEGIS will see them.
func calls(t *testing.T, body []byte) []string {
	t.Helper()
	var in struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, m := range in.Messages {
		for _, c := range m.ToolCalls {
			if !json.Valid([]byte(c.Function.Arguments)) {
				t.Errorf("arguments are not JSON: %s", c.Function.Arguments)
			}
			list = append(list, c.Function.Name+c.Function.Arguments)
		}
	}
	return list
}

func longestRepeat(list []string) int {
	longest, run := 0, 0
	for i, c := range list {
		if i == 0 || c != list[i-1] {
			run = 0
		}
		run++
		longest = max(longest, run)
	}
	return longest
}

func TestAgentTurns(t *testing.T) {
	want := map[string]struct{ repeat, largest int }{ // at turn 28
		"agent-loop":            {27, 300 + 27*46},
		"agent-over-budget":     {1, 300},
		"agent-healthy-repeats": {4, 300 + 27*46},
		"agent-healthy-varies":  {1, 300 + 27*46},
	}
	for _, a := range mainScenario(t).Agents {
		q := agentTurn(a, 1, 28, 1)
		if got := messageTokens(t, q.Body); got != q.Input || got != want[a.Name].largest {
			t.Errorf("%s: %d tokens, plan says %d, want %d", a.Name, got, q.Input, want[a.Name].largest)
		}
		if got := longestRepeat(calls(t, q.Body)); got != want[a.Name].repeat {
			t.Errorf("%s: %d identical calls in a row, want %d", a.Name, got, want[a.Name].repeat)
		}
		again := agentTurn(a, 1, 28, 2)
		if !bytes.Equal(q.Body, again.Body) || q.ID == again.ID || q.Output != again.Output {
			t.Errorf("%s: trying the turn again must send the same content under a new ID", a.Name)
		}
		last := agentTurn(a, 1, a.MaxTurns, 1)
		if messageTokens(t, last.Body) != last.Input || last.Input+last.MaxTokens >= 5500 {
			t.Errorf("%s: the last turn needs %d tokens", a.Name, last.Input+last.MaxTokens)
		}
	}
	// The loop's conversation holds 5 identical calls from turn 6 on.
	loop := mainScenario(t).Agents[0]
	if n := longestRepeat(calls(t, agentTurn(loop, 1, 6, 1).Body)); n != 5 {
		t.Errorf("turn 6 holds %d identical calls, want 5", n)
	}
}

// Chat and the healthy agents must leave clear room for batch.
func TestPlanLeavesRoom(t *testing.T) {
	for seed := range uint64(5) {
		list, err := planTokens(mainScenario(t), seed)
		if err != nil {
			t.Fatal(err)
		}
		used := 0.0
		for _, p := range list {
			if p.name == kindChat || strings.Contains(p.name, "healthy") {
				used += p.perSec
			}
		}
		if used > 1500 {
			t.Errorf("seed %d: chat and the healthy agents plan %0.f of 2000 tokens a second", seed, used)
		}
	}
}

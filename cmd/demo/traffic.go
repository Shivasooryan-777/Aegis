package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// The load of the demo. It was chosen before the demo ran for the first time
// and is not tuned afterwards, whatever the table shows.
//
//   - The sizes, the pace of chat and the agent's pause are those of the load in
//     the measured runs (scenarios/main.json), so that the problem is the same.
//   - There are fewer batch workers (20, not 26) and chat connections (12, not
//     17), and 40 s instead of 2 minutes, to stay gentle on a laptop and below
//     3 minutes in all.
//   - There is one agent instead of four, and no outage and no user who leaves
//     early. The table stays small that way, and the measured runs have them.
//   - The seed is 1 because it is the plainest choice.
const (
	seed            = 1
	chatPerSecond   = 2.0
	chatConnections = 12
	batchWorkers    = 20
	agentPause      = time.Second
	agentRetryPause = 2 * time.Second
	identicalCalls  = 5 // AEGIS's default: after this many it stops an agent
)

// The kinds of request, as the simulated provider counts them.
const (
	kindChat      = "chat"
	kindBatch     = "batch"
	kindAgent     = "agent"
	kindAgentLate = "agent-after-5-identical-calls"
)

// request is one request to the provider. Its retries are exactly the same.
type request struct {
	id, kind        string
	priority, runID string // for AEGIS
	body            []byte
	answer          int           // tokens that the simulated provider answers with
	due             time.Duration // for chat: when the user presses enter
}

// random gives numbers that depend on the seed and two others alone. So both
// halves of the demo send the same requests, however fast they go.
func random(a, b int) *rand.Rand { return rand.New(rand.NewPCG(seed, uint64(a)<<32|uint64(b))) }

func between(r *rand.Rand, low, high int) int { return low + r.IntN(high-low+1) }

// chatPlan lists every chat request. Users come at random moments.
func chatPlan(length time.Duration) []request {
	r := random(1, 0)
	next := func() time.Duration { return time.Duration(r.ExpFloat64() / chatPerSecond * float64(time.Second)) }
	var list []request
	for due := next(); due < length; due += next() {
		list = append(list, request{id: fmt.Sprintf("chat-%d", len(list)+1), kind: kindChat, priority: "interactive", due: due,
			body: body(200, userMessage(between(r, 200, 400))), answer: between(r, 50, 150)})
	}
	return list
}

// batchItem is item n of one worker.
func batchItem(worker, n int) request {
	return request{id: fmt.Sprintf("batch-%d-%d", worker, n), kind: kindBatch, priority: "batch",
		body: body(400, userMessage(between(random(2+worker, n), 720, 880))), answer: 400}
}

// agentTurn is one turn of an agent that is stuck: its conversation holds the
// same tool call again and again. The try is part of the ID, because an agent
// that comes back to a turn sends a new request.
func agentTurn(turn, try int) request {
	messages := []message{userMessage(300)}
	for i := 1; i < turn; i++ {
		id := fmt.Sprintf("call-%d", i)
		messages = append(messages,
			message{Role: "assistant", ToolCalls: []toolCall{{ID: id, Type: "function", Function: function{Name: "search", Arguments: `{"text":"TODO"}`}}}},
			message{Role: "tool", ToolCallID: id, Content: "nothing found"})
	}
	kind := kindAgent
	if turn > identicalCalls { // the conversation now holds 5 identical calls
		kind = kindAgentLate
	}
	return request{id: fmt.Sprintf("agent-%d-%d", turn, try), kind: kind, priority: "agent", runID: "demo-run",
		body: body(100, messages...), answer: between(random(1000, turn), 30, 80)}
}

// The parts of a request in the OpenAI format.
type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function function `json:"function"`
}

type function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// userMessage is filler text. Alone in a request it counts as this many tokens,
// because AEGIS and the simulated provider take 4 bytes as one token.
func userMessage(tokens int) message {
	const words = "some plain filler text to give this message a realistic size "
	size := 4*tokens - len(`[{"role":"user","content":""}]`)
	return message{Role: "user", Content: strings.Repeat(words, size/len(words)+1)[:size]}
}

func body(maxTokens int, messages ...message) []byte {
	data, err := json.Marshal(map[string]any{"model": "simulated", "max_tokens": maxTokens, "messages": messages})
	if err != nil {
		panic("the demo made a request that is not JSON: " + err.Error()) // plain text cannot cause this
	}
	return data
}

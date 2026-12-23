package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
)

const (
	kindChat  = "chat"
	kindBatch = "batch"

	bytesPerToken  = 4
	minStartTokens = 80
	minGrowTokens  = 46
)

// Request is one planned request. Retries send exactly the same one again.
type Request struct {
	ID        string
	Kind      string
	Tenant    string
	Priority  string
	RunID     string
	Turn      int // for agents
	Body      []byte
	Input     int
	Output    int
	MaxTokens int     // 0 means the request leaves it out
	At        float64 // for chat: when it is scheduled, in seconds
	LeaveIn   float64 // the client leaves after this many seconds; 0 means it stays
}

// stream returns random numbers that depend on the seed and a name alone. Every
// kind of traffic has its own, so adding batch work cannot change chat.
func stream(seed uint64, name string) *rand.Rand {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d|%s", seed, name))
	return rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum[:8]), binary.BigEndian.Uint64(sum[8:16])))
}

func (s Span) pick(r *rand.Rand) float64 { return s[0] + r.Float64()*(s[1]-s[0]) }

func (s Span) pickInt(r *rand.Rand) int { return int(s[0]) + r.IntN(int(s[1]-s[0])+1) }

// chatPlan lists every chat request of a run before the run starts.
func chatPlan(s Scenario, seed uint64) []Request {
	times := stream(seed, "chat times")
	var list []Request
	for at := times.ExpFloat64() / s.Chat.PerSecond; at < s.StopSending; at += times.ExpFloat64() / s.Chat.PerSecond {
		id := fmt.Sprintf("chat-%04d", len(list)+1)
		r := stream(seed, id)
		q := Request{ID: id, Kind: kindChat, Tenant: kindChat, Priority: "interactive", At: at,
			Input: s.Chat.Input.pickInt(r), Output: s.Chat.Output.pickInt(r), MaxTokens: s.Chat.MaxTokens}
		if r.Float64() < s.Chat.NoMaxShare {
			q.MaxTokens = 0
		}
		if r.Float64() < s.Chat.LeaveShare {
			q.LeaveIn = s.Chat.LeaveAfter.pick(r)
		}
		q.Body = body(userMessage(id, q.Input), q.MaxTokens)
		list = append(list, q)
	}
	return list
}

// batchItem is item n of one worker. It is the same however fast the run goes.
func batchItem(s Scenario, seed uint64, worker, n int) Request {
	id := fmt.Sprintf("batch-%02d-%04d", worker, n)
	r := stream(seed, id)
	q := Request{ID: id, Kind: kindBatch, Tenant: kindBatch, Priority: "batch",
		Input: s.Batch.Input.pickInt(r), Output: s.Batch.Output, MaxTokens: s.Batch.Output}
	if r.Float64() < s.Batch.LeaveShare {
		q.LeaveIn = s.Batch.LeaveAfter.pick(r)
	}
	q.Body = body(userMessage(id, q.Input), q.MaxTokens)
	return q
}

// agentTurn is one turn of an agent. The try number is for an agent that comes
// back to the same turn after a failure: the content is the same, but it is a
// new request with its own ID.
func agentTurn(a Agent, seed uint64, turn, try int) Request {
	r := stream(seed, fmt.Sprintf("%s-%d", a.Name, turn))
	q := Request{ID: fmt.Sprintf("%s-t%03d-%d", a.Name, turn, try), Kind: a.Name, Tenant: "agents", Priority: "agent",
		RunID: a.Name, Turn: turn, Output: a.Output.pickInt(r), MaxTokens: a.MaxTokens}

	var text string
	if a.Grow == 0 {
		// A fixed size: one task and one earlier tool call.
		call := toolCall(a, turn, minGrowTokens*bytesPerToken)
		text = userMessage(a.Name, a.Start-len(call)/bytesPerToken) + call
		q.Input = a.Start
	} else {
		// The whole conversation is sent every time, as real agents do.
		var b strings.Builder
		b.WriteString(userMessage(a.Name, a.Start))
		for earlier := 1; earlier < turn; earlier++ {
			b.WriteString(toolCall(a, earlier, a.Grow*bytesPerToken))
		}
		text = b.String()
		q.Input = a.Start + (turn-1)*a.Grow
	}
	q.Body = body(text, q.MaxTokens)
	return q
}

// userMessage makes a message so that the list holding it is exactly tokens
// long. The two brackets of the list are added in body.
func userMessage(name string, tokens int) string {
	open, end := `{"role":"user","content":"Task `+name+`. `, `"}`
	fill := tokens*bytesPerToken - len(open) - len(end) - len("[]")
	return open + filler(fill) + end
}

// toolCall is a tool call the model made earlier, with its result.
func toolCall(a Agent, number, size int) string {
	what := "x"
	switch a.Calls {
	case callsDifferent:
		what = fmt.Sprintf("d%d", number)
	case callsFour:
		what = fmt.Sprintf("f%d", (number-1)/4) // four the same, then a new one
	}
	open := fmt.Sprintf(`,{"role":"assistant","tool_calls":[{"id":"c%d","type":"function","function":{"name":"grep","arguments":"{\"q\":\"%s\"}"}}]}`, number, what) +
		fmt.Sprintf(`,{"role":"tool","tool_call_id":"c%d","content":"`, number)
	end := `"}`
	return open + filler(size-len(open)-len(end)) + end
}

func filler(n int) string {
	const words = "some plain filler text to give this message a realistic size "
	return strings.Repeat(words, max(n, 0)/len(words)+1)[:max(n, 0)]
}

func body(messages string, maxTokens int) []byte {
	in := struct {
		Model     string          `json:"model"`
		Messages  json.RawMessage `json:"messages"`
		MaxTokens int             `json:"max_tokens,omitempty"`
	}{"simulated", json.RawMessage("[" + messages + "]"), maxTokens}
	data, err := json.Marshal(in)
	if err != nil {
		panic("loadgen made a body that is not JSON: " + err.Error())
	}
	return data
}

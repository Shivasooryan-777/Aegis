package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
)

// The names of the calls. The result files use them, so a later run can tell
// which calls are still missing.
const (
	idUnknownModel = "unknown-model"
	idDirect       = "direct"
	idTools        = "tools"
	idToolResult   = "tool-result"
	idOtherField   = "other-field"
	idAgent        = "agent"
	idThinking     = "thinking"
	idShort        = "speed-short-1"
)

const (
	shortLimit = 4
	longLimit  = 64
	otherLimit = 16
	agentRun   = "real-check-agent"
)

// call is one planned call.
type call struct {
	No     int // in the whole plan
	ID     string
	Text   string // the kind of text, for the calls that measure the estimate
	Model  string
	Field  string // that holds the answer limit; empty if AEGIS has to add one
	Limit  int
	Direct bool   // straight to the provider, not through AEGIS
	RunID  string // of an agent run
	Agent  bool   // sent with the agent priority
	Heavy  bool   // may use far more tokens than its estimate
	Extra  map[string]any
	Body   []byte
}

func message(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

// encode writes JSON as most apps do: letters of other scripts stay as they are.
func encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic("realcheck: a planned request cannot be written as JSON") // only our own plain values
	}
	return bytes.TrimSpace(b.Bytes())
}

// body builds the request of a call.
func (c call) body(messages []any) []byte {
	in := map[string]any{"model": c.Model, "messages": messages}
	if c.Field != "" {
		in[c.Field] = c.Limit
	}
	maps.Copy(in, c.Extra)
	return encode(in)
}

// estimate works out AEGIS's estimate for the input: the bytes of these four
// parts divided by 4, rounded up. A test compares it with AEGIS itself.
func estimate(body []byte) int {
	var in map[string]json.RawMessage
	if json.Unmarshal(body, &in) != nil {
		return 0
	}
	size := 0
	for _, name := range []string{"messages", "tools", "functions", "response_format"} {
		if part := in[name]; string(part) != "null" {
			size += len(part)
		}
	}
	return (size + 3) / 4
}

// ask puts a question behind a text and cuts the text to the wanted size.
func ask(text, question string, size int) []any {
	letters := []rune(text) // so that no letter is cut in half
	for {
		messages := []any{message("user", string(letters)+"\n\n"+question)}
		over := len(encode(messages)) - 4*size
		if over <= 0 || len(letters) == 0 {
			return messages
		}
		letters = letters[:max(0, len(letters)-max(1, over/4))]
	}
}

const (
	// About 110 tokens. If a provider ignored the limit, the answer would still end soon.
	countTo40 = "Ignore the text above. Write the numbers from 1 to 40, separated by commas, and nothing else."
	sayOK     = "Ignore the text above. Reply with the single word OK."
	// About 40 tokens, so an ignored limit of 16 would show and still stay under 64.
	countTo16 = "Write the numbers from 1 to 16, separated by commas, without spaces, and nothing else."
	riddle    = "A shelf holds 3 red and 5 blue books. Two blue books are lent out. How many books are left? Answer with one number."
)

// tools are made-up tool definitions.
func tools() []any {
	field := func(kind, text string) map[string]any { return map[string]any{"type": kind, "description": text} }
	tool := func(name, text string, required []string, fields map[string]any) map[string]any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": text,
			"parameters": map[string]any{"type": "object", "properties": fields, "required": required}}}
	}
	return []any{
		tool("find_book", "Find a book in the small library by its title. Returns the shelf and whether the book is lent out.",
			[]string{"title"}, map[string]any{"title": field("string", "The title of the book, or a part of it")}),
		tool("lend_book", "Lend a book to a reader. Fails if the book is lent out already or the reader has too many books.",
			[]string{"title", "reader"}, map[string]any{
				"title":  field("string", "The exact title of the book"),
				"reader": field("string", "The name of the reader, as written on the library card"),
				"weeks":  field("integer", "For how many weeks, from 1 to 6. The usual time is 3 weeks"),
			}),
		tool("list_overdue", "List the books that should have come back before a given day, with the oldest at the start.",
			[]string{"day"}, map[string]any{
				"day":   field("string", "The day in the form YYYY-MM-DD"),
				"shelf": field("string", "Only look at this shelf. Leave it out to look at all shelves"),
				"most":  field("integer", "The largest number of books to return, from 1 to 50"),
			}),
		tool("reserve_room", "Reserve the reading room for a group. The room has 12 chairs and is closed on Sundays.",
			[]string{"day", "from", "people"}, map[string]any{
				"day":    field("string", "The day in the form YYYY-MM-DD"),
				"from":   field("string", "The time when the group arrives, in the form HH:MM"),
				"people": field("integer", "The number of people in the group, from 2 to 12"),
				"tea":    field("boolean", "Whether tea should be ready when the group arrives"),
			}),
	}
}

const toolQuestion = "Where is the book called Winter Bridges? Call the tool find_book with that title."

// sampleToolCall stands in for the model's tool call in the dry run. The real
// one is only known once the model has answered.
var sampleToolCall = json.RawMessage(`[{"id":"call_example01","type":"function","function":{"name":"find_book","arguments":"{\"title\":\"Winter Bridges\"}"}}]`)

// toolReply is what the model's message with its tool call is reduced to. Extra
// may hold a signature that the provider wants to see again.
type toolReply struct {
	Calls json.RawMessage
	Extra json.RawMessage
	ID    string // of the call that is answered
}

// withToolResult builds the call that sends the tool's result back.
func (c call) withToolResult(r toolReply) call {
	said := map[string]any{"role": "assistant", "content": nil, "tool_calls": r.Calls}
	if len(r.Extra) > 0 {
		said["extra_content"] = r.Extra
	}
	c.Body = c.body([]any{message("user", toolQuestion), said,
		map[string]any{"role": "tool", "tool_call_id": r.ID, "content": `{"shelf":"C4","lent_out":false}`}})
	return c
}

// planFor lists the calls for one provider. The short plan is for accounts with
// few requests a day.
func planFor(p provider, short bool) []call {
	extra := func(more ...map[string]any) map[string]any {
		all := maps.Clone(p.Off)
		for _, m := range more {
			maps.Copy(all, m)
		}
		return all
	}
	speed := func(id string, limit int) call {
		c := call{ID: id, Text: "English", Model: p.Model, Field: p.Field, Limit: limit, Extra: extra()}
		c.Body = c.body(ask(textFile("english"), countTo40, usualSize))
		return c
	}
	kind := func(id, name, text string, size int) call {
		c := call{ID: id, Text: name, Model: p.Model, Field: p.Field, Limit: shortLimit, Extra: extra(), Heavy: size == heavySize}
		c.Body = c.body(ask(text, sayOK, size))
		return c
	}
	small := func(c call, question string) call {
		c.Body = c.body([]any{message("user", question)})
		return c
	}
	direct := speed(idDirect, shortLimit)
	direct.Direct = true

	withTools := call{ID: idTools, Text: "tool definitions", Model: p.Model, Field: p.Field, Limit: longLimit, Agent: true,
		Extra: extra(p.WithTools, map[string]any{"tools": tools(), "tool_choice": p.ToolChoice})}
	withTools = small(withTools, toolQuestion)
	result := withTools
	result.ID, result.Text = idToolResult, "tool result"
	result.Extra = extra(p.WithTools, map[string]any{"tools": tools(), "tool_choice": "auto"})
	result = result.withToolResult(toolReply{Calls: sampleToolCall, ID: "call_example01"})

	all := []call{
		speed(idShort, shortLimit),
		speed("speed-long-1", longLimit),
		speed("speed-short-2", shortLimit),
		speed("speed-long-2", longLimit),
		speed("speed-short-3", shortLimit),
		small(call{ID: idUnknownModel, Model: p.NoSuchModel, Field: p.Field, Limit: shortLimit}, "Hello"),
		direct,
		kind("numbers", "long numbers", longNumbers(), heavySize),
		kind("code", "code", textFile("code"), usualSize),
		kind("hindi", "Hindi", textFile("hindi"), usualSize),
		kind("json", "JSON", orders(), usualSize),
		kind("random", "random letters and digits", randomLetters(), heavySize),
		kind("chinese", "Chinese", textFile("chinese"), usualSize),
		withTools,
		result,
		small(call{ID: idOtherField, Model: p.Model, Field: p.Other, Limit: otherLimit, Extra: extra()}, countTo16),
		small(call{ID: idAgent, Model: p.Model, Limit: longLimit, RunID: agentRun, Agent: true, Extra: extra()}, countTo16),
		small(call{ID: idThinking, Model: p.Thinker, Field: p.Field, Limit: longLimit, Extra: maps.Clone(p.On)}, riddle),
	}
	for i := range all {
		all[i].No = i + 1
	}
	if short {
		left := []string{"speed-short-2", "speed-long-2", "speed-short-3", "code", "json", idOtherField}
		all = slices.DeleteFunc(all, func(c call) bool { return slices.Contains(left, c.ID) })
	}
	return all
}

package runguard

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func called(args string) string { return calledTool("grep", args) }

var number int

// calledTool is an assistant message with one tool call. Its ID is always new.
func calledTool(name, args string) string {
	number++
	text, _ := json.Marshal(args)
	return fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"c%d","type":"function","function":{"name":%q,"arguments":%s}}]},{"role":"tool","tool_call_id":"c%d","content":"result %d"}`,
		number, name, text, number, number)
}

func older(args string) string {
	text, _ := json.Marshal(args)
	return fmt.Sprintf(`{"content":null,"function_call":{"arguments":%s,"name":"grep"},"role":"assistant"}`, text)
}

func times(n int, f func() string) string {
	var list []string
	for range n {
		list = append(list, f())
	}
	return strings.Join(list, ",")
}

func talk(messages ...string) []byte {
	return []byte(`{"model":"m","messages":[{"role":"user","content":"go"},` + strings.Join(messages, ",") + `]}`)
}

func TestIdentical(t *testing.T) {
	todo := `{"path":"src","pattern":"TODO"}`
	same := func() string { return called(todo) }
	several := func(args ...string) string {
		var list []string
		for i, a := range args {
			text, _ := json.Marshal(a)
			list = append(list, fmt.Sprintf(`{"id":"x%d","function":{"name":"grep","arguments":%s}}`, i, text))
		}
		return `{"role":"assistant","tool_calls":[` + strings.Join(list, ",") + `]}`
	}
	tests := []struct {
		name  string
		body  []byte
		wants int
	}{
		{"no tool calls", talk(`{"role":"assistant","content":"hi"}`), 0},
		{"the example in DESIGN.md 3.6", talk(same(), calledTool("read", `{"path":"main.go"}`), same(), called(`{"pattern":"TODO", "path":"src"}`), times(3, same)), 5},
		{"5 identical", talk(times(5, same)), 5},
		{"8 identical, counted up to 5", talk(times(8, same)), 5},
		{"4 identical", talk(times(4, same)), 4},
		{"4 and then a different one", talk(times(4, same), called(`{"path":"x"}`)), 1},
		{"5 long ago, then a different one", talk(times(5, same), called(`{"path":"x"}`)), 1},
		{"same tool, always new arguments", talk(times(8, func() string { number++; return called(fmt.Sprintf(`{"q":%d}`, number)) })), 1},
		{"same arguments, another tool", talk(times(4, same), calledTool("find", todo)), 1},
		{"spaces and order", talk(called(`{"a":1,"b":{"c":2,"d":3}}`), called("{ \"b\": {\"d\":3,\n\"c\":2}, \"a\":1 }")), 2},
		{"escaped letters", talk(called(`{"a":"é/"}`), called(`{"a":"\u00e9\/"}`)), 2},
		{"order in a list matters", talk(called(`{"a":[1,2]}`), called(`{"a":[2,1]}`)), 1},
		{"large numbers are not rounded", talk(called(`{"id":9007199254740993}`), called(`{"id":9007199254740992}`)), 1},
		{"larger ones", talk(called(`{"id":123456789012345678901234567890}`), called(`{"id":123456789012345678901234567891}`)), 1},
		{"long fractions", talk(called(`{"x":0.12345678901234567891}`), called(`{"x":0.12345678901234567892}`)), 1},
		{"large numbers, same", talk(called(`{"id":9007199254740993}`), called(`{ "id" : 9007199254740993 }`)), 2},
		{"not JSON, same", talk(called(`path=src TODO`), called(`path=src TODO`)), 2},
		{"not JSON, different", talk(called(`path=src TODO`), called(`path=src  TODO`)), 1},
		{"cut off JSON", talk(called(`{"path":"sr`), called(`{"path":"src`)), 1},
		{"no arguments", talk(called(``), called(``)), 2},
		{"broken characters that differ", talk(called(`{"a":"\ud800"}`), called(`{"a":"\ud801"}`)), 1},
		{"double names keep their order", talk(called(`{"a":1,"a":2}`), called(`{"a":2,"a":1}`)), 1},
		{"several calls in one message", talk(several(todo, todo, todo), several(todo, todo)), 5},
		{"a pair of calls again and again is not caught", talk(times(5, func() string { return several(todo, `{"q":1}`) })), 1},
		{"older form", talk(times(5, func() string { return older(todo) })), 5},
		{"older and newer form", talk(times(2, func() string { return older(todo) }), times(3, same)), 5},
		{"both forms in one message count once", talk(`{"role":"assistant","tool_calls":[{"function":{"name":"grep","arguments":"{}"}}],"function_call":{"name":"grep","arguments":"{}"}}`), 1},
		{"custom tools", talk(times(3, func() string {
			return `{"role":"assistant","tool_calls":[{"type":"custom","custom":{"name":"sh","input":"ls"}}]}`
		})), 3},
		{"arguments as an object", talk(times(3, func() string {
			return `{"role":"assistant","tool_calls":[{"function":{"name":"sh","arguments":{"b":1,"a":2}}}]}`
		})), 3},
		{"a call without a name is like no other", talk(times(5, func() string { return `{"role":"assistant","tool_calls":[{"function":{"arguments":"{}"}}]}` })), 1},
		{"tool_calls that are null", talk(`{"role":"assistant","tool_calls":null,"function_call":null}`), 0},
		{"a user message resets", talk(times(4, same), `{"role":"user","content":"go on"}`, same()), 1},
		{"a user message at the end", talk(times(5, same), `{"role":"user","content":"go on"}`), 0},
		{"assistant text does not reset", talk(times(4, same), `{"role":"assistant","content":"hm"}`, same()), 5},
		{"system and developer do not reset", talk(times(4, same), `{"role":"system","content":"x"},{"role":"developer","content":"x"}`, same()), 5},
		{"calls by the user do not count", talk(strings.ReplaceAll(times(5, same), `"assistant"`, `"user"`)), 0},
		{"long arguments, written the same", talk(times(5, func() string { return called(`{"a":"` + strings.Repeat("x", 70_000) + `"}`) })), 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Identical(tt.body, 5, true)
			if err != nil || got != tt.wants {
				t.Errorf("got %d, %v; want %d", got, err, tt.wants)
			}
		})
	}
	if got, _ := Identical(talk(times(4, same), `{"role":"user","content":"continue"}`, same()), 5, false); got != 5 {
		t.Errorf("with the reset switched off: %d", got)
	}
	if got, _ := Identical(talk(times(9, same)), 7, true); got != 7 {
		t.Errorf("with a limit of 7: %d", got)
	}
}

// What cannot be read is an error and never a crash or a count.
func TestIdenticalWithStrangeBodies(t *testing.T) {
	good := string(talk(times(5, func() string { return called(`{"q":"x"}`) })))
	for i := range len(good) {
		if got, err := Identical([]byte(good[:i]), 5, true); err == nil || got != 0 {
			t.Fatalf("cut after %d bytes: %d, %v", i, got, err)
		}
	}
	for _, body := range []string{`null`, `[]`, `{}`, `7`, `{"messages":7}`, `{"messages":[1,null,[],{}]}`,
		`{"messages":[{"role":7,"tool_calls":[7,null,{"function":7},{"function":{"name":7}}]}]}`} {
		if got, _ := Identical([]byte(body), 5, true); got > 1 {
			t.Errorf("%s: %d", body, got)
		}
	}
}

// Too much nesting would end the whole program, and recover cannot stop that.
func TestIdenticalWithDeepBodies(t *testing.T) {
	brackets := strings.Repeat("[", 1<<20)
	for _, body := range []string{brackets, `{"messages":` + brackets, `{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":` + brackets} {
		if got, err := Identical([]byte(body), 5, true); err == nil || got != 0 {
			t.Errorf("%.80s: %d, %v", body, got, err)
		}
	}
	// Inside the text of the arguments nesting is allowed. It is too deep for the
	// standard form, so such arguments are compared as they are.
	deep := strings.Repeat("[", 30_000) + strings.Repeat("]", 30_000)
	for args, want := range map[string]int{deep: 2, " " + deep: 1} {
		if got, err := Identical(talk(called(deep), called(args)), 5, true); err != nil || got != want {
			t.Errorf("deep arguments: %d, %v; want %d", got, err, want)
		}
	}
}

func FuzzIdentical(f *testing.F) {
	f.Add([]byte(`{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":"{}"}}]}]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		_, err := Identical(body, 5, true)
		if err != nil && strings.Contains(err.Error(), "crashed") {
			t.Errorf("crashed on %q", body)
		}
		if json.Valid(body) && err != nil {
			t.Errorf("%q is valid JSON, but: %v", body, err)
		}
	})
}

// A conversation of 1 MiB must not cost many times its size.
func TestMemoryOfTheLoopCheck(t *testing.T) {
	const mib = 1 << 20
	call := called(`{"q":"x"}`) + ","
	for name, body := range map[string]string{
		"tiny items":          `{"messages":[` + strings.Repeat("0,", mib/2-10) + `0]}`,
		"tiny messages":       `{"messages":[` + strings.Repeat("{},", mib/3-10) + `0]}`,
		"many calls":          `{"messages":[` + strings.Repeat(call, mib/len(call)) + `0]}`,
		"many tiny calls":     `{"messages":[{"role":"assistant","tool_calls":[` + strings.Repeat("{},", mib/3-30) + `0]}]}`,
		"arguments with tiny": string(talk(called(`[`+strings.Repeat("0,", 30_000)+`0]`), called(`[0,`+strings.Repeat("0,", 30_000)+` 0]`))),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, err := Identical([]byte(body), 5, true); err != nil {
			t.Fatal(name, err)
		}
		runtime.ReadMemStats(&after)
		used := float64(after.TotalAlloc-before.TotalAlloc)/mib - float64(len(body))/mib // less the copy made for this test
		t.Logf("%-20s %.2f MiB body: %.3f MiB", name, float64(len(body))/mib, used)
		if name != "arguments with tiny" && used > 0.25 || used > 1 {
			t.Errorf("%s: took %.2f MiB", name, used)
		}
	}
}

package jsonwalk

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// build walks through the next value and puts it together like encoding/json
// does. steps guards against a walk that never ends.
func build(w *Walker, body []byte, kind byte, steps *int) any {
	if *steps--; *steps < 0 {
		panic("the walk does not end")
	}
	switch kind {
	case '{':
		m := map[string]any{}
		if w.Enter('{') {
			for w.More() {
				name := clean(w.Name())
				m[name] = build(w, body, next(w), steps) // the last of two equal names wins
			}
		}
		return m
	case '[':
		list := []any{}
		if w.Enter('[') {
			for w.More() {
				list = append(list, build(w, body, next(w), steps))
			}
		}
		return list
	}
	raw := w.Value()
	if w.Err() != nil {
		return nil
	}
	if !bytes.Equal(raw, body[w.Start():w.Start()+len(raw)]) {
		panic("Start does not point at the value")
	}
	switch raw[0] {
	case '"':
		return clean(Text(raw))
	case 't', 'f':
		return raw[0] == 't'
	case 'n':
		return nil
	}
	return json.Number(raw)
}

func next(w *Walker) byte { return byte(w.dec.PeekKind()) }

// clean replaces every broken byte, as encoding/json does.
func clean(text []byte) string { return string([]rune(string(text))) }

func walk(body []byte) (any, error) {
	w, steps := New(body), 10*len(body)+100
	v := build(w, body, next(w), &steps)
	return v, w.Err()
}

// first is the first value in body, as Go's own JSON package reads it.
func first(body []byte) (v any, err error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	err = d.Decode(&v)
	return v, err
}

func compare(t *testing.T, body []byte) (broken bool) {
	t.Helper()
	got, err := walk(body)
	want, wantErr := first(body)
	if (err == nil) != (wantErr == nil) {
		t.Fatalf("%q: error %v, encoding/json says %v", body, err, wantErr)
	}
	if err == nil && !reflect.DeepEqual(got, want) {
		t.Fatalf("%q:\n got %#v\nwant %#v", body, got, want)
	}
	return err != nil
}

func TestWalk(t *testing.T) {
	type m = map[string]any
	n := func(s string) json.Number { return json.Number(s) }
	for _, tt := range []struct {
		name, body string
		want       any // broken means an error
	}{
		{"nested", `{"a":[1,{"b":[[true],null]}],"c":{"d":{"e":"f"}}}`, m{"a": []any{n("1"), m{"b": []any{[]any{true}, nil}}}, "c": m{"d": m{"e": "f"}}}},
		{"escaped quotes and backslashes", `{"a\"b":"c\\","d":"\\\"","e":"\\\\"}`, m{`a"b`: `c\`, "d": `\"`, "e": `\\`}},
		{"brackets inside text", `{"a":"}],{","b":"\"}"}`, m{"a": "}],{", "b": `"}`}},
		{"other escapes", `["\u00e9\n\/","\ud83d\ude00"]`, []any{"é\n/", "😀"}},
		{"empty", `{"a":{},"b":[],"":""}`, m{"a": m{}, "b": []any{}, "": ""}},
		{"empty object", `{}`, m{}},
		{"empty list", `[]`, []any{}},
		{"duplicate names", `{"a":1,"b":2,"a":[3]}`, m{"a": []any{n("3")}, "b": n("2")}},
		{"invalid UTF-8", "{\"a\xff\":\"\xfe\xfd\"}", m{"a\ufffd": "\ufffd\ufffd"}},
		{"half a surrogate pair", `["\ud800"]`, []any{"\ufffd"}},
		{"unusual spacing", " \r\n\t{ \"a\"\n:\t[ 1 ,\r2 ] , \"b\" : { } } ", m{"a": []any{n("1"), n("2")}, "b": m{}}},
		{"numbers as they are written", `[1.0,1e2,-0,9007199254740993]`, []any{n("1.0"), n("1e2"), n("-0"), n("9007199254740993")}},
		{"missing comma", `[1 2]`, broken},
		{"comma at the end", `{"a":1,}`, broken},
		{"wrong bracket", `[1}`, broken},
		{"name without quotes", `{a:1}`, broken},
		{"nothing", ``, broken},
	} {
		got, err := walk([]byte(tt.body))
		if tt.want == broken {
			if err == nil {
				t.Errorf("%s: no error", tt.name)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %v\n got %#v\nwant %#v", tt.name, err, got, tt.want)
		}
		compare(t, []byte(tt.body))
	}
}

const broken = "an error"

func TestCutOff(t *testing.T) {
	body := `{"a":[1,{"b":"c\"\u00e9"}],"d":{"e":null},"f":true}`
	for i := range len(body) {
		if _, err := walk([]byte(body[:i])); err == nil {
			t.Errorf("no error after %d bytes: %s", i, body[:i])
		}
	}
}

// Skip, Value and Enter on another kind all move on by exactly one value.
func TestMovingOn(t *testing.T) {
	w := New([]byte(`{"a":{"x":[1]},"b":[{"y":2}],"c":3}`))
	if !w.Enter('{') || !w.More() || string(w.Name()) != "a" {
		t.Fatal("the first name", w.Err())
	}
	w.Skip()
	if !w.More() || string(w.Name()) != "b" || w.Enter('{') { // it is a list
		t.Fatal("the second name", w.Err())
	}
	if !w.More() || string(w.Name()) != "c" || string(w.Value()) != "3" || w.More() || w.Err() != nil {
		t.Fatal("the third name", w.Err())
	}

	// After an error nothing happens any more.
	w = New([]byte(`[1,}`))
	if !w.Enter('[') || !w.More() {
		t.Fatal(w.Err())
	}
	w.Skip()
	for range 3 {
		if w.More() && w.Value() != nil {
			t.Error("it goes on after an error")
		}
		w.Skip()
		if w.Err() == nil || w.Enter('[') || w.More() || w.Value() != nil || w.Name() != nil {
			t.Error("it goes on after an error")
		}
	}
	if Text(nil) != nil || Text([]byte(`"`)) != nil || Text([]byte(`12`)) != nil {
		t.Error("text from something that is not a string")
	}
}

// randomJSON writes a random valid value with random spacing.
func randomJSON(r *rand.Rand, b *bytes.Buffer, depth int) {
	pick := func(list ...string) string { return list[r.IntN(len(list))] }
	space := func() { b.WriteString(pick("", "", "", " ", "\n", "\t ", "\r\n")) }
	text := func() {
		b.WriteByte('"')
		for range r.IntN(5) {
			b.WriteString(pick("a", "messages", "role", " ", "{", "]", ",", ":", "é", "😀", "\xff", "\xc3", `\"`, `\\`, `\/`, `\n`,
				`\u0061`, `\u00E9`, `\ud83d\ude00`, `\ud800`, `\udc00x`))
		}
		b.WriteByte('"')
	}
	space()
	defer space()
	kind := r.IntN(8)
	if depth == 0 {
		kind = r.IntN(4)
	}
	switch kind {
	case 0:
		b.WriteString(pick("null", "true", "false"))
	case 1, 2:
		b.WriteString(pick("0", "-0", "7", "1.50", "-2e+10", "1E400", "123456789012345678901234567890"))
	case 3:
		text()
	default:
		open, end := "[", "]"
		if kind > 5 {
			open, end = "{", "}"
		}
		b.WriteString(open)
		space()
		for i := range r.IntN(5) {
			if i > 0 {
				b.WriteByte(',')
			}
			if open == "{" {
				space()
				if r.IntN(3) == 0 {
					b.WriteString(`"same"`) // so that names are often there twice
				} else {
					text()
				}
				space()
				b.WriteByte(':')
			}
			randomJSON(r, b, depth-1)
		}
		b.WriteString(end)
	}
}

func randomObject(r *rand.Rand) []byte {
	var b bytes.Buffer
	b.WriteString(`{"a":`)
	randomJSON(r, &b, 5)
	b.WriteString(`,"b":`)
	randomJSON(r, &b, 5)
	b.WriteString(`}`)
	return b.Bytes()
}

func TestRandomValidBodies(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1))
	size := 0
	for range 40_000 {
		body := randomObject(r)
		if compare(t, body) {
			t.Fatalf("the generator made a broken body: %q", body)
		}
		size += len(body)
	}
	t.Logf("40,000 bodies, %d bytes on average", size/40_000)
}

// compare fails if the walk crashes, does not end, or judges a body in another
// way than encoding/json.
func TestRandomBrokenBodies(t *testing.T) {
	r := rand.New(rand.NewPCG(2, 2))
	broken := 0
	for range 60_000 {
		body := randomObject(r)
		for range 1 + r.IntN(3) {
			at := r.IntN(len(body))
			switch r.IntN(4) {
			case 0:
				body = body[:at+1]
			case 1:
				body = append(body[:at:at], body[at+1:]...)
			case 2:
				body = bytes.Clone(body)
				body[at] = "{}[]\",:\\0e-\x00\xff "[r.IntN(14)]
			case 3:
				body = append(append(body[:at:at], "{}[]\",:\\"[r.IntN(8)]), body[at:]...)
			}
			if len(body) == 0 {
				body = []byte{'{'}
			}
		}
		if compare(t, body) {
			broken++
		}
	}
	t.Logf("%d of 60,000 bodies were broken", broken)
	if broken < 30_000 {
		t.Error("too few of them were broken")
	}
}

// Every nested level uses stack, and Go ends the whole program when the stack is
// full. So the reader must give up at a fixed depth, however it is used.
func TestTooDeep(t *testing.T) {
	const most = 10_000 // the same as in encoding/json
	for _, open := range []string{"[", `{"a":`} {
		deep := []byte(strings.Repeat(open, 1<<20/len(open)))
		for name, read := range map[string]func(*Walker) int{
			"Skip":  func(w *Walker) int { w.Skip(); return 0 },
			"Value": func(w *Walker) int { w.Value(); return 0 },
			"Enter": func(w *Walker) (depth int) {
				for w.Enter(open[0]) {
					depth++
					if w.More() && open != "[" {
						w.Name()
					}
				}
				return depth
			},
		} {
			w := New(deep)
			depth := read(w)
			if w.Err() == nil || !strings.Contains(w.Err().Error(), "depth") || depth > most {
				t.Errorf("%s of %q: depth %d, error %v", name, open, depth, w.Err())
			}
			if name == "Enter" && depth != most {
				t.Errorf("%q: stopped at depth %d, want %d", open, depth, most)
			}
		}
	}
	for depth, ok := range map[int]bool{most: true, most + 1: false} {
		body := []byte(strings.Repeat("[", depth) + strings.Repeat("]", depth))
		w := New(body)
		w.Skip()
		if (w.Err() == nil) != ok || json.Valid(body) != ok {
			t.Error(fmt.Sprintf("depth %d: ", depth), w.Err(), json.Valid(body))
		}
	}
}

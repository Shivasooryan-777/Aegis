package runguard

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"unicode/utf8"

	"github.com/Shivasooryan-777/Aegis/internal/jsonwalk"
)

// Longer arguments are compared as they are written. Putting them in standard
// form could need many times their size in memory.
const longestStandardForm = 64 << 10

// call is one tool call. Both parts point into the request's body, so nothing
// is copied and nothing is kept after the check.
type call struct {
	name, args []byte // as written in JSON
}

// tail remembers the last few calls, however many there are. It is a ring: a
// new call overwrites the oldest.
type tail struct {
	ring []call
	n    int // calls added so far
}

func (t *tail) add(c call) { t.ring[t.n%len(t.ring)] = c; t.n++ }

func (t *tail) kept() int { return min(t.n, len(t.ring)) }

// fromEnd is the last call for 0, the one before it for 1, and so on.
func (t *tail) fromEnd(i int) call { return t.ring[(t.n-1-i)%len(t.ring)] }

// Identical counts the tool calls at the end of the conversation that have the
// same tool name and arguments. It counts no further than most. An error means
// that the body could not be read, which is no reason to refuse the request.
func Identical(body []byte, most int, userResets bool) (count int, err error) {
	// The check looks at text that anyone can send. Should it ever crash, the
	// request must still go through.
	defer func() {
		if recover() != nil {
			count, err = 0, errors.New("the loop check crashed")
		}
	}()
	all := tail{ring: make([]call, most)}
	own := tail{ring: make([]call, most)} // of the message being read
	w := jsonwalk.New(body)
	if w.Enter('{') {
		for w.More() {
			if !bytes.EqualFold(w.Name(), []byte("messages")) {
				w.Skip()
				continue
			}
			all.n = 0 // of two lists with this name the last one counts
			if w.Enter('[') {
				for w.More() {
					readMessage(w, &all, &own, userResets)
				}
			}
		}
	}
	if w.Err() != nil {
		return 0, errors.New("the conversation could not be read")
	}
	return sameAtEnd(&all), nil
}

func readMessage(w *jsonwalk.Walker, all, own *tail, userResets bool) {
	own.n = 0
	if !w.Enter('{') {
		return
	}
	var role []byte
	var older call
	hasOlder := false
	for w.More() {
		switch string(w.Name()) {
		case "role":
			role = jsonwalk.Text(w.Value())
		case "tool_calls":
			own.n = 0
			if w.Enter('[') {
				for w.More() {
					own.add(readToolCall(w))
				}
			}
		case "function_call": // the older form of a single tool call
			older, hasOlder = readFunction(w)
		default:
			w.Skip()
		}
	}
	switch string(role) {
	case "user":
		if userResets {
			all.n = 0
		}
	case "assistant":
		if own.n == 0 && hasOlder {
			own.add(older)
		}
		for i := own.kept() - 1; i >= 0; i-- {
			all.add(own.fromEnd(i))
		}
	}
}

// readToolCall ignores the call's ID, which is different every time.
func readToolCall(w *jsonwalk.Walker) call {
	var c call
	if w.Enter('{') {
		for w.More() {
			switch string(w.Name()) {
			case "function", "custom":
				if f, ok := readFunction(w); ok {
					c = f
				}
			default:
				w.Skip()
			}
		}
	}
	return c
}

func readFunction(w *jsonwalk.Walker) (c call, ok bool) {
	if !w.Enter('{') {
		return c, false
	}
	for w.More() {
		switch string(w.Name()) {
		case "name":
			c.name = w.Value()
		case "arguments", "input": // input belongs to custom tools
			c.args = w.Value()
		default:
			w.Skip()
		}
	}
	return c, true
}

func sameAtEnd(t *tail) int {
	if t.n == 0 {
		return 0
	}
	last, count := t.fromEnd(0), 1
	for count < t.kept() && same(last, t.fromEnd(count)) {
		count++
	}
	return count
}

func same(a, b call) bool {
	name := jsonwalk.Text(a.name)
	if len(name) == 0 || !bytes.Equal(name, jsonwalk.Text(b.name)) {
		return false // a call without a name is like no other
	}
	if bytes.Equal(a.args, b.args) {
		return true
	}
	x, okX := standard(a.args)
	y, okY := standard(b.args)
	return okX && okY && bytes.Equal(x, y)
}

// standard gives arguments one form: names in order and no extra spaces.
// Numbers stay as they are written, because converting a large one would round
// it. ok is false if two different texts could end up the same.
func standard(raw []byte) (form []byte, ok bool) {
	if len(raw) > longestStandardForm {
		return nil, false
	}
	text := raw // some apps send an object where a text belongs
	if len(raw) > 0 && raw[0] == '"' {
		text = jsonwalk.Text(raw)
	}
	v := jsontext.Value(bytes.Clone(text)) // Format changes it in place
	// Duplicate names are an error here on purpose: sorting would hide their
	// order, so such arguments are compared as they are.
	err := v.Format(jsontext.AllowDuplicateNames(false), jsontext.AllowInvalidUTF8(true),
		jsontext.ReorderRawObjects(true), jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false))
	if err != nil {
		v = text // not JSON, or duplicate names
	}
	// Broken characters are all replaced by this one, so they look the same.
	return v, utf8.Valid(v) && !bytes.ContainsRune(v, utf8.RuneError)
}

// Package jsonwalk reads a JSON text piece by piece without building it in
// memory. It accepts what encoding/json accepts, including duplicate names and
// invalid UTF-8, because AEGIS must not be stricter than its own body check.
package jsonwalk

import (
	"bytes"
	"encoding/json/jsontext"
)

// Walker moves through a text once, from start to end. After an error every
// method does nothing, so the caller can check Err once, at the end.
type Walker struct {
	body  []byte
	dec   *jsontext.Decoder
	start int
	err   error
}

// New starts at the beginning of body. body must not change meanwhile.
func New(body []byte) *Walker {
	return &Walker{body: body, dec: jsontext.NewDecoder(bytes.NewBuffer(body),
		jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))}
}

// Err is the first problem, if there was one.
func (w *Walker) Err() error { return w.err }

// Enter goes into the next value if it is an object ('{') or a list ('['), as
// asked. Anything else is skipped.
func (w *Walker) Enter(kind byte) bool {
	if w.err != nil {
		return false
	}
	if w.dec.PeekKind() != jsontext.Kind(kind) {
		w.Skip()
		return false
	}
	_, w.err = w.dec.ReadToken()
	return w.err == nil
}

// More tells whether the object or list has another item. At its end it goes
// back out.
func (w *Walker) More() bool {
	if w.err != nil {
		return false
	}
	switch w.dec.PeekKind() {
	case '}', ']', jsontext.KindInvalid:
		_, w.err = w.dec.ReadToken()
		return false
	}
	return true
}

// Name reads the name of an object's next member.
func (w *Walker) Name() []byte { return Text(w.Value()) }

// Value reads the next value as it is written. The result is a part of the
// body, not a copy.
func (w *Walker) Value() []byte {
	if w.err != nil {
		return nil
	}
	v, err := w.dec.ReadValue()
	if err != nil {
		w.err = err
		return nil
	}
	end := int(w.dec.InputOffset())
	w.start = end - len(v)
	return w.body[w.start:end]
}

// Start is where the last value or name begins.
func (w *Walker) Start() int { return w.start }

// Skip passes over the next value.
func (w *Walker) Skip() {
	if w.err == nil {
		w.err = w.dec.SkipValue()
	}
}

// Text decodes a JSON string. Without escapes it is a part of raw, not a copy.
// Anything that is not a string gives nil.
func Text(raw []byte) []byte {
	if len(raw) < 2 || raw[0] != '"' {
		return nil
	}
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}
	text, _ := jsontext.AppendUnquote(nil, raw) // an error means invalid UTF-8, which is allowed
	return text
}

package main

import (
	"embed"
	"fmt"
	"math/rand/v2"
	"strings"
)

// The texts are made up for this check. Free tiers may use what they are sent,
// so nothing real may be in them.
//
//go:embed texts/*.txt
var textFiles embed.FS

// The sizes of the texts, by AEGIS's own estimate. A token is at least one byte
// and AEGIS counts 4 bytes as one token, so a text can never use more than about
// 4 times its estimate. These sizes keep even that under the provider's limit.
const (
	usualSize = 580
	heavySize = 350 // for numbers and random letters, which may come close to it
)

func textFile(name string) string {
	data, err := textFiles.ReadFile("texts/" + name + ".txt")
	if err != nil {
		panic("realcheck: a text is missing: " + name) // it is part of the program
	}
	return strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n")) // Git may change line endings
}

// luck gives the same numbers in every run, so every provider gets the same texts.
func luck() *rand.Rand { return rand.New(rand.NewPCG(2026, 12)) }

// longNumbers are numbers of 9 to 18 digits.
func longNumbers() string {
	r := luck()
	var b strings.Builder
	for b.Len() < 4*usualSize {
		for i := range 9 + r.IntN(10) {
			low := 0
			if i == 0 {
				low = 1 // no number starts with 0
			}
			b.WriteByte(byte('0' + low + r.IntN(10-low)))
		}
		b.WriteByte(' ')
	}
	return b.String()
}

func randomLetters() string {
	const from = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	r := luck()
	var b strings.Builder
	for b.Len() < 4*usualSize {
		for range 16 + r.IntN(17) {
			b.WriteByte(from[r.IntN(len(from))])
		}
		b.WriteByte(' ')
	}
	return b.String()
}

// orders is a made-up JSON document.
func orders() string {
	r := luck()
	goods := []string{"lamp", "chair", "teapot", "ladder", "blanket", "clock", "bucket", "kite"}
	states := []string{"open", "packed", "sent", "returned"}
	var b strings.Builder
	b.WriteString(`{"shop":"Corner Goods","orders":[`)
	for i := 0; b.Len() < 4*usualSize; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"state":"%s","gift":%t,"items":[{"name":"%s","count":%d,"price":%d.%02d}],"note":null}`,
			1000+i*7, states[r.IntN(len(states))], r.IntN(2) == 0, goods[r.IntN(len(goods))], 1+r.IntN(9), 1+r.IntN(80), r.IntN(100))
	}
	b.WriteString("]}")
	return b.String()
}

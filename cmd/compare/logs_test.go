package main

import (
	"maps"
	"strings"
	"testing"
)

func line(tenant, run, call, reason string, status, tries, first int) logLine {
	return logLine{Msg: "request", Tenant: tenant, RunID: run, Call: call, Reason: reason, Provider: status, Tries: tries, FirstStatus: first}
}

func TestCallsLoggedAgainstCallsCounted(t *testing.T) {
	ok := line("chat", "", "finished", "forwarded", 200, 1, 0)
	left := line("chat", "", "cancelled", "client_left", 0, 1, 0)
	broken := line("chat", "", "failed", "provider_unreachable", 0, 1, 0)
	late := line("chat", "", "timed_out", "provider_timeout", 0, 1, 0)
	waiting := line("chat", "", "not_sent", "client_left", 0, 0, 0)
	chat := func(status int) providerRecord { return providerRecord{Kind: "chat", Status: status} }
	batch := providerRecord{Kind: "batch", Status: 200}
	for _, tt := range []struct {
		name  string
		lines []logLine
		seen  []providerRecord
		extra int
		want  string // the problem, or empty for a valid run
	}{
		{"the same", []logLine{ok, left, waiting}, []providerRecord{chat(200), chat(0)}, 0, ""},
		{"provider counted more", []logLine{ok}, []providerRecord{chat(200), chat(200)}, 0, "the provider counted 2 calls and AEGIS logged 1"},
		{"provider counted a call that AEGIS says was not sent", []logLine{waiting}, []providerRecord{chat(200)}, 0, "counted 1 calls"},
		{"extra: client left", []logLine{ok, left}, []providerRecord{chat(200)}, 1, ""},
		{"extra: connection failed", []logLine{ok, broken, left}, []providerRecord{chat(200)}, 2, ""},
		{"extra: timed out", []logLine{ok, late}, []providerRecord{chat(200)}, 1, "did not reach the provider"},
		{"extra: could be the one that timed out", []logLine{left, late}, []providerRecord{chat(0)}, 1, "did not reach the provider"},
		{"timed out, but counted", []logLine{late}, []providerRecord{chat(0)}, 0, ""},
		{"extra: answered", []logLine{ok, ok}, []providerRecord{chat(200)}, 1, "2 answers with status 200"},
		{"client left just as the answer came", []logLine{left}, []providerRecord{chat(200)}, 0, ""},
		{"a second try", []logLine{line("chat", "", "finished", "forwarded", 200, 2, 500)}, []providerRecord{chat(500), chat(200)}, 0, ""},
		{"a second try after a failed connection", []logLine{line("chat", "", "finished", "forwarded", 200, 2, 0)}, []providerRecord{chat(200)}, 1, ""},
		{"one kind hides another", []logLine{ok, left}, []providerRecord{chat(200), batch}, 1, "batch: the provider counted 1 calls and AEGIS logged 0"},
		{"agents are told apart by run", []logLine{line("agents", "a", "finished", "forwarded", 200, 1, 0)},
			[]providerRecord{{Kind: "a", RunID: "a", Status: 200}}, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, problems := compareCalls(tt.lines, tt.seen)
			text := strings.Join(problems, "; ")
			if c.Extra != tt.extra || (text == "") != (tt.want == "") || !strings.Contains(text, tt.want) {
				t.Errorf("%+v, problems %q; want %d extra and %q", c, text, tt.extra, tt.want)
			}
		})
	}
}

func TestStartUpLogIsChecked(t *testing.T) {
	good := func() map[string]any {
		m := maps.Clone(startUp(settingsBreak))
		m["time"], m["address"] = "now", "here"
		return m
	}
	if wrong := checkStartUp(good(), settingsBreak); len(wrong) != 0 {
		t.Errorf("the right log: %q", wrong)
	}
	if wrong := checkStartUp(good(), settingsMain); len(wrong) != 1 || !strings.Contains(wrong[0], "breaker_on is true, want false") {
		t.Errorf("the breaker's log for the usual settings: %q", wrong)
	}
	more, less := good(), good()
	more["new_setting"] = 1
	delete(less, "token_floor")
	for name, m := range map[string]map[string]any{"one too many": more, "one missing": less, "no log": nil} {
		if len(checkStartUp(m, settingsBreak)) != 1 {
			t.Errorf("%s: %q", name, checkStartUp(m, settingsBreak))
		}
	}
}

func TestDelayRunsMustNotWait(t *testing.T) {
	good := logLine{Msg: "request", Status: 200, Tries: 1}
	wait, refused, twice := good, good, good
	wait.WaitTokens, refused.Status, twice.Tries = 1, 413, 2
	for i, l := range []logLine{good, wait, refused, twice} {
		if got := checkNothingWaited([]logLine{good, l}); (len(got) == 0) != (i == 0) {
			t.Errorf("line %d: %q", i, got)
		}
	}
}

func TestLogSummary(t *testing.T) {
	from := `{"msg":"aegis started","breaker_on":false}
{"msg":"request","reason":"forwarded","turn":"overdue","wait_for_place_ms":1500,"wait_for_tokens_ms":20}
{"msg":"request","reason":"exceeds_token_limit","pushed_out":true}
{"msg":"request","reason":"forwarded","turn":"chat","wait_for_place_ms":500,"provider_pause_ms":1000,"second_try":"sent","crashed_at":"x"}
{"msg":"breaker","event":"opened"}
`
	first, lines, err := readLog(strings.NewReader(from))
	if err != nil || first["breaker_on"] != false || len(lines) != 4 {
		t.Fatalf("%v %v, %d lines", err, first, len(lines))
	}
	s := summarizeLog(lines)
	if s.Requests != 3 || s.ForPlace != (waits{2, 2}) || s.ForTokens != (waits{1, 0.02}) || s.Turns["overdue"] != 1 || s.PushedOut != 1 ||
		s.Reasons["exceeds_token_limit"] != 1 || s.Pauses != 1 || s.SecondTries["sent"] != 1 || s.InternalError != 1 || s.BreakerEvents["opened"] != 1 {
		t.Errorf("%+v", s)
	}
}

// Eight answers of 100 tokens at once take 8/7 of 1.5 s each.
func TestTimingAgainstTheRules(t *testing.T) {
	var records []providerRecord
	for range 8 {
		records = append(records, providerRecord{Outcome: "finished", Output: 100, Start: 1e9, Stop: 1e9 + 1_714_285_714})
	}
	records = append(records, providerRecord{Outcome: "finished", Output: 100, Start: 9e9, Stop: 10_504_000_000},
		providerRecord{Outcome: "rate_limited", Start: 1e9, Stop: 9e9}) // takes no work
	if o := checkTiming(records); o.Answers != 9 || o.Least != 0 || o.Most != 4 {
		t.Errorf("%+v, want 0 to 4 ms", o)
	}
}

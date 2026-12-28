package proxy

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

func TestErrorInside(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		inside bool
		code   int
	}{
		{"429", 200, `{"error":{"code":429,"message":"x"}}`, true, 429},
		{"502 with other fields", 200, `{"id":"a","error":{"code":502},"usage":{"total_tokens":9},"user_id":"u"}`, true, 502},
		{"choices is null", 200, `{"error":{"code":500},"choices":null}`, true, 500},
		{"lowest", 200, `{"error":{"code":400}}`, true, 400},
		{"highest", 200, `{"error":{"code":599}}`, true, 599},
		{"no code", 200, `{"error":{"message":"x"}}`, true, 0},
		{"null as code", 200, `{"error":{"code":null}}`, true, 0},
		{"a text as code", 200, `{"error":{"code":"rate_limit_exceeded"}}`, true, 0},
		{"a number in quotes", 200, `{"error":{"code":"429"}}`, true, 0},
		{"not a status", 200, `{"error":{"code":8}}`, true, 0},
		{"below", 200, `{"error":{"code":399}}`, true, 0},
		{"above", 200, `{"error":{"code":600}}`, true, 0},
		{"huge", 200, `{"error":{"code":1e999}}`, true, 0},
		{"not a whole number", 200, `{"error":{"code":429.5}}`, true, 0},
		{"the error is a text", 200, `{"error":"broken"}`, true, 0},

		{"with choices", 200, `{"error":{"code":429},"choices":[{"message":{"content":"x"}}]}`, false, 0},
		{"with empty choices", 200, `{"error":{"code":429},"choices":[]}`, false, 0},
		{"error is null", 200, `{"error":null}`, false, 0},
		{"inside a choice", 200, `{"choices":[{"error":{"code":502}}]}`, false, 0},
		{"a list", 200, `[{"error":{"code":429}}]`, false, 0},
		{"deeper", 200, `{"data":{"error":{"code":429}}}`, false, 0},
		{"another spelling", 200, `{"Error":{"code":429}}`, false, 0},
		{"only in the text of the answer", 200, `{"choices":[{"message":{"content":"\"error\": 500"}}]}`, false, 0},
		{"no JSON", 200, `"error" <html>`, false, 0},
		{"cut off", 200, `{"error":{"code":429}`, false, 0},
		{"empty", 200, ``, false, 0},
		{"another good status", 201, `{"error":{"code":429}}`, false, 0},
		{"a real error status", 429, `{"error":{"code":500}}`, false, 0},
	} {
		if inside, code := errorInside(tt.status, []byte(tt.body)); inside != tt.inside || code != tt.code {
			t.Errorf("%s: %v, %d", tt.name, inside, code)
		}
	}
}

// An error inside a 200 has exactly the effects of the same error with a normal
// status: every log line and every counter is the same, apart from the status.
func TestErrorIn200ActsLikeTheRealStatus(t *testing.T) {
	differs := []string{"status", "provider_status", "first_status", "error_in_200", "error_code_in_200", "first_error_code_in_200"}
	play := func(t *testing.T, code int, inside bool, after string) (lines []map[string]any, state string) {
		synctest.Test(t, func(t *testing.T) {
			body := fmt.Sprintf(`{"error":{"code":%d,"message":"SECRET"}}`, code)
			l := inLab(t, withBreaker(func(c *config.Config) { c.Breaker.Results, c.Breaker.MinResults = 4, 4 }), func(call int, _ string) step {
				if call == 3 || call == 6 {
					return step{status: 200, took: time.Second}
				}
				if inside {
					return step{status: 200, body: body, after: after, took: time.Second}
				}
				return step{status: code, body: body, after: after, took: time.Second}
			})
			l.save(5)
			for i := range 5 {
				h := http.Header{"X-Aegis-Run-Id": {"r"}, "X-Aegis-Priority": {"agent"}}
				if i == 4 { // one without a run
					h = nil
				}
				g := l.ask(t.Context(), h, `{"max_tokens":60,"messages":["hello"]}`)
				state += fmt.Sprint(g.reason, g.header.Get("Retry-After"), " ")
			}
			lines = logLines(t, l.logs)
			for _, line := range lines {
				for _, name := range differs {
					delete(line, name)
				}
			}
			state += fmt.Sprint(len(l.called()), l.at, l.s.repeats.Level(), l.s.budget.Level(time.Now()), l.s.queue.BreakerClosed())
			if strings.Contains(l.logs.String(), "SECRET") {
				t.Error("the text of the error was logged")
			}
		})
		return lines, state
	}
	for _, code := range []int{400, 401, 402, 403, 404, 408, 422, 429, 499, 500, 501, 502, 503, 504, 520, 599} {
		for _, after := range []string{"", "2"} {
			t.Run(fmt.Sprintf("%d, Retry-After %q", code, after), func(t *testing.T) {
				want, wantState := play(t, code, false, after)
				got, gotState := play(t, code, true, after)
				if gotState != wantState {
					t.Errorf("got  %s\nwant %s", gotState, wantState)
				}
				if len(got) != len(want) {
					t.Fatalf("%d log lines, want %d", len(got), len(want))
				}
				for i := range want {
					if !maps.EqualFunc(got[i], want[i], func(a, b any) bool { return reflect.DeepEqual(a, b) }) {
						t.Errorf("line %d\ngot  %v\nwant %v", i, got[i], want[i])
					}
				}
			})
		}
	}
}

// What the table in docs/DESIGN.md section 3.7 says, written out.
func TestErrorIn200(t *testing.T) {
	for _, tt := range []struct {
		code    string
		settled string
		tries   float64
		pause   float64
		opens   bool // the breaker, after two of them
		logged  float64
	}{
		{"429", settledReturned, 2, 1000, false, 429},
		{"500", settledReturned, 2, 0, true, 500},
		{"502", settledReturned, 2, 0, true, 502},
		{"503", settledReturned, 2, 0, true, 503},
		{"504", settledReturned, 2, 0, true, 504},
		{"501", settledReturned, 1, 0, true, 501},
		{"400", settledReturned, 1, 0, false, 400},
		{"401", settledReturned, 1, 0, false, 401},
		{"null", settledKept, 1, 0, true, 0},
		{`"429"`, settledKept, 1, 0, true, 0},
		{`"server_error"`, settledKept, 1, 0, true, 0},
		{"8", settledKept, 1, 0, true, 0},
	} {
		t.Run(tt.code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := `{ "error":{"code":` + tt.code + `,  "message":"SECRET"} }`
				l := inLab(t, withBreaker(func(c *config.Config) { c.Breaker.Results, c.Breaker.MinResults = 2, 2 }),
					func(int, string) step { return step{status: 200, body: body} })
				l.save(5)
				r := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(`{"max_tokens":60,"messages":["hello"]}`))
				r.Header.Set(headerRunID, "r")
				w := httptest.NewRecorder()
				l.s.ServeHTTP(w, r)
				if w.Code != 200 || w.Body.String() != body {
					t.Errorf("the app got %d %s", w.Code, w.Body)
				}
				line := l.line("r")
				for name, want := range map[string]any{"reason": reasonForwarded, "status": 200.0, "provider_status": 200.0, "error_in_200": true,
					"error_code_in_200": tt.logged, "reservation": tt.settled, "tries": tt.tries, "provider_pause_ms": tt.pause, "connection_failure": ""} {
					if line[name] != want {
						t.Errorf("%s is %v, want %v", name, line[name], want)
					}
				}
				if again := line["second_try"] == secondSent; again != (tt.tries == 2) || again && line["first_error_code_in_200"] != tt.logged {
					t.Errorf("second try %v after %v", line["second_try"], line["first_error_code_in_200"])
				}
				if kept := l.s.budget.Level(time.Now()) < 9500; kept != (tt.settled == settledKept) {
					t.Errorf("the tank is at %d", l.s.budget.Level(time.Now()))
				}
				if tt.tries == 1 { // a second result for the breaker
					l.ask(t.Context(), nil, goodBody)
				}
				if l.s.queue.BreakerClosed() == tt.opens {
					t.Errorf("breaker closed: %v", l.s.queue.BreakerClosed())
				}
				if strings.Contains(l.logs.String(), "SECRET") || strings.Contains(l.logs.String(), "server_error") {
					t.Error("more than the number was logged")
				}
			})
		})
	}
}

// The usual case: the first try fails like this and the second one works.
func TestSecondTryAfterAnErrorIn200(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, func(call int, _ string) step {
			return []step{{status: 200, body: `{"error":{"code":503}}`}, {status: 200}}[call-1]
		})
		l.save(1)
		l.ask(t.Context(), nil, goodBody)
		line := l.line("")
		for name, want := range map[string]any{"second_try": secondSent, "first_error_code_in_200": 503.0, "first_status": 200.0,
			"error_in_200": false, "error_code_in_200": 0.0, "tokens_used": 100.0} {
			if line[name] != want {
				t.Errorf("%s is %v, want %v", name, line[name], want)
			}
		}
	})
}

// A client that leaves gets agents or batch an early turn only if the provider
// was all right.
func TestErrorIn200WithoutClient(t *testing.T) {
	for code, bad := range map[int]bool{0: true, 429: true, 500: true, 400: false, 404: false} {
		plain := code
		if code == 0 {
			plain = 500 // a code that cannot be used is a failure
		}
		got := endingWithoutClient(&answer{status: 200, errorIn200: true, errorCode: code}, "finished", false)
		want := endingWithoutClient(&answer{status: plain}, "finished", false)
		if got != want || (got == endingWithoutClient(&answer{status: 500}, "finished", false)) != bad {
			t.Errorf("code %d: %v, want %v", code, got, want)
		}
	}
}

// Through real connections, with the log line that docs/PROGRESS.md shows.
func TestErrorIn200Log(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"error":{"code":502,"message":"SECRET"}}`)
	})
	a := start(t, p.URL, nil)
	mustPost(t, a.url+chatPath, goodBody, nil)
	line := lastRequest(t, a)
	if line["error_in_200"] != true || line["error_code_in_200"] != 502.0 || line["second_try"] != secondNoRepeats {
		t.Errorf("logged %v", line)
	}
	t.Log(strings.TrimSpace(a.logs.String()))
}

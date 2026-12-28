package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/proxy"
)

// Every test uses a fake provider on this machine and a made-up key.
const testKey = "made-up_0123456789abcdefghijklmnopqrstuvwxyz"

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// arrival is a request as the fake provider saw it.
type arrival struct {
	body   string
	header http.Header
}

func (a arrival) model() string {
	var in struct{ Model string }
	_ = json.Unmarshal([]byte(a.body), &in)
	return in.Model
}

// fake is a provider that counts what arrives. answer gets the number of the
// call, from 1.
type fake struct {
	mu       sync.Mutex // the handler runs in goroutines of the server
	arrivals []arrival
	answer   func(n int, a arrival, w http.ResponseWriter)
	url      string
}

func newFake(t *testing.T, answer func(n int, a arrival, w http.ResponseWriter)) *fake {
	f := &fake{answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		a := arrival{string(b), r.Header.Clone()}
		f.mu.Lock()
		f.arrivals = append(f.arrivals, a)
		n := len(f.arrivals)
		f.mu.Unlock()
		f.answer(n, a, w)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/v1"
	return f
}

func (f *fake) got() []arrival {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.arrivals)
}

// normal answers like a provider: tool calls for tools, 404 for a strange model.
func normal(_ int, a arrival, w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-Id", "SECRET-REQUEST-ID")
	w.Header().Set("Set-Cookie", "SECRET-COOKIE")
	if strings.Contains(a.model(), "does-not-exist") {
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"error":{"message":"SECRET-MESSAGE of org_123","type":"invalid_request_error","code":"model_not_found"}}`)
		return
	}
	message := `"content":"SECRET-ANSWER"`
	if strings.Contains(a.body, `"tools"`) && !strings.Contains(a.body, `"role":"tool"`) {
		message = `"content":null,"tool_calls":[{"id":"call_7","type":"function","function":{"name":"find_book","arguments":"{\"title\":\"x\"}"},"extra_content":{"google":{"thought_signature":"SIGNATURE"}}}]`
	}
	_, _ = fmt.Fprintf(w, `{"model":"m","choices":[{"finish_reason":"stop","message":{"role":"assistant",%s}}],"usage":{"prompt_tokens":%d,"completion_tokens":3,"total_tokens":%d}}`,
		message, estimate([]byte(a.body)), estimate([]byte(a.body))+3)
}

// clock is moved by hand; pauses move it too, so no test waits.
type clock struct{ now time.Time }

func (c *clock) sleep(ctx context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return ctx.Err()
}

// bench is a checker with the real AEGIS code in between, and a fake provider.
type bench struct {
	*checker
	clock  *clock
	out    *bytes.Buffer
	folder string
	starts int // of AEGIS
}

func newBench(t *testing.T, name string, f *fake, change func(set map[string]any)) *bench {
	t.Helper()
	p, ok := findProvider(name)
	if !ok {
		t.Fatal("no such provider")
	}
	var set map[string]any
	if err := json.Unmarshal(must(os.ReadFile(filepath.Join("..", "..", "scenarios", p.Settings)))(t), &set); err != nil {
		t.Fatal(err)
	}
	p.URL, set["provider_url"] = f.url, f.url
	// Pauses take no real time here, so the budget must not make anyone wait.
	set["start_stock_percent"], set["requests_per_minute"], set["request_stock"] = 100, 60, 40
	set["tokens_per_minute"], set["token_stock"] = 100_000, 100_000
	if change != nil {
		change(set)
	}
	folder := t.TempDir()
	file := filepath.Join(folder, "settings.json")
	if err := os.WriteFile(file, must(json.Marshal(set))(t), 0o600); err != nil {
		t.Fatal(err)
	}
	b := &bench{clock: &clock{time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local)}, out: &bytes.Buffer{}, folder: filepath.Join(folder, "results")}
	b.checker = &checker{p: p, limits: limits{500, 1_000_000, 1000}, given: true, key: testKey, set: file, logs: filepath.Join(folder, "logs"),
		store: store{b.folder, testKey}, out: b.out, now: func() time.Time { return b.clock.now }, sleep: b.clock.sleep,
		hashes:  func(string) (hashes, error) { return hashes{"a", "b", true}, nil },
		through: plainTransport(), direct: plainTransport()}
	b.aegis = func(ctx context.Context, settings, logPath string, _ int) (*running, error) {
		b.starts++
		return aegisInside(t, settings, logPath), nil
	}
	return b
}

// aegisInside runs AEGIS's proxy inside the test, with its log in a file.
func aegisInside(t *testing.T, settings, logPath string) *running {
	t.Helper()
	cfg := must(config.Load(settings))(t)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	file := must(os.Create(logPath))(t)
	log := slog.New(slog.NewJSONHandler(file, nil))
	flow := flowOf(cfg)
	log.Info("aegis started", "token_tank_size", flow.Tank, "token_refill_per_minute", flow.Refill, "tokens_kept_for_chat", flow.Kept,
		"max_calls_at_once", flow.CallsAtOnce, "places_kept_for_chat", flow.PlacesForChat, "second_try_on", cfg.SecondTry.On, "breaker_on", cfg.Breaker.On)
	calls, stopCalls := context.WithCancel(context.Background())
	s := must(proxy.New(calls, cfg, log))(t)
	srv := httptest.NewServer(s)
	stop := sync.OnceFunc(func() { stopCalls(); srv.Close(); s.Close(); file.Close() })
	t.Cleanup(stop)
	return &running{url: srv.URL, log: logPath, stop: stop}
}

func (b *bench) files(t *testing.T) []dayFile {
	t.Helper()
	return must(b.store.earlier(b.p.Name))(t)
}

func (b *bench) mustRun(t *testing.T) dayFile {
	t.Helper()
	if err := b.run(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, b.out)
	}
	list := b.files(t)
	return list[len(list)-1]
}

// everything is all text that the checker and AEGIS have written.
func (b *bench) everything(t *testing.T) string {
	t.Helper()
	text := b.out.String()
	err := filepath.WalkDir(filepath.Dir(b.folder), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		text += "\n" + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// The plans as they would really be sent, with the real limits.
func TestPlansStayUnderTheLimits(t *testing.T) {
	for _, p := range providers() {
		for _, short := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, short %v", p.Name, short), func(t *testing.T) {
				l := p.Usual
				l.RequestsPerDay = max(l.RequestsPerDay, 20)
				calls := planFor(p, short)
				busy, wait, err := checkPlan(p, calls, l)
				if err != nil {
					t.Fatal(err)
				}
				if want := map[bool]int{false: 18, true: 12}[short]; len(calls) != want {
					t.Errorf("%d calls, want %d", len(calls), want)
				}
				// Point 7: even at 4 times the estimate, no 60 s go over the limit.
				if busy.Worst > l.TokensPerMinute {
					t.Errorf("%d tokens at 4 times the estimate", busy.Worst)
				}
				if 2*busy.Requests >= l.RequestsPerMinute || 2*busy.Estimated >= l.TokensPerMinute {
					t.Errorf("not under half of the limits: %+v", busy)
				}
				for i, c := range calls {
					if i > 0 && c.Heavy && calls[i-1].Heavy {
						t.Error("numbers and random letters follow each other")
					}
					if i > 0 && wait[i] < 21*time.Second {
						t.Errorf("only %s before %s", wait[i], c.ID)
					}
					if size := estimate(c.Body); c.Heavy && (size < 340 || size > 350) || c.Text != "" && !c.Heavy && (size < 500 || size > 580) {
						t.Errorf("%s has an estimate of %d", c.ID, size)
					}
					if c.ID == idOtherField && c.Limit != 16 {
						t.Errorf("limit %d in the call with the other field", c.Limit)
					}
				}
				if last := calls[len(calls)-1]; last.ID != idThinking {
					t.Errorf("%s is last: only the call with thinking may use more than 80 tokens", last.ID)
				}
			})
		}
	}
}

// The windows are also right when only a few calls are left.
func TestHeavyTextsNeverFollowEachOther(t *testing.T) {
	p := providers()[0]
	calls := slices.DeleteFunc(planFor(p, false), func(c call) bool { return !c.Heavy })
	busy, wait, err := checkPlan(p, calls, p.Usual)
	if err != nil || len(calls) != 2 || wait[1] <= time.Minute || busy.Requests != 1 {
		t.Errorf("%d calls, pause %v, %+v, %v", len(calls), wait, busy, err)
	}
}

func TestCheckPlanRefuses(t *testing.T) {
	p := providers()[0]
	calls := planFor(p, false)
	many := append(slices.Clone(calls), calls[:3]...)
	for _, tt := range []struct {
		name  string
		calls []call
		l     limits
		want  string
	}{
		{"21 calls", many, p.Usual, "at most 20"},
		{"too many for the day", calls, limits{10, 8000, 17}, "17 a day"},
		{"too few tokens", calls, limits{10, 7000, 100}, "over the limit of 7000"},
		{"too few requests", calls, limits{2, 8000, 100}, "too few"},
	} {
		if _, _, err := checkPlan(p, tt.calls, tt.l); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestCheckCall(t *testing.T) {
	groq, router := providers()[0], providers()[1]
	for _, tt := range []struct {
		name string
		p    provider
		body string
		run  string
		want string // empty: allowed
	}{
		{"64", groq, `{"model":"m","max_tokens":64}`, "", ""},
		{"65", groq, `{"model":"m","max_tokens":65}`, "", "from 1 to 64"},
		{"65 in the new field", groq, `{"model":"m","max_tokens":4,"max_completion_tokens":65}`, "", "from 1 to 64"},
		{"0", groq, `{"model":"m","max_tokens":0}`, "", "from 1 to 64"},
		{"null", groq, `{"model":"m","max_tokens":null}`, "", "from 1 to 64"},
		{"text", groq, `{"model":"m","max_tokens":"4"}`, "", "from 1 to 64"},
		{"none", groq, `{"model":"m"}`, "", "no answer limit"},
		{"none, but AEGIS adds it", groq, `{"model":"m"}`, "r", ""},
		{"several answers", groq, `{"model":"m","max_tokens":4,"n":2}`, "", "several answers"},
		{"a list of models", router, `{"model":"m:free","models":["x"],"max_tokens":4}`, "", "list of models"},
		{"a paid model", router, `{"model":"m","max_tokens":4}`, "", "not a free one"},
		{"a free model", router, `{"model":"m:free","max_tokens":4}`, "", ""},
		{"no model", groq, `{"max_tokens":4}`, "", "no model"},
	} {
		err := checkCall(tt.p, call{Body: []byte(tt.body), RunID: tt.run})
		if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestWholeRun(t *testing.T) {
	for _, p := range providers() {
		t.Run(p.Name, func(t *testing.T) {
			f := newFake(t, normal)
			b := newBench(t, p.Name, f, nil)
			d := b.mustRun(t)
			got := f.got()
			if len(got) != 18 || d.Sent != 18 || len(d.Calls) != 18 || d.Stopped != "" || !d.Complete {
				t.Fatalf("%d arrived, %d counted, stopped %q, complete %v\n%s", len(got), d.Sent, d.Stopped, d.Complete, b.out)
			}
			for i, a := range got {
				r := d.Calls[i]
				if a.header.Get("Authorization") != "Bearer "+testKey {
					t.Errorf("%s: wrong key", r.ID)
				}
				for name := range a.header {
					if strings.HasPrefix(name, "X-Aegis") {
						t.Errorf("%s: %s reached the provider", r.ID, name)
					}
				}
				if (r.Way == "direct") != (r.ID == idDirect) || (r.Aegis == nil) != (r.ID == idDirect) {
					t.Errorf("%s went %s", r.ID, r.Way)
				}
				if r.Aegis == nil {
					continue
				}
				// The checker's own estimate is the one that AEGIS reserved.
				if r.Aegis.Reserved-r.Limit != r.Estimate {
					t.Errorf("%s: AEGIS reserved %d with a limit of %d, estimate %d", r.ID, r.Aegis.Reserved, r.Limit, r.Estimate)
				}
				if r.Aegis.Tries != 1 {
					t.Errorf("%s: %d tries", r.ID, r.Aegis.Tries)
				}
			}
			if got[0].body != got[6].body {
				t.Error("the direct call is not the same as the one through AEGIS")
			}
			if a := got[14].body; !strings.Contains(a, "SIGNATURE") || !strings.Contains(a, `"tool_call_id":"call_7"`) {
				t.Error("the tool call was not sent back as it came")
			}
			if a := got[16].body; !strings.HasPrefix(a, `{"`+p.Field+`":64,`) || d.Calls[16].Aegis.Added != 64 {
				t.Errorf("AEGIS did not add the limit: %.60s", a)
			}
			if c := d.Calls[5].Outcome; c.Status != 404 || c.ErrorCode != "model_not_found" || c.ErrorType != "invalid_request_error" {
				t.Errorf("the harmless error was saved as %+v", c)
			}
			if d.Calls[0].Ratio == nil || *d.Calls[0].Ratio != 1 {
				t.Errorf("ratio %v", d.Calls[0].Ratio)
			}
			text := b.everything(t)
			for _, secret := range []string{testKey, "SECRET", "SIGNATURE", "org_123", "Authorization", "Bearer"} {
				if strings.Contains(text, secret) {
					t.Errorf("%q was written", secret)
				}
			}
			if d.Hashes != (hashes{"a", "b", true}) || d.StartUp == nil {
				t.Error("the hashes or the start-up log are missing")
			}
			if err := b.run(t.Context()); err == nil || !strings.Contains(err.Error(), "no call is missing") {
				t.Errorf("a finished check can be run again: %v", err)
			}
		})
	}
}

// Call 21 is never sent, even if the plan's own check is left out.
func TestCall21IsNeverSent(t *testing.T) {
	f := newFake(t, normal)
	b := newBench(t, "groq", f, nil)
	a := must(b.aegis(t.Context(), b.set, filepath.Join(b.logs, "x.log"), 0))(t)
	var many []call
	for range 25 {
		many = append(many, planFor(b.p, false)[0])
	}
	d := &dayFile{Provider: "groq", Day: "2026-12-29", Started: b.now()}
	if err := b.store.create(d); err != nil {
		t.Fatal(err)
	}
	why := b.sendAll(t.Context(), prepared{calls: many, wait: make([]time.Duration, 25)}, a, d)
	if len(f.got()) != 20 || d.Sent != 20 || !strings.Contains(why, "limit of 20 calls") {
		t.Errorf("%d arrived, %d counted, %q", len(f.got()), d.Sent, why)
	}
}

func TestLimitAbove64IsNeverSent(t *testing.T) {
	f := newFake(t, normal)
	b := newBench(t, "groq", f, nil)
	a := must(b.aegis(t.Context(), b.set, filepath.Join(b.logs, "x.log"), 0))(t)
	d := &dayFile{Provider: "groq", Day: "2026-12-29", Started: b.now()}
	if err := b.store.create(d); err != nil {
		t.Fatal(err)
	}
	k := call{ID: "x", Body: []byte(`{"model":"m","max_tokens":65,"messages":["x"]}`)}
	why := b.sendAll(t.Context(), prepared{calls: []call{k}, wait: make([]time.Duration, 1)}, a, d)
	if len(f.got()) != 0 || d.Sent != 0 || !strings.Contains(why, "from 1 to 64") {
		t.Errorf("%d arrived, %q", len(f.got()), why)
	}
}

// The count is on the disk before the call leaves, so a cut-off call counts.
func TestCountIsSavedBeforeEachCall(t *testing.T) {
	var b *bench
	f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
		data, err := os.ReadFile(b.store.path("groq", "2026-12-29"))
		var d dayFile
		if err != nil || json.Unmarshal(data, &d) != nil || d.Sent != n || len(d.Calls) != n || d.Calls[n-1].Ended {
			t.Errorf("call %d arrived and the file says %d (%v)", n, d.Sent, err)
		}
		normal(n, a, w)
	})
	b = newBench(t, "groq", f, nil)
	b.mustRun(t)
}

func TestOneRunADay(t *testing.T) {
	f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
		if n%3 == 0 { // every run stops at its third call
			w.WriteHeader(429)
			return
		}
		normal(n, a, w)
	})
	b := newBench(t, "groq", f, nil)
	b.mustRun(t)
	for _, tt := range []struct {
		name  string
		later time.Duration
		ok    bool
	}{
		{"at once", 0, false},
		{"the same evening", 12 * time.Hour, false},
		{"the next day, but too soon", 15 * time.Hour, false},
		{"a clock that was set back", -48 * time.Hour, false},
		{"the next day", 24 * time.Hour, true},
	} {
		// A new clock and checker, as after a restart. Only the files are the same.
		again := *b.checker
		start := time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local).Add(tt.later)
		again.now = func() time.Time { return start }
		before := len(f.got())
		err := again.run(t.Context())
		if (err == nil) != tt.ok || !tt.ok && len(f.got()) != before {
			t.Errorf("%s: %v, %d calls", tt.name, err, len(f.got())-before)
		}
	}
}

func TestTwoProgramsAtOnce(t *testing.T) {
	s := store{folder: t.TempDir(), key: testKey}
	d := &dayFile{Provider: "groq", Day: "2026-12-29", Started: time.Now()}
	if err := s.create(d); err != nil {
		t.Fatal(err)
	}
	if err := s.create(d); err == nil {
		t.Error("the day's file was made twice")
	}
}

func TestDamagedFileStopsARun(t *testing.T) {
	f := newFake(t, normal)
	b := newBench(t, "groq", f, nil)
	if err := os.MkdirAll(b.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.store.path("groq", "2026-12-01"), []byte(`{"calls_sent":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.run(t.Context()); err == nil || len(f.got()) != 0 {
		t.Errorf("ran in spite of a damaged file: %v", err)
	}
}

// A later run sends the missing calls and no others. Both files stay.
func TestLaterRunSendsWhatIsMissing(t *testing.T) {
	for _, tt := range []struct {
		name    string
		stopAt  string // the call that gets a 429
		later   []string
		planned int
	}{
		{"at the start", idShort, nil, 18},
		{"in the middle", "hindi", []string{"hindi", "json", "random", "chinese", idTools, idToolResult, idOtherField, idAgent, idThinking}, 9},
		{"between a tool call and its result", idToolResult, []string{idTools, idToolResult, idOtherField, idAgent, idThinking}, 5},
		{"at the end", idThinking, []string{idThinking}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			at := slices.IndexFunc(planFor(providers()[0], false), func(c call) bool { return c.ID == tt.stopAt }) + 1
			f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
				if n == at {
					w.WriteHeader(429)
					return
				}
				normal(n, a, w)
			})
			b := newBench(t, "groq", f, nil)
			one := b.mustRun(t)
			if one.Complete || one.Stopped == "" || one.Sent != at {
				t.Fatalf("the run went on: %+v", one.Stopped)
			}
			b.clock.now = time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
			two := b.mustRun(t)
			if two.Sent != tt.planned || tt.later != nil && !slices.Equal(two.Planned, tt.later) || !two.Complete {
				t.Errorf("then %d calls: %v, complete %v", two.Sent, two.Planned, two.Complete)
			}
			if list := b.files(t); len(list) != 2 || list[0].Day != "2026-12-29" || list[1].Day != "2026-12-30" {
				t.Errorf("%d files", len(list))
			}
		})
	}
}

// used is an answer with these token counts.
func used(in, out, total int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"content":""}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`, in, out, total)
}

// A call asks for at most 64 tokens. 65 to 80 are a finding, and more than 80
// stop the run. Only the last call, with thinking, may use more.
func TestAnswerTokens(t *testing.T) {
	const long, last = 4, 18 // two calls with a limit of 64
	for _, tt := range []struct {
		tokens, call  int
		finding, stop bool
	}{
		{64, long, false, false},
		{65, long, true, false},
		{80, long, true, false},
		{81, long, true, true},
		{64, last, false, false},
		{65, last, true, false},
		{80, last, true, false},
		{81, last, true, false},
		{300, last, true, false},
	} {
		for _, onlyInTotal := range []bool{false, true} { // where some providers put the thinking
			t.Run(fmt.Sprintf("%d in call %d, only in the total %v", tt.tokens, tt.call, onlyInTotal), func(t *testing.T) {
				reported := tt.tokens
				if onlyInTotal {
					reported = 4
				}
				f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
					if n == tt.call {
						_, _ = io.WriteString(w, used(9, reported, 9+tt.tokens))
						return
					}
					normal(n, a, w)
				})
				d := newBench(t, "groq", f, nil).mustRun(t)
				sent, why := last, ""
				if tt.stop {
					sent, why = tt.call, fmt.Sprintf("speed-long-2: the answer used %d tokens, more than 80", tt.tokens)
				}
				if len(f.got()) != sent || d.Sent != sent || d.Stopped != why {
					t.Errorf("%d calls, want %d; stopped because %q", len(f.got()), sent, d.Stopped)
				}
				rec := d.Calls[tt.call-1]
				if rec.Limit != 64 || rec.Outcome.AnswerAll != tt.tokens {
					t.Errorf("limit %d, %d tokens saved", rec.Limit, rec.Outcome.AnswerAll)
				}
				want := fmt.Sprintf("the answer used %d tokens, thinking included, with a limit of 64", tt.tokens)
				if got := slices.Contains(rec.Findings, want); got != tt.finding || !tt.finding && len(rec.Findings) > 0 {
					t.Errorf("findings %q, want one: %v", rec.Findings, tt.finding)
				}
			})
		}
	}
}

func TestWhenTheRunStops(t *testing.T) {
	reply := func(status int, body string, headers ...string) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			for i := 0; i+1 < len(headers); i += 2 {
				w.Header().Set(headers[i], headers[i+1])
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	const all = 18
	for _, tt := range []struct {
		name  string
		from  int // the calls that get the reply
		to    int
		reply func(w http.ResponseWriter)
		sent  int
		why   string
	}{
		{"429 with Retry-After", 3, 3, reply(429, `{}`, "Retry-After", "7"), 3, "429"},
		{"429 without it", 3, 3, reply(429, `{"error":{"code":"rate_limit_exceeded"}}`), 3, "429"},
		{"429 on the direct call", 7, 7, reply(429, ``), 7, "429"},
		{"401", 1, 1, reply(401, `{}`), 1, "401"},
		{"402", 2, 2, reply(402, `{}`), 2, "402"},
		{"403, not JSON", 2, 2, reply(403, `<html>`), 2, "403"},
		{"429 inside a 200", 3, 3, reply(200, `{"error":{"code":429,"message":"x"}}`), 3, "429"},
		{"401 inside a 200, as text", 3, 3, reply(200, `{"error":{"type":"authentication"}}`), 3, "401"},
		{"429 inside a choice", 3, 3, reply(200, `{"choices":[{"error":{"code":429}}]}`), 3, "429"},
		{"Google's list inside a 200", 3, 3, reply(200, `[{"error":{"code":8,"status":"RESOURCE_EXHAUSTED"}}]`), 3, "429"},
		{"one 500", 3, 3, reply(500, `{}`), all, ""},
		{"two 500 in a row", 3, 4, reply(500, `{}`), 4, "2 failures in a row"},
		{"two answers that are not JSON", 3, 4, reply(200, `<html>`), 4, "2 failures in a row"},
		{"two other errors inside a 200", 3, 4, reply(200, `{"error":{"code":502}}`), 4, "2 failures in a row"},
		{"a cost", 2, 2, reply(200, `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":0.01}}`), 2, "cost"},
		{"a lower token limit than assumed", 1, 1, reply(200, used(9, 1, 10), "X-Ratelimit-Limit-Tokens", "6000"), 1, "6000 tokens a minute"},
		{"fewer requests a day than assumed", 1, 1, reply(200, used(9, 1, 10), "X-Ratelimit-Limit-Requests", "50"), 1, "50 requests a day"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
				if n >= tt.from && n <= tt.to {
					tt.reply(w)
					return
				}
				normal(n, a, w)
			})
			b := newBench(t, "groq", f, nil)
			d := b.mustRun(t)
			if len(f.got()) != tt.sent || d.Sent != tt.sent || (tt.why == "") != (d.Stopped == "") || !strings.Contains(d.Stopped, tt.why) {
				t.Errorf("%d calls, want %d; stopped because %q\n%s", len(f.got()), tt.sent, d.Stopped, b.out)
			}
		})
	}
}

// The key must not get to another address, by either way.
func TestCheckerFollowsNoRedirect(t *testing.T) {
	elsewhere := newFake(t, func(_ int, _ arrival, _ http.ResponseWriter) { t.Error("a redirect was followed") })
	for _, at := range []int{1, 7} { // through AEGIS and direct
		f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
			if n == at {
				w.Header().Set("Location", elsewhere.url+"/chat/completions")
				w.WriteHeader(307)
				return
			}
			normal(n, a, w)
		})
		b := newBench(t, "groq", f, nil)
		if d := b.mustRun(t); d.Calls[at-1].Outcome.Status != 307 {
			t.Errorf("call %d has status %d", at, d.Calls[at-1].Outcome.Status)
		}
		if strings.Contains(b.everything(t), elsewhere.url) {
			t.Error("the other address was saved")
		}
	}
}

func TestBadKeysCostNothing(t *testing.T) {
	for _, tt := range []struct{ name, key, want string }{
		{"empty", "", "is not set"},
		{"a space at the end", testKey + " ", "space or a line break"},
		{"a space inside", testKey[:20] + " " + testKey[20:], "space or a line break"},
		{"a line break", testKey + "\r\n", "space or a line break"},
		{"quotes", `"` + testKey + `"`, "quote"},
		{"one quote", testKey + "'", "quote"},
		{"a strange character", testKey + "\u200b", "no key has"},
		{"cut off", testKey[:12], "too short"},
		{"shortened with dots", testKey + "...abcd", "shortened"},
		{"shortened with stars", "abcd****************************wxyz", "shortened"},
		{"of another provider", "sk-or-" + testKey, "another provider"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, normal)
			b := newBench(t, "groq", f, nil)
			b.key, b.store.key = tt.key, tt.key
			err := b.run(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v", err)
			}
			for i := 0; i+6 <= len(tt.key); i++ { // no part of it may be shown
				if strings.Contains(err.Error()+b.out.String(), tt.key[i:i+6]) {
					t.Fatal("a part of the key was shown")
				}
			}
			if _, err := os.Stat(b.folder); !errors.Is(err, os.ErrNotExist) || len(f.got()) != 0 || b.starts != 0 {
				t.Errorf("a file was made, AEGIS was started or a call was sent (%v)", err)
			}
		})
	}
	if err := checkKey(providers()[0], testKey); err != nil {
		t.Errorf("a good key is refused: %v", err)
	}
}

// The provider sends the key back in every place that is read. It must not be
// written anywhere, also not after a crash.
func TestKeyIsNeverWritten(t *testing.T) {
	echo := func(status int) func(int, arrival, http.ResponseWriter) {
		return func(_ int, _ arrival, w http.ResponseWriter) {
			for _, name := range keptHeaders {
				if name != "Content-Type" && name != "Date" {
					w.Header().Set(name, testKey)
				}
			}
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%[1]q,"type":%[1]q,"status":%[1]q,"message":"Bearer %[2]s"},"model":%[1]q,"provider":%[1]q,
				"choices":[{"finish_reason":%[1]q,"message":{"content":%[1]q,"reasoning":%[1]q,"tool_calls":[{"id":%[1]q,"function":{"name":%[1]q,"arguments":"{}"}}]}}]}`, testKey, testKey)
		}
	}
	for _, tt := range []struct {
		name   string
		answer func(int, arrival, http.ResponseWriter)
		crash  bool
		sent   int
	}{
		{"200", echo(200), false, 2}, {"400", echo(400), false, 2}, {"401", echo(401), false, 1}, {"429", echo(429), false, 1}, {"500", echo(500), false, 2},
		{"307", echo(307), false, 2},
		{"connection dropped", func(int, arrival, http.ResponseWriter) { panic(http.ErrAbortHandler) }, false, 2},
		{"crash", normal, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.answer)
			b := newBench(t, "groq", f, nil)
			if tt.crash {
				b.through = crashing{}
			}
			err := b.run(t.Context())
			if tt.crash && (err == nil || !strings.Contains(err.Error(), "crashed at")) {
				t.Errorf("the crash was not reported: %v", err)
			}
			text := b.everything(t) + fmt.Sprint(err)
			if strings.Contains(text, testKey) {
				t.Error("the key was written")
			}
			list, listErr := b.store.earlier("groq")
			if listErr != nil || len(list) != 1 || list[0].Sent != tt.sent || list[0].Ended == nil {
				t.Errorf("%d files, %v", len(list), listErr)
			}
		})
	}
}

// The last guard: a result with the key in it is not saved, and not printed.
func TestGuardsAgainstTheKey(t *testing.T) {
	b := newBench(t, "groq", newFake(t, normal), nil)
	d := &dayFile{Provider: "groq", Day: "2026-12-29", Started: b.now(), Stopped: "x" + testKey}
	if err := b.store.create(d); err == nil || strings.Contains(b.everything(t), testKey) {
		t.Errorf("saved with the key: %v", err)
	}
	b.say("look: %s", testKey)
	if strings.Contains(b.out.String(), testKey) {
		t.Error("printed with the key")
	}
	log := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(log, []byte("x"+testKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.searchLog(log); err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("the key in AEGIS's log was not found: %v", err)
	}
}

type crashing struct{}

func (crashing) RoundTrip(r *http.Request) (*http.Response, error) {
	panic("crash with " + r.Header.Get("Authorization"))
}

// Waiting in AEGIS is recorded by itself and is not in the time of the call.
func TestWaitingIsNotPartOfTheCall(t *testing.T) {
	f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
		if n == 1 { // uses far more than estimated, so the next call has to wait for tokens
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":2000,"completion_tokens":1,"total_tokens":2001}}`)
			return
		}
		if n == 2 {
			time.Sleep(50 * time.Millisecond)
		}
		if n == 3 {
			w.WriteHeader(429) // enough
			return
		}
		normal(n, a, w)
	})
	b := newBench(t, "groq", f, func(set map[string]any) {
		set["tokens_per_minute"], set["token_stock"] = 100_000, 2200 // 1,583 a second
	})
	d := b.mustRun(t)
	two := d.Calls[1]
	if two.Aegis.WaitTokens < 200 || two.Aegis.Wait < two.Aegis.WaitTokens {
		t.Fatalf("it did not wait for tokens: %+v", two.Aegis)
	}
	if two.CallMs < 30 || two.CallMs > float64(two.Aegis.Time-two.Aegis.Wait)+0.5 || two.ClientMs < two.CallMs+150 {
		t.Errorf("the call took %.0f ms, the client saw %.0f ms, waited %d ms", two.CallMs, two.ClientMs, two.Aegis.Wait)
	}
}

func TestDeadlineAndCtrlC(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{{context.DeadlineExceeded, "deadline of the whole run"}, {context.Canceled, "stopped by hand"}} {
		f := newFake(t, normal)
		b := newBench(t, "groq", f, nil)
		n := 0
		b.sleep = func(context.Context, time.Duration) error {
			if n++; n == 4 {
				return tt.err
			}
			return nil
		}
		d := b.mustRun(t)
		if d.Sent != 3 || !strings.Contains(d.Stopped, tt.want) || d.Ended == nil {
			t.Errorf("%d calls, %q", d.Sent, d.Stopped)
		}
	}
}

func TestSettingsAreChecked(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"second_try":                func(s map[string]any) { s["second_try"] = map[string]any{"on": true} },
		"default_answer_tokens":     func(s map[string]any) { s["default_answer_tokens"] = 65 },
		"provider_url":              func(s map[string]any) { s["provider_url"] = "https://example.com/v1" },
		"added_limit_field":         func(s map[string]any) { s["added_limit_field"] = "max_tokens" },
		"pause_without_retry_after": func(s map[string]any) { s["pause_without_retry_after"] = "1s" },
		"over the limit of 1000000": func(s map[string]any) { s["tokens_per_minute"] = 1_100_000 },
	} {
		f := newFake(t, normal)
		b := newBench(t, "groq", f, change)
		if err := b.run(t.Context()); err == nil || !strings.Contains(err.Error(), name) || len(f.got()) != 0 || b.starts != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOtherReasonsNotToRun(t *testing.T) {
	f := newFake(t, normal)
	b := newBench(t, "groq", f, nil)
	b.hashes = func(string) (hashes, error) { return hashes{}, errors.New("AEGIS has to be built before this") }
	if err := b.run(t.Context()); err == nil || !strings.Contains(err.Error(), "has to be built") {
		t.Errorf("no AEGIS: %v", err)
	}
	g := newBench(t, "gemini", f, nil)
	g.given = false
	if err := g.run(t.Context()); err == nil || !strings.Contains(err.Error(), "-rpm, -tpm and -rpd") {
		t.Errorf("limits not given: %v", err)
	}
	if len(f.got()) != 0 {
		t.Error("a call was sent")
	}
}

// Any build of AEGIS may be checked. The result says which one it was, and the
// other limits do not depend on it.
func TestAnyBuildIsAccepted(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("published %v", same), func(t *testing.T) {
			f := newFake(t, func(n int, a arrival, w http.ResponseWriter) {
				if n == 3 {
					w.WriteHeader(429)
					return
				}
				normal(n, a, w)
			})
			b := newBench(t, "groq", f, nil)
			sums := hashes{Aegis: "0123456789abcdef", Settings: "s", Same: same}
			b.hashes = func(string) (hashes, error) { return sums, nil }
			if d := b.mustRun(t); d.Hashes != sums || d.Sent != 3 {
				t.Errorf("saved %+v after %d calls", d.Hashes, d.Sent)
			}
			if said := strings.Contains(b.out.String(), "NOT the program of the published comparison (SHA-256 0123456789ab...)"); said == same {
				t.Errorf("the screen shows %s", b.out)
			}
			// Another build is no reason for a second run on the same day.
			sums.Aegis = "fedcba9876543210"
			if err := b.run(t.Context()); err == nil || len(f.got()) != 3 {
				t.Errorf("a second run with a new build: %v, %d calls", err, len(f.got()))
			}
		})
	}
}

// The hash is the one of the file that would be started.
func TestHashOfTheProgram(t *testing.T) {
	ownProject(t)
	set := filepath.Join("scenarios", providers()[0].Settings)
	if _, err := realHashes(set); err == nil {
		t.Error("no program and no error")
	}
	if err := os.Mkdir("bin", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(programPath(), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" // known from the standard
	sums, err := realHashes(set)
	if err != nil || sums.Aegis != abc || sums.Same || len(sums.Settings) != 64 {
		t.Errorf("%+v, %v", sums, err)
	}
}

// ownProject makes a temporary folder with the real settings files and no saved
// runs, and moves the test there. The command looks for both below the folder it
// is started in, so the runs in the real results/providers cannot change a test.
func ownProject(t *testing.T) {
	t.Helper()
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "scenarios"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range providers() {
		data := must(os.ReadFile(filepath.Join("..", "..", "scenarios", p.Settings)))(t)
		if err := os.WriteFile(filepath.Join(folder, "scenarios", p.Settings), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(folder)
}

// The dry run works from the project folder, as for the user.
func TestDryRun(t *testing.T) {
	ownProject(t)
	for _, p := range providers() {
		var out bytes.Buffer
		noKey := func(name string) string {
			t.Errorf("the dry run read %s", name)
			return ""
		}
		if err := command(t.Context(), []string{"-provider", p.Name, "-dry-run", "-bodies"}, noKey, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"nothing is sent", "speed-short-1", "thinking", p.Model, "--- 18 thinking"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: %q is missing", p.Name, want)
			}
		}
	}
}

// After a run that missed one call, the dry run lists that call and no other.
func TestDryRunListsOnlyWhatIsMissing(t *testing.T) {
	for _, left := range []string{idShort, "hindi", idToolResult, idThinking} {
		t.Run(left, func(t *testing.T) {
			ownProject(t)
			p := providers()[0]
			d := &dayFile{Provider: p.Name, Day: "2026-12-01", Started: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
			var want []string
			for _, c := range planFor(p, false) {
				status := 200
				switch c.ID {
				case left:
					status = 502
				case idUnknownModel:
					status = 404
				}
				d.Calls = append(d.Calls, callRecord{No: c.No, ID: c.ID, Ended: true, Outcome: &outcome{Status: status}})
				// The result of a tool call cannot be sent without the call itself.
				if c.ID == left || c.ID == idTools && left == idToolResult {
					want = append(want, fmt.Sprintf("%d %s", c.No, c.ID))
				}
			}
			d.Sent = len(d.Calls)
			saved := store{folder: filepath.Join("results", "providers")} // below the temporary folder
			if err := saved.create(d); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			noKey := func(string) string { t.Error("the dry run read a key"); return "" }
			if err := command(t.Context(), []string{"-provider", p.Name, "-dry-run", "-bodies"}, noKey, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			var table, bodies []string // the calls listed in each of the two parts
			for _, line := range strings.Split(out.String(), "\n") {
				words := strings.Fields(line)
				if rest, ok := strings.CutPrefix(line, "--- "); ok {
					bodies = append(bodies, strings.TrimSpace(rest))
				} else if len(words) > 5 && words[1] != "calls." {
					if _, err := strconv.Atoi(words[0]); err == nil {
						table = append(table, words[0]+" "+words[1])
					}
				}
			}
			if !slices.Equal(table, want) || !slices.Equal(bodies, want) {
				t.Errorf("listed %v, in full %v, want %v", table, bodies, want)
			}
			for _, text := range []string{fmt.Sprintf("%d calls.", len(want)), "Earlier runs: 2026-12-01."} {
				if !strings.Contains(out.String(), text) {
					t.Errorf("%q is missing", text)
				}
			}
		})
	}
}

func TestCommandLine(t *testing.T) {
	ownProject(t)
	for _, args := range [][]string{{}, {"-provider", "x"}, {"-provider", "groq", "more"}, {"-provider", "groq", "-rpm", "10"}, {"-provider", "groq", "-max", "3"},
		{"-provider", "gemini"}, {"-provider", "groq"}} { // the last two: no limits, no key
		if err := command(t.Context(), args, func(string) string { return "" }, io.Discard, io.Discard); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

func TestAegisGetsNoKey(t *testing.T) {
	got := withoutKeys([]string{"PATH=x", "GROQ_API_KEY=1", "openrouter_api_key=2", "GEMINI_API_KEY=3", "GOMEMLIMIT=4", "OTHER=GROQ_API_KEY"})
	if !slices.Equal(got, []string{"PATH=x", "OTHER=GROQ_API_KEY"}) {
		t.Errorf("AEGIS would get %v", got)
	}
}

// The real program starts with each settings file and is gone afterwards. It
// sends nothing by itself. bin/ is not in Git, so this is left out on GitHub.
func TestRealProgramStartsAndStops(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	if _, err := os.Stat(programPath()); err != nil {
		t.Skip("bin/aegis has not been built")
	}
	for _, p := range providers() {
		t.Run(p.Name, func(t *testing.T) {
			set := filepath.Join("scenarios", p.Settings)
			cfg := must(config.Load(set))(t)
			if portUsed("127.0.0.1:" + strconv.Itoa(cfg.Port)) {
				t.Skip("the port is in use")
			}
			a := must(startAegis(t.Context(), set, filepath.Join(t.TempDir(), "a.log"), cfg.Port))(t)
			first, _, err := a.read()
			if err := errors.Join(err, checkStartUp(first, flowOf(cfg))); err != nil {
				t.Error(err)
			}
			a.stop()
			a.stop() // twice does no harm
			if portUsed("127.0.0.1:" + strconv.Itoa(cfg.Port)) {
				t.Error("AEGIS is still running")
			}
			// Which build it is does not matter here.
			if sums, err := realHashes(set); err != nil || len(sums.Aegis) != 64 || len(sums.Settings) != 64 {
				t.Errorf("no hashes: %v", err)
			}
		})
	}
}

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
	"github.com/Shivasooryan-777/Aegis/internal/scheduler"
)

// step is how the played provider treats one call.
type step struct {
	status int
	after  string // Retry-After
	body   string // empty means a normal usage
	took   time.Duration
	hang   bool // until AEGIS ends the call
	drop   bool // the connection breaks
	crash  bool // AEGIS itself crashes during the call
}

// lab is AEGIS with a provider that is played by the test. It runs with fake
// time, so a wait of seconds takes no time at all.
type lab struct {
	*testing.T
	s    *Server
	logs *safeBuffer
	play func(call int, name string) step // must not touch anything of the test without a lock

	mu    sync.Mutex // guards the two below
	calls []string   // the X-Name of every call
	at    []time.Duration
	begun time.Time
}

// inLab must be called inside synctest.Test.
func inLab(t *testing.T, change func(*config.Config), play func(int, string) step) *lab {
	t.Helper()
	l := &lab{T: t, play: play, begun: time.Now()}
	l.s, l.logs = newServer(t, "http://127.0.0.1:1", withBudget(change))
	l.s.sender = l
	l.s.random = func() float64 { return 0.5 } // so the wait is 250 ms
	return l
}

func (l *lab) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, r.Body)
	name := r.Header.Get("X-Name")
	l.mu.Lock()
	l.calls = append(l.calls, name)
	l.at = append(l.at, time.Since(l.begun))
	p := l.play(len(l.calls), name)
	l.mu.Unlock()
	if p.crash {
		panic("test")
	}
	end := time.After(p.took)
	if p.hang {
		end = nil // a nil channel never answers
	}
	select {
	case <-end:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if p.drop {
		return nil, errors.New("dropped")
	}
	if p.body == "" {
		p.body = `{"usage":{"prompt_tokens":40,"completion_tokens":60}}`
	}
	h := http.Header{}
	if p.after != "" {
		h.Set("Retry-After", p.after)
	}
	return &http.Response{StatusCode: p.status, Header: h, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

func (l *lab) called() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.calls...)
}

type got struct {
	status int
	reason string
	header http.Header
}

// ask sends one request and waits for its end.
func (l *lab) ask(ctx context.Context, h http.Header, body string) got {
	r := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(body)).WithContext(ctx)
	for name, v := range h {
		r.Header[http.CanonicalHeaderKey(name)] = v
	}
	w := httptest.NewRecorder()
	l.s.ServeHTTP(w, r)
	return got{w.Code, reasonIn(w.Body.String()), w.Header()}
}

// withBreaker switches the breaker on, which is off by default.
func withBreaker(change func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) {
		c.Breaker.On = true
		if change != nil {
			change(c)
		}
	}
}

// save fills the allowance.
func (l *lab) save(repeats int) {
	for range repeats * 10 {
		l.s.repeats.Original().Sent()
	}
}

// line is the log line of the request with this run ID.
func (l *lab) line(run string) map[string]any {
	l.Helper()
	for _, line := range logLines(l.T, l.logs) {
		if line["run_id"] == run && line["msg"] == "request" {
			return line
		}
	}
	l.Fatalf("no log line for %q in %s", run, l.logs)
	return nil
}

func named(h http.Header, name string) http.Header { h.Set("X-Name", name); return h }

func marked(n string) http.Header { return http.Header{headerRetryCount: {n}} }

func status(list ...int) func(int, string) step {
	return func(call int, _ string) step { return step{status: list[min(call, len(list))-1]} }
}

// The journey of one failed chat call: it fails, waits outside the line, is
// sent again and is answered. Everything is settled once for each call.
func TestSecondTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, func(call int, _ string) step { return step{status: []int{500, 200}[call-1], took: time.Second} })
		l.save(1)
		if g := l.ask(t.Context(), nil, goodBody); g.status != 200 {
			t.Fatalf("got %+v", g)
		}
		line := l.line("")
		for name, want := range map[string]any{"reason": reasonForwarded, "tries": 2.0, "second_try": secondSent, "first_status": 500.0,
			"provider_status": 200.0, "retry_wait_ms": 250.0, "time_ms": 2250.0, "repeat": false, "tokens_used": 100.0} {
			if line[name] != want {
				t.Errorf("%s is %v, want %v", name, line[name], want)
			}
		}
		if l.at[1]-l.at[0] != 1250*time.Millisecond {
			t.Errorf("sent at %v", l.at)
		}
		// 100 for the 1 repeat, and the original earned 10.
		if got := l.s.repeats.Level(); got != 10 {
			t.Errorf("allowance %d, want 10", got)
		}
		if taken := 9500 - l.s.budget.Level(time.Now()); taken < 99 || taken > 100 {
			t.Errorf("%d tokens taken, want the 100 of the answer", taken)
		}
	})
}

func TestWhichFailuresAreTriedAgain(t *testing.T) {
	for _, tt := range []struct {
		name  string
		first step
		calls int
		want  int // status for the app, if the second try works
	}{
		{"429", step{status: 429}, 2, 200}, {"500", step{status: 500}, 2, 200}, {"502", step{status: 502}, 2, 200},
		{"503", step{status: 503}, 2, 200}, {"504", step{status: 504}, 2, 200}, {"dropped", step{drop: true}, 2, 200},
		{"200", step{status: 200}, 1, 200}, {"400", step{status: 400}, 1, 400}, {"401", step{status: 401}, 1, 401},
		{"404", step{status: 404}, 1, 404}, {"501", step{status: 501}, 1, 501},
		{"provider timeout", step{hang: true}, 1, 504},
		{"answer too large", step{status: 200, body: strings.Repeat("x", 3<<20)}, 1, 502},
	} {
		synctest.Test(t, func(t *testing.T) {
			l := inLab(t, func(c *config.Config) { c.ProviderTimeout = config.Duration(5 * time.Second) }, func(call int, _ string) step {
				if call == 1 {
					return tt.first
				}
				return step{status: 200}
			})
			l.save(5)
			if g := l.ask(t.Context(), nil, goodBody); g.status != tt.want || len(l.called()) != tt.calls {
				t.Errorf("%s: %d after %d calls, want %d after %d", tt.name, g.status, len(l.called()), tt.want, tt.calls)
			}
		})
	}
}

// There is never a third, and the app gets the last answer.
func TestOnlyOneSecondTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, status(500, 502, 200))
		l.save(5)
		if g := l.ask(t.Context(), nil, goodBody); g.status != 502 || len(l.called()) != 2 {
			t.Errorf("%d after %d calls", g.status, len(l.called()))
		}
	})
}

func TestSecondTryWaitsAsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, func(call int, _ string) step {
			return []step{{status: 429, after: "2"}, {status: 200}}[call-1]
		})
		l.save(1)
		l.ask(t.Context(), nil, goodBody)
		if len(l.at) != 2 || l.at[1] != 2*time.Second {
			t.Errorf("sent at %v, want 0 and 2 s", l.at)
		}
	})
}

// If the second try is never sent, for whatever reason, the allowance, the run
// guard's call and the tokens all come back exactly once.
func TestSecondTryThatIsNeverSent(t *testing.T) {
	const failed = 500
	onePlace := func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 }
	// The request itself is "me". Another one, "other", takes the only place
	// while it waits between its tries, and keeps it.
	takePlace := func(l *lab, _ context.CancelFunc) {
		time.Sleep(100 * time.Millisecond)
		go l.ask(l.Context(), named(http.Header{}, "other"), goodBody)
	}
	for _, tt := range []struct {
		name     string
		change   func(*config.Config)
		first    step
		saved    int
		deadline string
		repeat   bool
		during   func(l *lab, leave context.CancelFunc) // starts when the request does
		status   int                                    // for the app; 0 if it left
		reason   string                                 // in the log
		second   string
		others   int // originals sent by other requests
	}{
		{name: "client left between the tries", saved: 15, first: step{status: failed, after: "2"},
			during: func(l *lab, leave context.CancelFunc) { time.Sleep(time.Second); leave() }, reason: reasonClientLeft, second: secondClientLeft},
		{name: "stopping between the tries", saved: 15, first: step{status: failed, after: "2"},
			during: func(l *lab, _ context.CancelFunc) { time.Sleep(time.Second); l.s.StopQueue() }, status: 503, reason: reasonStopping, second: secondStopping},
		{name: "client left in the line", saved: 15, first: step{status: failed}, change: onePlace,
			during: func(l *lab, leave context.CancelFunc) { takePlace(l, leave); time.Sleep(time.Second); leave() }, reason: reasonClientLeft, second: secondClientLeft, others: 1},
		{name: "stopping in the line", saved: 15, first: step{status: failed}, change: onePlace,
			during: func(l *lab, leave context.CancelFunc) { takePlace(l, leave); time.Sleep(time.Second); l.s.StopQueue() }, status: 503, reason: reasonStopping, second: secondStopping, others: 1},
		{name: "deadline in the line", saved: 15, first: step{status: failed}, change: onePlace, deadline: "5000",
			during: takePlace, status: 504, reason: reasonDeadline, second: secondDeadline, others: 1},
		{name: "the wait would pass the deadline", saved: 15, first: step{status: failed, after: "5"}, deadline: "5000",
			status: failed, reason: reasonForwarded, second: secondTooLate},
		{name: "the line is full", saved: 15, first: step{status: failed}, change: func(c *config.Config) { onePlace(c); c.QueueLengths.Agent = 0 },
			during: takePlace, status: failed, reason: reasonForwarded, second: secondQueueFull, others: 1},
		{name: "the line is full, and there was no answer", saved: 15, first: step{drop: true}, change: func(c *config.Config) { onePlace(c); c.QueueLengths.Agent = 0 },
			during: takePlace, status: 502, reason: reasonUnreachable, second: secondQueueFull, others: 1},
		{name: "the breaker opens between the tries", saved: 15, first: step{status: failed, after: "2"},
			change: withBreaker(func(c *config.Config) { c.Breaker.Results, c.Breaker.MinResults = 2, 2 }),
			during: func(l *lab, _ context.CancelFunc) {
				time.Sleep(time.Second)
				l.ask(l.Context(), named(http.Header{}, "fails"), goodBody)
			}, status: failed, reason: reasonForwarded, second: secondOpen, others: 1},
		{name: "this failure opens the breaker", saved: 15, first: step{status: failed}, change: withBreaker(func(c *config.Config) { c.Breaker.MinResults = 1 }),
			status: failed, reason: reasonForwarded, second: secondOpen},
		{name: "the run is over its budget", saved: 15, first: step{status: failed}, change: runCalls(1),
			status: failed, reason: reasonForwarded, second: secondRunBudget},
		{name: "nothing saved up", first: step{status: failed}, status: failed, reason: reasonForwarded, second: secondNoRepeats},
		{name: "what is saved is kept for chat", saved: 10, first: step{status: failed}, status: failed, reason: reasonForwarded, second: secondNoRepeats},
		{name: "too many between their tries", saved: 15, first: step{status: failed},
			during: func(l *lab, _ context.CancelFunc) { l.s.between.Add(20) }, status: failed, reason: reasonForwarded, second: secondNoRoom},
		{name: "the app retries by itself", saved: 15, first: step{status: failed}, repeat: true, status: failed, reason: reasonForwarded, second: secondAppRetries},
		{name: "switched off", saved: 15, first: step{status: failed}, change: func(c *config.Config) { c.SecondTry.On = false },
			status: failed, reason: reasonForwarded, second: secondOff},
		{name: "AEGIS crashes before it is sent", saved: 15, first: step{status: failed}, during: nil, status: 500, reason: reasonInternal, second: "crash"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var l *lab
				l = inLab(t, func(c *config.Config) {
					runCalls(20)(c)
					if tt.change != nil {
						tt.change(c)
					}
				}, func(_ int, name string) step {
					switch name {
					case "other":
						return step{hang: true}
					case "fails":
						return step{status: 500}
					}
					if tt.second == "crash" {
						l.s.target = nil // the next call crashes while it is being prepared
					}
					first := tt.first
					first.took = 10 * time.Millisecond
					return first
				})
				l.save(tt.saved)
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				if tt.during != nil {
					go tt.during(l, leave)
				}
				h := named(inRun("small"), "me")
				if tt.deadline != "" {
					h.Set(headerDeadline, tt.deadline)
				}
				want := tt.saved*100 + 10 + tt.others*10
				if tt.repeat {
					h.Set(headerRetryCount, "1")
					want = tt.saved*100 - 100 // the app's own repeat was sent and paid for
				}
				g := l.ask(ctx, h, goodBody)
				line := l.line("small")
				if tt.name == "stopping between the tries" && time.Since(l.begun) != time.Second {
					t.Errorf("answered after %v, want at once when AEGIS stops", time.Since(l.begun))
				}
				if tt.status != 0 && g.status != tt.status {
					t.Errorf("status %d, want %d", g.status, tt.status)
				}
				if line["reason"] != tt.reason || (line["second_try"] != tt.second && tt.second != "crash") || line["tries"] != 1.0 {
					t.Errorf("log: %v", line)
				}
				mine := 0
				for _, name := range l.called() {
					if name == "me" {
						mine++
					}
				}
				if mine != 1 {
					t.Errorf("sent %d times", mine)
				}
				if got := l.s.repeats.Level(); got != min(want, 2000) {
					t.Errorf("allowance %d, want %d", got, want)
				}
				if calls, _, held := runUsed(l.s, "small"); calls != 1 || held != 0 {
					t.Errorf("run guard: %d calls, %d tokens held; want 1 and 0", calls, held)
				}
				held := 0 // the other call that is still running keeps its reservation
				for _, name := range l.called() {
					if name == "other" {
						held = goodEstimate
					}
				}
				kept := 0
				if tt.first.drop {
					kept = goodEstimate // the first try may have done the work
				}
				if taken := 9500 - l.s.budget.Level(time.Now()); taken > held+kept || taken < held+kept-1 {
					t.Errorf("%d tokens taken, want %d", taken, held+kept)
				}
				if tt.second != secondNoRoom && l.s.between.Load() != 0 {
					t.Errorf("%d still counted between their tries", l.s.between.Load())
				}
				l.s.StopQueue()
				synctest.Wait()
			})
		})
	}
}

// A repeat that is refused was never sent, so it costs the run nothing.
func TestRefusedRepeatInARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, status(200))
		h := inRun("r")
		h.Set(headerRetryCount, "1")
		if g := l.ask(t.Context(), h, goodBody); g.reason != reasonRetryLimit {
			t.Errorf("got %+v", g)
		}
		if calls, tokens, held := runUsed(l.s, "r"); calls+tokens+held != 0 {
			t.Errorf("%d calls, %d tokens, %d held", calls, tokens, held)
		}
	})
}

// A final retry_limit would end a whole agent run, so an agent may come back.
// For chat and batch it is final.
func TestRetryLimitByPriority(t *testing.T) {
	final := func(c *config.Config) { c.RepeatLimit.AgentRetryAfter = 0 }
	for _, tt := range []struct {
		priority    config.Priority
		change      func(*config.Config)
		after, stop string // Retry-After and x-should-retry
	}{
		{config.Interactive, nil, "", "false"}, {config.Agent, nil, "5", ""}, {config.Batch, nil, "", "false"},
		{config.Agent, final, "", "false"},
	} {
		synctest.Test(t, func(t *testing.T) {
			l := inLab(t, tt.change, status(200))
			h := marked("1")
			h.Set(headerPriority, string(tt.priority))
			g := l.ask(t.Context(), h, goodBody)
			if g.status != 503 || g.reason != reasonRetryLimit || g.header.Get("Retry-After") != tt.after || g.header.Get(headerShouldRetry) != tt.stop || len(l.called()) != 0 {
				t.Errorf("%s: got %+v after %d calls", tt.priority, g, len(l.called()))
			}
		})
	}
}

// An agent is refused, comes back and gets through once the allowance has filled
// up. Being refused does not make its repeat free.
func TestAgentGetsThroughLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, status(200))
		ask := func(retry string) got {
			h := inRun("r")
			h.Set(headerRetryCount, retry)
			return l.ask(t.Context(), h, goodBody)
		}
		l.save(10) // all of it is kept for chat
		for _, retry := range []string{"1", "2", "3"} {
			if g := ask(retry); g.reason != reasonRetryLimit || len(l.called()) != 0 {
				t.Fatalf("retry %s: %+v after %d calls", retry, g, len(l.called()))
			}
			time.Sleep(5 * time.Second)
		}
		if !l.s.unsent.Empty() || l.s.repeats.Level() != 1000 {
			t.Errorf("a refused repeat was remembered as unsent, or cost something: %d left", l.s.repeats.Level())
		}
		l.save(1)
		if g := ask("4"); g.status != 200 || len(l.called()) != 1 {
			t.Errorf("got %+v after %d calls", g, len(l.called()))
		}
		if l.s.repeats.Level() != 1000 {
			t.Errorf("%d left, want 1000: it is a repeat and is paid for", l.s.repeats.Level())
		}
		if calls, _, held := runUsed(l.s, "r"); calls != 1 || held != 0 {
			t.Errorf("run guard: %d calls, %d tokens held; want 1 and 0", calls, held)
		}
	})
}

// An app's retry of something the provider never saw is not a repeat.
func TestRetryMemoryThroughTheProxy(t *testing.T) {
	const other = `{"messages":[{"role":"user","content":"other"}]}`
	fullLine := func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths.Interactive = 1, 0, 0
		c.SecondTry.On = false
	}
	run := func(name string, change func(*config.Config), test func(l *lab, ask func(retry, body string) string)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := inLab(t, func(c *config.Config) {
					fullLine(c)
					if change != nil {
						change(c)
					}
				}, func(_ int, name string) step {
					if name == "holds" {
						return step{status: 200, took: time.Second}
					}
					return step{status: 500}
				})
				test(l, func(retry, body string) string {
					g := l.ask(t.Context(), marked(retry), body)
					if g.reason == reasonRetryLimit && (g.header.Get(headerShouldRetry) != "false" || g.header.Get("Retry-After") != "" || g.status != 503) {
						t.Errorf("retry_limit must be final: %+v", g)
					}
					return fmt.Sprint(g.status, " ", g.reason)
				})
			})
		})
	}
	// hold makes the line full for a second.
	hold := func(l *lab) {
		go l.ask(l.Context(), named(http.Header{}, "holds"), other)
		synctest.Wait()
	}
	want := func(l *lab, when, got, want string) {
		l.Helper()
		if got != want {
			l.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	const full, limit, sent = "503 " + reasonQueueFull, "503 " + reasonRetryLimit, "500 "
	run("refused then retried, refused twice, sent then retried", nil, func(l *lab, ask func(string, string) string) {
		hold(l)
		want(l, "the line is full", ask("0", goodBody), full)
		want(l, "its retry is free, and refused again", ask("1", goodBody), full)
		time.Sleep(2 * time.Second)
		want(l, "the next one is free too", ask("2", goodBody), sent)
		if l.s.repeats.Level() != 20 { // this one and the one that held the place
			l.Errorf("allowance %d, want 20: it counts as an original", l.s.repeats.Level())
		}
		want(l, "now it was sent", ask("3", goodBody), limit)
		want(l, "a refused repeat is not remembered", ask("4", goodBody), limit)
	})
	run("two the same, one refused", nil, func(l *lab, ask func(string, string) string) {
		want(l, "the first is sent", ask("0", goodBody), sent)
		hold(l)
		want(l, "the second is refused", ask("0", goodBody), full)
		time.Sleep(2 * time.Second)
		want(l, "one retry is free", ask("1", goodBody), sent)
		want(l, "the other is not", ask("1", goodBody), limit)
	})
	run("left the line, then retried", func(c *config.Config) { c.QueueLengths.Interactive = 5 }, func(l *lab, ask func(string, string) string) {
		hold(l)
		ctx, leave := context.WithTimeout(l.Context(), 100*time.Millisecond)
		defer leave()
		l.ask(ctx, nil, goodBody)
		time.Sleep(2 * time.Second)
		want(l, "its retry is free", ask("1", goodBody), sent)
	})
	run("expired", nil, func(l *lab, ask func(string, string) string) {
		hold(l)
		want(l, "refused", ask("0", goodBody), full)
		time.Sleep(2 * time.Minute)
		want(l, "two minutes later", ask("1", goodBody), limit)
	})
	run("memory full", func(c *config.Config) { c.RepeatLimit.MostUnsent = 1 }, func(l *lab, ask func(string, string) string) {
		hold(l)
		ask("0", goodBody)
		ask("0", other)
		time.Sleep(2 * time.Second)
		want(l, "the oldest was dropped", ask("1", goodBody), limit)
		want(l, "the newest was not", ask("1", other), sent)
	})
	run("another tenant or body", nil, func(l *lab, ask func(string, string) string) {
		hold(l)
		ask("0", goodBody)
		time.Sleep(2 * time.Second)
		want(l, "another body", ask("1", other), limit)
		h := marked("1")
		h.Set(headerTenant, "someone")
		want(l, "another tenant", l.ask(l.Context(), h, goodBody).reason, reasonRetryLimit)
		want(l, "the same", ask("1", goodBody), sent)
	})
	run("which marks count", func(c *config.Config) { c.QueueLengths.Interactive = 5 }, func(l *lab, ask func(string, string) string) {
		for _, mark := range []string{"0", "", "x", "-1", "1.5"} {
			want(l, "marked "+mark, ask(mark, goodBody), sent)
		}
		want(l, "marked 1", ask("1", goodBody), limit)
	})
	run("switched off", func(c *config.Config) { c.RepeatLimit.On = false }, func(l *lab, ask func(string, string) string) {
		for range 5 {
			want(l, "every repeat goes", ask("1", goodBody), sent)
		}
	})
}

// AEGIS adds max_tokens to runs. The fingerprint must be that of the body as
// the app sent it, without a second copy in memory.
func TestFingerprintOfTheOriginalBody(t *testing.T) {
	f := newFingerprinter()
	for _, body := range []string{goodBody, ` { "max_tokens": null, "messages":["x"]}`, `{"messages":["x"],"max_completion_tokens":null}`, `{"max_tokens":7,"messages":["x"]}`} {
		change, added, err := limitEdit([]byte(body), config.FieldMaxTokens, 1024)
		if err != nil {
			t.Fatal(err)
		}
		changed := change.apply([]byte(body))
		if added == bytes.Equal(changed, []byte(body)) {
			t.Errorf("%s: added %v, but the body is %s", body, added, changed)
		}
		if f.hash("t", changed, change) != f.hash("t", []byte(body), edit{}) {
			t.Errorf("%s: the change is in the fingerprint", body)
		}
	}
	a := f.hash("ab", []byte("c"), edit{})
	if a == f.hash("a", []byte("bc"), edit{}) || a == newFingerprinter().hash("ab", []byte("c"), edit{}) {
		t.Error("the tenant's length or the secret is not part of the fingerprint")
	}
}

// Every way a test of the provider can end, and what the breaker does then.
func TestEveryEndingOfATest(t *testing.T) {
	const open, testing_, closer = "open", "testing", "one more closes it"
	for _, tt := range []struct {
		name     string
		test     step
		change   func(*config.Config)
		deadline string
		leave    time.Duration
		want     string
	}{
		{"answered", step{status: 200}, nil, "", 0, closer},
		{"400", step{status: 400}, nil, "", 0, closer},
		{"401", step{status: 401}, nil, "", 0, closer},
		{"429", step{status: 429, after: "1"}, nil, "", 0, testing_},
		{"500", step{status: 500}, nil, "", 0, open},
		{"503", step{status: 503}, nil, "", 0, open},
		{"dropped", step{drop: true}, nil, "", 0, open},
		{"provider timeout", step{hang: true}, func(c *config.Config) { c.ProviderTimeout = config.Duration(5 * time.Second) }, "", 0, open},
		{"provider timeout after the hand-over", step{hang: true}, func(c *config.Config) { c.ProviderTimeout = config.Duration(15 * time.Second) }, "", 0, open},
		{"the app's deadline", step{hang: true}, nil, "5000", 0, testing_},
		{"client left", step{hang: true}, nil, "", 5 * time.Second, testing_},
		{"client left, cancellation off", step{status: 200, took: 6 * time.Second}, func(c *config.Config) { c.CancelWhenClientLeaves = false }, "", 5 * time.Second, closer},
		{"answer too large", step{status: 200, body: strings.Repeat("x", 3<<20)}, nil, "", 0, testing_},
		{"AEGIS crashes", step{crash: true}, nil, "", 0, testing_},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := inLab(t, withBreaker(tt.change), func(call int, _ string) step {
					switch {
					case call <= 10:
						return step{status: 500}
					case call == 11:
						return tt.test
					}
					return step{status: 200}
				})
				for range 10 {
					l.ask(t.Context(), nil, goodBody)
				}
				if l.s.queue.BreakerClosed() {
					t.Fatal("ten failures did not open it")
				}
				time.Sleep(3 * time.Second)
				ctx, h := t.Context(), http.Header{}
				if tt.deadline != "" {
					h.Set(headerDeadline, tt.deadline)
				}
				if tt.leave > 0 {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tt.leave)
					defer stop()
				}
				l.ask(ctx, h, goodBody)
				if len(l.called()) != 11 {
					t.Fatalf("%d calls, want 11", len(l.called()))
				}
				time.Sleep(time.Second) // a pause after a 429 is over
				if n := l.s.atOnce.Load(); n != 0 {
					t.Errorf("%d still counted", n)
				}
				// The next request shows the state. It starts at once unless it is open.
				before := time.Now()
				g := l.ask(t.Context(), nil, goodBody)
				waited, closed := time.Since(before), l.s.queue.BreakerClosed()
				got := testing_
				switch {
				case waited > 0:
					got = open
				case closed:
					got = closer
				}
				if g.status != 200 || got != tt.want {
					t.Errorf("%d after %v, closed %v: that is %q, want %q", g.status, waited, closed, got, tt.want)
				}
			})
		})
	}
}

func TestCircuitOpenRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, withBreaker(nil), func(call int, _ string) step {
			if call <= 10 {
				return step{status: 500}
			}
			return step{status: 200}
		})
		for range 10 {
			l.ask(t.Context(), nil, goodBody)
		}
		waits := make(chan got, 1)
		go func() { waits <- l.ask(t.Context(), nil, goodBody) }() // has the seat for the next test
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		g := l.ask(t.Context(), nil, goodBody)
		if g.status != 503 || g.reason != reasonCircuitOpen || g.header.Get("Retry-After") != "6" || g.header.Get(headerShouldRetry) == "false" {
			t.Errorf("got %+v", g)
		}
		// A retry of something that was sent, with nothing saved up: the open
		// breaker is the reason that matters.
		l.s.repeats, _ = retry.NewAllowance(retry.AllowanceSettings{On: true, Percent: 10, Max: 1})
		l.s.unsent.Take(l.s.prints.hash("default", []byte(goodBody), edit{}))
		if g := l.ask(t.Context(), marked("1"), goodBody); g.reason != reasonCircuitOpen {
			t.Errorf("a repeat got %q", g.reason)
		}
		if g := <-waits; g.status != 200 {
			t.Errorf("the one that waited got %+v", g)
		}
		if line := logLines(t, l.logs); line[len(line)-2]["turn"] != string(scheduler.TurnTest) && line[len(line)-1]["turn"] != string(scheduler.TurnTest) {
			t.Errorf("log: %v", line[len(line)-2:])
		}
		text := l.logs.String()
		for _, want := range []string{`"event":"opened"`, `"failed":10,"results":10`, `"event":"test_started"`} {
			if !strings.Contains(text, want) {
				t.Errorf("the log has no %s", want)
			}
		}
	})
}

// Chance can add whole seconds to the Retry-After of circuit_open. It is off
// unless the setting is above 0, and then no random number is asked for.
func TestRetryAfterSpread(t *testing.T) {
	for _, tt := range []struct {
		spread time.Duration
		random float64
		want   string // 3 s open and 3 s for the tests, and the extra
	}{{0, 0.999, "6"}, {3 * time.Second, 0, "6"}, {3 * time.Second, 0.5, "8"}, {3 * time.Second, 0.999, "9"}} {
		synctest.Test(t, func(t *testing.T) {
			l := inLab(t, func(c *config.Config) {
				c.SecondTry.On, c.Breaker.On = false, true
				if tt.spread > 0 { // or else this tests the default
					c.Breaker.RetryAfterSpread = config.Duration(tt.spread)
				}
			}, func(int, string) step { return step{status: 500} })
			asked := 0
			l.s.random = func() float64 { asked++; return tt.random }
			for range 10 {
				l.ask(t.Context(), nil, goodBody)
			}
			ctx, leave := context.WithCancel(t.Context())
			gone := make(chan struct{})
			go func() { l.ask(ctx, nil, goodBody); close(gone) }() // has the seat for the next test
			synctest.Wait()
			asked = 0 // each failed call before asked for one too
			g := l.ask(t.Context(), nil, goodBody)
			if g.reason != reasonCircuitOpen || g.header.Get("Retry-After") != tt.want || (asked > 0) != (tt.spread > 0) {
				t.Errorf("%+v: %q, Retry-After %q, %d random numbers", tt, g.reason, g.header.Get("Retry-After"), asked)
			}
			leave()
			<-gone
		})
	}
}

// A 429 is about how often AEGIS asks, not about the provider's health.
func Test429DoesNotOpenTheBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, withBreaker(nil), status(429))
		for range 30 {
			l.ask(t.Context(), nil, goodBody)
		}
		if !l.s.queue.BreakerClosed() {
			t.Error("it is open")
		}
	})
}

// With everything switched off, AEGIS does what it did before.
func TestAllSwitchedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, func(c *config.Config) { c.SecondTry.On, c.RepeatLimit.On, c.Breaker.On = false, false, false }, status(500))
		for i := range 50 {
			if g := l.ask(t.Context(), marked(fmt.Sprint(i%3)), goodBody); g.status != 500 || len(l.called()) != i+1 {
				t.Fatalf("request %d: %+v after %d calls", i+1, g, len(l.called()))
			}
		}
		if time.Since(l.begun) != 0 || !l.s.unsent.Empty() {
			t.Error("something waited or was remembered")
		}
	})
}

// Requests between their two tries are in no line but count towards the safety
// stop. A full line must still be reported as such.
func TestFullLineIsNeverTheSafetyStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const saved = 5
		l := inLab(t, func(c *config.Config) {
			c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths = 1, 0, config.QueueLengths{Interactive: 1, Agent: 1, Batch: 1}
			c.RepeatLimit.MostSaved, c.RepeatLimit.KeptForChat = saved, 0
			c.Breaker.On = false
			c.MaxRequestsAtOnce = 3 + 1 + saved + 50 // the least that a settings file may say
		}, func(_ int, name string) step {
			if name == "fails" {
				return step{status: 500, after: "20"}
			}
			return step{hang: true}
		})
		l.save(saved)
		send := func(name string, p config.Priority) {
			go l.ask(t.Context(), http.Header{"X-Name": {name}, headerPriority: {string(p)}}, goodBody)
			synctest.Wait()
		}
		for range saved + 3 { // the last three find no room between the tries
			send("fails", config.Interactive)
		}
		if l.s.between.Load() != saved {
			t.Fatalf("%d between their tries, want %d", l.s.between.Load(), saved)
		}
		for _, p := range []config.Priority{config.Interactive, config.Interactive, config.Agent, config.Batch} {
			send("hangs", p)
		}
		letGo, stuck := make(chan struct{}), make(chan struct{}, 50)
		for range 49 { // as many as may be read at the same time as the next one
			go func() {
				r := httptest.NewRequest(http.MethodPost, chatPath, &stuckBody{strings.NewReader(goodBody), stuck, letGo})
				r.ContentLength = -1
				l.s.ServeHTTP(httptest.NewRecorder(), r)
			}()
		}
		synctest.Wait()
		if n := l.s.atOnce.Load(); n != 3+1+saved+49 {
			t.Fatalf("%d at once", n)
		}
		if g := l.ask(t.Context(), nil, goodBody); g.reason != reasonQueueFull {
			t.Errorf("a full line gave %q", g.reason)
		}
		l.s.StopQueue()
		close(letGo)
	})
}

// Between its tries a request keeps its body and the first answer.
func TestMemoryBetweenTheTries(t *testing.T) {
	const requests, calculated = 20, 3.75 // MiB
	large := `{"messages":["` + strings.Repeat("x", mib-17) + `"]}`
	failure := strings.Repeat("x", 2*mib)
	s, _ := newServer(t, "http://127.0.0.1:1", func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat = requests, 0
		c.Breaker.On = false
	})
	s.sender = failing{failure}
	for range 200 {
		s.repeats.Original().Sent()
	}
	before := heapInUse()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	for range requests {
		go func() {
			r := httptest.NewRequest(http.MethodPost, chatPath, io.NopCloser(strings.NewReader(large))).WithContext(ctx)
			r.ContentLength = int64(len(large))
			r.Header.Set("X-Large", strings.Repeat("h", 60_000))
			s.ServeHTTP(httptest.NewRecorder(), r)
		}()
	}
	waitFor(t, "all to be between their tries", func() bool { return s.between.Load() == requests })
	time.Sleep(200 * time.Millisecond)
	each := (heapInUse() - before) / requests / mib
	t.Logf("between the tries: calculated %.2f MiB, measured %.2f MiB each", calculated, each)
	if each > calculated {
		t.Error("more than calculated")
	}
	leave()
	waitFor(t, "all to end", handling(s, 0))
}

type failing struct{ body string }

func (f failing) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, r.Body)
	return &http.Response{StatusCode: 500, Header: http.Header{"Retry-After": {"20"}}, Body: io.NopCloser(strings.NewReader(f.body))}, nil
}

// Neither a body nor a fingerprint may reach the log.
func TestNoSecretsFromRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secret = `{"messages":["SECRET-PROMPT"]}`
		l := inLab(t, withBreaker(nil), func(int, string) step { return step{status: 500, body: "SECRET-ANSWER"} })
		l.save(2)
		for i := range 30 {
			l.ask(t.Context(), http.Header{"Authorization": {"Bearer SECRET-KEY"}, headerRetryCount: {fmt.Sprint(i % 3)}}, secret)
		}
		h := l.s.prints.hash("default", []byte(secret), edit{})
		if text := l.logs.String(); strings.Contains(text, "SECRET") || strings.Contains(text, fmt.Sprintf("%x", h[:4])) {
			t.Error("a secret was logged")
		}
	})
}

func BenchmarkHash1MiB(b *testing.B) {
	f, body := newFingerprinter(), bytes.Repeat([]byte("x"), mib)
	b.SetBytes(mib)
	for b.Loop() {
		f.hash("default", body, edit{})
	}
}

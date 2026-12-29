package proxy

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/metrics"
)

// look reads one of the pages without a network.
func look(s *Server, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = "127.0.0.1:8080"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func counters(t *testing.T, s *Server) map[string]float64 {
	t.Helper()
	list, err := metrics.Read(look(s, "/metrics").Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]float64{}
	for _, row := range list {
		rows[row.Name+"{"+row.Labels+"}"] = row.Value
	}
	return rows
}

// agree works out from the log what the counters must say, without using the
// code that counts, and compares every row. It returns the lines about requests.
func agree(t *testing.T, s *Server, logs *safeBuffer) []map[string]any {
	t.Helper()
	want := map[string]float64{}
	add := func(n float64, name string, labels ...string) {
		for i := 0; i < len(labels); i += 2 {
			labels[i] += `="` + labels[i+1] + `"`
			labels[i+1] = ""
		}
		labels = slices.DeleteFunc(labels, func(l string) bool { return l == "" })
		want["aegis_"+name+"{"+strings.Join(labels, ",")+"}"] += n
	}
	group := func(status float64, inside bool) string {
		if inside {
			return "error_in_200"
		}
		return fmt.Sprintf("%dxx", int(status)/100)
	}
	var lines []map[string]any
	for _, line := range logLines(t, logs) {
		if line["msg"] != "request" {
			continue
		}
		lines = append(lines, line)
		text := func(name string) string { return line[name].(string) }
		number := func(name string) float64 { return line[name].(float64) }
		is := func(name string) bool { return line[name].(bool) }
		reason, p := text("reason"), text("priority")
		if p == "" {
			p = "unknown"
		}
		add(1, "requests_total", "priority", p, "reason", reason)
		reply := group(number("status"), reason == reasonForwarded && is("error_in_200"))
		if number("status") == 0 {
			reply = "none"
		}
		add(1, "replies_total", "priority", p, "status", reply)
		if p == "unknown" {
			continue
		}
		tenant := text("tenant")
		if tenant == "default" {
			tenant = "(no name)"
		} else if _, inTenants := s.cfg.Tenants[tenant]; !inTenants &&
			!slices.ContainsFunc(s.cfg.RunRules, func(rule config.RunRule) bool { return rule.Tenant == tenant }) {
			tenant = "(other)"
		}
		outcome := map[string]string{reasonForwarded: "passed_on", reasonClientLeft: "client_left"}[reason]
		if outcome == "" {
			outcome = "refused"
		}
		add(1, "tenant_requests_total", "tenant", tenant, "outcome", outcome)
		if is("no_priority_label") {
			add(1, "unlabelled_requests_total", "tenant", tenant)
		}
		tries := number("tries")
		if tries > 0 || number("wait_ms") > 0 {
			add(1, "wait_seconds_count", "priority", p)
			add(number("wait_ms")/1000, "wait_seconds_sum", "priority", p)
		}
		if reason == reasonForwarded && reply == "2xx" && !is("reply_cut_off") {
			add(1, "answer_seconds_count", "priority", p)
			add(number("time_ms")/1000, "answer_seconds_sum", "priority", p)
		}
		if reason == reasonClientLeft {
			when := "before_sending"
			if tries > 0 {
				when = "after_sending"
			}
			add(1, "clients_left_total", "priority", p, "when", when)
		}
		if is("repeat") {
			add(1, "repeats_total", "priority", p)
		}
		if second := text("second_try"); second != "" {
			add(1, "second_tries_total", "outcome", second)
		}
		// The line shows the last call that was sent, and also the call before
		// it. If there was only one, both parts are about the same call, unless
		// AEGIS crashed while it prepared the second.
		type part struct {
			status, ms float64
			inside     bool
			failure    string
			kept       bool
		}
		last := part{number("provider_status"), number("provider_ms"), is("error_in_200"), text("connection_failure"),
			!slices.Contains([]string{settledUsed, settledReturned}, text("reservation"))}
		first := part{number("first_status"), number("first_provider_ms"), number("first_error_code_in_200") > 0, text("first_connection_failure"),
			number("first_status") == 0}
		var calls []part
		switch {
		case tries == 2:
			calls = []part{first, last}
		case tries == 1 && text("reservation") == settledNotSent:
			calls = []part{first}
		case tries == 1:
			calls = []part{last}
		}
		for _, c := range calls {
			result := group(c.status, c.inside)
			switch {
			case c.status == 0:
				result = "no_answer"
			case c.status == 429:
				result = "429"
			}
			add(1, "provider_calls_total", "priority", p, "result", result)
			if c.status > 0 {
				add(1, "provider_call_seconds_count", "priority", p)
				add(c.ms/1000, "provider_call_seconds_sum", "priority", p)
			}
			if c.failure != "" {
				add(1, "connection_failures_total", "kind", c.failure)
			}
			if c.kept {
				add(number("tokens_reserved"), "tokens_total", "priority", p, "kind", "kept")
			}
		}
		add(number("tokens_used"), "tokens_total", "priority", p, "kind", "reported")
	}
	got := counters(t, s)
	for key, n := range got {
		gauge := !strings.Contains(key, "_total{") && !strings.Contains(key, "_seconds_count{") && !strings.Contains(key, "_seconds_sum{")
		if strings.Contains(key, "_seconds_bucket{") || gauge {
			continue
		}
		if math.Abs(n-want[key]) > 1e-6 {
			t.Errorf("%s is %v, but the log says %v", key, n, want[key])
		}
		delete(want, key)
	}
	for key, n := range want {
		if n != 0 {
			t.Errorf("the log has %v of %s, which is not counted", n, key)
		}
	}
	return lines
}

// send is ask for any path.
func (l *lab) send(ctx context.Context, w http.ResponseWriter, path string, h http.Header, body string) {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	r.Header = h.Clone()
	if r.Header == nil {
		r.Header = http.Header{}
	}
	defer func() { _ = recover() }() // a crash in the middle of a reply is passed on to Go's server
	l.s.ServeHTTP(w, r)
}

func of(p config.Priority) http.Header {
	return http.Header{headerPriority: {string(p)}, headerTenant: {"reports"}}
}

// Every way a request can end: it is in the log once, and counted once.
func TestEveryEndingIsCountedOnce(t *testing.T) {
	onePlace := func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths = 1, 0, config.QueueLengths{Interactive: 1, Agent: 1, Batch: 1}
	}
	plain := func(l *lab, h http.Header, body string) { l.ask(l.Context(), h, body) }
	background := func(l *lab, ctx context.Context, h http.Header) {
		go l.ask(ctx, h, goodBody)
		synctest.Wait()
	}
	hang := func(int, string) step { return step{hang: true} }
	loop := `{"messages":[` + strings.Repeat(`{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":"{}"}}]},`, 5) + `{"role":"tool"}]}`
	seen := map[string]bool{}
	for _, tt := range []struct {
		name   string
		change func(*config.Config)
		play   func(int, string) step
		do     func(l *lab)
		want   []string // the reasons, in any order
	}{
		{"every kind of answer", nil, func(call int, _ string) step {
			return step{status: []int{200, 307, 400, 429, 500, 200, 200, 200}[call-1], took: 30 * time.Millisecond, body: map[int]string{
				6: `{"error":{"code":502}}`, 7: `{"error":"no code"}`, 8: `{"no":"usage"}`}[call]}
		}, func(l *lab) {
			for i := range 8 {
				plain(l, of([]config.Priority{config.Interactive, config.Agent, config.Batch}[i%3]), goodBody)
			}
		}, slices.Repeat([]string{reasonForwarded}, 8)},
		{"second tries", nil, func(call int, _ string) step {
			return []step{{status: 500}, {status: 200}, {drop: true}, {status: 200}, {status: 200, body: `{"error":{"code":429}}`}, {drop: true},
				{status: 503}, {status: 503}, {status: 500}, {crash: true}}[call-1]
		}, func(l *lab) {
			l.save(20)
			for range 5 {
				plain(l, nil, goodBody)
			}
		}, []string{reasonForwarded, reasonForwarded, reasonUnreachable, reasonForwarded, reasonInternal}},
		{"a crash between the tries", nil, func(int, string) step { return step{status: 500} }, func(l *lab) {
			l.save(5)
			l.play = func(int, string) step { l.s.target = nil; return step{status: 500, took: time.Second} }
			plain(l, nil, goodBody)
		}, []string{reasonInternal}},
		{"refused before anything is sent", func(c *config.Config) { c.MaxBodyBytes = 100_000 }, hang, func(l *lab) {
			plain(l, nil, `{}`)
			plain(l, nil, `{"messages":[1],"stream":true}`)
			plain(l, nil, `{"messages":["`+strings.Repeat("x", 100_000)+`"]}`)
			plain(l, nil, message(60_000))
			plain(l, nil, `{"messages":`+message(60_000)+`}`)
			plain(l, inRun("r"), loop)
			plain(l, http.Header{headerPriority: {"urgent"}}, goodBody)
			l.send(l.Context(), httptest.NewRecorder(), "/v1/models", nil, goodBody)
			plain(l, marked("1"), goodBody)
		}, []string{reasonBadRequest, reasonStreaming, reasonTooLarge, reasonBadRequest, reasonTokenLimit, reasonLoop, reasonBadRequest, reasonPath, reasonRetryLimit}},
		{"in the line", onePlace, hang, func(l *lab) {
			ctx, leave := context.WithCancel(l.Context())
			background(l, ctx, nil)
			background(l, ctx, of(config.Batch))
			plain(l, of(config.Batch), goodBody) // the line is full
			h := of(config.Agent)
			h.Set(headerDeadline, "70")
			plain(l, h, goodBody)
			background(l, l.Context(), of(config.Agent))
			time.Sleep(time.Second)
			l.s.StopQueue()
			synctest.Wait()
			leave()
		}, []string{reasonQueueFull, reasonDeadline, reasonStopping, reasonStopping, reasonClientLeft}},
		{"left in the line, and before it was sent again", onePlace, hang, func(l *lab) {
			ctx, leave := context.WithCancel(l.Context())
			background(l, l.Context(), nil)
			background(l, ctx, of(config.Batch))
			time.Sleep(time.Second)
			leave()
			time.Sleep(time.Minute) // the first one runs into its deadline
		}, []string{reasonClientLeft, reasonDeadline}},
		{"during the call", func(c *config.Config) { c.ProviderTimeout = config.Duration(time.Second); c.MaxAnswerBytes = 1000 }, func(call int, _ string) step {
			return []step{{hang: true}, {hang: true}, {hang: true}, {status: 200, body: strings.Repeat("x", 2000)}, {crash: true}, {hang: true}}[call-1]
		}, func(l *lab) {
			plain(l, nil, goodBody)
			plain(l, http.Header{headerDeadline: {"300"}}, goodBody)
			ctx, leave := context.WithTimeout(l.Context(), 200*time.Millisecond)
			defer leave()
			l.ask(ctx, nil, goodBody)
			plain(l, nil, goodBody)
			plain(l, nil, goodBody)
			calls, stop := context.WithCancel(context.Background())
			l.s.calls = calls // as when AEGIS cuts off what did not end in time
			background(l, l.Context(), nil)
			stop()
		}, []string{reasonTimeout, reasonDeadline, reasonClientLeft, reasonAnswerTooBig, reasonInternal, reasonStopping}},
		{"a client that left before it had sent everything", nil, hang, func(l *lab) {
			ctx, leave := context.WithCancel(l.Context())
			leave()
			l.ask(ctx, nil, goodBody)
		}, []string{reasonClientLeft}},
		{"agent runs", func(c *config.Config) { runCalls(1)(c); c.MaxRuns = 1 }, func(int, string) step { return step{status: 200, took: time.Second} }, func(l *lab) {
			ctx, leave := context.WithCancel(l.Context())
			defer leave()
			l.s.cfg.MaxCallsAtOnce = 7
			background(l, ctx, inRun("small"))
			plain(l, inRun("small"), goodBody)
			plain(l, inRun("another"), goodBody)
			time.Sleep(2 * time.Second)
		}, []string{reasonForwarded, reasonRunBudget, reasonTooManyRuns}},
		{"a run whose budget is reserved", func(c *config.Config) { onePlace(c); runCalls(1)(c) }, func(int, string) step { return step{status: 200, took: time.Second} }, func(l *lab) {
			background(l, l.Context(), nil)
			background(l, l.Context(), inRun("small"))
			plain(l, inRun("small"), goodBody)
			time.Sleep(3 * time.Second)
		}, []string{reasonForwarded, reasonForwarded, reasonRunReserved}},
		{"the breaker is open", withBreaker(nil), func(int, string) step { return step{status: 500} }, func(l *lab) {
			for range 10 {
				plain(l, nil, goodBody)
			}
			background(l, l.Context(), nil) // has the seat for the next test
			plain(l, nil, goodBody)
			time.Sleep(10 * time.Second)
		}, append(slices.Repeat([]string{reasonForwarded}, 11), reasonCircuitOpen)},
		{"the safety limit", nil, hang, func(l *lab) {
			l.s.cfg.MaxRequestsAtOnce = 0
			plain(l, nil, goodBody)
		}, []string{reasonSafety}},
		{"a crash in the middle of the reply", nil, status(200), func(l *lab) {
			l.send(l.Context(), halfWriter{httptest.NewRecorder()}, chatPath, nil, goodBody)
		}, []string{reasonInternal}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := inLab(t, tt.change, tt.play)
				tt.do(l)
				synctest.Wait()
				var got []string
				for _, line := range agree(t, l.s, l.logs) {
					got = append(got, line["reason"].(string))
					seen[line["reason"].(string)] = true
				}
				want := slices.Sorted(slices.Values(tt.want))
				if slices.Sort(got); !slices.Equal(got, want) {
					t.Errorf("ended with %v\nwant       %v", got, want)
				}
				if n := l.s.uncounted.Load(); n != 0 {
					t.Errorf("counting crashed %d times", n)
				}
			})
		})
	}
	for _, reason := range allReasons {
		if !seen[reason] {
			t.Errorf("no request ended with %s", reason)
		}
	}
}

var allReasons = []string{reasonForwarded, reasonClientLeft, reasonBadRequest, reasonStreaming, reasonPath, reasonTooLarge, reasonSafety,
	reasonUnreachable, reasonAnswerTooBig, reasonTimeout, reasonStopping, reasonQueueFull, reasonInternal, reasonDeadline, reasonTokenLimit,
	reasonLoop, reasonRunBudget, reasonRunReserved, reasonTooManyRuns, reasonCircuitOpen, reasonRetryLimit}

// The time of each call is logged on its own, without the wait between them.
func TestTimeOfEachCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, func(call int, _ string) step {
			return step{status: []int{500, 200}[call-1], took: []time.Duration{time.Second, 2 * time.Second}[call-1]}
		})
		l.save(1)
		l.ask(t.Context(), nil, goodBody)
		line := l.line("")
		if line["first_provider_ms"] != 1000.0 || line["provider_ms"] != 2000.0 || line["time_ms"] != 3250.0 {
			t.Errorf("%v and %v of %v ms", line["first_provider_ms"], line["provider_ms"], line["time_ms"])
		}
		rows := counters(t, l.s)
		if n, sum := rows[`aegis_provider_call_seconds_count{priority="interactive"}`], rows[`aegis_provider_call_seconds_sum{priority="interactive"}`]; n != 2 || sum != 3 {
			t.Errorf("%v calls took %v s", n, sum)
		}
	})
}

// Thousands of invented names change no row, and none of them can be read
// anywhere but in the log, which has always had tenants and run IDs.
func TestInventedNamesAndSecrets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, func(c *config.Config) { runCalls(3)(c); c.MaxRuns = 500 }, func(call int, _ string) step {
			switch call % 5 {
			case 0:
				return step{status: 500, body: "SECRET-ANSWER"}
			case 1:
				return step{status: 200, body: `{"error":"SECRET-ANSWER"}`}
			}
			return step{status: 200, body: `{"answer":"SECRET-ANSWER","usage":{"prompt_tokens":4,"completion_tokens":6}}`}
		})
		before := len(counters(t, l.s))
		const body = `{"messages":["SECRET-PROMPT"],"max_tokens":10}`
		for i := range 3000 {
			h := http.Header{"Authorization": {"Bearer SECRET-KEY"}, headerTenant: {fmt.Sprint("INVENTED-", i)}, headerRunID: {fmt.Sprint("RUN-", i)}}
			switch i % 10 {
			case 1:
				h.Set(headerTenant, "<img src=x onerror=alert(1)>"+fmt.Sprint(i))
			case 2:
				h.Set(headerPriority, "SECRET-KEY")
			case 3:
				h.Set(headerRunID, "SECRET-PROMPT "+fmt.Sprint(i))
			}
			l.ask(t.Context(), h, body)
			l.send(t.Context(), httptest.NewRecorder(), "/t/INVENTED/"+fmt.Sprint(i)+"?key=SECRET-KEY", nil, body)
		}
		if after := len(counters(t, l.s)); after != before {
			t.Errorf("%d rows, %d at the start", after, before)
		}
		if lines := agree(t, l.s, l.logs); len(lines) != 6000 {
			t.Errorf("%d lines for 6000 requests", len(lines))
		}
		all := look(l.s, "/metrics").Body.String() + look(l.s, "/status").Body.String() + look(l.s, "/status/data").Body.String()
		for _, word := range []string{"SECRET", "INVENTED", "RUN-", "onerror"} {
			if strings.Contains(all, word) {
				t.Errorf("%s can be read", word)
			}
		}
		if text := l.logs.String(); strings.Contains(text, "SECRET") || strings.Contains(text, "onerror") {
			t.Error("a secret was logged")
		}
	})
}

// Whatever goes wrong in the metrics, apps notice nothing: they get their
// answer, the only place and the tokens are given back, and the log is complete.
func TestMetricsNeverHarmARequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 }, func(call int, _ string) step {
			return step{status: 200, took: time.Second, crash: call == 5}
		})
		real := l.s.count
		l.s.count = func(metrics.Record) { panic("SECRET-CRASH in the metrics") }
		l.s.pages = metrics.NewPages(metrics.New(nil, time.Now), func() metrics.Now { panic("SECRET-CRASH in the page") })
		var all sync.WaitGroup
		for i := range 10 {
			all.Go(func() {
				time.Sleep(time.Duration(i) * time.Millisecond)
				want := 200
				if i == 4 {
					want = 500 // AEGIS itself crashes too
				}
				if g := l.ask(t.Context(), nil, goodBody); g.status != want {
					t.Errorf("request %d got %+v", i+1, g)
				}
				if w := look(l.s, "/metrics"); w.Code != 500 || strings.Contains(w.Body.String(), "SECRET") {
					t.Errorf("the page: %d %s", w.Code, w.Body)
				}
			})
		}
		all.Wait()
		if see := l.s.queue.Snapshot(); see.Running != [3]int{} || see.Waiting != [3]int{} || l.s.atOnce.Load() != 0 {
			t.Errorf("something is still held: %+v", see)
		}
		// Nine answers used 100 each. The crashed call keeps its reservation.
		if taken := 9500 - l.s.budget.Level(time.Now()); taken != 9*100+goodEstimate {
			t.Errorf("%d tokens taken, want %d", taken, 9*100+goodEstimate)
		}
		text := l.logs.String()
		if n := strings.Count(text, `"msg":"request"`); n != 10 || l.s.uncounted.Load() != 10 {
			t.Errorf("%d lines for 10 requests, %d not counted", n, l.s.uncounted.Load())
		}
		if strings.Count(text, `"msg":"counting failed"`) != 1 || strings.Contains(text, "SECRET") {
			t.Errorf("the log: %s", text)
		}
		// Afterwards the page says how many are missing.
		l.s.count = real
		l.s.pages = metrics.NewPages(metrics.New(nil, time.Now), l.s.moment)
		if n := counters(t, l.s)["aegis_not_counted_total{}"]; n != 10 {
			t.Errorf("the page says %v", n)
		}
	})
}

// The same busy minutes twice, once with somebody who reads all the time. Every
// line of the log must be the same.
func TestReadingChangesNoDecision(t *testing.T) {
	day := func(reading bool) (text string) {
		synctest.Test(t, func(t *testing.T) {
			chance := rand.New(rand.NewPCG(5, 5))
			l := inLab(t, withBreaker(func(c *config.Config) { runCalls(8)(c); c.TokensPerMinute, c.Breaker.MinResults = 120_000, 5 }), func(_ int, name string) step {
				// The answer depends on the request and not on the order of calls:
				// two that start at the same moment have no fixed order. No two
				// calls end at the same moment.
				var i int
				_, _ = fmt.Sscan(name, &i)
				took := time.Duration(600+i*37%900)*time.Millisecond + time.Duration(i)*time.Microsecond
				if i > 60 && i < 90 && i%3 > 0 {
					return step{status: 500, took: took}
				}
				if i%25 == 0 {
					return step{status: 429, after: "2", took: took}
				}
				return step{status: 200, took: took}
			})
			ctx, stop := context.WithCancel(t.Context())
			var reader sync.WaitGroup
			if reading {
				reader.Go(func() {
					for ctx.Err() == nil {
						look(l.s, "/metrics")
						look(l.s, "/status/data")
						time.Sleep(97*time.Millisecond + 13*time.Microsecond)
					}
				})
			}
			var all sync.WaitGroup
			for i := range 300 {
				time.Sleep(time.Duration(50+chance.IntN(500))*time.Millisecond + time.Duration(i)*time.Nanosecond)
				h := of([]config.Priority{config.Interactive, config.Interactive, config.Agent, config.Batch}[chance.IntN(4)])
				if h.Get(headerPriority) == "agent" {
					h = inRun(fmt.Sprint("small", i%6))
				}
				all.Go(func() { l.ask(t.Context(), named(h, fmt.Sprint(i)), goodBody) })
			}
			all.Wait()
			stop()
			reader.Wait()
			agree(t, l.s, l.logs)
			lines := strings.SplitAfter(l.logs.String(), "\n")
			slices.Sort(lines) // those of the same moment have no fixed order either
			text = strings.Join(lines, "")
		})
		return text
	}
	alone, watched := day(false), day(true)
	if again := day(false); again != alone {
		t.Fatal("two days without a reader differ, so this test shows nothing")
	}
	if alone != watched {
		a, b := strings.Split(alone, "\n"), strings.Split(watched, "\n")
		for i := range min(len(a), len(b)) {
			if a[i] != b[i] {
				t.Fatalf("line %d differs:\n%s\n%s", i+1, a[i], b[i])
			}
		}
		t.Fatal("one log is longer")
	}
	for _, word := range []string{reasonCircuitOpen, reasonRunBudget, `"event":"opened"`, `"second_try":"sent"`, `"provider_status":429`} {
		if !strings.Contains(alone, word) {
			t.Errorf("nothing with %s happened, so this proves too little", word)
		}
	}
}

// Real connections and goroutines, for the race check on GitHub.
func TestManyAtOnceWhileThePageIsRead(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
		w.WriteHeader([]int{200, 200, 200, 429, 500}[rand.IntN(5)])
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":4,"completion_tokens":6}}`)
	})
	a := start(t, p.URL, withBreaker(func(c *config.Config) { c.PauseWithoutRetryAfter = config.Duration(time.Millisecond) }))
	stop := make(chan struct{})
	var readers, apps sync.WaitGroup
	for _, path := range []string{"/metrics", "/status", "/status/data"} {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := client.Get(a.url + path)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Errorf("%s: %d", path, res.StatusCode)
				}
			}
		})
	}
	const each = 25
	for i := range 40 {
		apps.Go(func() {
			for range each {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(1+rand.IntN(200))*time.Millisecond)
				_, _, _ = post(ctx, a.url+chatPath, goodBody, http.Header{headerPriority: {[]string{"interactive", "agent", "batch"}[i%3]}, headerDeadline: {"3000"}})
				cancel()
			}
		})
	}
	apps.Wait()
	waitFor(t, "the last request", handling(a.server, 0))
	close(stop)
	readers.Wait()
	var before string // a line is written just after its request stops being handled
	waitFor(t, "the last line", func() bool {
		now := a.logs.String()
		same := now == before
		before = now
		time.Sleep(20 * time.Millisecond)
		return same
	})
	lines := agree(t, a.server, a.logs)
	if len(lines) == 0 || len(lines) > 40*each {
		t.Errorf("%d lines", len(lines))
	}
}

// closing is a pipeListener that ends when the server closes it.
type closing struct{ pipeListener }

func (l closing) Close() error { close(l.conns); return nil }

// Readers that do nothing: one never takes its answer, one never sends the body
// it announced. Both are cut off, apps are not held up, and AEGIS can stop.
func TestStuckReader(t *testing.T) {
	for name, request := range map[string]string{
		"never reads": "GET /metrics HTTP/1.1\r\nHost: localhost\r\n\r\n",
		"never sends": "GET /status HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000\r\n\r\n",
	} {
		synctest.Test(t, func(t *testing.T) {
			l := inLab(t, nil, status(200))
			conns := closing{pipeListener{make(chan net.Conn, 10)}}
			srv := &http.Server{Handler: l.s}
			go func() { _ = srv.Serve(conns) }()
			for range 6 { // more than may read at once
				reader, inside := net.Pipe()
				defer reader.Close()
				conns.conns <- inside
				go func() { _, _ = io.WriteString(reader, request) }()
			}
			synctest.Wait()
			begun := time.Now()
			if g := l.ask(t.Context(), nil, goodBody); g.status != 200 || time.Since(begun) != 0 {
				t.Errorf("%s: an app got %+v after %v", name, g, time.Since(begun))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // what cmd/aegis allows
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				t.Errorf("%s: AEGIS could not stop: %v", name, err)
			}
			if took := time.Since(begun); took > 3*time.Second {
				t.Errorf("%s: stopping took %v", name, took)
			}
			if w := look(l.s, "/metrics"); w.Code != 200 {
				t.Errorf("%s: afterwards %d", name, w.Code)
			}
		})
	}
}

// The pages are no app traffic: not in the log, not in the counters, and not
// under the safety limit. Every other path gives 404 as before.
func TestPagesAreNoTraffic(t *testing.T) {
	a := start(t, "http://127.0.0.1:1", nil)
	a.server.cfg.MaxRequestsAtOnce = 0 // so every request of an app is one too many
	get := func(method, path, host string) *http.Response {
		r, err := http.NewRequestWithContext(t.Context(), method, a.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			r.Host = host
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	for _, path := range []string{"/metrics", "/status", "/status/data"} {
		for _, tt := range []struct {
			method, host string
			want         int
		}{{"GET", "", 200}, {"POST", "", 405}, {"GET", "evil.example", 403}} {
			res := get(tt.method, path, tt.host)
			if res.StatusCode != tt.want || res.Header.Get("Access-Control-Allow-Origin") != "" ||
				!strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Errorf("%s %s for %q: %d %v", tt.method, path, tt.host, res.StatusCode, res.Header)
			}
		}
	}
	if a.logs.String() != "" || counters(t, a.server)["aegis_requests_total{priority=\"unknown\",reason=\"unsupported_path\"}"] != 0 {
		t.Errorf("the pages are in the log or the counters: %s", a.logs)
	}
	for _, path := range []string{"/", "/status/", "/metrics/x", "/statusx", "/status/data/"} {
		if res := get("GET", path, ""); res.StatusCode != 404 || res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	if n := len(agree(t, a.server, a.logs)); n != 5 {
		t.Errorf("%d lines, want 5", n)
	}
}

func TestTenantsWithoutRow(t *testing.T) {
	cfg := config.Default()
	cfg.Tenants = map[string]config.Tenant{}
	for i := range 55 {
		cfg.Tenants[fmt.Sprint("t", i)] = config.Tenant{Priority: config.Batch}
	}
	cfg.RunRules = []config.RunRule{{Tenant: "t1"}, {Tenant: "bots"}, {Tenant: "bots", StartsWith: "x"}}
	if n := TenantsWithoutRow(cfg); n != 6 {
		t.Errorf("%d, want 6", n)
	}
	if n := TenantsWithoutRow(config.Default()); n != 0 {
		t.Errorf("%d, want 0", n)
	}
}

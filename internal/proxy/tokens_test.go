package proxy

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/scheduler"
)

// freeRequest and neverSent take a place and give it back unused.
var (
	freeRequest = scheduler.Request{Class: scheduler.Interactive}
	neverSent   = scheduler.Result{NotSent: true}
)

// message makes a list of messages that is exactly n bytes long.
func message(n int) string { return `["` + strings.Repeat("x", n-4) + `"]` }

func TestEstimate(t *testing.T) {
	const bad = -1
	tests := []struct {
		name, fields string // added to 1,200 bytes of messages, which are 300 tokens
		want         int
	}{
		{"nothing set", ``, 300 + 1024},
		{"max_tokens", `,"max_tokens":200`, 500},
		{"max_completion_tokens", `,"max_completion_tokens":200`, 500},
		{"both: the larger counts", `,"max_tokens":200,"max_completion_tokens":700`, 1000},
		{"both, the other way", `,"max_tokens":700,"max_completion_tokens":200`, 1000},
		{"three answers", `,"max_tokens":200,"n":3`, 900},
		{"three answers without a limit", `,"n":3`, 300 + 3*1024},
		{"null means not set", `,"max_tokens":null,"max_completion_tokens":null,"n":null`, 1324},
		{"one null", `,"max_tokens":null,"max_completion_tokens":100`, 400},
		{"tools, functions and response_format", `,"max_tokens":100,"tools":` + message(400) + `,"functions":` + message(200) + `,"response_format":` + message(4000), 400 + 100 + 50 + 1000},
		{"null tools", `,"max_tokens":100,"tools":null,"response_format":null`, 400},
		{"rounded up", `,"max_tokens":100,"tools":[1,2]`, 300 + 100 + 2},
		{"100.0 and 1e2", `,"max_tokens":100.0,"n":1e0`, 400},
		{"huge limit", `,"max_tokens":9223372036854775807`, mostTokens},
		{"huge limit times huge n", `,"max_tokens":4294967296,"n":4294967296`, mostTokens},
		{"larger than any number", `,"max_tokens":1e999,"n":1e999`, mostTokens},
		{"30 digits", `,"max_tokens":` + strings.Repeat("9", 30), mostTokens},
		{"zero", `,"max_tokens":0`, bad},
		{"below zero", `,"max_completion_tokens":-5`, bad},
		{"far below zero", `,"max_tokens":-1e999`, bad},
		{"a fraction", `,"max_tokens":1.5`, bad},
		{"text", `,"max_tokens":"100"`, bad},
		{"n is zero", `,"n":0`, bad},
		{"n is a list", `,"n":[1]`, bad},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := estimate([]byte(`{"messages":`+message(1200)+tt.fields+`}`), 1024)
			if tt.want == bad {
				if err == nil || strings.Contains(err.Error(), "100") {
					t.Errorf("got %d, %v", got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %d, %v; want %d", got, err, tt.want)
			}
		})
	}
}

func TestSettlement(t *testing.T) {
	ok := func(body string) *answer { return &answer{status: 200, header: http.Header{}, body: []byte(body)} }
	refused := func(status int) *answer {
		return &answer{status: status, header: http.Header{}, body: []byte(`{"usage":{"total_tokens":7}}`)}
	}
	packed := ok(`{"usage":{"total_tokens":7}}`)
	packed.header.Set("Content-Encoding", "gzip")
	plain := ok(`{"usage":{"total_tokens":7}}`)
	plain.header.Set("Content-Encoding", "Identity")
	tests := []struct {
		name string
		got  *answer
		sent bool
		how  string
		used int
	}{
		{"never sent", nil, false, settledNotSent, 0},
		{"no answer", nil, true, settledKept, 0},
		{"usage", ok(`{"usage":{"prompt_tokens":790,"completion_tokens":250,"total_tokens":1040}}`), true, settledUsed, 1040},
		{"no total", ok(`{"usage":{"prompt_tokens":790,"completion_tokens":250}}`), true, settledUsed, 1040},
		{"total alone", ok(`{"usage":{"total_tokens":1040}}`), true, settledUsed, 1040},
		{"a total above the sum", ok(`{"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":50}}`), true, settledUsed, 50},
		{"a sum above the total", ok(`{"usage":{"prompt_tokens":30,"completion_tokens":20,"total_tokens":3}}`), true, settledUsed, 50},
		{"absurd", ok(`{"usage":{"total_tokens":1e300}}`), true, settledUsed, mostTokens},
		{"missing", ok(`{"choices":[]}`), true, settledNoUsage, 0},
		{"null", ok(`{"usage":null}`), true, settledNoUsage, 0},
		{"zero", ok(`{"usage":{"total_tokens":0}}`), true, settledNoUsage, 0},
		{"below zero", ok(`{"usage":{"prompt_tokens":-5,"completion_tokens":250}}`), true, settledNoUsage, 0},
		{"text", ok(`{"usage":{"total_tokens":"many"}}`), true, settledNoUsage, 0},
		{"another shape", ok(`{"usage":[1]}`), true, settledNoUsage, 0},
		{"not JSON", ok(`hello`), true, settledNoUsage, 0},
		{"compressed", packed, true, settledUnreadable, 0},
		{"marked as not compressed", plain, true, settledUsed, 7},
		{"302", refused(302), true, settledReturned, 0},
		{"400", refused(400), true, settledReturned, 0},
		{"429", refused(429), true, settledReturned, 0},
		{"500", refused(500), true, settledReturned, 0},
	}
	for _, tt := range tests {
		if how, used := settlement(tt.got, tt.sent); how != tt.how || used != tt.used {
			t.Errorf("%s: %s %d, want %s %d", tt.name, how, used, tt.how, tt.used)
		}
	}
}

func TestPauseAfter429(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	date := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	for _, tt := range []struct {
		name, after, date string
		want              time.Duration
	}{
		{"missing", "", "", time.Second},
		{"seconds", "7", "", 7 * time.Second},
		{"a fraction", "1.5", "", 1500 * time.Millisecond},
		{"zero", "0", "", time.Second},
		{"below zero", "-3", "", time.Second},
		{"not readable", "soon", "", time.Second},
		{"not a number", "NaN", "", time.Second},
		{"very long", "86400", "", time.Minute},
		{"without end", "1e999", "", time.Minute},
		{"a date", date(9 * time.Second), "", 9 * time.Second},
		{"a date by the provider's clock", date(9 * time.Second), date(-20 * time.Second), 29 * time.Second},
		{"a date that is past", date(-time.Minute), "", time.Second},
		{"a date that is now", date(0), "", time.Second},
		{"a date next year", date(9000 * time.Hour), "", time.Minute},
	} {
		h := http.Header{"Retry-After": {tt.after}, "Date": {tt.date}}
		if got := pause(h, now, config.Default()); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// withBudget switches the default budget on again. No tokens come in during
// the test, so the level shows exactly what was settled.
func withBudget(change func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) {
		c.TokensPerMinute = 1
		if change != nil {
			change(c)
		}
	}
}

func (a setup) level() int { return a.server.budget.Level(time.Now()) }

// goodBody has 32 bytes of messages, 8 tokens, and sets no limit.
const goodEstimate = 8 + 1024

// Each way a call can end, through the real proxy.
func TestEveryEndingIsSettled(t *testing.T) {
	const usage = `{"usage":{"prompt_tokens":40,"completion_tokens":60,"total_tokens":100}}`
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	hang := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}
	drop := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for _, tt := range []struct {
		name     string
		provider http.HandlerFunc
		change   func(*config.Config)
		deadline string
		leave    bool
		status   int
		reason   string
		settled  string
		taken    int
	}{
		{"answered", reply(200, usage), nil, "", false, 200, reasonForwarded, settledUsed, 100},
		{"answered without usage", reply(200, `{}`), nil, "", false, 200, reasonForwarded, settledNoUsage, goodEstimate},
		{"400", reply(400, usage), nil, "", false, 400, reasonForwarded, settledReturned, 0},
		{"429", reply(429, `{}`), nil, "", false, 429, reasonForwarded, settledReturned, 0},
		{"500", reply(500, `{}`), nil, "", false, 500, reasonForwarded, settledReturned, 0},
		{"dropped", drop, nil, "", false, 502, reasonUnreachable, settledKept, goodEstimate},
		{"too large", reply(200, strings.Repeat("x", 200)), func(c *config.Config) { c.MaxAnswerBytes = 100 }, "", false, 502, reasonAnswerTooBig, settledKept, goodEstimate},
		{"provider timeout", hang, func(c *config.Config) { c.ProviderTimeout = config.Duration(50 * time.Millisecond) }, "", false, 504, reasonTimeout, settledKept, goodEstimate},
		{"deadline", hang, nil, "50", false, 504, reasonDeadline, settledKept, goodEstimate},
		{"deadline, cancellation off", hang, func(c *config.Config) { c.CancelWhenClientLeaves = false }, "50", false, 504, reasonDeadline, settledKept, goodEstimate},
		{"client left", hang, nil, "", true, 0, reasonClientLeft, settledKept, goodEstimate},
		{"client left, cancellation off, ended by the deadline", hang, func(c *config.Config) { c.CancelWhenClientLeaves = false }, "200", true, 0, reasonClientLeft, settledKept, goodEstimate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := provider(t, tt.provider)
			a := start(t, p.URL, withBudget(tt.change))
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			if tt.leave {
				time.AfterFunc(80*time.Millisecond, leave)
			}
			h := http.Header{}
			if tt.deadline != "" {
				h.Set(headerDeadline, tt.deadline)
			}
			res, _, err := post(ctx, a.url+chatPath, goodBody, h)
			if tt.leave != (err != nil) || (err == nil && res.StatusCode != tt.status) {
				t.Errorf("got %v, %v", res, err)
			}
			if tt.reason == reasonDeadline && (res.Header.Get(headerShouldRetry) != "false" || res.Header.Get("Retry-After") != "") {
				t.Errorf("headers %v", res.Header)
			}
			waitFor(t, "the log line", func() bool { return len(logLines(t, a.logs)) == 1 })
			line := logLines(t, a.logs)[0]
			if line["reason"] != tt.reason || line["reservation"] != tt.settled || line["tokens_reserved"].(float64) != goodEstimate {
				t.Errorf("log: %v", line)
			}
			if got := 9500 - a.level(); got != tt.taken {
				t.Errorf("%d tokens taken, want %d", got, tt.taken)
			}
		})
	}
}

// A crash before the call was sent returns the reservation, one after keeps it.
func TestCrashAndTheReservation(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprint("sent ", sent), func(t *testing.T) {
			s, logs := newServer(t, "http://127.0.0.1:1", withBudget(nil))
			want, settled := 0, settledNotSent
			if sent {
				s.sender = crashOnSend{}
				want, settled = goodEstimate, settledKept
			} else {
				s.target = nil // crashes while the call is being prepared
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(goodBody)))
			line := logLines(t, logs)[0]
			if w.Code != 500 || line["reason"] != reasonInternal || line["reservation"] != settled {
				t.Errorf("status %d, log %v", w.Code, line)
			}
			if got := 9500 - s.budget.Level(time.Now()); got != want {
				t.Errorf("%d tokens taken, want %d", got, want)
			}
		})
	}
}

type crashOnSend struct{}

func (crashOnSend) RoundTrip(*http.Request) (*http.Response, error) { panic("test") }

// Exactly at the limit and one token over, for each priority.
func TestRequestsThatNeverFit(t *testing.T) {
	var arrived atomic.Int64
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived.Add(1)
		_, _ = io.WriteString(w, `{"usage":{"total_tokens":1}}`)
	})
	for _, tt := range []struct {
		priority config.Priority
		limit    int
	}{{config.Interactive, 9500}, {config.Agent, 5500}, {config.Batch, 5500}} {
		for over := range 2 {
			a := start(t, p.URL, withBudget(func(c *config.Config) { c.OverdueAfter = config.Duration(20 * time.Millisecond) }))
			before := arrived.Load()
			body := fmt.Sprintf(`{"messages":%s,"max_tokens":%d}`, message(8000), tt.limit-2000+over)
			res, text, err := post(t.Context(), a.url+chatPath, body, http.Header{headerPriority: {string(tt.priority)}})
			if err != nil {
				t.Fatal(err)
			}
			if over == 0 {
				if res.StatusCode != 200 {
					t.Errorf("%s, exactly %d: %d %s", tt.priority, tt.limit, res.StatusCode, text)
				}
				continue
			}
			if res.StatusCode != 413 || !strings.Contains(text, `"exceeds_token_limit"`) || res.Header.Get(headerShouldRetry) != "false" ||
				!strings.Contains(text, fmt.Sprint(tt.limit+1)) || !strings.Contains(text, fmt.Sprint(tt.limit)) || arrived.Load() != before {
				t.Errorf("%s, one over: %d %s", tt.priority, res.StatusCode, text)
			}
		}
	}
	a := start(t, p.URL, withBudget(nil))
	res, text, err := post(t.Context(), a.url+chatPath, `{"messages":["x"],"max_tokens":9223372036854775807,"n":9223372036854775807}`, nil)
	if err != nil || res.StatusCode != 413 {
		t.Errorf("a huge limit times a huge n: %v %s", err, text)
	}
}

// A deadline that passes in line ends the wait, and the call is never sent.
func TestDeadlineWhileWaiting(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, withBudget(func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 }))
	running := ask(t.Context(), a.url, "running", config.Interactive)
	<-p.arrived
	begun := time.Now()
	res, text, err := post(t.Context(), a.url+chatPath, goodBody, http.Header{headerDeadline: {"100"}})
	if err != nil || res.StatusCode != 504 || !strings.Contains(text, `"deadline"`) || res.Header.Get(headerShouldRetry) != "false" {
		t.Fatalf("%v %s", err, text)
	}
	if took := time.Since(begun); took < 95*time.Millisecond || took > 2*time.Second {
		t.Errorf("after %v", took)
	}
	close(p.finish)
	<-running
	if len(p.arrived) != 0 {
		t.Error("it reached the provider")
	}
}

// Reading the body counts: the clock starts when AEGIS begins with a request.
func TestDeadlineWhileReading(t *testing.T) {
	a := start(t, "http://127.0.0.1:1", withBudget(nil))
	slow, write := io.Pipe()
	defer write.Close()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.url+chatPath, slow)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(headerDeadline, "100")
	go func() { _, _ = io.WriteString(write, `{"messages":`) }()
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if text, _ := io.ReadAll(res.Body); res.StatusCode != 504 || !strings.Contains(string(text), `"deadline"`) {
		t.Errorf("got %d %s", res.StatusCode, text)
	}
}

// The time for reading is part of the deadline, not added to it.
func TestReadingCountsTowardsTheDeadline(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, withBudget(nil))
	slow, write := io.Pipe()
	go func() {
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(write, goodBody)
		_ = write.Close()
	}()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.url+chatPath, slow)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(headerDeadline, "600")
	begun := time.Now()
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if took := time.Since(begun); res.StatusCode != 504 || took < 590*time.Millisecond || took > 950*time.Millisecond {
		t.Errorf("got %d after %v", res.StatusCode, took)
	}
}

// Only a client that leaves a healthy call gives its class an early turn.
func TestEndingWithoutClient(t *testing.T) {
	status := func(code int) *answer { return &answer{status: code} }
	for _, tt := range []struct {
		name string
		got  *answer
		call string
		late bool
		want scheduler.Ending
	}{
		{"cancelled", nil, "cancelled", false, scheduler.ClientLeft},
		{"cancelled at the deadline", nil, "cancelled", true, scheduler.ClientLeftAndFailed},
		{"ended by the deadline", nil, "deadline", true, scheduler.ClientLeftAndFailed},
		{"answered", status(200), "finished", false, scheduler.ClientLeft},
		{"answered at the deadline", status(200), "finished", true, scheduler.ClientLeftAndFailed},
		{"429", status(429), "finished", false, scheduler.ClientLeftAndFailed},
		{"500", status(500), "finished", false, scheduler.ClientLeftAndFailed},
		{"provider timeout", nil, "timed_out", false, scheduler.ClientLeftAndFailed},
	} {
		if got := endingWithoutClient(tt.got, tt.call, tt.late); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// After a provider 429 nothing starts until its Retry-After has passed.
func TestPauseThroughTheProxy(t *testing.T) {
	var mu sync.Mutex // guards the times, which the fake provider writes
	var times []time.Time
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "0.3")
			w.WriteHeader(429)
		}
	})
	a := start(t, p.URL, withBudget(nil))
	if res, _, err := post(t.Context(), a.url+chatPath, goodBody, nil); err != nil || res.StatusCode != 429 || res.Header.Get("Retry-After") != "0.3" {
		t.Fatalf("the app must get the provider's own answer: %v %v", res, err)
	}
	if got := <-ask(t.Context(), a.url, "next", config.Interactive); got.status != 200 {
		t.Errorf("got %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := times[1].Sub(times[0]); gap < 295*time.Millisecond {
		t.Errorf("the next call came after %v", gap)
	}
	for _, line := range logLines(t, a.logs) {
		if line["status"] == 200.0 && line["wait_for_pause_ms"].(float64) < 250 {
			t.Errorf("log: %v", line)
		}
	}
}

// The provider is asked not to compress. If it does, the app still gets the
// answer as it is.
func TestCompressedAnswers(t *testing.T) {
	asked := make(chan string, 1)
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked <- strings.Join(r.Header.Values("Accept-Encoding"), ",")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, "packed")
	})
	a := start(t, p.URL, withBudget(nil))
	res, text, err := post(t.Context(), a.url+chatPath, goodBody, http.Header{"Accept-Encoding": {"gzip, br"}})
	if err != nil || text != "packed" || res.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("%v %q %v", err, text, res)
	}
	if got := <-asked; got != "identity" {
		t.Errorf("the provider was asked for %q", got)
	}
	waitFor(t, "the log line", func() bool { return len(logLines(t, a.logs)) == 1 })
	if line := logLines(t, a.logs)[0]; line["reservation"] != settledUnreadable || line["level"] != "WARN" || 9500-a.level() != goodEstimate {
		t.Errorf("log: %v", line)
	}
}

// Many requests at once with the budget on: answers, errors, 429s, cancelled
// calls and deadlines. At the end every place is free, and the tank holds
// exactly what the settlements left.
func TestManyRequestsWithBudget(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprint("cancellation ", cancel), func(t *testing.T) {
			p := provider(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				random := rand.New(rand.NewPCG(uint64(len(r.Header.Get("X-Name"))), uint64(r.ContentLength)))
				select {
				case <-time.After(time.Duration(random.IntN(20)) * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				switch r.Header.Get("X-Name")[:1] {
				case "e":
					w.WriteHeader(500)
				case "l":
					w.Header().Set("Retry-After", "0.01")
					w.WriteHeader(429)
				case "n":
					_, _ = io.WriteString(w, `{}`)
				default:
					fmt.Fprintf(w, `{"usage":{"total_tokens":%d}}`, 1+random.IntN(3000))
				}
			})
			const stock = 100_000_000
			a := start(t, p.URL, withBudget(func(c *config.Config) {
				c.TokenStock, c.CancelWhenClientLeaves = stock, cancel
				c.OverdueAfter = config.Duration(20 * time.Millisecond)
			}))
			var all sync.WaitGroup
			var sent atomic.Int64
			for i := range 30 {
				all.Go(func() {
					random := rand.New(rand.NewPCG(uint64(i), 3))
					for range 25 {
						ctx, leave := context.WithCancel(t.Context())
						if random.IntN(4) == 0 {
							ctx, leave = context.WithTimeout(t.Context(), time.Duration(random.IntN(60))*time.Millisecond)
						}
						h := http.Header{"X-Name": {string("aaaaennl"[random.IntN(8)]) + strings.Repeat("x", random.IntN(50))},
							headerPriority: {[]string{"interactive", "agent", "batch"}[random.IntN(3)]}, headerTenant: {fmt.Sprint("t", random.IntN(4))}}
						if random.IntN(4) == 0 {
							h.Set(headerDeadline, fmt.Sprint(1+random.IntN(60)))
						}
						_, _, _ = post(ctx, a.url+chatPath, goodBody, h)
						sent.Add(1)
						leave()
					}
				})
			}
			all.Wait()
			waitFor(t, "everything to end", handling(a.server, 0))
			left, kinds := stock*95/100, map[string]int{}
			waitFor(t, "every place to be free", func() bool {
				ctx, stop := context.WithTimeout(t.Context(), time.Second)
				defer stop()
				var tickets []func()
				for range 7 { // all seven places can be taken at the same time
					ticket, _, err := a.server.queue.Admit(ctx, freeRequest)
					if err != nil {
						return false
					}
					tickets = append(tickets, func() { ticket.Finish(neverSent) })
				}
				for _, free := range tickets {
					free()
				}
				return true
			})
			for _, line := range logLines(t, a.logs) {
				how, _ := line["reservation"].(string)
				kinds[how+" "+line["reason"].(string)]++
				switch how {
				case settledUsed:
					left -= int(line["tokens_used"].(float64))
				case settledKept, settledNoUsage:
					left -= int(line["tokens_reserved"].(float64))
				}
			}
			t.Logf("%d requests: %v", sent.Load(), kinds)
			if got := a.level(); got != left {
				t.Errorf("the tank holds %d, the settlements leave %d", got, left)
			}
			for _, must := range []string{"used forwarded", "returned forwarded", "no_usage forwarded", "kept client_left", "kept deadline", " deadline"} {
				if must == "kept client_left" && !cancel {
					continue // the call goes on and is answered
				}
				if kinds[must] == 0 {
					t.Errorf("no request ended as %q", must)
				}
			}
		})
	}
}

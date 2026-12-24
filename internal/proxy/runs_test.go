package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/runguard"
)

func inRun(id string) http.Header {
	return http.Header{headerTenant: {"bots"}, headerPriority: {"agent"}, headerRunID: {id}}
}

func runCalls(n int) func(*config.Config) {
	return func(c *config.Config) {
		c.RunRules = []config.RunRule{{Tenant: "bots", StartsWith: "small", RunBudget: config.RunBudget{MaxCalls: n}}}
	}
}

// runUsed is what the guard has counted for a run. It asks for more tokens than
// any budget has, so the question itself never takes a place.
func runUsed(s *Server, id string) (calls, tokens, held int) {
	_, state, _ := s.runs.Reserve("bots", id, runguard.Need{Answer: mostTokens})
	return state.Calls, state.Tokens, state.Held
}

func reasonIn(text string) string {
	var in struct{ Reason string }
	_ = json.Unmarshal([]byte(text), &in)
	return in.Reason
}

func TestThirtyOfMany(t *testing.T) {
	var arrived atomic.Int64
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived.Add(1)
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":8,"completion_tokens":2}}`)
	})
	a := start(t, p.URL, runCalls(30))
	begin, ready := make(chan struct{}), sync.WaitGroup{}
	var all sync.WaitGroup
	var mu sync.Mutex
	got := map[string]int{}
	for range 100 {
		ready.Add(1)
		all.Go(func() {
			ready.Done()
			<-begin // so that all start at the same moment
			res, text, err := post(t.Context(), a.url+chatPath, goodBody, inRun("small-1"))
			if err != nil {
				t.Error(err)
				return
			}
			reason := reasonIn(text)
			retry, after := res.Header.Get(headerShouldRetry), res.Header.Get("Retry-After")
			if (reason == reasonRunBudget && (retry != "false" || after != "")) || (reason == reasonRunReserved && (retry != "" || after == "")) {
				t.Errorf("%s: headers %v", reason, res.Header)
			}
			mu.Lock()
			got[fmt.Sprint(res.StatusCode, " ", reason)]++
			mu.Unlock()
		})
	}
	ready.Wait()
	close(begin)
	all.Wait()
	t.Logf("%d reached the provider: %v", arrived.Load(), got)
	if arrived.Load() != 30 || got["200 "] != 30 || got["429 "+reasonRunBudget]+got["429 "+reasonRunReserved] != 70 {
		t.Errorf("%d reached the provider: %v", arrived.Load(), got)
	}
	if res, text := mustPost(t, a.url+chatPath, goodBody, inRun("small-1")); res.StatusCode != 429 || reasonIn(text) != reasonRunBudget {
		t.Errorf("call 31: %d %s", res.StatusCode, text)
	}
	if res, _ := mustPost(t, a.url+chatPath, goodBody, inRun("large-1")); res.StatusCode != 200 {
		t.Error("another run was refused")
	}
}

// The three moments of the last calls, with real requests.
func TestLastCallsThroughTheProxy(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) {
		runCalls(2)(c)
		c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0
	})
	call := func(ctx context.Context) chan string {
		done := make(chan string, 1)
		go func() {
			_, text, err := post(ctx, a.url+chatPath, goodBody, inRun("small"))
			if err != nil {
				text = `{"reason":"left"}`
			}
			done <- reasonIn(text)
		}()
		return done
	}
	first := call(t.Context())
	<-p.arrived
	ctx, leave := context.WithCancel(t.Context())
	second := call(ctx)
	waitFor(t, "the second to wait", handling(a.server, 2))
	waitFor(t, "its place in the budget", func() bool { calls, _, _ := runUsed(a.server, "small"); return calls >= 2 })
	if got := <-call(t.Context()); got != reasonRunReserved {
		t.Errorf("while one waits: %s", got)
	}
	leave()
	<-second
	waitFor(t, "the second to end", handling(a.server, 1))
	third := call(t.Context())
	waitFor(t, "the third to wait", handling(a.server, 2))
	p.finish <- struct{}{}
	<-p.arrived // all are sent now
	if got := <-call(t.Context()); got != reasonRunBudget {
		t.Errorf("all are sent: %s", got)
	}
	close(p.finish)
	if a, b := <-first, <-third; a+b != "" {
		t.Errorf("answers %q %q", a, b)
	}
}

// Each way a request can end, as the run guard sees it.
func TestEveryEndingInARun(t *testing.T) {
	const kept = goodEstimate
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
	const usage = `{"usage":{"prompt_tokens":40,"completion_tokens":60}}`
	many := `{"messages":["` + strings.Repeat("x", 30_000) + `"]}`
	loop := `{"messages":[` + strings.Repeat(`{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":"{}"}}]},`, 5) + `{"role":"tool"}]}`
	for _, tt := range []struct {
		name          string
		provider      http.HandlerFunc
		change        func(*config.Config)
		body          string
		deadline      string
		leave         bool
		reason        string
		calls, tokens int
	}{
		{"answered", reply(200, usage), nil, goodBody, "", false, reasonForwarded, 1, 100},
		{"without usage", reply(200, `{}`), nil, goodBody, "", false, reasonForwarded, 1, kept},
		{"400 from the provider", reply(400, usage), nil, goodBody, "", false, reasonForwarded, 1, 0},
		{"429 from the provider", reply(429, `{}`), nil, goodBody, "", false, reasonForwarded, 1, 0},
		{"500 from the provider", reply(500, `{}`), nil, goodBody, "", false, reasonForwarded, 1, 0},
		{"dropped", drop, nil, goodBody, "", false, reasonUnreachable, 1, kept},
		{"answer too large", reply(200, strings.Repeat("x", 200)), func(c *config.Config) { c.MaxAnswerBytes = 100 }, goodBody, "", false, reasonAnswerTooBig, 1, kept},
		{"provider timeout", hang, func(c *config.Config) { c.ProviderTimeout = config.Duration(50 * time.Millisecond) }, goodBody, "", false, reasonTimeout, 1, kept},
		{"deadline during the call", hang, nil, goodBody, "50", false, reasonDeadline, 1, kept},
		{"client left during the call", hang, nil, goodBody, "", true, reasonClientLeft, 1, kept},
		{"needs too many tokens", hang, nil, many, "", false, reasonTokenLimit, 0, 0},
		{"not valid", hang, nil, `{}`, "", false, reasonBadRequest, 0, 0},
		{"body too large", hang, func(c *config.Config) { c.MaxBodyBytes = 10 }, goodBody, "", false, reasonTooLarge, 0, 0},
		{"loop", hang, nil, loop, "", false, reasonLoop, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := provider(t, tt.provider)
			a := start(t, p.URL, withBudget(tt.change))
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			if tt.leave {
				time.AfterFunc(80*time.Millisecond, leave)
			}
			h := inRun("r")
			if tt.deadline != "" {
				h.Set(headerDeadline, tt.deadline)
			}
			_, _, _ = post(ctx, a.url+chatPath, tt.body, h)
			waitFor(t, "the log line", func() bool { return len(logLines(t, a.logs)) == 1 })
			if line := logLines(t, a.logs)[0]; line["reason"] != tt.reason {
				t.Errorf("log: %v", line)
			}
			if calls, tokens, held := runUsed(a.server, "r"); calls != tt.calls || tokens != tt.tokens || held != 0 {
				t.Errorf("%d calls, %d tokens, %d held; want %d and %d", calls, tokens, held, tt.calls, tt.tokens)
			}
		})
	}
}

// Requests that end in the line were never sent, so they cost nothing.
func TestEndingsInTheLine(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths.Agent = 1, 0, 1
	})
	running := ask(t.Context(), a.url, "running", config.Interactive)
	<-p.arrived
	reason := func(ctx context.Context, deadline string) string {
		h := inRun("r")
		if deadline != "" {
			h.Set(headerDeadline, deadline)
		}
		_, text, err := post(ctx, a.url+chatPath, goodBody, h)
		if err != nil {
			return "left"
		}
		return reasonIn(text)
	}
	nothing := func(when string) {
		t.Helper()
		if calls, tokens, held := runUsed(a.server, "r"); calls+tokens+held != 0 {
			t.Errorf("%s: %d calls, %d tokens, %d held", when, calls, tokens, held)
		}
	}
	if got := reason(t.Context(), "50"); got != reasonDeadline {
		t.Error(got)
	}
	nothing("deadline")
	ctx, leave := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer leave()
	if got := reason(ctx, ""); got != "left" {
		t.Error(got)
	}
	waitFor(t, "the client to be gone", handling(a.server, 1))
	nothing("client left")
	waiting := make(chan string, 1)
	go func() { waiting <- reason(t.Context(), "") }()
	waitFor(t, "one to wait", func() bool { calls, _, _ := runUsed(a.server, "r"); return calls == 1 })
	time.Sleep(100 * time.Millisecond) // from the budget into the line
	if got := reason(t.Context(), ""); got != reasonQueueFull {
		t.Error(got)
	}
	if calls, _, _ := runUsed(a.server, "r"); calls != 1 {
		t.Errorf("a full line: %d calls", calls)
	}
	a.server.StopQueue()
	if got := <-waiting; got != reasonStopping {
		t.Error(got)
	}
	nothing("stopping")
	close(p.finish)
	<-running
}

func TestCrashInARun(t *testing.T) {
	for _, sent := range []bool{false, true} {
		s, _ := newServer(t, "http://127.0.0.1:1", nil)
		wantCalls, wantTokens := 0, 0
		if sent {
			s.sender = crashOnSend{}
			wantCalls, wantTokens = 1, goodEstimate
		} else {
			s.target = nil // crashes while the call is being prepared
		}
		r := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(goodBody))
		r.Header = inRun("r")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if calls, tokens, held := runUsed(s, "r"); w.Code != 500 || calls != wantCalls || tokens != wantTokens || held != 0 {
			t.Errorf("sent %v: status %d, %d calls, %d tokens, %d held", sent, w.Code, calls, tokens, held)
		}
	}
}

func TestTooManyRunsThroughTheProxy(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	a := start(t, p.URL, func(c *config.Config) { c.MaxRuns = 1 })
	mustPost(t, a.url+chatPath, goodBody, inRun("one"))
	res, text := mustPost(t, a.url+chatPath, goodBody, inRun("two"))
	if res.StatusCode != 503 || reasonIn(text) != reasonTooManyRuns || res.Header.Get("Retry-After") != "60" {
		t.Errorf("%d %s %v", res.StatusCode, text, res.Header)
	}
	if res, _ := mustPost(t, a.url+chatPath, goodBody, nil); res.StatusCode != 200 {
		t.Error("a request outside a run was refused")
	}
}

func TestWithLimit(t *testing.T) {
	const m = `"messages":[1]`
	for _, tt := range []struct{ name, body, field, want string }{
		{"missing", `{` + m + `}`, "max_tokens", `{"max_tokens":1024,` + m + `}`},
		{"missing, the other field", `{` + m + `}`, "max_completion_tokens", `{"max_completion_tokens":1024,` + m + `}`},
		{"spacing", " \r\n{\t\"a\" : 1.0e2 ,\n " + m + " \n} \n", "max_tokens", " \r\n{\"max_tokens\":1024,\t\"a\" : 1.0e2 ,\n " + m + " \n} \n"},
		{"duplicate names", `{"a":1,` + m + `,"a":2,"messages":[2]}`, "max_tokens", `{"max_tokens":1024,"a":1,` + m + `,"a":2,"messages":[2]}`},
		{"broken characters", "{\"a\":\"\xff\"," + m + "}", "max_tokens", "{\"max_tokens\":1024,\"a\":\"\xff\"," + m + "}"},
		{"null", `{"max_tokens" : null , ` + m + `}`, "max_tokens", `{"max_tokens" : 1024 , ` + m + `}`},
		{"null at the end", `{` + m + `,"max_tokens":null}`, "max_tokens", `{` + m + `,"max_tokens":1024}`},
		{"the other one is null", `{"max_completion_tokens":null,` + m + `}`, "max_tokens", `{"max_completion_tokens":1024,` + m + `}`},
		{"both are null", `{"max_completion_tokens":null,"max_tokens":null}`, "max_tokens", `{"max_completion_tokens":null,"max_tokens":1024}`},
		{"an escaped name", `{"max\u005ftokens":null}`, "max_tokens", `{"max\u005ftokens":1024}`},
		{"another null inside", `{"a":{"max_tokens":null},` + m + `}`, "max_tokens", `{"max_tokens":1024,"a":{"max_tokens":null},` + m + `}`},
		{"a similar name", `{"Max_Tokens":5}`, "max_tokens", `{"max_tokens":1024,"Max_Tokens":5}`},
		{"set", `{"max_tokens":7}`, "max_tokens", ""},
		{"the other one is set", `{"max_completion_tokens":7}`, "max_tokens", ""},
		{"null and the other one is set", `{"max_tokens":null,"max_completion_tokens":7}`, "max_tokens", ""},
		{"set twice", `{"max_tokens":null,"max_tokens":7}`, "max_tokens", ""},
	} {
		got, added, err := withLimit([]byte(tt.body), tt.field, 1024)
		want := tt.want
		if want == "" {
			want = tt.body
		}
		if err != nil || string(got) != want || added != (tt.want != "") {
			t.Errorf("%s: %q, %v, %v", tt.name, got, added, err)
		}
	}
	for _, body := range []string{``, `[]`, `{"a"`, `null`} {
		if got, added, err := withLimit([]byte(body), "max_tokens", 1024); err == nil || added || string(got) != body {
			t.Errorf("%q: %q %v %v", body, got, added, err)
		}
	}
}

func TestLimitOnlyInARun(t *testing.T) {
	type seen struct {
		body   string
		length int64
	}
	got := make(chan seen, 1)
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got <- seen{string(data), r.ContentLength}
		_, _ = io.WriteString(w, `{}`)
	})
	a := start(t, p.URL, withBudget(nil))
	for _, tt := range []struct {
		name, body, want, header string
		run                      bool
		reserved                 int
	}{
		{"in a run", goodBody, `{"max_tokens":1024,` + goodBody[1:], "1024", true, goodEstimate},
		{"not in a run", goodBody, goodBody, "", false, goodEstimate},
		{"its own limit", `{"messages":[1],"max_tokens":5}`, `{"messages":[1],"max_tokens":5}`, "", true, 6},
		{"three answers", `{"messages":[1],"n":3}`, `{"max_tokens":1024,"messages":[1],"n":3}`, "1024", true, 1 + 3*1024},
		{"a similar name", `{"messages":[1],"Max_Tokens":5}`, `{"max_tokens":1024,"messages":[1],"Max_Tokens":5}`, "1024", true, 1 + 1024},
	} {
		before := len(logLines(t, a.logs))
		var h http.Header
		if tt.run {
			h = inRun("r")
		}
		res, _ := mustPost(t, a.url+chatPath, tt.body, h)
		sent := <-got
		if sent.body != tt.want || sent.length != int64(len(tt.want)) || res.Header.Get(headerAddedLimit) != tt.header {
			t.Errorf("%s: sent %+v, header %q", tt.name, sent, res.Header.Get(headerAddedLimit))
		}
		waitFor(t, "the log line", func() bool { return len(logLines(t, a.logs)) > before })
		if line := logLines(t, a.logs)[before]; line["tokens_reserved"].(float64) != float64(tt.reserved) {
			t.Errorf("%s: %v", tt.name, line)
		}
	}
}

// Bodies that the JSON reader of the loop check would refuse by default.
func TestLoopCheckIsNotStricter(t *testing.T) {
	const call = `{"role":"assistant","tool_calls":[{"id":"%d","function":{"name":"grep","arguments":"{\"SECRETARG\":1}"}}]},`
	talk := func(calls int) string {
		text := ""
		for i := range calls {
			text += fmt.Sprintf(call, i)
		}
		return `"messages":[{"role":"user","content":"SECRET"},` + text + `{"role":"tool","content":"x"}]`
	}
	var arrived atomic.Int64
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		arrived.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{}`)
	})
	a := start(t, p.URL, nil)
	for name, frame := range map[string]string{
		"plain":           `{%s}`,
		"duplicate names": `{"a":1,%s,"a":{"b":1,"b":2}}`,
		"invalid UTF-8":   "{\"a\":\"\xff\xfe\",%s}",
		"lone surrogate":  `{"a":"\ud800",%s}`,
	} {
		for _, run := range []http.Header{nil, inRun(strings.ReplaceAll(name, " ", "-"))} {
			for calls, want := range map[int]int{4: 200, 5: 429} {
				body := strings.Replace(frame, "%s", talk(calls), 1)
				sameVerdict(t, []byte(body))
				before := arrived.Load()
				res, text := mustPost(t, a.url+chatPath, body, run)
				if res.StatusCode != want || (want == 429) != (reasonIn(text) == reasonLoop) || arrived.Load()-before != int64((429-want)/229) {
					t.Errorf("%s, %d calls: %d %s", name, calls, res.StatusCode, text)
				}
				if want == 429 && (res.Header.Get(headerShouldRetry) != "false" || res.Header.Get("Retry-After") != "") {
					t.Errorf("headers %v", res.Header)
				}
			}
		}
	}
	if text := a.logs.String(); strings.Contains(text, "SECRET") || strings.Contains(text, "grep") || strings.Contains(text, `"body_not_understood":true`) {
		t.Error("the log shows the conversation, or a body was not understood")
	}
}

// If the check cannot read a body, the request goes on and the log says so.
func TestUnreadableForTheLoopCheck(t *testing.T) {
	s, _ := newServer(t, "http://127.0.0.1:1", nil)
	var res result
	if no := s.guardRun([]byte(`{"messages":[`), &res); no != nil || !res.unread {
		t.Errorf("%v, unread %v", no, res.unread)
	}
	// Every body that is accepted can be read by both.
	for _, body := range bodies {
		if checkBody([]byte(body)) != nil {
			continue
		}
		if _, err := runguard.Identical([]byte(body), 5, true); err != nil {
			t.Errorf("%q: %v", body, err)
		}
		if _, _, err := withLimit([]byte(body), "max_tokens", 1024); err != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestInputTheProviderCounted(t *testing.T) {
	for body, want := range map[string]int{
		`{"usage":{"prompt_tokens":40,"completion_tokens":60}}`:   40,
		`{"usage":{"total_tokens":100}}`:                          0,
		`{"usage":{"prompt_tokens":null,"total_tokens":100}}`:     0,
		`{"usage":{"prompt_tokens":0,"total_tokens":100}}`:        0,
		`{"usage":{"prompt_tokens":"many","total_tokens":100}}`:   0,
		`{"usage":{"prompt_tokens":-4,"completion_tokens":100}}`:  0,
		`{"usage":{"prompt_tokens":1.5,"completion_tokens":100}}`: 0,
	} {
		if _, got, _ := usageParts([]byte(body)); got != want {
			t.Errorf("%s: %d", body, got)
		}
	}
}

// The raised estimate is for the run budget. The 413 check and the token tank
// keep the plain one.
func TestRaisedEstimateStaysInTheRun(t *testing.T) {
	const plain = 1000 + 100
	body := `{"messages":` + message(4000) + `,"max_tokens":100}`
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":6000,"completion_tokens":10}}`)
	})
	a := start(t, p.URL, withBudget(func(c *config.Config) { c.TokenStock = 1_000_000 }))
	for i, want := range []float64{plain, 6100} {
		if res, text := mustPost(t, a.url+chatPath, body, inRun("r")); res.StatusCode != 200 {
			t.Fatal(text)
		}
		waitFor(t, "the log line", func() bool { return len(logLines(t, a.logs)) == i+1 })
		line := logLines(t, a.logs)[i]
		if line["run_tokens_reserved"].(float64) != want || line["tokens_reserved"].(float64) != plain {
			t.Errorf("call %d: %v", i+1, line)
		}
	}
}

// With another call open, a raised estimate that does not fit is refused for now
// and not for good. The agent is told when to try again.
func TestRaisedEstimateAndAnOpenCall(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) { c.RunBudget.MaxTokens = 9000 })
	v, _, err := a.server.runs.Reserve("bots", "r", runguard.Need{Input: 1000, Answer: 100})
	if err != nil {
		t.Fatal(err)
	}
	v.Sent()
	v.Settle(runguard.Ending{Known: true, Used: 6050, Input: 6000}) // 2,950 are left
	body := `{"messages":` + message(4000) + `,"max_tokens":100}`   // plain 1,100 and raised 6,100
	first := make(chan int, 1)
	go func() {
		res, _, err := post(t.Context(), a.url+chatPath, body, inRun("r"))
		if err != nil {
			first <- 0
			return
		}
		first <- res.StatusCode
	}()
	<-p.arrived // alone, so it may go
	res, text := mustPost(t, a.url+chatPath, body, inRun("r"))
	if res.StatusCode != 429 || reasonIn(text) != reasonRunReserved || res.Header.Get("Retry-After") == "" || res.Header.Get(headerShouldRetry) != "" {
		t.Errorf("%d %s %v", res.StatusCode, text, res.Header)
	}
	close(p.finish)
	if got := <-first; got != 200 {
		t.Errorf("the first call: %d", got)
	}
}

// How long the new checks take for one request. Run it with -bench.
func BenchmarkRunChecks(b *testing.B) {
	for _, turns := range []int{1, 28, 5000} {
		text := ""
		for i := range turns {
			text += fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"c%d","function":{"name":"grep","arguments":"{\"q\":%d}"}}]},{"role":"tool","content":"%s"},`, i, i, strings.Repeat("x", 90))
		}
		body := []byte(`{"messages":[` + text + `{"role":"tool"}]}`)
		b.Run(fmt.Sprintf("%d turns, %d KiB", turns, len(body)>>10), func(b *testing.B) {
			for b.Loop() {
				_, _ = runguard.Identical(body, 5, true)
				_, _, _ = withLimit(body, "max_tokens", 1024)
			}
		})
	}
}

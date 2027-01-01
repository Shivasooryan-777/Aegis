package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Both halves must send the same requests, or the table would compare two
// different things.
func TestBothHalvesSendTheSame(t *testing.T) {
	if a, b := chatPlan(40*time.Second), chatPlan(40*time.Second); !reflect.DeepEqual(a, b) || len(a) < 50 || len(a) > 110 {
		t.Errorf("the chat plans differ or have an odd size: %d and %d", len(a), len(b))
	}
	if !reflect.DeepEqual(batchItem(3, 7), batchItem(3, 7)) || reflect.DeepEqual(batchItem(3, 7).body, batchItem(4, 7).body) {
		t.Error("batch items must be repeatable and differ between workers")
	}
	if !reflect.DeepEqual(agentTurn(4, 1), agentTurn(4, 1)) {
		t.Error("agent turns must be repeatable")
	}
}

// The size in tokens is what AEGIS and the provider work out from the bytes.
func TestUserMessageHasTheRightSize(t *testing.T) {
	for _, tokens := range []int{200, 300, 880} {
		all := body(1, userMessage(tokens))
		start, end := bytes.IndexByte(all, '['), bytes.LastIndexByte(all, ']')
		if got := end - start + 1; got != 4*tokens {
			t.Errorf("%d tokens: the messages have %d bytes, want %d", tokens, got, 4*tokens)
		}
	}
}

// The agent's 6th request is the earliest one that holds 5 identical calls.
func TestAgentKinds(t *testing.T) {
	for turn, want := range map[int]string{1: kindAgent, 5: kindAgent, 6: kindAgentLate, 9: kindAgentLate} {
		q := agentTurn(turn, 1)
		if calls := bytes.Count(q.body, []byte(`"name":"search"`)); q.kind != want || calls != turn-1 {
			t.Errorf("turn %d: kind %s with %d calls, want %s with %d", turn, q.kind, calls, want, turn-1)
		}
	}
}

func TestWithin(t *testing.T) {
	for _, c := range []struct {
		share   float64
		seconds []float64
		want    string
	}{
		{0.5, nil, "no answer"},
		{0.95, []float64{2}, "2.0 s"},
		{0.5, []float64{4, 1, 3, 2}, "2.0 s"},
		{0.95, []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, "10.0 s"},
	} {
		if got := within(c.share, c.seconds); got != c.want {
			t.Errorf("within(%v, %v) = %q, want %q", c.share, c.seconds, got, c.want)
		}
	}
}

// Rows in which AEGIS does worse must stay in the table.
func TestTable(t *testing.T) {
	var out strings.Builder
	printTable(&out,
		numbers{chatPlanned: 3, chatSeconds: []float64{5, 6}, batchDone: 30, lateAgent: 8, atProvider: 500},
		numbers{chatPlanned: 3, chatSeconds: []float64{1, 2, 3}, batchDone: 20, atProvider: 100})
	var rows []string
	for line := range strings.Lines(out.String()) {
		rows = append(rows, strings.Join(strings.Fields(line), " "))
	}
	for _, want := range []string{
		"Chat: half of the answers came within 5.0 s 2.0 s",
		"Chat: 95% of the answers came within (p95) 6.0 s 3.0 s",
		"Chat: users without an answer 1 of 3 0 of 3",
		"Stuck agent: calls after 5 identical ones 8 0",
		"Batch job: items finished 30 20",
		"Calls that reached the provider 500 100",
	} {
		if !strings.Contains(strings.Join(rows, "\n"), want) {
			t.Errorf("the row %q is missing in:\n%s", want, out.String())
		}
	}
	if !strings.Contains(out.String(), "a demo, not a measurement") {
		t.Error("the table must say that it is a demo")
	}
}

func newLoad(o options, send func(context.Context, request, int) reply) *load {
	return &load{o: o, send: send, stop: func(error) {}}
}

func TestRetries(t *testing.T) {
	later, final := reply{status: 429, retryAfter: 7 * time.Second}, reply{status: 429, final: true}
	for name, c := range map[string]struct {
		replies         []reply
		answered, final bool
		tries           int
		waited          time.Duration
	}{
		"answered at once":      {[]reply{{status: 200}}, true, false, 1, 0},
		"answered in the end":   {[]reply{later, {status: 500}, {status: 200}}, true, false, 3, 8 * time.Second},
		"given up after 2 more": {[]reply{{}, {}, {}}, false, false, 3, 1500 * time.Millisecond},
		"told not to try again": {[]reply{final}, false, true, 1, 0},
		"a mistake in the call": {[]reply{{status: 400}}, false, true, 1, 0},
	} {
		// Inside synctest.Test time is not real: when everything waits, the clock
		// jumps ahead. So a test about waiting takes no time.
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tries := 0
				l := newLoad(options{limit: 10}, func(_ context.Context, _ request, retry int) reply {
					if retry != tries {
						t.Errorf("retry %d is numbered %d", tries, retry)
					}
					tries++
					return c.replies[retry]
				})
				began := time.Now()
				answered, final := l.ask(t.Context(), request{})
				if answered != c.answered || final != c.final || tries != c.tries || time.Since(began) != c.waited {
					t.Errorf("answered %v, final %v, %d tries, waited %v; want %v, %v, %d, %v",
						answered, final, tries, time.Since(began), c.answered, c.final, c.tries, c.waited)
				}
			})
		})
	}
}

// The limit stops the whole half, and no request is sent after it.
func TestLimitOfRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		sent := 0
		l := newLoad(options{send: 10 * time.Second, chatEnd: 10 * time.Second, limit: 25}, func(context.Context, request, int) reply {
			mu.Lock()
			defer mu.Unlock()
			sent++
			return reply{status: 200}
		})
		if err := l.run(t.Context()); !errors.Is(err, errLimit) {
			t.Errorf("the error is %v, want %v", err, errLimit)
		}
		if sent != 25 {
			t.Errorf("%d requests were sent, want 25", sent)
		}
	})
}

// At most 33 requests are open at once: 12 chat, 20 batch and 1 agent.
func TestConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		open, most := 0, 0
		l := newLoad(options{send: 12 * time.Second, chatEnd: 12 * time.Second, limit: 1000}, func(ctx context.Context, _ request, _ int) reply {
			mu.Lock()
			open++
			most = max(most, open)
			mu.Unlock()
			<-ctx.Done() // nobody is ever answered, so everything piles up
			mu.Lock()
			open--
			mu.Unlock()
			return reply{}
		})
		if err := l.run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if most != 33 || open != 0 {
			t.Errorf("%d requests were open at once and %d at the end, want 33 and 0", most, open)
		}
	})
}

func TestSenderHeadersAndAnswer(t *testing.T) {
	seen := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.Header().Set("Retry-After", "7")
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	got := httpSender(&http.Transport{}, server.URL)(t.Context(), agentTurn(2, 1), 1)
	if want := (reply{status: 429, retryAfter: 7 * time.Second, final: true}); got != want {
		t.Errorf("the reply is %+v, want %+v", got, want)
	}
	h := <-seen
	for name, want := range map[string]string{"X-Aegis-Priority": "agent", "X-Aegis-Run-Id": "demo-run", "X-Stainless-Retry-Count": "1", "X-Mock-Kind": kindAgent} {
		if h.Get(name) != want {
			t.Errorf("%s is %q, want %q", name, h.Get(name), want)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// testOptions runs the demo with the real programs on two free ports.
func testOptions(t *testing.T, send, longest time.Duration) options {
	t.Helper()
	t.Chdir("../..") // the project's folder
	return options{aegisPort: freePort(t), providerPort: freePort(t), folder: t.TempDir(), send: send, chatEnd: send + 3*time.Second, longest: longest, limit: 200}
}

// checkGone fails if one of the two programs still answers.
func checkGone(t *testing.T, o options) {
	t.Helper()
	for name, port := range map[string]int{"AEGIS": o.aegisPort, "the provider": o.providerPort} {
		if err := checkPort(name, "-", port); err != nil {
			t.Errorf("%s is still there: %v", name, err)
		}
	}
}

func TestPortInUse(t *testing.T) {
	for _, flag := range []string{"-port", "-provider-port"} {
		t.Run(flag, func(t *testing.T) {
			o := testOptions(t, time.Second, time.Second)
			port := o.aegisPort
			if flag == "-provider-port" {
				port = o.providerPort
			}
			l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			var out strings.Builder
			err = run(t.Context(), o, &out)
			if err == nil || !strings.Contains(err.Error(), "port "+strconv.Itoa(port)+" is in use") || !strings.Contains(err.Error(), "with "+flag+"\n") && !strings.HasSuffix(err.Error(), "with "+flag) {
				t.Errorf("the message does not name the port and %s: %v", flag, err)
			}
			if files, _ := os.ReadDir(o.folder); out.Len() > 0 || len(files) > 0 {
				t.Error("nothing may be built or started when a port is in use")
			}
		})
	}
	o := testOptions(t, time.Second, time.Second)
	o.providerPort = o.aegisPort
	if err := run(t.Context(), o, &strings.Builder{}); err == nil {
		t.Error("the same port twice must be refused")
	}
}

// A short run with the real programs, from the start to the end.
func TestShortRun(t *testing.T) {
	o := testOptions(t, 4*time.Second, 25*time.Second)
	var out strings.Builder
	if err := run(t.Context(), o, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	checkGone(t, o)
	for _, want := range []string{"about 2 minutes and at most 3", "1 of 2: without AEGIS", "2 of 2: with AEGIS", "without an answer", address(o.aegisPort) + "/status", "is stopped."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing in:\n%s", want, out.String())
		}
	}
	log, err := os.ReadFile(o.folder + "/aegis.log")
	if err != nil || !bytes.Contains(log, []byte(`"priority":"batch"`)) {
		t.Errorf("the log of AEGIS shows no batch request (%v)", err)
	}
}

// waitForTraffic returns when the provider has seen a request.
func waitForTraffic(t *testing.T, o options) {
	t.Helper()
	for range 600 {
		if t.Context().Err() != nil {
			return // the test is over already
		}
		var totals struct {
			All struct {
				Arrivals int `json:"arrivals"`
			} `json:"all"`
		}
		if getJSON(t.Context(), address(o.providerPort)+"/mock/totals", &totals) == nil && totals.All.Arrivals > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("no traffic within a minute")
}

// Ctrl+C cancels the context. Nothing may stay behind.
func TestNothingStaysAfterAStop(t *testing.T) {
	o := testOptions(t, 20*time.Second, time.Minute)
	ctx, stop := context.WithCancel(t.Context())
	go func() {
		waitForTraffic(t, o)
		stop()
	}()
	var out strings.Builder
	if err := run(ctx, o, &out); !errors.Is(err, errByHand) {
		t.Errorf("the error is %v, want %v", err, errByHand)
	}
	checkGone(t, o)
}

// If the provider cannot start, AEGIS must not run either, and the other way round.
func TestNothingStaysAfterAnError(t *testing.T) {
	o := testOptions(t, time.Second, time.Minute)
	for _, name := range []string{nameProvider, nameAegis} {
		if err := build(t.Context(), o.folder, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := startAndWait(t.Context(), o.folder, nameProvider, address(o.providerPort)+"/mock/totals", "-port", "-1"); err == nil || !strings.Contains(err.Error(), "its log is") {
		t.Errorf("a program that ends at once must give an error with its log: %v", err)
	}
	provider, err := startProvider(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	provider.stop()
	provider.stop() // a second time changes nothing
	checkGone(t, o)
}

// TestHold is not a test by itself. It runs the demo almost without traffic and
// keeps the page open, as the real program does. Other tests, and people who
// want to try it by hand, end it from outside.
func TestHold(t *testing.T) {
	folder := os.Getenv("AEGIS_DEMO_HOLD")
	if folder == "" {
		t.Skip("only for trying what happens when the demo is ended from outside")
	}
	ports := strings.Split(os.Getenv("AEGIS_DEMO_PORTS"), ",")
	aegis, _ := strconv.Atoi(ports[0])
	provider, _ := strconv.Atoi(ports[len(ports)-1])
	t.Chdir("../..")
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	defer stop()
	o := options{aegisPort: aegis, providerPort: provider, folder: folder, send: time.Millisecond, chatEnd: time.Millisecond, longest: time.Minute, limit: 100}
	if err := run(ctx, o, os.Stdout); err != nil {
		t.Fatal(err)
	}
}

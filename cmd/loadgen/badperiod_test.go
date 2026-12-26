package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/proxy"
)

// These tests send the frozen load through the real proxy, with a simulated
// provider in the same program and fake time. Nothing uses the network, and two
// minutes take a moment. They show how the parts work together. They are not
// results: only a run with the real programs is one.

// pretend is a provider with the bad period and the luck of cmd/mockprovider.
// It has no token limit and never slows down, because AEGIS stays below both.
type pretend struct {
	seed uint64
	zero time.Time
	s    Scenario

	mu       sync.Mutex
	arrivals map[string]int
	records  []Record
	totals   Totals
}

func (p *pretend) fails(id string, n int, at float64) bool {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d|error|%d|%s", p.seed, n, id))
	luck := float64(binary.BigEndian.Uint64(sum[:8])>>11) / (1 << 53)
	return at >= 70 && at < 90 && luck < 0.8
}

func (p *pretend) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var in struct{ Messages json.RawMessage }
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	output, err := strconv.Atoi(r.Header.Get("X-Mock-Answer-Tokens"))
	if err != nil {
		return nil, err
	}
	input := (len(in.Messages) + 3) / 4
	begun := time.Now()
	rec := Record{Sender: r.Header.Get("X-Mock-Attempt"), Kind: r.Header.Get("X-Mock-Kind"), RequestID: r.Header.Get("X-Mock-Request-Id"),
		Start: begun.UnixNano(), Outcome: "finished", Status: 200, Charged: input + output}
	p.mu.Lock()
	p.arrivals[rec.RequestID]++
	n := p.arrivals[rec.RequestID]
	p.totals.All.Arrivals++
	if n == 1 {
		p.totals.All.Originals++
	} else {
		p.totals.All.Repeats++
	}
	p.mu.Unlock()
	rec.Attempt, rec.Accepted = n, n

	took := 500*time.Millisecond + time.Duration(output)*10*time.Millisecond
	if p.fails(rec.RequestID, n, begun.Sub(p.zero).Seconds()) {
		took, rec.Outcome, rec.Status, rec.Charged = 500*time.Millisecond, "failed", 500, 0
	}
	// Up to 1 ms that depends on the request, or calls that started together would
	// end together, and chance would decide which one asks for what first.
	took += time.Duration(stream(p.seed, fmt.Sprint("answer ", rec.RequestID, n)).IntN(1_000_000))
	select {
	case <-time.After(took):
	case <-r.Context().Done():
		rec.Outcome, rec.Status, rec.Charged = "cancelled", 0, input
		err = r.Context().Err()
	}
	rec.Stop = time.Now().UnixNano()
	p.mu.Lock()
	p.records = append(p.records, rec)
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf(`{"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, input, output)
	if rec.Status != 200 {
		text = `{"error":{"code":"failed"}}`
	}
	return &http.Response{StatusCode: rec.Status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte(text)))}, nil
}

// pretended is what one such run showed.
type pretended struct {
	run      *runner
	provider *pretend
	m        Measures
	log      []map[string]any
}

func pretendRun(t *testing.T, seed uint64, change func(*config.Config)) (out pretended) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		cfg, err := config.Load("../../scenarios/aegis-budget-30.json")
		if err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(&cfg)
		}
		s := mainScenario(t)
		zero := time.Now()
		p := &pretend{seed: seed, zero: zero, s: s, arrivals: map[string]int{}}
		calls, stop := context.WithCancel(t.Context())
		defer stop()
		var logs lockedBuffer
		aegis, err := proxy.New(calls, cfg, slog.New(slog.NewJSONHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex // many requests may ask for a number at once
		numbers := stream(seed, "aegis")
		aegis.ReplaceForTest(p, func() float64 { mu.Lock(); defer mu.Unlock(); return numbers.Float64() })
		send := func(ctx context.Context, q Request, retry int) reply {
			// Up to 1 ms of its own for every try. Otherwise many requests come at
			// the very same moment, and chance decides which one is first.
			time.Sleep(time.Duration(stream(seed, fmt.Sprint("offset ", q.ID, retry)).IntN(1_000_000)))
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(q.Body)).WithContext(ctx)
			r.Header = headers(q, retry)
			w := httptest.NewRecorder()
			aegis.ServeHTTP(w, r)
			if ctx.Err() != nil { // the client left, or the run is over
				return reply{Sent: true}
			}
			got := reply{Status: w.Code, Sent: true, NoRetry: w.Header().Get("X-Should-Retry") == "false"}
			if n, err := strconv.Atoi(w.Header().Get("Retry-After")); err == nil && n > 0 {
				got.RetryAfter = time.Duration(n) * time.Second
			}
			if w.Code >= 300 {
				got.Reason = reasonIn(w.Body.Bytes())
			}
			return got
		}
		r := newRunner(s, seed, send, func() int64 { return time.Now().UnixNano() }, zero.UnixNano())
		if err := r.run(t.Context(), false); err != nil {
			t.Error(err)
		}
		synctest.Wait() // until the last calls have ended
		m, err := measure(s, zero.UnixNano(), r.chat, p.records, p.totals, r.turns, r.agentEnd)
		if err != nil {
			t.Fatal(err)
		}
		out = pretended{run: r, provider: p, m: m, log: logs.lines(t)}
	})
	return out
}

// lockedBuffer can be written by many goroutines at once.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) lines(t *testing.T) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var list []map[string]any
	for d := json.NewDecoder(&l.b); d.More(); {
		var line map[string]any
		if err := d.Decode(&line); err != nil {
			t.Fatal(err)
		}
		list = append(list, line)
	}
	return list
}

// seen is one such run in numbers.
type seen struct {
	Seed                            uint64
	Answered, Failed, Refused, Left int // chat from 70 to 100 s
	RecoveryFirst, Recovery         float64
	Again                           int // of the 5 behind RecoveryFirst, those with a second try by AEGIS
	Repeats                         Share
	Turns                           int     // that an agent began again under a new ID
	WhileFailing, Attempts          int     // calls to the provider from 70 to 90 s; tries by the load
	Closed                          float64 // seconds after 90 s; -1 if it never opened
	Tests, TestsAfter               int     // in all, and from 90 s on
	Opened                          int
	ChatP95                         float64
	ChatTurnedAway                  int // outside 70 to 100 s
	Refusals                        ChatRefusals
	BatchPercent, BatchGap          float64
	AgentsEnded                     int // healthy agents that were told to stop
	SafetyLimit                     int
	Edge                            int // chat refused that was due from 68 to 70 s
}

func look(o pretended) seen {
	m := o.m
	s := seen{Seed: o.provider.seed, Answered: m.ChatBad.Answered, Failed: m.ChatBad.Failed, Refused: m.ChatBad.Refused, Left: m.ChatBad.Left,
		RecoveryFirst: float64(m.RecoveryFirst), Recovery: float64(m.Recovery), Again: m.RecoveryAgain, Repeats: m.Repeats, Turns: m.RepeatedTurns,
		Attempts: o.run.attempts, Closed: -1, ChatP95: float64(m.Chat.P95Answered), ChatTurnedAway: m.Chat.Refused, Refusals: m.Refusals,
		BatchPercent: m.Batch.Percent, BatchGap: float64(m.Batch.LongestGap), SafetyLimit: o.run.reasons["safety_limit"]}
	for _, c := range o.run.chat {
		if c.Scheduled >= 68 && c.Scheduled < 70 && c.End == endRefused {
			s.Edge++
		}
	}
	at := func(r Record) float64 { return seconds(r.Start, o.provider.zero.UnixNano()) }
	for _, r := range o.provider.records {
		if at(r) >= 70 && at(r) < 90 {
			s.WhileFailing++
		}
	}
	for _, a := range m.Agents[2:] {
		if a.Ended != "" {
			s.AgentsEnded++
		}
	}
	for _, line := range o.log {
		if line["msg"] != "breaker" {
			continue
		}
		when, _ := time.Parse(time.RFC3339Nano, line["at"].(string))
		after := when.Sub(o.provider.zero).Seconds() - 90
		switch line["event"] {
		case "opened":
			s.Opened++
		case "test_started":
			s.Tests++
			if after >= 0 {
				s.TestsAfter++
			}
		case "closed":
			s.Closed = after
		}
	}
	return s
}

// The bad period of the frozen load, with many seeds. AEGIS_SEEDS sets how many
// and AEGIS_TABLE names a file for the figures; both are for work on the table
// in docs/DESIGN.md.
func TestBadPeriod(t *testing.T) {
	seeds := uint64(8)
	if n, err := strconv.Atoi(os.Getenv("AEGIS_SEEDS")); err == nil {
		seeds = uint64(n)
	}
	// Every switch is set here, so that the variants keep their meaning.
	variant := func(second, limit, breaker bool, agentAfter time.Duration) func(*config.Config) {
		return func(c *config.Config) {
			c.SecondTry.On, c.RepeatLimit.On, c.Breaker.On = second, limit, breaker
			c.RepeatLimit.AgentRetryAfter = config.Duration(agentAfter)
		}
	}
	table := map[string][]seen{}
	for seed := uint64(100); seed < 100+seeds; seed++ {
		if os.Getenv("AEGIS_TABLE") != "" {
			table["today"] = append(table["today"], look(pretendRun(t, seed, variant(false, false, false, 0))))
			table["limit"] = append(table["limit"], look(pretendRun(t, seed, variant(true, true, false, 0))))
		}
		// The defaults: no breaker, and an agent is not told to stop.
		d := look(pretendRun(t, seed, nil))
		table["default"] = append(table["default"], d)
		if d.Repeats.Repeats*10 > d.Repeats.Originals || d.Opened != 0 || d.AgentsEnded != 0 || d.ChatTurnedAway != 0 || d.SafetyLimit != 0 {
			t.Errorf("seed %d, defaults: %+v", seed, d)
		}
		// The same with the breaker, and a final refusal for agents.
		s := look(pretendRun(t, seed, variant(true, true, true, 0)))
		table["both"] = append(table["both"], s)
		if s.Repeats.Repeats*10 > s.Repeats.Originals {
			t.Errorf("seed %d: %.1f%% repeats", seed, s.Repeats.Percent)
		}
		if s.Opened == 0 || s.Closed < 0 || s.Closed > 15 {
			t.Errorf("seed %d: opened %d times, closed %.1f s after the bad period", seed, s.Opened, s.Closed)
		}
		// Chat due just before 70 s can start after it, and then its calls run in
		// the bad period. Such refusals are counted in Edge and not hidden.
		if s.ChatTurnedAway != s.Edge || s.Refusals.RetryLimitOutside != 0 || s.SafetyLimit != 0 {
			t.Errorf("seed %d: %+v", seed, s)
		}
	}
	for _, s := range table["both"] {
		t.Logf("seed %d: chat from 70 to 100 s: %d answered, %d failed, %d refused; repeats %.1f%%; closed %.1f s after the bad period; %d tests; %d healthy agents told to stop",
			s.Seed, s.Answered, s.Failed, s.Refused, s.Repeats.Percent, s.Closed, s.Tests, s.AgentsEnded)
	}
	if name := os.Getenv("AEGIS_TABLE"); name != "" {
		data, err := json.Marshal(table)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

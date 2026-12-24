package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

func TestOnlyThisMachine(t *testing.T) {
	for address, ok := range map[string]bool{
		"http://127.0.0.1:8090": true, "http://localhost:8090": false, "http://example.com:80": false,
		"https://127.0.0.1:8090": false, "http://127.0.0.1": false, "http://127.0.0.1:80/x": false,
		"http://127.0.0.1:80@example.com:80": false, "": false,
	} {
		if (checkLocal(address) == nil) != ok {
			t.Errorf("%q: allowed should be %v", address, ok)
		}
	}
}

// Headers and content must not depend on where the traffic is sent.
func TestHeadersAndReply(t *testing.T) {
	// The server runs its handler in another goroutine, so the handler and the
	// test may touch these two only while holding the lock.
	var mu sync.Mutex
	var got http.Header
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		calls++
		got = r.Header.Clone()
		call := calls
		mu.Unlock()
		if call == 2 { // drop a reused connection without an answer
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Header().Set("Retry-After", "4")
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"code":"run_budget"}}`)
	}))
	defer srv.Close()
	var open openCounter
	transport := newTransport(&open)
	defer transport.CloseIdleConnections()
	if transport.Proxy != nil || transport.MaxConnsPerHost != 50 {
		t.Error("transport uses a system proxy or has no connection limit")
	}
	send := httpSender(transport, srv.URL)
	q := agentTurn(mainScenario(t).Agents[0], 1, 2, 1)
	r := send(t.Context(), q, 1)
	want := reply{Status: 429, RetryAfter: 4 * time.Second, NoRetry: true, Reason: "run_budget", Sent: true}
	if r != want {
		t.Errorf("got %+v, want %+v", r, want)
	}
	mu.Lock()
	headers := got
	mu.Unlock()
	for name, value := range map[string]string{
		"X-Aegis-Tenant": "agents", "X-Aegis-Priority": "agent", "X-Aegis-Run-Id": "agent-loop", "X-Stainless-Retry-Count": "1",
		"X-Mock-Kind": "agent-loop", "X-Mock-Run-Id": "agent-loop", "X-Mock-Request-Id": "agent-loop-t002-1", "X-Mock-Attempt": "2",
	} {
		if headers.Get(name) != value {
			t.Errorf("%s is %q, want %q", name, headers.Get(name), value)
		}
	}
	if open.now.Load() != 1 || open.most.Load() != 1 {
		t.Errorf("%d open and at most %d, want 1 and 1", open.now.Load(), open.most.Load())
	}
	r = send(t.Context(), q, 1)
	mu.Lock()
	total := calls
	mu.Unlock()
	if r.Status != 0 || !r.Sent || total != 2 {
		t.Errorf("after a dropped connection: %+v and %d calls, want no hidden resend", r, total)
	}
}

// tinyProvider answers like cmd/mockprovider, without its limits or delays.
type tinyProvider struct {
	mu       sync.Mutex
	settings map[string]string
	hide     int // attempts it "forgets" to count
	totals   Totals
	records  []Record
}

func (p *tinyProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/mock/config":
		reply(p.settings)
	case "/mock/reset":
		p.totals = Totals{Valid: true, StartedNanos: hiresclock.Now()}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("seed")), &p.totals.Seed)
		p.records = nil
		reply(p.totals)
	case "/mock/totals":
		t := p.totals
		t.All.Arrivals -= p.hide
		reply(t)
	case "/mock/records":
		reply(map[string]any{"records": p.records})
	default:
		now := hiresclock.Now()
		_, _ = io.Copy(io.Discard, r.Body)
		p.totals.All.Arrivals++
		p.totals.All.Originals++
		p.records = append(p.records, Record{Kind: r.Header.Get("X-Mock-Kind"), RequestID: r.Header.Get("X-Mock-Request-Id"),
			Attempt: 1, Accepted: 1, Start: now, Stop: now, Outcome: "finished", Status: 200, Charged: 10})
		reply(map[string]any{})
	}
}

// shortFile is the main scenario made about half a second long.
func shortFile(t *testing.T) string {
	t.Helper()
	s := mainScenario(t)
	s.Length, s.StopSending, s.CountBefore = 0.5, 0.4, 0.3
	s.Chat.PerSecond, s.Batch.Workers = 20, 1
	s.Batch.LeaveShare, s.Chat.LeaveShare = 0, 0
	s.Batch.Pause = 0.05
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "private-folder-name.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWholeProgram(t *testing.T) {
	good := maps.Clone(mainScenario(t).Provider)
	good["port"], good["seed"], good["time-limit"] = "1", "1", "10m0s"
	wrong := maps.Clone(good)
	wrong["full-speed"] = "8"
	tests := []struct {
		name      string
		provider  *tinyProvider
		wantErr   string
		wantValid bool
	}{
		{"valid run", &tinyProvider{settings: good}, "", true},
		{"provider missed an attempt", &tinyProvider{settings: good, hide: 1}, "", false},
		{"provider has other settings", &tinyProvider{settings: wrong}, "full-speed", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The batch worker would send without pause to a provider that
			// answers at once, so each answer takes a moment.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/v1/") {
					time.Sleep(5 * time.Millisecond)
				}
				tt.provider.ServeHTTP(w, r)
			}))
			defer srv.Close()
			folder := t.TempDir()
			var out bytes.Buffer
			err := start(context.Background(), []string{"-scenario", shortFile(t), "-seed", "7", "-provider", srv.URL,
				"-purpose", "tuning", "-laptop", "test", "-out", folder}, &out, always("yes"))
			files, _ := filepath.Glob(filepath.Join(folder, "*.json"))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || len(files) != 0 {
					t.Fatalf("error %v and %d files", err, len(files))
				}
				return
			}
			if err != nil || len(files) != 1 {
				t.Fatalf("error %v and %d files", err, len(files))
			}
			data, _ := os.ReadFile(files[0])
			// "no answer" is text, so read just the parts checked here.
			var part struct {
				Valid    bool
				Problems []string
				Attempts int
				Sent     int    `json:"attempts_sent"`
				Hash     string `json:"scenario_sha256"`
				Seed     uint64
				Go       string
			}
			if err := json.Unmarshal(data, &part); err != nil {
				t.Fatal(err)
			}
			if part.Valid != tt.wantValid || part.Attempts == 0 || part.Sent != part.Attempts || len(part.Hash) != 64 || part.Seed != 7 || part.Go == "" {
				t.Errorf("result %+v", part)
			}
			host, _ := os.Hostname()
			for _, private := range []string{host, os.Getenv("USERNAME"), "private-folder-name", "plain filler", "127.0.0.1"} {
				if private != "" && bytes.Contains(data, []byte(private)) {
					t.Errorf("the result file contains %q", private)
				}
			}
		})
	}
}

// If this fails, the frozen load was changed. Do not just update the hash: see
// "Frozen load" in docs/TARGETS.md.
func TestScenarioIsTheFrozenOne(t *testing.T) {
	_, hash, err := loadScenario(filepath.Join("..", "..", "scenarios", "main.json"))
	if err != nil {
		t.Fatal(err)
	}
	if hash != frozenHash {
		t.Errorf("scenarios/main.json has hash %s, the frozen one is %s", hash, frozenHash)
	}
	targets, err := os.ReadFile(filepath.Join("..", "..", "docs", "TARGETS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(targets, []byte(frozenHash)) {
		t.Error("docs/TARGETS.md does not show the frozen hash")
	}
}

func TestOnlyTheFrozenScenarioIsMeasured(t *testing.T) {
	tests := []struct {
		purpose string
		refused bool
	}{{"baseline", true}, {"comparison", true}, {"tuning", false}, {"trial", false}}
	for _, tt := range tests {
		t.Run(tt.purpose, func(t *testing.T) {
			var asked atomic.Int64 // counted in the server's goroutine
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.WriteHeader(http.StatusTeapot) // stops the runs that are allowed
			}))
			defer srv.Close()
			err := start(t.Context(), []string{"-scenario", shortFile(t), "-provider", srv.URL, "-purpose", tt.purpose,
				"-laptop", "test", "-out", t.TempDir()}, io.Discard, always("yes"))
			if err == nil || strings.Contains(err.Error(), "frozen") != tt.refused || (asked.Load() == 0) != tt.refused {
				t.Errorf("error %v after %d requests", err, asked.Load())
			}
		})
		if err := checkFrozen(tt.purpose, frozenHash); err != nil {
			t.Errorf("%s with the frozen scenario was refused: %v", tt.purpose, err)
		}
	}
}

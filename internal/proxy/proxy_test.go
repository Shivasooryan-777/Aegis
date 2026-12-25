package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

const goodBody = `{ "model":"m",  "messages":[{"role":"user","content":"hi"}] }`

// safeBuffer can be written by one goroutine while another reads it.
type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type setup struct {
	url       string
	server    *Server
	logs      *safeBuffer
	stopCalls context.CancelFunc
}

// start runs AEGIS in front of a fake provider.
func start(t *testing.T, providerURL string, change func(*config.Config)) setup {
	t.Helper()
	cfg := config.Default()
	cfg.ProviderURL = providerURL + "/v1"
	cfg.TokensPerMinute = 0 // these fake providers report no usage; see tokens_test.go
	if change != nil {
		change(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	logs := &safeBuffer{}
	calls, stopCalls := context.WithCancel(context.Background())
	s, err := New(calls, cfg, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { stopCalls(); srv.Close(); s.Close() })
	return setup{srv.URL, s, logs, stopCalls}
}

func provider(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// client adds nothing of its own and does not follow redirects.
var client = &http.Client{
	Transport:     &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 100},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func post(ctx context.Context, url, body string, headers http.Header) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header = headers.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	text, err := io.ReadAll(res.Body)
	return res, string(text), err
}

func mustPost(t *testing.T, url, body string, headers http.Header) (*http.Response, string) {
	t.Helper()
	res, text, err := post(t.Context(), url, body, headers)
	if err != nil {
		t.Fatal(err)
	}
	return res, text
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
	}
}

func reasonOf(t *testing.T, body string) string {
	t.Helper()
	var got struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("not JSON: %s", body)
	}
	return got.Reason
}

func TestForwardsRequestUnchanged(t *testing.T) {
	// The handler runs in another goroutine and hands over copies: a request may
	// not be used after its handler has returned.
	type arrival struct {
		method, uri, host, body string
		header                  http.Header
	}
	arrivals := make(chan arrival, 10)
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		arrivals <- arrival{r.Method, r.URL.RequestURI(), r.Host, string(b), r.Header.Clone()}
	})
	a := start(t, p.URL, func(c *config.Config) { c.RepeatLimit.On = false }) // it sends a request marked as a retry
	mustPost(t, a.url+"/t/reports/v1/chat/completions?version=2", goodBody, http.Header{
		"Authorization":           {"Bearer k"},
		"Content-Type":            {"application/json"},
		"X-Mock-Request-Id":       {"r1"},
		"X-Stainless-Retry-Count": {"1"},
		"X-Many":                  {"one", "two"},
		"X-Aegis-Priority":        {"batch"},
		"X-Aegis-Anything":        {"x"},
		"Connection":              {"X-Private"},
		"X-Private":               {"x"},
		"Keep-Alive":              {"timeout=5"},
		"Te":                      {"trailers"},
		"Proxy-Authorization":     {"x"},
		"User-Agent":              {""}, // stops the test client adding one
	})
	if n := len(arrivals); n != 1 {
		t.Fatalf("the provider got %d requests, want 1", n)
	}
	got := <-arrivals
	if got.body != goodBody {
		t.Errorf("body changed to %q", got.body)
	}
	if got.uri != "/v1/chat/completions?version=2" || got.method != "POST" {
		t.Errorf("called %s %s", got.method, got.uri)
	}
	if want := strings.TrimPrefix(p.URL, "http://"); got.host != want {
		t.Errorf("host %s, want %s", got.host, want)
	}
	want := http.Header{
		"Authorization":           {"Bearer k"},
		"Content-Type":            {"application/json"},
		"X-Mock-Request-Id":       {"r1"},
		"X-Stainless-Retry-Count": {"1"},
		"X-Many":                  {"one", "two"},
		"Content-Length":          {fmt.Sprint(len(goodBody))},
	}
	if fmt.Sprint(got.header) != fmt.Sprint(want) {
		t.Errorf("headers\n got %v\nwant %v", got.header, want)
	}
}

func TestReturnsAnswerUnchanged(t *testing.T) {
	tests := []struct {
		status int
		body   string
	}{
		{200, "{\"ok\":true}\n"}, {400, "bad"}, {401, "no key"}, {404, "no model"}, {413, "too big"},
		{429, "slow down"}, {500, "broken"}, {503, ""}, {307, "moved"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			elsewhere := provider(t, func(http.ResponseWriter, *http.Request) {
				t.Error("a redirect was followed")
			})
			p := provider(t, func(w http.ResponseWriter, _ *http.Request) {
				h := w.Header()
				h.Set("Retry-After", "7")
				h.Set("Content-Type", "text/x-test")
				h.Set("Location", elsewhere.URL)
				h.Set("Date", "Wed, 23 Dec 2026 00:00:00 GMT")
				h.Add("X-Many", "one")
				h.Add("X-Many", "two")
				h.Set("Keep-Alive", "timeout=5")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			res, body := mustPost(t, start(t, p.URL, nil).url+"/v1/chat/completions", goodBody, http.Header{"Authorization": {"Bearer k"}})
			want := http.Header{
				"Retry-After": {"7"}, "Content-Type": {"text/x-test"}, "Location": {elsewhere.URL}, "X-Many": {"one", "two"},
				"Date": {"Wed, 23 Dec 2026 00:00:00 GMT"}, "Content-Length": {fmt.Sprint(len(tt.body))},
			}
			if res.StatusCode != tt.status || body != tt.body || fmt.Sprint(res.Header) != fmt.Sprint(want) {
				t.Errorf("got %d %q %v\nwant headers %v", res.StatusCode, body, res.Header, want)
			}
		})
	}
}

func TestRefusals(t *testing.T) {
	p := provider(t, func(http.ResponseWriter, *http.Request) { t.Error("a refused request reached the provider") })
	const path = "/v1/chat/completions"
	tests := []struct {
		name, path, body string
		headers          http.Header
		status           int
		reason           string
	}{
		{"not JSON", path, "hello", nil, 400, reasonBadRequest},
		{"no messages", path, `{"model":"m"}`, nil, 400, reasonBadRequest},
		{"messages is not a list", path, `{"messages":"hi"}`, nil, 400, reasonBadRequest},
		{"streaming", path, `{"messages":[{}],"stream":true}`, nil, 400, reasonStreaming},
		{"misspelled priority", path, goodBody, http.Header{headerPriority: {"batc"}}, 400, reasonBadRequest},
		{"bad deadline", path, goodBody, http.Header{headerDeadline: {"soon"}}, 400, reasonBadRequest},
		{"bad tenant in the path", "/t/a%20b" + path, goodBody, nil, 400, reasonBadRequest},
		{"too large", path, `{"messages":["` + strings.Repeat("x", 2000) + `"]}`, nil, 413, reasonTooLarge},
		{"other path", "/v1/models", goodBody, nil, 404, reasonPath},
	}
	a := start(t, p.URL, func(c *config.Config) { c.MaxBodyBytes = 1000 })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body := mustPost(t, a.url+tt.path, tt.body, tt.headers)
			if res.StatusCode != tt.status || reasonOf(t, body) != tt.reason || res.Header.Get(headerShouldRetry) != "false" {
				t.Errorf("got %d %s %v", res.StatusCode, body, res.Header)
			}
		})
	}
	res, err := client.Get(a.url + path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Errorf("GET gave %d, want 404", res.StatusCode)
	}
}

// drop closes the connection without a proper answer.
func drop(t *testing.T, w http.ResponseWriter, sendBefore string) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = io.WriteString(conn, sendBefore)
	conn.Close()
}

func TestProviderFailures(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc // nil means nothing is listening
		status  int
		reason  string
		retry   bool
	}{
		{"nothing is listening", nil, 502, reasonUnreachable, true},
		{"dropped before the answer", func(w http.ResponseWriter, _ *http.Request) { drop(t, w, "") }, 502, reasonUnreachable, true},
		{"dropped in the middle of the answer", func(w http.ResponseWriter, _ *http.Request) {
			drop(t, w, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhalf")
		}, 502, reasonUnreachable, true},
		{"answer never comes", func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, 504, reasonTimeout, false},
		{"answer starts but never ends", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, "start")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, 504, reasonTimeout, false},
		{"answer too large", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat("x", 1001))
		}, 502, reasonAnswerTooBig, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := closedAddress(t)
			if tt.handler != nil {
				url = provider(t, tt.handler).URL
			}
			a := start(t, url, func(c *config.Config) {
				c.MaxAnswerBytes = 1000
				if tt.reason == reasonTimeout {
					c.ProviderTimeout = config.Duration(50 * time.Millisecond)
				}
			})
			res, body := mustPost(t, a.url+"/v1/chat/completions", goodBody, nil)
			if res.StatusCode != tt.status || reasonOf(t, body) != tt.reason || (res.Header.Get("Retry-After") != "") != tt.retry ||
				(res.Header.Get(headerShouldRetry) == "false") == tt.retry {
				t.Errorf("got %d %s %v", res.StatusCode, body, res.Header)
			}
		})
	}
}

// closedAddress is an address on this machine that nothing listens on.
func closedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "http://" + l.Addr().String()
}

func TestAnswerExactlyAtTheLimit(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("x", 1000)) })
	a := start(t, p.URL, func(c *config.Config) { c.MaxAnswerBytes = 1000 })
	if res, body := mustPost(t, a.url+"/v1/chat/completions", goodBody, nil); res.StatusCode != 200 || len(body) != 1000 {
		t.Errorf("got %d with %d bytes", res.StatusCode, len(body))
	}
}

func TestClientLeaves(t *testing.T) {
	tests := []struct {
		name     string
		cancel   bool
		timeout  time.Duration
		finish   bool // the provider answers after the client has left
		wantCall string
	}{
		{"cancellation on", true, time.Minute, false, "cancelled"},
		{"cancellation off, provider answers", false, time.Minute, true, "finished"},
		{"cancellation off, time limit ends it", false, 150 * time.Millisecond, false, "timed_out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrived, finish, ended := make(chan struct{}), make(chan struct{}), make(chan string, 1)
			p := provider(t, func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(arrived)
				select {
				case <-finish:
					ended <- "answered"
				case <-r.Context().Done():
					ended <- "stopped"
				}
			})
			a := start(t, p.URL, func(c *config.Config) {
				c.CancelWhenClientLeaves = tt.cancel
				c.ProviderTimeout = config.Duration(tt.timeout)
			})
			ctx, leave := context.WithCancel(t.Context())
			gone := make(chan struct{})
			go func() {
				defer close(gone)
				_, _, _ = post(ctx, a.url+"/v1/chat/completions", goodBody, nil)
			}()
			<-arrived
			left := time.Now()
			leave()
			<-gone
			want := "stopped"
			if tt.finish {
				time.Sleep(30 * time.Millisecond) // the call must survive this
				if n := a.server.atOnce.Load(); n != 1 {
					t.Errorf("%d requests counted, want 1: the call is still running", n)
				}
				close(finish)
				want = "answered"
			}
			if got := <-ended; got != want {
				t.Errorf("the provider's call %s, want %s", got, want)
			}
			if took := time.Since(left); took > time.Second {
				t.Errorf("took %v", took)
			}
			waitFor(t, "the log line", func() bool { return a.logs.String() != "" })
			logs := a.logs.String()
			if !strings.Contains(logs, `"reason":"client_left"`) || !strings.Contains(logs, `"provider_call":"`+tt.wantCall+`"`) {
				t.Errorf("log: %s", logs)
			}
			if n := a.server.atOnce.Load(); n != 0 {
				t.Errorf("%d requests still counted", n)
			}
		})
	}
}

// A call whose client has left still counts, and the limit recovers after it.
func TestSafetyStop(t *testing.T) {
	arrived, finish := make(chan struct{}, 3), make(chan struct{})
	p := provider(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		<-finish
	})
	a := start(t, p.URL, func(c *config.Config) { c.MaxRequestsAtOnce = 2; c.CancelWhenClientLeaves = false })
	url := a.url + "/v1/chat/completions"

	ctx, leave := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { _, _, _ = post(ctx, url, goodBody, nil) })
	wg.Go(func() { _, _, _ = post(t.Context(), url, goodBody, nil) })
	<-arrived
	<-arrived
	leave()
	time.Sleep(20 * time.Millisecond) // time for AEGIS to notice

	res, body := mustPost(t, url, goodBody, nil)
	if res.StatusCode != 503 || reasonOf(t, body) != reasonSafety || res.Header.Get("Retry-After") == "" {
		t.Errorf("got %d %s", res.StatusCode, body)
	}
	if !strings.Contains(a.logs.String(), `"level":"ERROR"`) {
		t.Error("the safety stop was not logged as an error")
	}
	close(finish)
	wg.Wait()
	waitFor(t, "the calls to end", func() bool { return a.server.atOnce.Load() == 0 })
	if res, _ := mustPost(t, url, goodBody, nil); res.StatusCode != 200 {
		t.Errorf("got %d after the calls ended, want 200", res.StatusCode)
	}
}

func TestStoppingEndsCalls(t *testing.T) {
	arrived := make(chan struct{})
	p := provider(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-r.Context().Done()
	})
	a := start(t, p.URL, func(c *config.Config) { c.CancelWhenClientLeaves = false })
	go func() { <-arrived; a.stopCalls() }()
	if res, body := mustPost(t, a.url+"/v1/chat/completions", goodBody, nil); res.StatusCode != 503 || reasonOf(t, body) != reasonStopping {
		t.Errorf("got %d %s", res.StatusCode, body)
	}
}

func TestManyAtOnceReuseConnections(t *testing.T) {
	const atOnce, rounds = 50, 3
	var opened atomic.Int64
	p := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		time.Sleep(20 * time.Millisecond) // keeps all 50 in progress together
		_, _ = w.Write(b)
	}))
	p.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	p.Start()
	t.Cleanup(p.Close)
	a := start(t, p.URL, nil)
	for range rounds {
		var wg sync.WaitGroup
		for i := range atOnce {
			wg.Go(func() {
				body := fmt.Sprintf(`{"messages":[%d]}`, i)
				res, got, err := post(t.Context(), a.url+"/v1/chat/completions", body, nil)
				if err != nil || res.StatusCode != 200 || got != body {
					t.Errorf("request %d got %q, %v", i, got, err)
				}
			})
		}
		wg.Wait()
	}
	// Go's default of 2 would open about 50 more in every round.
	if n := opened.Load(); n > atOnce+10 {
		t.Errorf("%d connections opened for %d requests, want about %d", n, atOnce*rounds, atOnce)
	}
}

func TestIdleConnectionsAreClosed(t *testing.T) {
	closed := make(chan struct{})
	p := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	p.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			close(closed)
		}
	}
	p.Start()
	t.Cleanup(p.Close)
	a := start(t, p.URL, func(c *config.Config) { c.IdleConnectionTimeout = config.Duration(20 * time.Millisecond) })
	mustPost(t, a.url+"/v1/chat/completions", goodBody, nil)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the unused connection was not closed")
	}
}

// Go may resend a request with an Idempotency-Key by itself. AEGIS must not.
func TestNoHiddenResend(t *testing.T) {
	var calls atomic.Int64
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 2 {
			drop(t, w, "")
		}
	})
	a := start(t, p.URL, nil)
	h := http.Header{"Idempotency-Key": {"k"}}
	mustPost(t, a.url+"/v1/chat/completions", goodBody, h) // leaves a connection to reuse
	res, _ := mustPost(t, a.url+"/v1/chat/completions", goodBody, h)
	if res.StatusCode != 502 || calls.Load() != 2 {
		t.Errorf("status %d after %d calls, want 502 after 2", res.StatusCode, calls.Load())
	}
}

func TestIgnoresSystemProxy(t *testing.T) {
	if newTransport(config.Default()).Proxy != nil {
		t.Error("a system proxy could receive keys")
	}
}

func TestLogs(t *testing.T) {
	const key, prompt = "SECRET-KEY", "SECRET-PROMPT"
	fail := atomic.Bool{}
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			drop(t, w, "")
			return
		}
		w.WriteHeader(429)
		_, _ = io.WriteString(w, "SECRET-ANSWER")
	})
	a := start(t, p.URL, func(c *config.Config) { c.MaxBodyBytes = 1000 })
	url := a.url + "/v1/chat/completions?key=" + key
	body := `{"messages":["` + prompt + `"]}`
	auth := func(more ...string) http.Header {
		h := http.Header{"Authorization": {"Bearer " + key}}
		for i := 0; i < len(more); i += 2 {
			h.Set(more[i], more[i+1])
		}
		return h
	}
	mustPost(t, url, body, auth())
	mustPost(t, url, body, auth(headerPriority, "batch", headerRunID, "run-1"))
	fail.Store(true)
	mustPost(t, url, body, auth())
	mustPost(t, url, prompt, auth())
	mustPost(t, url, body+strings.Repeat(prompt, 100), auth())
	mustPost(t, url, body, auth(headerTenant, key+" x"))
	mustPost(t, url, body, auth(headerPriority, key))
	mustPost(t, url, body, auth(headerRunID, prompt+" x"))
	mustPost(t, url, body, auth(headerDeadline, key))
	mustPost(t, a.url+"/"+key, body, auth())

	const requests = 10
	waitFor(t, "all log lines", func() bool { return strings.Count(a.logs.String(), "\n") >= requests })
	logs := a.logs.String()
	if strings.Contains(logs, "SECRET") {
		t.Errorf("a secret was logged:\n%s", logs)
	}
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if len(lines) != requests {
		t.Fatalf("%d lines for %d requests", len(lines), requests)
	}
	for i, want := range map[int]map[string]any{
		0: {"reason": reasonForwarded, "status": 429.0, "no_priority_label": true, "priority": "interactive"},
		1: {"reason": reasonForwarded, "status": 429.0, "no_priority_label": false, "priority": "batch", "run_id": "run-1"},
		2: {"reason": reasonUnreachable, "status": 502.0},
		9: {"reason": reasonPath, "status": 404.0, "no_priority_label": false}, // labels were never read
	} {
		var got map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &got); err != nil {
			t.Fatal(err)
		}
		if _, ok := got["time_ms"]; !ok {
			t.Error("no time_ms in the log line")
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("line %d: %s is %v, want %v", i, k, got[k], v)
			}
		}
	}
}

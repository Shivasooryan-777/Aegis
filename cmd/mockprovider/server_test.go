package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

const chatBody = `{"model":"m","messages":[{"role":"user","content":"SECRET-PROMPT"}],"max_tokens":100}`

func testServer(t *testing.T, change func(*Config)) (*httptest.Server, *Provider) {
	t.Helper()
	cfg := testConfig(t, change)
	p := newProvider(cfg, hiresclock.Now, quiet())
	srv := httptest.NewServer(newHandler(p, cfg, quiet()))
	t.Cleanup(srv.Close)
	return srv, p
}

func fast(c *Config) { c.FirstDelay = time.Millisecond; c.TokensPerSecond = 100_000 }

func post(ctx context.Context, url, body string, headers map[string]string) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer SECRET-KEY")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	text, err := io.ReadAll(res.Body)
	return res, string(text), err
}

func TestChatAnswerAndRecord(t *testing.T) {
	srv, _ := testServer(t, fast)
	res, body, err := post(t.Context(), srv.URL+"/v1/chat/completions", chatBody, map[string]string{
		headerKind: "chat", headerRunID: "run-1", headerRequestID: "req-1", headerAttempt: "2", headerAnswer: "150",
	})
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct{ Content string }
		}
		Usage struct {
			Completion int `json:"completion_tokens"`
		}
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || answer.Usage.Completion != 100 || answer.Choices[0].FinishReason != "length" ||
		len(strings.Fields(answer.Choices[0].Message.Content)) != 100 {
		t.Errorf("status %d, answer %s", res.StatusCode, body)
	}

	res, err = http.Get(srv.URL + "/mock/records")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	text, _ := io.ReadAll(res.Body)
	if strings.Contains(string(text), "SECRET") {
		t.Error("records contain a prompt or a key")
	}
	var got Records
	if err := json.Unmarshal(text, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Records) != 1 {
		t.Fatalf("got %d records", len(got.Records))
	}
	r := got.Records[0]
	if r.Kind != "chat" || r.RunID != "run-1" || r.RequestID != "req-1" || r.SenderAttempt != "2" || r.Attempt != 1 ||
		r.StopNanos <= r.StartNanos || r.TokensCharged != r.InputTokens+100 {
		t.Errorf("record %+v", r)
	}
}

func TestBadRequests(t *testing.T) {
	long := strings.Repeat("x", maxLabelBytes+1)
	tests := []struct {
		name, body string
		headers    map[string]string
	}{
		{"not JSON", "SECRET", nil},
		{"no messages", `{"model":"m"}`, nil},
		{"empty messages", `{"messages":[]}`, nil},
		{"streaming", `{"messages":[{}],"stream":true}`, nil},
		{"max_tokens of 0", `{"messages":[{}],"max_tokens":0}`, nil},
		{"answer length is not a number", chatBody, map[string]string{headerAnswer: "many"}},
		{"label too long", chatBody, map[string]string{headerKind: long}},
		{"body too large", `{"messages":["` + strings.Repeat("x", 5000) + `"]}`, nil},
	}
	srv, p := testServer(t, func(c *Config) { fast(c); c.MaxBodyBytes = 1000 })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body, err := post(t.Context(), srv.URL+"/v1/chat/completions", tt.body, tt.headers)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != 400 || strings.Contains(body, "SECRET") {
				t.Errorf("status %d, body %s", res.StatusCode, body)
			}
		})
	}
	if got := p.Totals(); got.ByOutcome[outcomeInvalid] != len(tests) || got.InProgress != 0 || got.All.TokensCharged != 0 {
		t.Errorf("totals %+v", got)
	}
}

func TestRetryAfterHeader(t *testing.T) {
	srv, _ := testServer(t, func(c *Config) { fast(c); c.TokenStock = 200; c.TokensPerMinute = 60 })
	send := func() *http.Response {
		res, _, err := post(t.Context(), srv.URL+"/v1/chat/completions", chatBody, map[string]string{headerAnswer: "100"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := send(); res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	res := send()
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || res.Header.Get("Retry-After") == "0" {
		t.Errorf("status %d, Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
}

func TestClientLeaving(t *testing.T) {
	srv, p := testServer(t, func(c *Config) { c.FirstDelay = 30 * time.Second })
	ctx, leave := context.WithCancel(t.Context())
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _, _ = post(ctx, srv.URL+"/v1/chat/completions", chatBody, nil)
	}()
	waitFor(t, func() bool { return p.Totals().All.Arrivals == 1 })
	leftAt := hiresclock.Now()
	leave()
	<-gone
	waitFor(t, func() bool { return p.Totals().InProgress == 0 })
	r := p.Records().Records[0]
	if r.Outcome != outcomeCancelled || r.StopNanos-leftAt > int64(time.Second) {
		t.Errorf("record %+v, client left at %d", r, leftAt)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("waited too long")
		}
	}
}

// Many requests at once, some leaving early, while totals are being read. This
// gives the race detector on CI something to check.
func TestManyAtOnce(t *testing.T) {
	srv, p := testServer(t, func(c *Config) {
		c.FirstDelay = 5 * time.Millisecond
		c.TokensPerSecond = 20_000
		c.ErrorRate = 0.2
		c.TokensPerMinute = 6e7
		c.TokenStock = 1e6
	})
	const requests = 40
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			ctx := t.Context()
			if i%5 == 0 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 8*time.Millisecond)
				defer stop()
			}
			_, _, _ = post(ctx, srv.URL+"/v1/chat/completions", chatBody, map[string]string{
				headerKind: fmt.Sprint("kind-", i%3), headerRequestID: fmt.Sprint("req-", i%20),
			})
			p.Totals()
			p.Records()
		})
	}
	wg.Wait()
	waitFor(t, func() bool { return p.Totals().InProgress == 0 })
	got := p.Totals()
	sum := 0
	for _, n := range got.ByOutcome {
		sum += n
	}
	// A client that leaves very early may never reach the provider.
	if !got.Valid || got.All.Arrivals < requests-requests/5 || sum != got.All.Arrivals || got.RecordsKept != got.All.Arrivals {
		t.Errorf("totals %+v", got)
	}
}

func TestReset(t *testing.T) {
	srv, _ := testServer(t, fast)
	for query, want := range map[string]int{"": 200, "?seed=42": 200, "?seed=-1": 400} {
		res, body, err := post(t.Context(), srv.URL+"/mock/reset"+query, "", nil)
		if err != nil || res.StatusCode != want {
			t.Errorf("%q: status %v, error %v, body %s", query, res, err, body)
		}
	}
}

func TestRunStopsAtTimeLimit(t *testing.T) {
	cfg := testConfig(t, func(c *Config) { c.Port = 0; c.TimeLimit = 50 * time.Millisecond })
	var address string
	if err := run(t.Context(), cfg, quiet(), func(a string) { address = a }); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(address, "127.0.0.1:") {
		t.Errorf("listened on %s", address)
	}
}

func TestConfigIsShown(t *testing.T) {
	cfg, err := parseConfig([]string{"-full-speed", "5"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newHandler(newProvider(cfg, hiresclock.Now, quiet()), cfg, quiet()))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/mock/config")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var got map[string]string
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["full-speed"] != "5" || got["bad-start"] != "1m10s" || got["tokens-per-minute"] != "120000" {
		t.Errorf("got %v", got)
	}
}

// Every answer with status 200 has choices and no error, and every error has its
// own status. AEGIS treats an error inside a 200 as a failure, so this is why
// that rule never acted in the published comparison.
func TestNoErrorInsideA200(t *testing.T) {
	srv, _ := testServer(t, func(c *Config) {
		fast(c)
		c.ErrorRate, c.Random429Rate = 0.4, 0.2
	})
	seen := map[int]int{}
	for i := range 60 {
		body := chatBody
		if i%10 == 0 {
			body = `{"messages":1}`
		}
		res, text, err := post(t.Context(), srv.URL+"/v1/chat/completions", body, map[string]string{headerRequestID: fmt.Sprint(i)})
		if err != nil {
			t.Fatal(err)
		}
		var in map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &in); err != nil {
			t.Fatal(err)
		}
		_, failed := in["error"]
		_, answered := in["choices"]
		if good := res.StatusCode == http.StatusOK; good != answered || good == failed {
			t.Errorf("status %d with %s", res.StatusCode, text)
		}
		seen[res.StatusCode]++
	}
	for _, status := range []int{200, 400, 429, 500} {
		if seen[status] == 0 {
			t.Errorf("no answer with status %d, so the test shows less than it should: %v", status, seen)
		}
	}
}

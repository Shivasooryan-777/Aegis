package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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

const chatPath = "/v1/chat/completions"

// newServer makes a Server that a test can still change before it is used.
func newServer(t *testing.T, providerURL string, change func(*config.Config)) (*Server, *safeBuffer) {
	t.Helper()
	cfg := config.Default()
	cfg.ProviderURL = providerURL + "/v1"
	cfg.TokensPerMinute = 0 // these fake providers report no usage; see tokens_test.go
	if change != nil {
		change(&cfg)
	}
	logs := &safeBuffer{}
	s, err := New(t.Context(), cfg, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, logs
}

// holding is a provider that reports each request it gets and keeps it until
// the test lets it go.
type holding struct {
	*httptest.Server
	arrived chan string   // the X-Name header
	finish  chan struct{} // one value ends one request; closing it ends all
}

func holdingProvider(t *testing.T) holding {
	h := holding{arrived: make(chan string, 1000), finish: make(chan struct{})}
	h.Server = provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h.arrived <- r.Header.Get("X-Name")
		select {
		case <-h.finish:
		case <-r.Context().Done():
		}
	})
	return h
}

type outcome struct {
	status int
	reason string
	header http.Header
	err    error
}

// ask sends one request in the background.
func ask(ctx context.Context, url, name string, priority config.Priority) chan outcome {
	done := make(chan outcome, 1)
	go func() {
		res, body, err := post(ctx, url+chatPath, goodBody, http.Header{"X-Name": {name}, headerPriority: {string(priority)}})
		if err != nil {
			done <- outcome{err: err}
			return
		}
		var in struct{ Reason string }
		_ = json.Unmarshal([]byte(body), &in)
		done <- outcome{res.StatusCode, in.Reason, res.Header, nil}
	}()
	return done
}

func logLines(t *testing.T, logs *safeBuffer) []map[string]any {
	t.Helper()
	var list []map[string]any
	for line := range strings.Lines(logs.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		list = append(list, m)
	}
	return list
}

func handling(s *Server, n int64) func() bool { return func() bool { return s.atOnce.Load() == n } }

func TestQueueFull(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths = 1, 0, config.QueueLengths{Interactive: 1, Agent: 1, Batch: 1}
	})
	running := ask(t.Context(), a.url, "first", config.Batch)
	<-p.arrived
	waitingBatch := ask(t.Context(), a.url, "waits", config.Batch)
	waitFor(t, "the line to fill", handling(a.server, 2))
	time.Sleep(20 * time.Millisecond) // it is counted a moment before it is in line
	got := <-ask(t.Context(), a.url, "refused", config.Batch)
	if got.status != 503 || got.reason != reasonQueueFull || got.header.Get("Retry-After") != "2" || got.header.Get(headerShouldRetry) != "" {
		t.Errorf("got %+v", got)
	}
	chat := ask(t.Context(), a.url, "chat", config.Interactive) // its own line is empty
	waitFor(t, "chat to wait", handling(a.server, 3))
	close(p.finish)
	for _, done := range []chan outcome{running, waitingBatch, chat} {
		if got := <-done; got.status != 200 {
			t.Errorf("got %+v", got)
		}
	}
	for range 2 {
		if name := <-p.arrived; name == "refused" {
			t.Error("the refused request reached the provider")
		}
	}
}

// Leaving the line works the same with the cancellation setting on and off.
func TestClientLeavesTheLine(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprint("cancellation ", cancel), func(t *testing.T) {
			p := holdingProvider(t)
			a := start(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat, c.CancelWhenClientLeaves = 1, 0, cancel })
			first := ask(t.Context(), a.url, "A", config.Batch)
			<-p.arrived
			ctx, leave := context.WithCancel(t.Context())
			left := ask(ctx, a.url, "B", config.Batch)
			waitFor(t, "B to wait", handling(a.server, 2))
			time.Sleep(20 * time.Millisecond)
			leave()
			<-left
			waitFor(t, "B to be removed", handling(a.server, 1))
			last := ask(t.Context(), a.url, "C", config.Batch)
			close(p.finish)
			if a, c := <-first, <-last; a.status != 200 || c.status != 200 {
				t.Errorf("A got %+v and C got %+v", a, c)
			}
			if name := <-p.arrived; name != "C" || len(p.arrived) != 0 {
				t.Errorf("the provider got %q after A, and %d more", name, len(p.arrived))
			}
			line := logLines(t, a.logs)[0]
			if line["reason"] != reasonClientLeft || line["provider_call"] != "not_sent" || line["wait_ms"].(float64) < 5 {
				t.Errorf("log: %v", line)
			}
		})
	}
}

// With cancellation off, an abandoned call keeps its place until it has ended.
func TestAbandonedCallKeepsItsPlace(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat, c.CancelWhenClientLeaves = 1, 0, false })
	ctx, leave := context.WithCancel(t.Context())
	left := ask(ctx, a.url, "A", config.Batch)
	<-p.arrived
	leave()
	<-left
	next := ask(t.Context(), a.url, "B", config.Batch)
	waitFor(t, "B to wait", handling(a.server, 2))
	time.Sleep(30 * time.Millisecond)
	if len(p.arrived) != 0 {
		t.Error("B started while A's call was still running")
	}
	p.finish <- struct{}{}
	<-p.arrived
	p.finish <- struct{}{}
	if got := <-next; got.status != 200 {
		t.Errorf("got %+v", got)
	}
}

func TestStoppingAnswersTheLine(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 })
	running := ask(t.Context(), a.url, "running", config.Interactive)
	<-p.arrived
	var waiting []chan outcome
	for _, priority := range []config.Priority{config.Interactive, config.Agent, config.Batch} {
		waiting = append(waiting, ask(t.Context(), a.url, "waiting", priority))
	}
	waitFor(t, "three to wait", handling(a.server, 4))
	a.server.StopQueue()
	waiting = append(waiting, ask(t.Context(), a.url, "too late", config.Interactive))
	for _, done := range waiting {
		if got := <-done; got.status != 503 || got.reason != reasonStopping || got.header.Get("Retry-After") != "1" {
			t.Errorf("got %+v", got)
		}
	}
	close(p.finish)
	if got := <-running; got.status != 200 {
		t.Errorf("the running call got %+v", got)
	}
	if len(p.arrived) != 0 {
		t.Errorf("%d requests reached the provider after stopping", len(p.arrived))
	}
}

// Requests answered with "stopping" must never have reached the provider.
func TestStoppingUnderLoad(t *testing.T) {
	var arrived atomic.Int64
	p := provider(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived.Add(1)
		time.Sleep(time.Millisecond)
	})
	a := start(t, p.URL, nil)
	var answered, stopped atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 10 {
				switch got := <-ask(t.Context(), a.url, "x", config.Agent); {
				case got.status == 200:
					answered.Add(1)
				case got.reason == reasonStopping:
					stopped.Add(1)
				default:
					t.Errorf("got %+v", got)
				}
			}
		})
	}
	waitFor(t, "some answers", func() bool { return answered.Load() > 30 })
	a.server.StopQueue()
	wg.Wait()
	if answered.Load() != arrived.Load() || stopped.Load() == 0 || answered.Load()+stopped.Load() != 200 {
		t.Errorf("%d answered, %d stopped, %d reached the provider", answered.Load(), stopped.Load(), arrived.Load())
	}
}

// The limit for writing a reply starts with the reply. It must not count the
// waiting, the call, or an earlier reply on the same connection.
func TestSlowRequestsGetTheirWholeAnswer(t *testing.T) {
	const limit = 60 * time.Millisecond
	answer := strings.Repeat("x", 300_000)
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(2 * limit)
		_, _ = io.WriteString(w, answer)
	})
	s, logs := newServer(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 })
	s.replyTime = limit
	srv := httptest.NewServer(s)
	defer srv.Close()
	for range 2 { // the second round uses the same connections again
		var wg sync.WaitGroup
		for range 2 { // one runs, one waits
			wg.Go(func() {
				res, body, err := post(t.Context(), srv.URL+chatPath, goodBody, http.Header{"Expect": {"100-continue"}})
				if err != nil || res.StatusCode != 200 || body != answer {
					t.Errorf("got %d bytes, %v", len(body), err)
				}
			})
		}
		wg.Wait()
		time.Sleep(2 * limit)
	}
	longest := 0.0
	for _, line := range logLines(t, logs) {
		longest = max(longest, line["wait_ms"].(float64))
		if line["reply_cut_off"] != false {
			t.Errorf("log: %v", line)
		}
	}
	if longest < 100 {
		t.Errorf("the longest wait was %v ms, too short for this test", longest)
	}
}

// pipeListener hands out in-memory connections, in which a write waits until
// the other side reads. Real connections have buffers of unknown size.
type pipeListener struct{ conns chan net.Conn }

func (l pipeListener) Accept() (net.Conn, error) {
	conn, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}
func (l pipeListener) Close() error   { return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// An app that never reads its reply is cut off, whether it is an answer from
// the provider or a refusal.
func TestAppThatDoesNotRead(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("x", 100_000)) })
	for path, reason := range map[string]string{chatPath: reasonForwarded, "/v1/models": reasonPath} {
		s, logs := newServer(t, p.URL, nil)
		s.replyTime = 50 * time.Millisecond
		l := pipeListener{make(chan net.Conn, 1)}
		srv := &http.Server{Handler: s}
		go func() { _ = srv.Serve(l) }()
		app, inside := net.Pipe()
		l.conns <- inside
		begun := time.Now()
		_, _ = fmt.Fprintf(app, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", path, len(goodBody), goodBody)
		waitFor(t, "the log line", func() bool { return logs.String() != "" })
		waitFor(t, "the request to end", handling(s, 0))
		time.Sleep(100 * time.Millisecond) // a small reply is only written after the handler
		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		if left, err := io.ReadAll(app); err != nil || len(left) > 5000 {
			t.Errorf("%s: read %d bytes, %v; want a closed connection", path, len(left), err)
		}
		line := logLines(t, logs)[0]
		if line["reason"] != reason || (reason == reasonForwarded && line["reply_cut_off"] != true) || time.Since(begun) > 3*time.Second {
			t.Errorf("%s: %v", path, line)
		}
		close(l.conns)
		_ = srv.Close()
		app.Close()
	}
}

// crashing plays a provider connection that crashes with a secret in its text.
type crashing struct{ inBody bool }

type crashingBody struct{}

func (crashingBody) Read([]byte) (int, error) { panic("SECRET-CRASH in the body") }
func (crashingBody) Close() error             { return nil }

func (c crashing) RoundTrip(*http.Request) (*http.Response, error) {
	if c.inBody {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: crashingBody{}}, nil
	}
	panic(errors.New("SECRET-CRASH before the answer"))
}

// halfWriter crashes after a part of the reply has been written.
type halfWriter struct{ http.ResponseWriter }

func (w halfWriter) Write(p []byte) (int, error) {
	_, _ = w.ResponseWriter.Write(p[:len(p)/2])
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	panic("SECRET-CRASH while writing")
}
func (w halfWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestCrash(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("x", 10_000)) })
	tests := []struct {
		name       string
		sender     http.RoundTripper // nil means the real one
		half       bool
		wantCall   string
		wantStatus float64 // in the log
		wantSite   string
	}{
		{"during the call", crashing{}, false, "crashed", 500, "proxy.crashing.RoundTrip:"},
		{"while reading the answer", crashing{inBody: true}, false, "crashed", 500, "proxy.crashingBody.Read:"},
		{"in the middle of the reply", nil, true, "finished", 200, "proxy.halfWriter.Write:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, logs := newServer(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 })
			if tt.sender != nil {
				s.sender = tt.sender
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.half {
					w = halfWriter{w}
				}
				s.ServeHTTP(w, r)
			}))
			goLogs := &safeBuffer{} // what Go's own server prints
			srv.Config.ErrorLog = log.New(goLogs, "", 0)
			srv.Start()
			defer srv.Close()
			// Twice with one place: a place that was not given back would block.
			for range 2 {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				res, body, err := post(ctx, srv.URL+chatPath+"?key=SECRET-KEY", `{"messages":["SECRET-PROMPT"]}`, nil)
				cancel()
				if tt.half {
					if !errors.Is(err, io.ErrUnexpectedEOF) || res != nil && res.StatusCode != 200 {
						t.Errorf("got %v, want a connection closed in the middle", err)
					}
				} else if err != nil || res.StatusCode != 500 || reasonOf(t, body) != reasonInternal || res.Header.Get(headerShouldRetry) != "false" {
					t.Errorf("got %v %s", err, body)
				}
			}
			waitFor(t, "two log lines", func() bool { return strings.Count(logs.String(), "\n") == 2 })
			for _, line := range logLines(t, logs) {
				site, _ := line["crashed_at"].(string)
				if line["reason"] != reasonInternal || line["level"] != "ERROR" || line["provider_call"] != tt.wantCall ||
					line["status"] != tt.wantStatus || line["reply_cut_off"] != tt.half || !strings.HasPrefix(site, tt.wantSite) {
					t.Errorf("log: %v", line)
				}
			}
			if all := logs.String() + goLogs.String(); strings.Contains(all, "SECRET") || goLogs.String() != "" {
				t.Errorf("logs: %s\nGo's own: %s", logs, goLogs)
			}
			if n := s.atOnce.Load(); n != 0 {
				t.Errorf("%d requests still counted", n)
			}
		})
	}
}

// A body over the limit still closes the connection, as Go does by itself.
func TestTooLargeClosesTheConnection(t *testing.T) {
	a := start(t, "http://127.0.0.1:1", func(c *config.Config) { c.MaxBodyBytes = 1000 })
	for _, chunked := range []bool{false, true} {
		var body io.Reader = strings.NewReader(strings.Repeat("x", 5000))
		if chunked {
			body = bufio.NewReader(body) // Go cannot tell how long this is
		}
		res, err := client.Post(a.url+chatPath, contentTypeJSON, body)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 413 || !res.Close {
			t.Errorf("chunked %v: status %d, connection closed %v", chunked, res.StatusCode, res.Close)
		}
	}
}

func TestReadAll(t *testing.T) {
	for _, tt := range []struct {
		length int64
		want   string
		ok     bool
	}{{5, "hello", true}, {-1, "hello", true}, {0, "", true}, {6, "", false}} {
		got, err := readAll(strings.NewReader("hello"), tt.length, 100)
		if (err == nil) != tt.ok || (tt.ok && string(got) != tt.want) {
			t.Errorf("length %d: %q, %v", tt.length, got, err)
		}
	}
}

// checkBodyByCopying is the check as it was before 2026-12-24. It is the measure
// of what must be accepted.
func checkBodyByCopying(body []byte) error {
	var in struct {
		Messages json.RawMessage `json:"messages"`
		Stream   bool            `json:"stream"`
	}
	if json.Unmarshal(body, &in) != nil {
		return errors.New("not valid")
	}
	var messages []json.RawMessage
	if json.Unmarshal(in.Messages, &messages) != nil || len(messages) == 0 {
		return errors.New("no messages")
	}
	if in.Stream {
		return errStreaming
	}
	return nil
}

func sameVerdict(t *testing.T, body []byte) {
	t.Helper()
	before, now := checkBodyByCopying(body), checkBody(body)
	if (before == nil) != (now == nil) || errors.Is(before, errStreaming) != errors.Is(now, errStreaming) {
		t.Errorf("%.200q: %v before, %v now", body, before, now)
	}
}

var bodies = []string{
	``, ` `, `null`, `[]`, `{}`, `{"messages":[{}]}`, `{"messages":[]}`, `{"messages": [ \n ] }`, `{"messages":[ 1 ]}`,
	`{"messages":null}`, `{"messages":[null]}`, `{"messages":{}}`, `{"messages":"[1]"}`, `{"messages":1}`, `{"messages":true}`,
	`{"messages":[1],"messages":[]}`, `{"messages":[],"messages":[1]}`, `{"messages":[1],"messages":null}`, `{"MESSAGES":[1]}`,
	`{"messages":[1],"stream":true}`, `{"messages":[1],"stream":null}`, `{"messages":[1],"stream":"yes"}`, `{"messages":[],"stream":true}`,
	`{"messages":[1],"stream":true,"stream":false}`, `{"messages":[1]} x`, `{"messages":[1}`, `{"messages":[1,]}`, `{"messages":[[]]}`,
	"\ufeff{\"messages\":[1]}", "{\"messages\":[\"\xff\"]}", "{\"messages\":\t\r\n[\t\r\n]}", "{\"messages\":[\"\x00\"]}",
	`{"a":{"messages":[1]}}`, `{"messages":[1],"a":{"messages":[]}}`, `[{"messages":[1]}]`,
}

func TestBodyCheckIsUnchanged(t *testing.T) {
	for _, body := range bodies {
		sameVerdict(t, []byte(body))
	}
	deep := strings.Repeat("[", 9_990) + strings.Repeat("]", 9_990)
	for _, body := range []string{deep, "[" + strings.Repeat("[", 20_000), strings.Repeat("[", 10_001) + strings.Repeat("]", 10_001)} {
		sameVerdict(t, []byte(`{"messages":`+body+`}`))
	}
}

func FuzzBodyCheckIsUnchanged(f *testing.F) {
	for _, body := range bodies {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) { sameVerdict(t, body) })
}

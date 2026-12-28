package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// systemError wraps an error number as Go does. Windows has its own numbers.
func systemError(windows int, other syscall.Errno) error {
	e := other
	if runtime.GOOS == "windows" {
		e = syscall.Errno(windows)
	}
	return &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("wsarecv", e)}
}

type slowError struct{}

func (slowError) Error() string   { return "SECRET slow" }
func (slowError) Timeout() bool   { return true }
func (slowError) Temporary() bool { return true }

func TestConnectionFailureWords(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"the system gave up waiting", systemError(10060, syscall.ETIMEDOUT), failedTimeout},
		{"the system refused", systemError(10061, syscall.ECONNREFUSED), failedRefused},
		{"reset", systemError(10054, syscall.ECONNRESET), failedReset},
		{"aborted", systemError(10053, syscall.ECONNABORTED), failedAborted},
		{"another number of the system", systemError(10065, syscall.EHOSTUNREACH), failedOther},
		{"Go's own time limit", slowError{}, failedTimeout},
		{"connecting took too long", &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, failedTimeout},
		{"name not found", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "SECRET", IsNotFound: true}}, failedNameLookup},
		{"name lookup too slow", &net.DNSError{IsTimeout: true}, failedNameLookup},
		{"certificate", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, failedCertificate},
		{"end of the data", io.EOF, failedClosedEarly},
		{"end in the middle", io.ErrUnexpectedEOF, failedClosedEarly},
		{"closed while idle", errors.New("http: server closed idle connection"), failedClosedEarly},
		{"anything else", errors.New("SECRET"), failedOther},
	} {
		for _, err := range []error{tt.err, fmt.Errorf("more: %w", tt.err)} {
			if got := connectionFailure(err); got != tt.want && !(tt.name == "closed while idle" && err != tt.err) {
				t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
			}
		}
	}
}

// Every kind of failure that can be made on this machine, through AEGIS. The
// log holds the word and nothing of Go's own text.
func TestConnectionFailuresAreLogged(t *testing.T) {
	read := func(r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }
	plain := func(h http.HandlerFunc) func(*testing.T) setup {
		return func(t *testing.T) setup { return start(t, provider(t, h).URL, nil) }
	}
	for _, tt := range []struct {
		want  string
		begin func(*testing.T) setup
	}{
		{failedRefused, func(t *testing.T) setup { return start(t, closedAddress(t), nil) }},
		{failedClosedEarly, plain(func(w http.ResponseWriter, r *http.Request) { read(r); drop(t, w, "") })},
		{failedClosedEarly, plain(func(w http.ResponseWriter, r *http.Request) {
			read(r)
			drop(t, w, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhalf")
		})},
		{failedReset, plain(func(w http.ResponseWriter, r *http.Request) {
			read(r)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.(*net.TCPConn).SetLinger(0) // closing now resets the connection
			conn.Close()
		})},
		{failedCertificate, func(t *testing.T) setup {
			fake, _ := httpsFake(t, "api.groq.com", func(http.ResponseWriter, *http.Request) {})
			return startReal(t, "groq", fake, x509.NewCertPool(), nil)
		}},
		{failedNameLookup, func(t *testing.T) setup {
			a := start(t, "http://127.0.0.1:1", nil)
			a.server.transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "SECRET-HOST"}}
			}
			return a
		}},
	} {
		t.Run(tt.want, func(t *testing.T) {
			a := tt.begin(t)
			res, body := mustPost(t, a.url+chatPath+"?key=SECRET-KEY", goodBody, http.Header{"Authorization": {"Bearer SECRET-KEY"}})
			if res.StatusCode != 502 || reasonOf(t, body) != reasonUnreachable {
				t.Fatalf("got %d %s", res.StatusCode, body)
			}
			line := lastRequest(t, a)
			if line["connection_failure"] != tt.want || line["connection_reused"] != false || line["reason"] != reasonUnreachable {
				t.Errorf("logged %v, reused %v", line["connection_failure"], line["connection_reused"])
			}
			for _, text := range []string{"SECRET", "127.0.0.1", "tcp", "groq", "x509", "wsarecv", "EOF"} {
				if strings.Contains(a.logs.String(), text) {
					t.Errorf("%q was logged", text)
				}
			}
		})
	}
}

// The case of the real runs as far as it can be played here: a kept-open
// connection breaks on its next use. The log shows how long it was unused.
func TestReusedConnectionThatBreaks(t *testing.T) {
	var calls atomic.Int64
	p := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	})
	a := start(t, p.URL, nil)
	mustPost(t, a.url+chatPath, goodBody, nil)
	time.Sleep(30 * time.Millisecond)
	if res, _ := mustPost(t, a.url+chatPath, goodBody, nil); res.StatusCode != 502 || calls.Load() != 2 {
		t.Fatalf("got %d after %d calls", res.StatusCode, calls.Load())
	}
	waitFor(t, "both log lines", func() bool { return strings.Count(a.logs.String(), `"msg":"request"`) == 2 })
	line := lastRequest(t, a)
	if line["connection_failure"] != failedReset || line["connection_reused"] != true || line["connection_idle_ms"].(float64) < 20 {
		t.Errorf("logged %v, reused %v, unused for %v ms", line["connection_failure"], line["connection_reused"], line["connection_idle_ms"])
	}
	t.Log(strings.Split(strings.TrimSpace(a.logs.String()), "\n")[1])
}

// silent is a provider that answers the call that opens a connection and goes
// silent on every later call over it, as if the connection had died unnoticed.
func silent(t *testing.T) *httptest.Server {
	var mu sync.Mutex
	known := map[string]bool{}
	return provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		again := known[r.RemoteAddr]
		known[r.RemoteAddr] = true
		mu.Unlock()
		if again {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
}

// A client that left, the app's deadline and AEGIS's own time limit end a call
// on purpose. They are not failures of the connection, also not on one that had
// died, and they keep their reasons.
func TestEndedOnPurposeIsNoConnectionFailure(t *testing.T) {
	for _, tt := range []struct {
		reason, call string
		limit        time.Duration // AEGIS's own
		deadline     string
		leave        time.Duration
	}{
		{reasonTimeout, "timed_out", 100 * time.Millisecond, "", 0},
		{reasonDeadline, "deadline", time.Minute, "100", 0},
		{reasonClientLeft, "cancelled", time.Minute, "", 100 * time.Millisecond},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			a := start(t, silent(t).URL, func(c *config.Config) { c.ProviderTimeout = config.Duration(tt.limit) })
			mustPost(t, a.url+chatPath, goodBody, nil)
			time.Sleep(30 * time.Millisecond) // the connection is unused
			ctx, h := t.Context(), http.Header{headerRunID: {"second"}}
			if tt.deadline != "" {
				h.Set(headerDeadline, tt.deadline)
			}
			if tt.leave > 0 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, tt.leave)
				defer stop()
			}
			res, body, err := post(ctx, a.url+chatPath, goodBody, h)
			if tt.leave > 0 != (err != nil) || err == nil && (res.StatusCode != 504 || reasonOf(t, body) != tt.reason) {
				t.Fatalf("got %s, %v", body, err)
			}
			waitFor(t, "both log lines", func() bool { return strings.Count(a.logs.String(), `"msg":"request"`) == 2 })
			line := lastRequest(t, a)
			for name, want := range map[string]any{"reason": tt.reason, "provider_call": tt.call, "connection_failure": "",
				"first_connection_failure": "", "connection_reused": true, "tries": 1.0} {
				if line[name] != want {
					t.Errorf("%s is %v, want %v", name, line[name], want)
				}
			}
			if idle := line["connection_idle_ms"].(float64); idle < 20 || idle > 5000 {
				t.Errorf("unused for %v ms, want about 30", idle)
			}
		})
	}
}

// With a short idle time, AEGIS opens a new connection and never meets the dead one.
func TestShortIdleTimeAvoidsADeadConnection(t *testing.T) {
	a := start(t, silent(t).URL, func(c *config.Config) {
		c.IdleConnectionTimeout = config.Duration(20 * time.Millisecond)
		c.ProviderTimeout = config.Duration(5 * time.Second)
	})
	for range 2 {
		if res, body := mustPost(t, a.url+chatPath, goodBody, nil); res.StatusCode != 200 {
			t.Fatalf("got %d %s", res.StatusCode, body)
		}
		time.Sleep(200 * time.Millisecond)
	}
	waitFor(t, "both log lines", func() bool { return strings.Count(a.logs.String(), `"msg":"request"`) == 2 })
	if line := lastRequest(t, a); line["connection_reused"] != false || line["connection_idle_ms"] != 0.0 {
		t.Errorf("reused %v after %v ms", line["connection_reused"], line["connection_idle_ms"])
	}
}

// The first failure stays visible when a second try works.
func TestFirstConnectionFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := inLab(t, nil, func(call int, _ string) step { return []step{{drop: true}, {status: 200}}[call-1] })
		l.save(1)
		l.ask(t.Context(), nil, goodBody)
		line := l.line("")
		if line["first_connection_failure"] != failedOther || line["connection_failure"] != "" || line["second_try"] != secondSent {
			t.Errorf("logged %v, then %v", line["first_connection_failure"], line["connection_failure"])
		}
	})
}

// The client leaves while the connection is still being opened. Go goes on with
// it in another goroutine, and it is ready only after the request has ended.
func TestClientLeavesWhileConnecting(t *testing.T) {
	p := provider(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	a := start(t, p.URL, nil)
	begun, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var first sync.Once
	a.server.transport.DialContext = func(_ context.Context, network, address string) (net.Conn, error) {
		mine := false
		first.Do(func() { mine = true })
		if mine {
			close(begun)
			<-goOn // pays no attention to the client
			defer close(done)
		}
		return net.Dial(network, address)
	}
	ctx, leave := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _, _ = post(ctx, a.url+chatPath, goodBody, nil)
	}()
	<-begun
	leave()
	<-ended
	line := lastRequest(t, a) // written before the connection is ready
	if line["reason"] != reasonClientLeft || line["connection_failure"] != "" || line["connection_reused"] != false {
		t.Errorf("logged %v, %q, reused %v", line["reason"], line["connection_failure"], line["connection_reused"])
	}
	close(goOn)
	<-done
	if res, _ := mustPost(t, a.url+chatPath, goodBody, nil); res.StatusCode != 200 {
		t.Errorf("the next request got %d", res.StatusCode)
	}
}

// lateHooks reports connections from other goroutines, during the call and long
// after it, which Go says may happen.
type lateHooks struct {
	wg    *sync.WaitGroup
	begun map[string]chan struct{} // for the calls whose client leaves, by X-Name
}

func (l lateHooks) RoundTrip(r *http.Request) (*http.Response, error) {
	hook := httptrace.ContextClientTrace(r.Context()).GotConn
	for i := range 4 {
		l.wg.Go(func() {
			for n := range 200 {
				if n%2 == i%2 {
					hook(httptrace.GotConnInfo{Reused: true, WasIdle: true, IdleTime: 7 * time.Millisecond})
				} else {
					hook(httptrace.GotConnInfo{})
				}
			}
		})
	}
	if begun := l.begun[r.Header.Get("X-Name")]; begun != nil {
		close(begun) // now the client may leave
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
}

// The race check on GitHub fails here if the hook and the request share
// anything without a lock. Without that check this test shows only that the two
// values belong together.
func TestHooksFromOtherGoroutines(t *testing.T) {
	a := start(t, "http://127.0.0.1:1", nil)
	var hooks, requests sync.WaitGroup
	begun := map[string]chan struct{}{}
	for i := range 20 {
		begun[fmt.Sprint(i)] = make(chan struct{})
	}
	a.server.sender = lateHooks{&hooks, begun}
	for name, started := range begun {
		requests.Go(func() { _, _, _ = post(t.Context(), a.url+chatPath, goodBody, nil) })
		requests.Go(func() {
			ctx, leave := context.WithCancel(t.Context())
			go func() { <-started; leave() }()
			_, _, _ = post(ctx, a.url+chatPath, goodBody, http.Header{"X-Name": {name}})
		})
	}
	requests.Wait()
	waitFor(t, "40 log lines", func() bool { return strings.Count(a.logs.String(), `"msg":"request"`) == 40 })
	hooks.Wait()
	for _, line := range logLines(t, a.logs) {
		if line["connection_reused"] != (line["connection_idle_ms"] == 7.0) {
			t.Errorf("reused %v after %v ms: from two different reports", line["connection_reused"], line["connection_idle_ms"])
		}
	}
}

// AEGIS speaks HTTP/1.1 even to a server that offers HTTP/2, because Go leaves
// HTTP/2 off for a transport with its own DialContext.
func TestNoHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ask := func(by *http.Transport) string {
		t.Helper()
		defer by.CloseIdleConnections()
		trust := x509.NewCertPool()
		trust.AddCert(srv.Certificate())
		by.TLSClientConfig = &tls.Config{RootCAs: trust}
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		res, err := by.RoundTrip(&http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		text, _ := io.ReadAll(res.Body)
		return string(text)
	}
	if got := ask(&http.Transport{ForceAttemptHTTP2: true}); got != "HTTP/2.0" {
		t.Fatalf("this server offers no HTTP/2 (%s), so the test shows nothing", got)
	}
	ours := newTransport(config.Default())
	if ours.ForceAttemptHTTP2 || ours.Protocols != nil || ours.TLSNextProto != nil || ours.DialContext == nil {
		t.Error("the transport now asks for other protocols")
	}
	if got := ask(ours); got != "HTTP/1.1" {
		t.Errorf("AEGIS spoke %s", got)
	}
}

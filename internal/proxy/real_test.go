package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// These tests play the real providers on this machine, over https and with the
// formats of their docs (read on 2026-12-28). Nothing leaves the laptop: every
// connection goes to the fake, whatever address AEGIS wants.

const (
	realKey  = "made-up-key-SECRET-0123456789"
	realBody = `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"SECRET-PROMPT hello"}]}`
)

// realProvider is one provider with its settings file and an answer as documented.
type realProvider struct {
	name, host, path string
	answer           string
	headers          map[string]string
	used             float64 // what AEGIS has to count for the answer
}

func realProviders() []realProvider {
	return []realProvider{
		{"groq", "api.groq.com", "/openai/v1/chat/completions",
			`{"id":"chatcmpl-1","object":"chat.completion","model":"qwen/qwen3.8-27b","choices":[{"index":0,"message":{"role":"assistant","content":"SECRET-ANSWER"},"finish_reason":"stop"}],` +
				`"usage":{"queue_time":0.037,"prompt_tokens":18,"prompt_time":0.0007,"completion_tokens":20,"completion_time":0.46,"total_tokens":38,"total_time":0.461},"x_groq":{"id":"req_1"}}`,
			map[string]string{"X-Ratelimit-Limit-Requests": "100", "X-Ratelimit-Limit-Tokens": "8000", "X-Ratelimit-Remaining-Tokens": "7962", "X-Ratelimit-Reset-Tokens": "7.66s"}, 38},
		{"openrouter", "openrouter.ai", "/api/v1/chat/completions",
			`{"id":"gen-1","provider":"Nvidia","model":"nvidia/nemotron-3.5-super-vl:free","choices":[{"message":{"role":"assistant","content":"SECRET-ANSWER"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":21,"completion_tokens":9,"total_tokens":30,"cost":0,"is_byok":false,"completion_tokens_details":{"reasoning_tokens":0}}}`,
			nil, 30},
		// Thinking that is only in the total still has to be counted.
		{"gemini", "generativelanguage.googleapis.com", "/v1beta/openai/chat/completions",
			`{"model":"gemini-3.5-flash-lite","choices":[{"message":{"role":"assistant","content":"SECRET-ANSWER"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":55}}`,
			nil, 55},
	}
}

// httpsFake is a server with a certificate for one host name. trust holds the
// certificate, for the clients that should accept it.
func httpsFake(t *testing.T, host string, h http.HandlerFunc) (srv *httptest.Server, trust *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	about := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	signed, err := x509.CreateCertificate(rand.Reader, about, about, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(signed)
	if err != nil {
		t.Fatal(err)
	}
	trust = x509.NewCertPool()
	trust.AddCert(cert)
	srv = httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused certificates are part of the tests
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{signed}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, trust
}

// startReal runs AEGIS with a provider's own settings file and address. Only
// the connection is led to the fake.
func startReal(t *testing.T, name string, fake *httptest.Server, trust *x509.CertPool, change func(*config.Config)) setup {
	t.Helper()
	cfg, err := config.Load("../../scenarios/aegis-real-" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(&cfg)
	}
	a := start(t, "http://127.0.0.1:1", func(c *config.Config) { *c = cfg })
	a.server.transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", fake.Listener.Addr().String())
	}
	// Only the list of trusted certificates is changed. The check stays on.
	a.server.transport.TLSClientConfig = &tls.Config{RootCAs: trust}
	return a
}

func bearer() http.Header {
	return http.Header{"Authorization": {"Bearer " + realKey}, "Content-Type": {"application/json"}, "X-Aegis-Priority": {"agent"}, "X-Aegis-Run-Id": {"r1"}}
}

// lastRequest is the log line of the latest request.
func lastRequest(t *testing.T, a setup) map[string]any {
	t.Helper()
	var last map[string]any
	waitFor(t, "the log line", func() bool {
		for _, text := range strings.Split(strings.TrimSpace(a.logs.String()), "\n") {
			var line map[string]any
			if json.Unmarshal([]byte(text), &line) == nil && line["msg"] == "request" {
				last = line
			}
		}
		return last != nil
	})
	return last
}

func TestRealProviderAddresses(t *testing.T) {
	type arrival struct{ host, path, key, aegis, body string }
	for _, p := range realProviders() {
		for _, slash := range []bool{false, true} {
			for _, path := range []string{"/v1/chat/completions", "/t/reports/v1/chat/completions"} {
				t.Run(fmt.Sprintf("%s, slash %v, %s", p.name, slash, path), func(t *testing.T) {
					arrivals := make(chan arrival, 5)
					fake, trust := httpsFake(t, p.host, func(w http.ResponseWriter, r *http.Request) {
						b, _ := io.ReadAll(r.Body)
						arrivals <- arrival{r.Host, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Aegis-Run-Id"), string(b)}
						for k, v := range p.headers {
							w.Header().Set(k, v)
						}
						_, _ = io.WriteString(w, p.answer)
					})
					a := startReal(t, p.name, fake, trust, func(c *config.Config) {
						c.ProviderURL = strings.TrimSuffix(c.ProviderURL, "/")
						if slash {
							c.ProviderURL += "/"
						}
					})
					res, body := mustPost(t, a.url+path, realBody, bearer())
					if res.StatusCode != 200 || body != p.answer {
						t.Fatalf("got %d %s", res.StatusCode, body)
					}
					for k, v := range p.headers {
						if res.Header.Get(k) != v {
							t.Errorf("%s did not reach the app", k)
						}
					}
					if n := len(arrivals); n != 1 {
						t.Fatalf("%d calls arrived, want 1", n)
					}
					if got, want := <-arrivals, (arrival{p.host, p.path, "Bearer " + realKey, "", realBody}); got != want {
						t.Errorf("got  %+v\nwant %+v", got, want)
					}
					if line := lastRequest(t, a); line["reservation"] != settledUsed || line["tokens_used"] != p.used {
						t.Errorf("settled as %v with %v tokens, want %v", line["reservation"], line["tokens_used"], p.used)
					}
				})
			}
		}
	}
}

// The key must not leave if the other side cannot prove who it is.
func TestCertificatesAreChecked(t *testing.T) {
	for _, tt := range []struct {
		name, host string
		trusted    bool
	}{{"unknown certificate", "api.groq.com", false}, {"certificate of another host", "example.com", true}} {
		t.Run(tt.name, func(t *testing.T) {
			fake, trust := httpsFake(t, tt.host, func(http.ResponseWriter, *http.Request) { t.Error("the request was sent") })
			if !tt.trusted {
				trust = nil // the usual list of the system
			}
			a := startReal(t, "groq", fake, trust, nil)
			res, body := mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
			if res.StatusCode != 502 || reasonOf(t, body) != reasonUnreachable {
				t.Errorf("got %d %s", res.StatusCode, body)
			}
		})
	}
}

// AEGIS follows no redirect, so the key cannot get to another address. The app
// gets the redirect as it is.
func TestRealRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			elsewhere := provider(t, func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") })
			fake, trust := httpsFake(t, "openrouter.ai", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", elsewhere.URL+"/v1/chat/completions")
				w.WriteHeader(status)
			})
			a := startReal(t, "openrouter", fake, trust, nil)
			res, _ := mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
			if res.StatusCode != status || res.Header.Get("Location") == "" {
				t.Errorf("the app got %d with Location %q", res.StatusCode, res.Header.Get("Location"))
			}
		})
	}
}

// AEGIS reads the wait from Retry-After alone. FINDING: a wait that is only in
// another header or in the body is not seen. The default is then 1 s; the
// settings for real providers make it 60 s.
func TestReal429(t *testing.T) {
	inAMinute := fmt.Sprint(time.Now().Add(40 * time.Second).UnixMilli())
	for _, tt := range []struct {
		name, provider string
		headers        map[string]string
		body           string
		usual, real    float64 // seconds of pause with the default and with the real settings
	}{
		{"Retry-After as a number", "groq", map[string]string{"Retry-After": "7"}, `{"error":{"message":"SECRET org_1","type":"tokens","code":"rate_limit_exceeded"}}`, 7, 7},
		{"no Retry-After", "groq", nil, `{"error":{"message":"SECRET","type":"tokens","code":"rate_limit_exceeded"}}`, 1, 60},
		{"only x-ratelimit-reset-tokens", "groq", map[string]string{"X-Ratelimit-Reset-Tokens": "7.66s"}, `{"error":{"message":"SECRET"}}`, 1, 60},
		{"only X-RateLimit-Reset in ms", "openrouter", map[string]string{"X-Ratelimit-Limit": "20", "X-Ratelimit-Remaining": "0", "X-Ratelimit-Reset": inAMinute}, `{"error":{"code":429,"message":"SECRET"}}`, 1, 60},
		{"only in the body", "gemini", nil, `[{"error":{"code":429,"message":"SECRET","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"34s"}]}}]`, 1, 60},
		{"a daily limit: an hour is cut to a minute", "groq", map[string]string{"Retry-After": "3600"}, `{"error":{"message":"SECRET","type":"requests","code":"rate_limit_exceeded"}}`, 60, 60},
	} {
		for _, usual := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, default pause %v", tt.name, usual), func(t *testing.T) {
				var host string
				for _, p := range realProviders() {
					if p.name == tt.provider {
						host = p.host
					}
				}
				calls := make(chan bool, 5)
				fake, trust := httpsFake(t, host, func(w http.ResponseWriter, _ *http.Request) {
					calls <- true
					for k, v := range tt.headers {
						w.Header().Set(k, v)
					}
					w.WriteHeader(429)
					_, _ = io.WriteString(w, tt.body)
				})
				want := tt.real
				a := startReal(t, tt.provider, fake, trust, func(c *config.Config) {
					if usual {
						c.PauseWithoutRetryAfter, want = config.Default().PauseWithoutRetryAfter, tt.usual
					}
				})
				res, body := mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
				if res.StatusCode != 429 || body != tt.body {
					t.Errorf("the app got %d %s", res.StatusCode, body)
				}
				line := lastRequest(t, a)
				if got := line["provider_pause_ms"]; got != want*1000 {
					t.Errorf("a pause of %v ms, want %v", got, want*1000)
				}
				if len(calls) != 1 || line["second_try"] != secondOff || line["tries"] != 1.0 {
					t.Errorf("%d calls, second try %v: one request has to be one call", len(calls), line["second_try"])
				}
				if line["reservation"] != settledReturned {
					t.Errorf("tokens %v", line["reservation"])
				}
			})
		}
	}
}

// FINDING, kept as it is today: AEGIS takes a 200 with an error inside for a
// success. The tokens stay reserved in full, in the tank and in the run, the
// breaker counts a good result, and nothing pauses even for a 429 inside.
func TestErrorInsideA200IsTakenForASuccess(t *testing.T) {
	const body = `{"error":{"code":429,"message":"SECRET"},"user_id":"SECRET"}`
	fake, trust := httpsFake(t, "openrouter.ai", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	a := startReal(t, "openrouter", fake, trust, func(c *config.Config) {
		c.Breaker.On, c.Breaker.Results, c.Breaker.MinResults = true, 2, 2
	})
	for i := range 3 { // with a breaker that opens after 2 failures
		res, got := mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
		if res.StatusCode != 200 || got != body {
			t.Fatalf("call %d: the app got %d %s", i, res.StatusCode, got)
		}
	}
	waitFor(t, "3 log lines", func() bool { return strings.Count(a.logs.String(), `"msg":"request"`) == 3 })
	line := lastRequest(t, a)
	want := map[string]any{"reason": "forwarded", "reservation": settledNoUsage, "tokens_used": 0.0, "provider_pause_ms": 0.0, "second_try": "", "run_calls": 3.0}
	for name, v := range want {
		if line[name] != v {
			t.Errorf("%s is %v, want %v", name, line[name], v)
		}
	}
	// The state is taken when a call is accepted: two earlier calls still count in full.
	if each := line["tokens_reserved"].(float64); line["run_tokens_used"] != 2*each {
		t.Errorf("the run was charged %v tokens for 2 calls of %v", line["run_tokens_used"], each)
	}
	if strings.Contains(a.logs.String(), `"msg":"breaker"`) || !a.server.queue.BreakerClosed() {
		t.Error("the breaker saw a failure")
	}
}

// Errors of any form reach the app unchanged, and their tokens come back.
func TestRealErrors(t *testing.T) {
	for _, tt := range []struct {
		name, provider, host string
		status               int
		body                 string
		settled              string
	}{
		{"Groq, unknown model", "groq", "api.groq.com", 404, `{"error":{"message":"SECRET","type":"invalid_request_error","code":"model_not_found"}}`, settledReturned},
		{"Groq, wrong key", "groq", "api.groq.com", 401, `{"error":{"message":"SECRET","type":"invalid_request_error","code":"invalid_api_key"}}`, settledReturned},
		{"OpenRouter, no credits", "openrouter", "openrouter.ai", 402, `{"error":{"code":402,"message":"SECRET"}}`, settledReturned},
		{"Gemini, error in a list", "gemini", "generativelanguage.googleapis.com", 400, `[{"error":{"code":400,"message":"SECRET","status":"INVALID_ARGUMENT"}}]`, settledReturned},
		{"not JSON", "groq", "api.groq.com", 503, "<html>SECRET</html>", settledReturned},
		{"200 that is not JSON", "groq", "api.groq.com", 200, "<html>SECRET</html>", settledNoUsage},
		{"empty 200", "groq", "api.groq.com", 200, "", settledNoUsage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake, trust := httpsFake(t, tt.host, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			a := startReal(t, tt.provider, fake, trust, nil)
			res, body := mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
			if res.StatusCode != tt.status || body != tt.body {
				t.Errorf("the app got %d %s", res.StatusCode, body)
			}
			if line := lastRequest(t, a); line["reservation"] != tt.settled || line["tries"] != 1.0 {
				t.Errorf("settled as %v after %v tries", line["reservation"], line["tries"])
			}
		})
	}
}

// AEGIS adds 64 to a run without a limit, in the field each provider knows.
func TestRealAddedLimit(t *testing.T) {
	fields := map[string]string{"groq": "max_completion_tokens", "openrouter": "max_tokens", "gemini": "max_tokens"}
	for _, p := range realProviders() {
		t.Run(p.name, func(t *testing.T) {
			bodies := make(chan string, 2)
			fake, trust := httpsFake(t, p.host, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bodies <- string(b)
				_, _ = io.WriteString(w, p.answer)
			})
			a := startReal(t, p.name, fake, trust, nil)
			res, _ := mustPost(t, a.url+"/v1/chat/completions", `{"model":"m","messages":["hi"]}`, bearer())
			if want := `{"` + fields[p.name] + `":64,"model":"m","messages":["hi"]}`; <-bodies != want {
				t.Errorf("not the wanted body %s", want)
			}
			if res.Header.Get(headerAddedLimit) != "64" {
				t.Error("the app was not told")
			}
		})
	}
}

// FINDING: the log shows the reservation as one number and the use as one
// number. Input and answer are not shown apart.
func TestLogHasNoSeparateInput(t *testing.T) {
	p := realProviders()[0]
	fake, trust := httpsFake(t, p.host, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, p.answer) })
	a := startReal(t, p.name, fake, trust, nil)
	mustPost(t, a.url+"/v1/chat/completions", realBody, bearer())
	line := lastRequest(t, a)
	input, answer, err := estimateParts([]byte(realBody), 64)
	if err != nil || line["tokens_reserved"] != float64(input+answer) || line["tokens_used"] != 38.0 {
		t.Errorf("reserved %v, used %v", line["tokens_reserved"], line["tokens_used"])
	}
	for name := range line {
		if strings.Contains(name, "input") || strings.Contains(name, "prompt") {
			t.Errorf("%s: the log says more than docs/PROVIDERS.md reports", name)
		}
	}
}

// A made-up key goes through every way a call can end. It must not be in the log.
func TestRealKeyIsNeverLogged(t *testing.T) {
	echo := func(status int, header bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if header {
				w.Header().Set("X-Echo", r.Header.Get("Authorization"))
				w.Header().Set("Location", "https://example.com/?key="+realKey)
				w.Header().Set("Retry-After", realKey)
			}
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"type":%q,"message":%q}}`, realKey, realKey, r.Header.Get("Authorization"))
		}
	}
	for _, tt := range []struct {
		name   string
		answer http.HandlerFunc
		sender http.RoundTripper
		body   string
		reason string
	}{
		{"answered", echo(200, true), nil, realBody, reasonForwarded},
		{"redirect", echo(307, true), nil, realBody, reasonForwarded},
		{"wrong key", echo(401, true), nil, realBody, reasonForwarded},
		{"429", echo(429, true), nil, realBody, reasonForwarded},
		{"500", echo(500, true), nil, realBody, reasonForwarded},
		{"connection dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, nil, realBody, reasonUnreachable},
		{"refused by AEGIS", echo(200, false), nil, `{"messages":[],"key":"` + realKey + `"}`, reasonBadRequest},
		{"crash", echo(200, false), crashWithKey{}, realBody, reasonInternal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake, trust := httpsFake(t, "api.groq.com", tt.answer)
			a := startReal(t, "groq", fake, trust, nil)
			if tt.sender != nil {
				a.server.sender = tt.sender
			}
			mustPost(t, a.url+"/v1/chat/completions?key="+realKey, tt.body, bearer())
			if line := lastRequest(t, a); line["reason"] != tt.reason {
				t.Errorf("reason %v, want %s", line["reason"], tt.reason)
			}
			if logs := a.logs.String(); strings.Contains(logs, realKey) || strings.Contains(logs, "SECRET") {
				t.Error("a secret was logged")
			}
		})
	}
}

type crashWithKey struct{}

func (crashWithKey) RoundTrip(r *http.Request) (*http.Response, error) {
	panic("crash with " + r.Header.Get("Authorization"))
}

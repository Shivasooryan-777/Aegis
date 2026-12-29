package metrics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func read(p http.Handler, method, path, host string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = host
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w
}

func newPages(now func() Now) (*Pages, *Registry) {
	r := New([]string{"agents"}, time.Now)
	return NewPages(r, now), r
}

func quiet() Now { return Now{} }

func TestWhoMayRead(t *testing.T) {
	p, _ := newPages(quiet)
	for _, tt := range []struct {
		method, host string
		status       int
	}{
		{"GET", "127.0.0.1:8080", 200}, {"GET", "localhost:8080", 200}, {"GET", "LOCALHOST", 200}, {"GET", "127.0.0.1", 200}, {"HEAD", "localhost", 200},
		{"GET", "evil.example:8080", 403}, {"GET", "127.0.0.1.evil.example", 403}, {"GET", "localhost.evil.example:8080", 403},
		{"GET", "", 403}, {"GET", "192.168.1.5:8080", 403}, {"GET", "0.0.0.0:8080", 403}, {"POST", "evil.example", 403},
		{"POST", "localhost:8080", 405}, {"PUT", "localhost:8080", 405}, {"DELETE", "localhost:8080", 405}, {"OPTIONS", "localhost:8080", 405},
	} {
		for _, path := range []string{pathText, pathPage, pathData} {
			w := read(p, tt.method, path, tt.host)
			if w.Code != tt.status {
				t.Errorf("%s %s for %q: %d, want %d", tt.method, path, tt.host, w.Code, tt.status)
			}
			h := w.Header()
			for name := range h {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Errorf("%s allows other websites: %s", path, name)
				}
			}
			if !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || h.Get("Cache-Control") != "no-store" ||
				h.Get("X-Content-Type-Options") != "nosniff" || (w.Code == 405) != (h.Get("Allow") != "") {
				t.Errorf("%s %s: headers %v", tt.method, path, h)
			}
			if tt.status != 200 && strings.Contains(w.Body.String(), "aegis_") {
				t.Error("numbers in a refusal")
			}
		}
	}
	for path, want := range map[string]bool{"/metrics": true, "/status": true, "/status/data": true, "/": false, "/metrics/": false,
		"/status/": false, "/v1/chat/completions": false, "/t/metrics/v1/chat/completions": false, "/favicon.ico": false} {
		if p.Has(path) != want {
			t.Errorf("Has(%s) is %v", path, !want)
		}
	}
}

// The page brings everything along, and its rules allow its own script.
func TestPageNeedsNothingElse(t *testing.T) {
	for _, word := range []string{"http:", "https:", "//cdn", "@import", "url(", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write",
		"eval(", " style=", " onclick=", " onload="} {
		if strings.Contains(page, word) {
			t.Errorf("the page contains %q", word)
		}
	}
	if n := strings.Count(page, "<script"); n != 1 || strings.Count(page, "<script>") != 1 || strings.Count(page, "<style>") != 1 {
		t.Errorf("%d scripts", n)
	}
	if strings.Contains(page, "\r") {
		t.Error("the page has line ends that the browser would change before it checks the fingerprint")
	}
	for _, bad := range []string{"unsafe-inline", "unsafe-eval", "*"} {
		if strings.Contains(policy, bad) {
			t.Errorf("the policy has %s", bad)
		}
	}
	// Every field that the page asks for by name must be in the data.
	p, _ := newPages(quiet)
	data := read(p, "GET", pathData, "localhost").Body.String()
	for _, m := range regexp.MustCompile(`\b(?:d|p|c|t|r|chat|agents|batch|group|minute|total|answer|wait|provider)\.([a-z_]+)\b[^(]`).FindAllStringSubmatch(page, -1) {
		known := strings.Contains(data, `"`+m[1]+`":`)
		if !known && !strings.Contains("words reason minute total chat map length replaceChildren", m[1]) {
			t.Errorf("the page uses %q, which is not in the data", m[0])
		}
	}
}

func TestPageData(t *testing.T) {
	p, r := newPages(func() Now {
		return Now{Waiting: [3]int{0, 1, 90}, Longest: [3]time.Duration{0, time.Second, 65 * time.Second}, Running: [3]int{2, 1, 1},
			Places: 7, Kept: 3, Tokens: 4200, TokenStock: 9500, Pause: 800 * time.Millisecond, Requests: 95, MostAtOnce: 280}
	})
	r.Count(answered(700))
	r.Count(Record{Reason: "forwarded", Status: 500, Tenant: "x", Priority: "interactive", Reservation: "returned", CallStatus: 500, Tries: 1})
	r.Count(Record{Reason: "queue_full", Status: 503, Tenant: "x", Priority: "batch"})
	r.Count(Record{Reason: "client_left", Tenant: "x", Priority: "batch", WaitMs: 3000})
	var v view
	if err := json.Unmarshal(read(p, "GET", pathData, "localhost").Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	chat, batch := v.Groups[0].Minute, v.Groups[2]
	if chat.Requests != 2 || chat.Answered != 1 || chat.Errors != 1 || chat.Refused != 0 || !strings.HasPrefix(chat.Answer.Half, "about") {
		t.Errorf("chat: %+v", chat)
	}
	if batch.Waiting != 90 || batch.Longest != "65 s" || batch.Total.Refused != 1 || batch.Total.Left != 1 || batch.Before != 1 || batch.After != 0 {
		t.Errorf("batch: %+v", batch)
	}
	if len(v.Refusals) != 1 || v.Refusals[0].Words == "" || v.Refusals[0].Total != 1 || v.Refusals[0].Chat != 0 {
		t.Errorf("refusals: %+v", v.Refusals)
	}
	if v.Provider.Calls != 4 || v.Provider.Pause != "0.80 s" || v.Provider.Breaker != "off" || len(v.Provider.Results) != 7 {
		t.Errorf("provider: %+v", v.Provider)
	}
}

func TestReadersCannotPileUp(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	p, _ := newPages(func() Now { arrived <- struct{}{}; <-release; return Now{} })
	done := make(chan int, mostReaders)
	for range mostReaders {
		go func() { done <- read(p, "GET", pathText, "localhost").Code }()
		<-arrived
	}
	if w := read(p, "GET", pathText, "localhost"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("one too many got %d", w.Code)
	}
	close(release)
	for range mostReaders {
		if code := <-done; code != 200 {
			t.Errorf("a reader got %d", code)
		}
	}
	if w := read(p, "GET", pathPage, "localhost"); w.Code != 200 {
		t.Errorf("afterwards: %d", w.Code)
	}
}

func TestCrashWhileReading(t *testing.T) {
	p, _ := newPages(func() Now { panic("SECRET") })
	for range mostReaders + 1 { // each one gives its turn back
		for _, path := range []string{pathText, pathData} {
			if w := read(p, "GET", path, "localhost"); w.Code != 500 || strings.Contains(w.Body.String(), "SECRET") {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
		}
	}
}

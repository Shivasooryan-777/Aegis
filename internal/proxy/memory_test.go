package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

const mib = 1 << 20

// heapInUse is the memory that is really in use, after a clean-up.
func heapInUse() float64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapAlloc)
}

// stuckWriter plays an app that does not read its answer.
type stuckWriter struct {
	header http.Header
	stuck  chan struct{}
	letGo  chan struct{}
}

func (w *stuckWriter) Header() http.Header { return w.header }
func (w *stuckWriter) WriteHeader(int)     {}
func (w *stuckWriter) Write(p []byte) (int, error) {
	w.stuck <- struct{}{}
	<-w.letGo
	return len(p), nil
}

// stuckBody gives the body but for its last byte, and then waits.
type stuckBody struct {
	data  io.Reader
	stuck chan struct{}
	letGo chan struct{}
}

func (b *stuckBody) Read(p []byte) (int, error) {
	n, err := b.data.Read(p)
	if err == io.EOF {
		b.stuck <- struct{}{}
		<-b.letGo
	}
	return n, err
}
func (b *stuckBody) Close() error { return nil }

type oneAnswer struct{ body func() io.ReadCloser }

func (o oneAnswer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: o.body()}, nil
}

// TestMemoryPerRequest holds 20 of the largest requests in each state and
// measures what one costs. The limits are the calculated ones in
// docs/DESIGN.md section 3.1. Run it with -v to see the figures.
func TestMemoryPerRequest(t *testing.T) {
	const requests = 20
	large := []byte(`{"messages":["` + strings.Repeat("x", mib-17) + `"]}`)
	answer := bytes.Repeat([]byte("x"), 2*mib)

	tests := []struct {
		name       string
		calculated float64 // MiB
	}{
		{"being read", 1.25}, {"waiting", 1.25}, {"call, answer arriving", 5.75}, {"being answered", 2.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stuck, letGo := make(chan struct{}, requests), make(chan struct{})
			places := requests
			if tt.name == "waiting" {
				places = 1
			}
			s, _ := newServer(t, "http://127.0.0.1:1", func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = places, 0 })
			s.sender = oneAnswer{func() io.ReadCloser {
				if tt.name == "being answered" {
					return io.NopCloser(bytes.NewReader(answer))
				}
				return &stuckBody{bytes.NewReader(answer), stuck, letGo}
			}}
			send := func() {
				var body io.ReadCloser = io.NopCloser(bytes.NewReader(large))
				if tt.name == "being read" {
					body = &stuckBody{bytes.NewReader(large[:mib-1]), stuck, letGo}
				}
				r := httptest.NewRequest(http.MethodPost, chatPath, body)
				r.ContentLength = int64(len(large))
				r.Header.Set("X-Large", strings.Repeat("h", 60_000)) // its own copy, as in real requests
				var w http.ResponseWriter = httptest.NewRecorder()
				if tt.name == "being answered" {
					w = &stuckWriter{http.Header{}, stuck, letGo}
				}
				s.ServeHTTP(w, r)
			}
			if tt.name == "waiting" { // one more takes the only place
				go send()
				<-stuck
			}
			before := heapInUse()
			for range requests {
				go send()
			}
			if tt.name == "waiting" {
				waitFor(t, "all to wait", handling(s, requests+1))
				time.Sleep(200 * time.Millisecond)
			} else {
				for range requests {
					<-stuck
				}
			}
			each := (heapInUse() - before) / requests / mib
			t.Logf("%-22s calculated %.2f MiB, measured %.2f MiB each", tt.name, tt.calculated, each)
			if each > tt.calculated {
				t.Errorf("more than calculated")
			}
			close(letGo)
			waitFor(t, "all to end", handling(s, 0))
		})
	}
}

// A body made of very many tiny items must not cost many times its size.
func TestMemoryOfTheBodyCheck(t *testing.T) {
	body := []byte(`{"messages":[` + strings.Repeat("0,", mib/2-10) + `0]}`)
	cost := func(check func([]byte) error) float64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := check(body); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		return float64(after.TotalAlloc-before.TotalAlloc) / mib
	}
	old, now := cost(checkBodyByCopying), cost(checkBody)
	t.Logf("checking %.1f MiB of tiny items takes %.2f MiB; before it took %.1f MiB", float64(len(body))/mib, now, old)
	if now > 0.25 {
		t.Errorf("the check took %.2f MiB", now)
	}
}

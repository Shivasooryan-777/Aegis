package proxy

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// askAs sends a request for a tenant.
func askAs(ctx context.Context, url, name, tenant string, priority config.Priority) chan outcome {
	return ask(ctx, url+"/t/"+tenant, name, priority)
}

// A cap of 1 shows the order: chat overtakes a batch request that came sooner.
func TestChatGoesAhead(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) { c.MaxCallsAtOnce, c.PlacesKeptForChat = 1, 0 })
	done := []chan outcome{ask(t.Context(), a.url, "running", config.Batch)}
	<-p.arrived
	for i, q := range []struct {
		name     string
		priority config.Priority
	}{{"batch", config.Batch}, {"agent", config.Agent}, {"chat", config.Interactive}} {
		done = append(done, ask(t.Context(), a.url, q.name, q.priority))
		waitFor(t, q.name+" to wait", handling(a.server, int64(i+2)))
		time.Sleep(20 * time.Millisecond) // it is counted a moment before it is in line
	}
	close(p.finish)
	for _, got := range done {
		if o := <-got; o.status != 200 {
			t.Errorf("got %+v", o)
		}
	}
	for _, want := range []string{"chat", "agent", "batch"} {
		if got := <-p.arrived; got != want {
			t.Errorf("the provider got %q, want %q", got, want)
		}
	}
	turns := map[string]string{}
	for _, line := range logLines(t, a.logs) {
		turns[line["priority"].(string)] = line["turn"].(string)
	}
	if turns["interactive"] != "chat" || turns["agent"] != "share" || turns["batch"] != "share" {
		t.Errorf("turns in the log: %v", turns)
	}
}

func TestPushedOut(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.QueueLengths.Batch = 1, 0, 2
	})
	running := askAs(t.Context(), a.url, "running", "greedy", config.Batch)
	<-p.arrived
	stays := askAs(t.Context(), a.url, "stays", "greedy", config.Batch)
	waitFor(t, "the line", handling(a.server, 2))
	time.Sleep(20 * time.Millisecond)
	out := askAs(t.Context(), a.url, "out", "greedy", config.Batch)
	waitFor(t, "the line to fill", handling(a.server, 3))
	time.Sleep(30 * time.Millisecond)
	other := askAs(t.Context(), a.url, "other", "small", config.Batch)
	got := <-out
	if got.status != 503 || got.reason != reasonQueueFull || got.header.Get("Retry-After") == "" || got.header.Get(headerShouldRetry) != "" {
		t.Errorf("the request that was pushed out got %+v", got)
	}
	waitFor(t, "the log line", func() bool { return a.logs.String() != "" })
	line := logLines(t, a.logs)[0]
	if line["reason"] != reasonQueueFull || line["pushed_out"] != true || line["wait_ms"].(float64) < 20 || line["provider_call"] != "not_sent" {
		t.Errorf("log: %v", line)
	}
	close(p.finish)
	for _, done := range []chan outcome{running, stays, other} {
		if got := <-done; got.status != 200 {
			t.Errorf("got %+v", got)
		}
	}
	for range 2 {
		if name := <-p.arrived; name == "out" {
			t.Error("the request that was pushed out reached the provider")
		}
	}
}

// Overdue work goes ahead of chat that never stops coming.
func TestOverdueThroughTheProxy(t *testing.T) {
	p := provider(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(5 * time.Millisecond)
	})
	a := start(t, p.URL, func(c *config.Config) {
		c.MaxCallsAtOnce, c.PlacesKeptForChat, c.OverdueAfter = 1, 0, config.Duration(100*time.Millisecond)
	})
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	for range 4 {
		go func() {
			defer func() { ended <- struct{}{} }()
			for ctx.Err() == nil {
				<-ask(ctx, a.url, "chat", config.Interactive)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	got := <-ask(t.Context(), a.url, "batch", config.Batch)
	stop()
	for range 4 {
		<-ended
	}
	if got.status != 200 {
		t.Errorf("batch got %+v", got)
	}
	for _, line := range logLines(t, a.logs) {
		if line["priority"] == "batch" && (line["turn"] != "overdue" || line["wait_ms"].(float64) < 99) {
			t.Errorf("log: %v", line)
		}
	}
}

// With 4 of 7 places kept for chat, batch gets the other 3.
func TestPlacesKeptForChat(t *testing.T) {
	p := holdingProvider(t)
	a := start(t, p.URL, func(c *config.Config) { c.PlacesKeptForChat = 4 })
	var done []chan outcome
	for range 4 {
		done = append(done, ask(t.Context(), a.url, "batch", config.Batch))
	}
	for range 3 {
		<-p.arrived
	}
	waitFor(t, "all four", handling(a.server, 4))
	time.Sleep(50 * time.Millisecond)
	if n := len(p.arrived); n != 0 {
		t.Errorf("%d batch requests took a place kept for chat", n)
	}
	done = append(done, ask(t.Context(), a.url, "chat", config.Interactive))
	if name := <-p.arrived; name != "chat" {
		t.Errorf("the provider got %q", name)
	}
	close(p.finish)
	for _, got := range done {
		if o := <-got; o.status != 200 {
			t.Errorf("got %+v", o)
		}
	}
}

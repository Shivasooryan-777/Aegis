package proxy

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// A's client leaves during its call while B waits. B may go early only when
// that call has ended, and only if the provider was all right.
func TestEarlyTurnThroughTheProxy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cancel bool
		status int // what the provider answers to A, if it gets that far
		turn   string
	}{
		{"cancellation on", true, 200, "overdue"},
		{"cancellation off", false, 200, "overdue"},
		{"cancellation off, provider says 429", false, 429, "share"},
		{"cancellation off, provider says 500", false, 500, "share"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			arrived, finish := make(chan string, 2), make(chan struct{})
			p := provider(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				name := r.Header.Get("X-Name")
				arrived <- name
				if name == "A" {
					select {
					case <-finish:
						w.WriteHeader(tt.status)
					case <-r.Context().Done():
					}
				}
			})
			// One of the two places is kept for chat and stays free.
			a := start(t, p.URL, func(c *config.Config) {
				c.MaxCallsAtOnce, c.PlacesKeptForChat, c.CancelWhenClientLeaves = 2, 1, tt.cancel
				c.OverdueAfter = config.Duration(time.Hour)
			})
			ctx, leave := context.WithCancel(t.Context())
			left := ask(ctx, a.url, "A", config.Batch)
			<-arrived
			next := ask(t.Context(), a.url, "B", config.Batch)
			waitFor(t, "B to wait", handling(a.server, 2))
			time.Sleep(20 * time.Millisecond)
			leave()
			<-left
			if !tt.cancel {
				time.Sleep(50 * time.Millisecond)
				if len(arrived) != 0 {
					t.Error("B started while A's call was still running")
				}
				close(finish)
			}
			if got := <-next; got.status != 200 {
				t.Errorf("B got %+v", got)
			}
			waitFor(t, "both log lines", handling(a.server, 0))
			waitFor(t, "both log lines", func() bool { return len(logLines(t, a.logs)) == 2 })
			for _, line := range logLines(t, a.logs) {
				if line["reason"] == reasonForwarded && line["turn"] != tt.turn {
					t.Errorf("B had the turn %q, want %q", line["turn"], tt.turn)
				}
			}
		})
	}
}

package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

func TestRoute(t *testing.T) {
	tests := []struct {
		path, tenant string
		ok           bool
	}{
		{"/v1/chat/completions", "", true},
		{"/t/reports/v1/chat/completions", "reports", true},
		{"/t//v1/chat/completions", "", false},
		{"/t/a/b/v1/chat/completions", "", false},
		{"/v1/models", "", false},
		{"/v1/chat/completions/", "", false},
		{"//v1/chat/completions", "", false},
		{"/", "", false},
	}
	for _, tt := range tests {
		tenant, ok := route(tt.path)
		if ok != tt.ok || (ok && tenant != tt.tenant) {
			t.Errorf("%s: got %q, %v", tt.path, tenant, ok)
		}
	}
}

func TestReadLabels(t *testing.T) {
	cfg := config.Default()
	cfg.Tenants = map[string]config.Tenant{"reports": {Priority: config.Batch}, "bots": {Priority: config.Agent}}
	tests := []struct {
		name       string
		pathTenant string
		headers    map[string]string
		want       Request
		bad        bool
	}{
		{name: "nothing set", want: Request{"default", config.Interactive, false, "", 30 * time.Second}},
		{name: "all headers", headers: map[string]string{headerTenant: "x", headerPriority: "agent", headerRunID: "run-1", headerDeadline: "1500"},
			want: Request{"x", config.Agent, true, "run-1", 1500 * time.Millisecond}},
		{name: "tenant in the path", pathTenant: "reports", want: Request{"reports", config.Batch, true, "", 5 * time.Minute}},
		{name: "header tenant wins, with its priority", pathTenant: "reports", headers: map[string]string{headerTenant: "bots"},
			want: Request{"bots", config.Agent, true, "", 2 * time.Minute}},
		{name: "header priority wins", pathTenant: "reports", headers: map[string]string{headerPriority: "interactive"},
			want: Request{"reports", config.Interactive, true, "", 30 * time.Second}},
		{name: "unknown tenant is unlabelled", pathTenant: "new", want: Request{"new", config.Interactive, false, "", 30 * time.Second}},
		{name: "misspelled priority", headers: map[string]string{headerPriority: "batc"}, bad: true},
		{name: "bad tenant", headers: map[string]string{headerTenant: "a b"}, bad: true},
		{name: "long tenant", headers: map[string]string{headerTenant: strings.Repeat("a", 65)}, bad: true},
		{name: "run ID with a space", headers: map[string]string{headerRunID: "a b"}, bad: true},
		{name: "long run ID", headers: map[string]string{headerRunID: strings.Repeat("a", 129)}, bad: true},
		{name: "deadline of 0", headers: map[string]string{headerDeadline: "0"}, bad: true},
		{name: "deadline is not a number", headers: map[string]string{headerDeadline: "30s"}, bad: true},
		{name: "deadline too long", headers: map[string]string{headerDeadline: "3600001"}, bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			got, err := readLabels(h, tt.pathTenant, cfg)
			if (err != nil) != tt.bad || got != tt.want {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

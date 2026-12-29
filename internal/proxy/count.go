package proxy

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/metrics"
)

// recordOf is the part of a result that is also counted. The log line takes
// these values from the record too, so the log and the counters cannot differ.
func recordOf(res *result, took time.Duration) metrics.Record {
	return metrics.Record{
		Reason: res.reason, Status: res.status, TimeMs: took.Milliseconds(), WaitMs: res.waited.Milliseconds(),
		Reserved: res.reserved, Used: res.used, Reservation: res.settled,
		Tenant: res.request.Tenant, Priority: string(res.request.Priority),
		// Requests refused before their labels were read are not "unlabelled".
		NoLabel:    res.request.Tenant != "" && !res.request.Labelled,
		CallStatus: res.providerStatus, ErrorIn200: res.errorIn200, Failure: res.failure, CallMs: res.took.Milliseconds(),
		Repeat: res.repeat, Tries: res.tries, SecondTry: res.second,
		FirstStatus: res.firstStatus, FirstCode: res.firstErrorCode, FirstFailure: res.firstFailure, FirstMs: res.firstTook.Milliseconds(),
		CutOff: res.cutOff,
	}
}

// countSafely counts one request. The app has its answer and the log its line
// by now, so if counting crashes, only the numbers on the page suffer.
func (s *Server) countSafely(rec metrics.Record) {
	defer func() {
		if recover() == nil {
			return
		}
		if s.uncounted.Add(1) == 1 { // once is enough; the page says how many
			s.log.LogAttrs(context.Background(), slog.LevelError, "counting failed", slog.String("crashed_at", crashSite()))
		}
	}()
	s.count(rec)
}

// moment is what the pages show about right now. Nothing changes by looking.
func (s *Server) moment() metrics.Now {
	see := s.queue.Snapshot()
	now := metrics.Now{Waiting: see.Waiting, Longest: see.Longest, Running: see.Running,
		Places: s.cfg.MaxCallsAtOnce, Kept: s.cfg.PlacesKeptForChat,
		Requests: int(s.atOnce.Load()), MostAtOnce: s.cfg.MaxRequestsAtOnce,
		Pause: see.Pause, Breaker: string(see.Breaker), NotCounted: s.uncounted.Load()}
	if s.cfg.TokensPerMinute > 0 {
		now.Tokens, now.TokenStock = see.Tokens, s.budget.Largest(0)
	}
	return now
}

// namedTenants are the tenants that the settings name anywhere.
func namedTenants(cfg config.Config) []string {
	names := slices.Collect(maps.Keys(cfg.Tenants))
	for _, rule := range cfg.RunRules {
		names = append(names, rule.Tenant)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// TenantsWithoutRow is the number of named tenants that the metrics have to
// count together with the unknown ones.
func TenantsWithoutRow(cfg config.Config) int {
	return max(len(namedTenants(cfg))-metrics.MostTenants, 0)
}

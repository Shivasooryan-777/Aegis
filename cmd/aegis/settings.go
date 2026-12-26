package main

import (
	"log/slog"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

// ruleForLog is one run rule. A number that the rule does not set is left out:
// it comes from another rule or from the budget of every run.
type ruleForLog struct {
	Tenant     string `json:"tenant"`
	StartsWith string `json:"run_id_starts_with,omitempty"`
	MaxCalls   int    `json:"max_calls,omitempty"`
	MaxTokens  int    `json:"max_tokens,omitempty"`
	MaxTime    string `json:"max_time,omitempty"`
}

// settingsForLog lists the settings that shape a result, so that the log of a
// run shows what it was made with. Settings are picked one by one: a new one
// that must stay private cannot get in by accident.
func settingsForLog(cfg config.Config) []slog.Attr {
	size, refill, floor := cfg.Limits().TokenTank()
	rules := []ruleForLog{}
	for _, r := range cfg.RunRules {
		rule := ruleForLog{Tenant: r.Tenant, StartsWith: r.StartsWith, MaxCalls: r.MaxCalls, MaxTokens: r.MaxTokens}
		if r.MaxTime > 0 {
			rule.MaxTime = time.Duration(r.MaxTime).String()
		}
		rules = append(rules, rule)
	}
	return []slog.Attr{
		slog.Bool("cancel_when_client_leaves", cfg.CancelWhenClientLeaves),
		slog.Int("max_calls_at_once", cfg.MaxCallsAtOnce),
		slog.Int("places_kept_for_chat", cfg.PlacesKeptForChat),
		slog.Int("tokens_per_minute", cfg.TokensPerMinute), // the provider's limit
		slog.Int("token_tank_size", size),                  // this and the next two are after the margin
		slog.Float64("token_refill_per_minute", refill),
		slog.Int64("token_floor", floor),
		slog.Int("tokens_kept_for_chat", cfg.TokensKeptForChat),
		slog.Int("run_max_calls", cfg.RunBudget.MaxCalls),
		slog.Int("run_max_tokens", cfg.RunBudget.MaxTokens),
		slog.String("run_max_time", time.Duration(cfg.RunBudget.MaxTime).String()),
		slog.Int("run_rules", len(rules)),
		slog.Any("run_rule_list", rules),
		slog.Int("identical_tool_calls", cfg.IdenticalToolCalls),
		slog.Bool("repeat_limit_on", cfg.RepeatLimit.On),
		slog.Int("repeat_limit_percent", cfg.RepeatLimit.Percent),
		slog.Int("repeat_limit_most_saved", cfg.RepeatLimit.MostSaved),
		slog.Int("repeat_limit_kept_for_chat", cfg.RepeatLimit.KeptForChat),
		slog.Bool("second_try_on", cfg.SecondTry.On),
		slog.Bool("breaker_on", cfg.Breaker.On),
		slog.String("agent_retry_after", time.Duration(cfg.RepeatLimit.AgentRetryAfter).String()),
	}
}

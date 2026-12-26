// Package config holds AEGIS's settings, their defaults and their checks.
// It never holds a provider key: AEGIS passes on the key each app sends.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
	"github.com/Shivasooryan-777/Aegis/internal/runguard"
)

// Priority says how urgent a request is.
type Priority string

const (
	Interactive Priority = "interactive"
	Agent       Priority = "agent"
	Batch       Priority = "batch"
)

// Valid reports whether p is one of the three known priorities.
func (p Priority) Valid() bool { return p == Interactive || p == Agent || p == Batch }

// Duration is a length of time written as text, such as "30s" or "2m".
type Duration time.Duration

// UnmarshalText is called by the JSON package to read a Duration.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("%q is not a length of time such as \"30s\" or \"2m\"", text)
	}
	*d = Duration(v)
	return nil
}

// Tenant holds the settings of one tenant.
type Tenant struct {
	Priority Priority `json:"priority"`
}

// Deadlines are used when the app does not send its own.
type Deadlines struct {
	Interactive Duration `json:"interactive"`
	Agent       Duration `json:"agent"`
	Batch       Duration `json:"batch"`
}

// For returns the default deadline of a priority.
func (d Deadlines) For(p Priority) time.Duration {
	switch p {
	case Agent:
		return time.Duration(d.Agent)
	case Batch:
		return time.Duration(d.Batch)
	default:
		return time.Duration(d.Interactive)
	}
}

// QueueLengths says how many requests of each priority may wait for a turn.
type QueueLengths struct {
	Interactive int `json:"interactive"`
	Agent       int `json:"agent"`
	Batch       int `json:"batch"`
}

// RunBudget is what one agent run may use.
type RunBudget struct {
	MaxCalls  int      `json:"max_calls"`
	MaxTokens int      `json:"max_tokens"`
	MaxTime   Duration `json:"max_time"`
}

// RunRule gives some runs of a tenant their own budget. Without a start text it
// is for all runs of the tenant. A number that is left out comes from the
// tenant's own rule, or else from run_budget.
type RunRule struct {
	Tenant     string `json:"tenant"`
	StartsWith string `json:"run_id_starts_with"`
	RunBudget
}

// SecondTry is about the one retry that AEGIS makes by itself.
type SecondTry struct {
	On          bool     `json:"on"`
	LongestWait Duration `json:"longest_wait"` // if the provider does not say how long
}

// RepeatLimit is about all repeats, by AEGIS and by apps.
type RepeatLimit struct {
	On            bool     `json:"on"`
	Percent       int      `json:"percent"`       // of the originals
	MostSaved     int      `json:"most_saved"`    // also the most requests between their two tries
	KeptForChat   int      `json:"kept_for_chat"` // of the saved ones
	UnsentKeptFor Duration `json:"unsent_kept_for"`
	MostUnsent    int      `json:"most_unsent"`
	// What an agent is told when its repeat is refused; 0 makes the refusal final,
	// as it always is for chat and batch. A final one would end a whole agent run.
	AgentRetryAfter Duration `json:"agent_retry_after"`
}

// Breaker is about a provider that is failing.
type Breaker struct {
	On             bool     `json:"on"`
	Results        int      `json:"results"`
	MinResults     int      `json:"min_results"`
	FailurePercent int      `json:"failure_percent"`
	ResultsExpire  Duration `json:"results_expire"`
	OpenFor        Duration `json:"open_for"`
	TestsToClose   int      `json:"tests_to_close"`
	TestHandOver   Duration `json:"test_hand_over"`
	TimeForTests   Duration `json:"time_for_tests"` // added to Retry-After
	// The most whole seconds that chance adds to Retry-After; 0 switches it off.
	RetryAfterSpread Duration `json:"retry_after_spread"`
}

// The answer limits that AEGIS can add to a request.
const (
	FieldMaxTokens     = "max_tokens"
	FieldMaxCompletion = "max_completion_tokens"
)

// Config is every setting. The names in quotes are the names in the file.
type Config struct {
	Port                   int               `json:"port"`
	ProviderURL            string            `json:"provider_url"`
	ProviderTimeout        Duration          `json:"provider_timeout"` // for the whole call
	CancelWhenClientLeaves bool              `json:"cancel_when_client_leaves"`
	MaxBodyBytes           int64             `json:"max_body_bytes"`
	MaxAnswerBytes         int64             `json:"max_answer_bytes"`
	MaxCallsAtOnce         int               `json:"max_calls_at_once"`    // provider calls
	PlacesKeptForChat      int               `json:"places_kept_for_chat"` // of those calls
	OverdueAfter           Duration          `json:"overdue_after"`        // then agents or batch go ahead of chat
	AgentStartsPerBatch    int               `json:"agent_starts_per_batch_start"`
	TokensKeptForChat      int               `json:"tokens_kept_for_chat"`
	TokensPerMinute        int               `json:"tokens_per_minute"` // the provider's limit; 0 switches the budget off
	TokenStock             int               `json:"token_stock"`       // the most tokens that the provider lets you save up
	RequestsPerMinute      int               `json:"requests_per_minute"`
	RequestStock           int               `json:"request_stock"`
	LimitMarginPercent     int               `json:"limit_margin_percent"` // stay this far below the provider's limits
	StartStockPercent      int               `json:"start_stock_percent"`
	DefaultAnswerTokens    int               `json:"default_answer_tokens"`     // reserved if the request sets no limit
	PauseWithoutRetryAfter Duration          `json:"pause_without_retry_after"` // after a provider 429
	LongestProviderPause   Duration          `json:"longest_provider_pause"`
	DeepestTokenDebt       Duration          `json:"deepest_token_debt"`   // as the time it takes to refill
	CallDebtPercent        int               `json:"call_debt_percent"`    // of a full tank, for one call
	RunBudget              RunBudget         `json:"run_budget"`           // for each agent run
	RunRules               []RunRule         `json:"run_rules"`            // the longest match wins
	RunForgottenAfter      Duration          `json:"run_forgotten_after"`  // without a call
	MaxRuns                int               `json:"max_runs"`             // remembered at once
	IdenticalToolCalls     int               `json:"identical_tool_calls"` // in a row, then refuse; 0 switches the check off
	UserMessageResetsLoop  bool              `json:"user_message_resets_loop"`
	AddedLimitField        string            `json:"added_limit_field"` // for requests in a run without a limit
	SecondTry              SecondTry         `json:"second_try"`
	RepeatLimit            RepeatLimit       `json:"repeat_limit"`
	Breaker                Breaker           `json:"breaker"`
	QueueLengths           QueueLengths      `json:"queue_lengths"`
	MaxRequestsAtOnce      int               `json:"max_requests_at_once"` // laptop safety stop
	MaxIdleConnections     int               `json:"max_idle_connections"`
	IdleConnectionTimeout  Duration          `json:"idle_connection_timeout"`
	DefaultPriority        Priority          `json:"default_priority"`
	Deadlines              Deadlines         `json:"deadlines"`
	Tenants                map[string]Tenant `json:"tenants"`
}

// Default returns the settings used when the file does not set them.
func Default() Config {
	return Config{
		Port:                   8080,
		ProviderURL:            "http://127.0.0.1:8090/v1",
		ProviderTimeout:        Duration(60 * time.Second),
		CancelWhenClientLeaves: true,
		MaxBodyBytes:           1 << 20,
		MaxAnswerBytes:         2 << 20,
		MaxCallsAtOnce:         7,
		PlacesKeptForChat:      3,
		OverdueAfter:           Duration(5 * time.Second),
		AgentStartsPerBatch:    2,
		TokensKeptForChat:      4000,
		TokensPerMinute:        120_000,
		TokenStock:             10_000,
		RequestsPerMinute:      0,
		RequestStock:           10,
		LimitMarginPercent:     5,
		StartStockPercent:      100,
		DefaultAnswerTokens:    1024,
		PauseWithoutRetryAfter: Duration(time.Second),
		LongestProviderPause:   Duration(time.Minute),
		DeepestTokenDebt:       Duration(20 * time.Second),
		CallDebtPercent:        100,
		RunBudget:              RunBudget{MaxCalls: 100, MaxTokens: 200_000, MaxTime: Duration(30 * time.Minute)},
		RunRules:               []RunRule{},
		RunForgottenAfter:      Duration(30 * time.Minute),
		MaxRuns:                10_000,
		IdenticalToolCalls:     5,
		UserMessageResetsLoop:  true,
		AddedLimitField:        FieldMaxTokens,
		SecondTry:              SecondTry{On: true, LongestWait: Duration(500 * time.Millisecond)},
		RepeatLimit: RepeatLimit{On: true, Percent: 10, MostSaved: 20, KeptForChat: 10,
			UnsentKeptFor: Duration(2 * time.Minute), MostUnsent: 10_000, AgentRetryAfter: Duration(5 * time.Second)},
		// Off since the simulations in docs/DESIGN.md section 3.7.
		Breaker: Breaker{On: false, Results: 20, MinResults: 10, FailurePercent: 50, ResultsExpire: Duration(time.Minute),
			OpenFor: Duration(3 * time.Second), TestsToClose: 2, TestHandOver: Duration(10 * time.Second), TimeForTests: Duration(3 * time.Second)},
		QueueLengths:          QueueLengths{Interactive: 50, Agent: 50, Batch: 100},
		MaxRequestsAtOnce:     280,
		MaxIdleConnections:    50,
		IdleConnectionTimeout: Duration(30 * time.Second),
		DefaultPriority:       Interactive,
		Deadlines: Deadlines{
			Interactive: Duration(30 * time.Second),
			Agent:       Duration(2 * time.Minute),
			Batch:       Duration(5 * time.Minute),
		},
	}
}

// Load reads the settings file at path. An empty path means the defaults.
func Load(path string) (Config, error) {
	c := Default()
	if path == "" {
		return c, errors.Join(c.Validate(), c.checkRoom())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("reading settings: %w", err)
	}
	if err := parse(data, &c); err != nil {
		return Config{}, fmt.Errorf("settings file %s: %w", path, err)
	}
	if err := errors.Join(c.Validate(), c.checkRoom()); err != nil {
		return Config{}, fmt.Errorf("settings file %s: %w", path, err)
	}
	return c, nil
}

// parse fills c from JSON. Settings that are not in the file keep their value.
func parse(data []byte, c *Config) error {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // some Windows editors add this mark
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields() // a misspelled setting is an error, not silence
	if err := d.Decode(c); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("there is extra text after the settings")
	}
	return nil
}

// roomOutsideQueue is kept for requests that are being read or answered.
const roomOutsideQueue = 50

// checkRoom makes sure that a full line is reported as a full line. If the
// safety stop were lower than all the lines together, it would answer instead.
func (c Config) checkRoom() error {
	needed := c.QueueLengths.Interactive + c.QueueLengths.Agent + c.QueueLengths.Batch + c.MaxCallsAtOnce + c.RepeatLimit.MostSaved + roomOutsideQueue
	if c.MaxRequestsAtOnce < needed {
		return fmt.Errorf("max_requests_at_once must be at least %d: all queue_lengths, max_calls_at_once, most_saved of repeat_limit and %d more", needed, roomOutsideQueue)
	}
	return nil
}

// Validate reports every problem at once.
func (c Config) Validate() error {
	var problems []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			problems = append(problems, fmt.Errorf(format, args...))
		}
	}
	check(c.Port >= 0 && c.Port <= 65535, "port must be from 0 to 65535")
	if err := c.checkProviderURL(); err != nil {
		problems = append(problems, err)
	}
	check(c.ProviderTimeout > 0, "provider_timeout must be above 0")
	check(c.MaxBodyBytes > 0 && c.MaxBodyBytes <= 64<<20, "max_body_bytes must be from 1 to 67108864")
	check(c.MaxAnswerBytes > 0 && c.MaxAnswerBytes <= 64<<20, "max_answer_bytes must be from 1 to 67108864")
	check(c.MaxCallsAtOnce > 0 && c.MaxCallsAtOnce <= 100, "max_calls_at_once must be from 1 to 100")
	// Agents and batch need at least one place that is not kept for chat.
	check(c.PlacesKeptForChat >= 0 && c.PlacesKeptForChat < max(c.MaxCallsAtOnce, 1),
		"places_kept_for_chat must be 0 or more and lower than max_calls_at_once")
	check(c.OverdueAfter > 0 && c.OverdueAfter <= Duration(time.Hour), "overdue_after must be above 0 and at most 1h")
	check(c.AgentStartsPerBatch > 0 && c.AgentStartsPerBatch <= 100, "agent_starts_per_batch_start must be from 1 to 100")
	check(c.TokensKeptForChat >= 0, "tokens_kept_for_chat must be 0 or more")
	c.checkLimits(check)
	c.checkRuns(check)
	c.checkRetries(check)
	for _, length := range []int{c.QueueLengths.Interactive, c.QueueLengths.Agent, c.QueueLengths.Batch} {
		check(length > 0 && length <= 1000, "every length in queue_lengths must be from 1 to 1000")
	}
	check(c.MaxRequestsAtOnce > 0 && c.MaxRequestsAtOnce <= 1000, "max_requests_at_once must be from 1 to 1000")
	check(c.MaxIdleConnections > 0 && c.MaxIdleConnections <= 1000, "max_idle_connections must be from 1 to 1000")
	check(c.IdleConnectionTimeout > 0, "idle_connection_timeout must be above 0")
	check(c.DefaultPriority.Valid(), "default_priority must be interactive, agent or batch")
	check(c.Deadlines.Interactive > 0 && c.Deadlines.Agent > 0 && c.Deadlines.Batch > 0, "every deadline must be above 0")
	for name, tenant := range c.Tenants {
		check(ValidTenant(name), "tenant name %q: %s", name, TenantRule)
		check(tenant.Priority.Valid(), "tenant %q: priority must be interactive, agent or batch", name)
	}
	return errors.Join(problems...)
}

// checkLimits checks the token and request budgets.
func (c Config) checkLimits(check func(ok bool, format string, args ...any)) {
	const most = budget.MaxNumber
	margin := min(max(c.LimitMarginPercent, 0), 90)
	check(c.LimitMarginPercent == margin, "limit_margin_percent must be from 0 to 90")
	check(c.StartStockPercent >= 0 && c.StartStockPercent <= 100, "start_stock_percent must be from 0 to 100")
	check(c.TokensPerMinute >= 0 && c.TokensPerMinute <= most, "tokens_per_minute must be from 0 to %d (0 is off)", most)
	check(c.RequestsPerMinute >= 0 && c.RequestsPerMinute <= most, "requests_per_minute must be from 0 to %d (0 is off)", most)
	check(c.TokenStock > 0 && c.TokenStock <= most, "token_stock must be from 1 to %d", most)
	check(c.RequestStock > 0 && c.RequestStock <= most, "request_stock must be from 1 to %d", most)
	check(c.DefaultAnswerTokens > 0 && c.DefaultAnswerTokens <= most, "default_answer_tokens must be from 1 to %d", most)
	if c.TokensPerMinute > 0 {
		size := budget.Size(c.TokenStock, margin)
		check(c.TokensKeptForChat < size, "tokens_kept_for_chat must be lower than token_stock minus the margin (%d)", size)
		check(c.DefaultAnswerTokens < size, "default_answer_tokens must be lower than token_stock minus the margin (%d)", size)
	}
	if c.RequestsPerMinute > 0 {
		check(budget.Size(c.RequestStock, margin) > 0, "request_stock is too small: less than 1 is left after the margin")
	}
	check(c.PauseWithoutRetryAfter > 0, "pause_without_retry_after must be above 0")
	check(c.LongestProviderPause >= c.PauseWithoutRetryAfter && c.LongestProviderPause <= Duration(time.Hour),
		"longest_provider_pause must be at least pause_without_retry_after and at most 1h")
	check(c.DeepestTokenDebt > 0 && c.DeepestTokenDebt <= Duration(time.Hour), "deepest_token_debt must be above 0 and at most 1h")
	check(c.CallDebtPercent > 0 && c.CallDebtPercent <= 1000, "call_debt_percent must be from 1 to 1000")
}

// checkRuns checks the budgets of agent runs and the loop check.
func (c Config) checkRuns(check func(ok bool, format string, args ...any)) {
	const most = runguard.MaxNumber
	b := c.RunBudget
	check(b.MaxCalls > 0 && b.MaxCalls <= most, "run_budget: max_calls must be from 1 to %d", most)
	check(b.MaxTokens > c.DefaultAnswerTokens && b.MaxTokens <= most, "run_budget: max_tokens must be above default_answer_tokens and at most %d", most)
	check(b.MaxTime > 0 && b.MaxTime <= Duration(24*time.Hour), "run_budget: max_time must be above 0 and at most 24h")
	check(len(c.RunRules) <= 1000, "there can be at most 1000 run_rules")
	type match struct{ tenant, start string }
	seen := map[match]bool{}
	for i, r := range c.RunRules {
		check(ValidTenant(r.Tenant), "run_rules, number %d: tenant: %s", i+1, TenantRule)
		check(ValidRunID(r.StartsWith), "run_rules, number %d: run_id_starts_with: %s", i+1, RunIDRule)
		check(r.RunBudget != RunBudget{}, "run_rules, number %d sets no budget", i+1)
		check(r.MaxCalls >= 0 && r.MaxCalls <= most, "run_rules, number %d: max_calls must be from 1 to %d", i+1, most)
		check(r.MaxTokens == 0 || (r.MaxTokens > c.DefaultAnswerTokens && r.MaxTokens <= most), "run_rules, number %d: max_tokens must be above default_answer_tokens and at most %d", i+1, most)
		check(r.MaxTime >= 0 && r.MaxTime <= Duration(24*time.Hour), "run_rules, number %d: max_time must be above 0 and at most 24h", i+1)
		check(!seen[match{r.Tenant, r.StartsWith}], "run_rules, number %d is for the same runs as an earlier one", i+1)
		seen[match{r.Tenant, r.StartsWith}] = true
	}
	check(c.RunForgottenAfter >= Duration(time.Second) && c.RunForgottenAfter <= Duration(24*time.Hour), "run_forgotten_after must be from 1s to 24h")
	check(c.MaxRuns > 0 && c.MaxRuns <= 100_000, "max_runs must be from 1 to 100000")
	check(c.IdenticalToolCalls == 0 || (c.IdenticalToolCalls >= 2 && c.IdenticalToolCalls <= 100), "identical_tool_calls must be from 2 to 100, or 0 for no check")
	check(c.AddedLimitField == FieldMaxTokens || c.AddedLimitField == FieldMaxCompletion, "added_limit_field must be %s or %s", FieldMaxTokens, FieldMaxCompletion)
}

// checkRetries checks the second try, the limit on repeats and the breaker.
func (c Config) checkRetries(check func(ok bool, format string, args ...any)) {
	hour := Duration(time.Hour)
	check(c.SecondTry.LongestWait > 0 && c.SecondTry.LongestWait <= hour, "second_try: longest_wait must be above 0 and at most 1h")
	r := c.RepeatLimit
	check(r.Percent >= 1 && r.Percent <= 100, "repeat_limit: percent must be from 1 to 100")
	check(r.MostSaved >= 1 && r.MostSaved <= 500, "repeat_limit: most_saved must be from 1 to 500")
	check(r.KeptForChat >= 0 && r.KeptForChat < max(r.MostSaved, 1), "repeat_limit: kept_for_chat must be 0 or more and lower than most_saved")
	check(r.UnsentKeptFor > 0 && r.UnsentKeptFor <= hour, "repeat_limit: unsent_kept_for must be above 0 and at most 1h")
	check(r.MostUnsent >= 1 && r.MostUnsent <= 100_000, "repeat_limit: most_unsent must be from 1 to 100000")
	check(r.AgentRetryAfter >= 0 && r.AgentRetryAfter <= Duration(time.Minute) && r.AgentRetryAfter%Duration(time.Second) == 0,
		"repeat_limit: agent_retry_after must be whole seconds from 0s to 1m")
	b := c.Breaker
	check(b.Results >= 1 && b.Results <= 1000, "breaker: results must be from 1 to 1000")
	check(b.MinResults >= 1 && b.MinResults <= max(b.Results, 1), "breaker: min_results must be from 1 to results")
	check(b.FailurePercent >= 1 && b.FailurePercent <= 100, "breaker: failure_percent must be from 1 to 100")
	check(b.ResultsExpire > 0 && b.ResultsExpire <= hour, "breaker: results_expire must be above 0 and at most 1h")
	check(b.OpenFor > 0 && b.OpenFor <= Duration(time.Minute), "breaker: open_for must be above 0 and at most 1m")
	check(b.TestsToClose >= 1 && b.TestsToClose <= 100, "breaker: tests_to_close must be from 1 to 100")
	check(b.TestHandOver > 0 && b.TestHandOver <= hour, "breaker: test_hand_over must be above 0 and at most 1h")
	check(b.TimeForTests >= 0 && b.TimeForTests <= Duration(time.Minute), "breaker: time_for_tests must be from 0s to 1m")
	check(b.RetryAfterSpread >= 0 && b.RetryAfterSpread <= Duration(time.Minute) && b.RetryAfterSpread%Duration(time.Second) == 0,
		"breaker: retry_after_spread must be whole seconds from 0s to 1m")
}

// Allowance are the settings of the limit on repeats.
func (c Config) Allowance() retry.AllowanceSettings {
	r := c.RepeatLimit
	return retry.AllowanceSettings{On: r.On, Percent: r.Percent, Max: r.MostSaved, KeptForChat: r.KeptForChat}
}

// BreakerRules are the settings of the circuit breaker.
func (c Config) BreakerRules() retry.BreakerSettings {
	b := c.Breaker
	return retry.BreakerSettings{Results: b.Results, MinResults: b.MinResults, Percent: b.FailurePercent, Expire: time.Duration(b.ResultsExpire),
		OpenFor: time.Duration(b.OpenFor), Successes: b.TestsToClose, HandOver: time.Duration(b.TestHandOver), TestTime: time.Duration(b.TimeForTests)}
}

// Limits are the settings of the token and request budget.
func (c Config) Limits() budget.Settings {
	return budget.Settings{
		TokensPerMinute: c.TokensPerMinute, TokenStock: c.TokenStock,
		RequestsPerMinute: c.RequestsPerMinute, RequestStock: c.RequestStock,
		MarginPercent: c.LimitMarginPercent, StartPercent: c.StartStockPercent,
		Debt: time.Duration(c.DeepestTokenDebt), CallDebtPercent: c.CallDebtPercent,
	}
}

// Runs are the settings of the run guard.
func (c Config) Runs() runguard.Settings {
	budgetOf := func(b RunBudget) runguard.Budget {
		return runguard.Budget{Calls: b.MaxCalls, Tokens: b.MaxTokens, Time: time.Duration(b.MaxTime)}
	}
	set := runguard.Settings{Default: budgetOf(c.RunBudget), Idle: time.Duration(c.RunForgottenAfter), MaxRuns: c.MaxRuns}
	for _, r := range c.RunRules {
		set.Rules = append(set.Rules, runguard.Rule{Tenant: r.Tenant, Prefix: r.StartsWith, Budget: budgetOf(r.RunBudget)})
	}
	return set
}

// DebtOutlastsChat tells whether the deepest token debt takes as long to refill
// as live chat may wait. All chat could then miss its deadline.
func (c Config) DebtOutlastsChat() (refill time.Duration, tooLong bool) {
	refill = c.Limits().LongestDebt()
	return refill, refill >= time.Duration(c.Deadlines.Interactive)
}

func (c Config) checkProviderURL() error {
	// The address itself is left out of these messages, in case someone put a
	// password in it.
	u, err := url.Parse(c.ProviderURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("provider_url must be an address such as https://api.example.com/v1")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("provider_url must not contain a user name, password, ? or #")
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme == "http" && !local {
		return errors.New("provider_url must use https, because keys would travel unprotected (http is allowed on this machine)")
	}
	if local && u.Port() == strconv.Itoa(c.Port) {
		return errors.New("provider_url points back at AEGIS itself")
	}
	return nil
}

// RunIDRule explains ValidRunID.
const RunIDRule = "at most 128 plain characters without spaces"

// ValidRunID reports whether id can be a run ID, or its start. Empty is fine.
func ValidRunID(id string) bool {
	return len(id) <= 128 && !strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r > '~' })
}

// TenantRule explains ValidTenant.
const TenantRule = "use 1 to 64 letters, digits, dots, dashes or underscores"

// ValidTenant reports whether name can be a tenant name.
func ValidTenant(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	allowed := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"
	return strings.Trim(name, allowed) == ""
}

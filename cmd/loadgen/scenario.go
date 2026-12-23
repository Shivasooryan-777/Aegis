package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

// Hard stops. A scenario cannot raise them.
const (
	maxConnections = 50
	maxLength      = 2 * time.Minute
	maxAttempts    = 5000
	loopRepeats    = 5 // identical tool calls in a row that AEGIS will allow
)

// frozenHash is the hash of the scenario that was frozen after tuning. It is
// recorded in docs/TARGETS.md. Results with another load cannot be compared.
const frozenHash = "86dd5ab91258a3bc852a7021aaef92c00506010020677509cc839628633f6715"

// How an agent chooses its tool calls.
const (
	callsSame      = "same"
	callsDifferent = "different"
	callsFour      = "four then new"
)

// Span is a range, written as [low, high].
type Span [2]float64

// Scenario describes the traffic. Its file is frozen after tuning.
type Scenario struct {
	Name          string            `json:"name"`
	Length        float64           `json:"length_s"`
	StopSending   float64           `json:"stop_sending_s"`
	CountBefore   float64           `json:"count_chat_before_s"`
	BadReportFrom float64           `json:"bad_report_from_s"`
	BadReportTo   float64           `json:"bad_report_to_s"`
	Provider      map[string]string `json:"provider"` // the provider's settings
	Retry         Retry             `json:"retry"`
	AfterFailure  AfterFailure      `json:"after_final_failure"`
	Chat          Chat              `json:"chat"`
	Batch         Batch             `json:"batch"`
	Agents        []Agent           `json:"agents"`
}

// Retry says how a client repeats a failed request.
type Retry struct {
	Max         int     `json:"max_retries"`
	FirstWait   float64 `json:"first_wait_s"` // doubles each time
	LongestWait float64 `json:"longest_wait_s"`
	Jitter      float64 `json:"jitter"` // the largest share taken off a wait
}

// AfterFailure puts the clients' behavior into the frozen file. The program
// knows these rules alone and refuses a file that says something else.
type AfterFailure struct {
	Chat             string `json:"chat"`
	Batch            string `json:"batch"`
	Agent            string `json:"agent"`
	AgentToldNotToGo string `json:"agent_told_not_to_retry"`
}

var knownRules = AfterFailure{
	Chat:             "gives up",
	Batch:            "moves on to its next item",
	Agent:            "waits, then tries the same turn again",
	AgentToldNotToGo: "ends its run",
}

// Chat is live chat traffic.
type Chat struct {
	Connections int     `json:"connections"`
	PerSecond   float64 `json:"per_second"`
	Input       Span    `json:"input_tokens"`
	Output      Span    `json:"output_tokens"`
	MaxTokens   int     `json:"max_tokens"`
	NoMaxShare  float64 `json:"no_max_tokens_share"`
	LeaveShare  float64 `json:"leave_share"`
	LeaveAfter  Span    `json:"leave_after_s"`
}

// Batch is a job with many workers that always have more work.
type Batch struct {
	Workers    int     `json:"workers"`
	Input      Span    `json:"input_tokens"`
	Output     int     `json:"output_tokens"`
	LeaveShare float64 `json:"leave_share"`
	LeaveAfter Span    `json:"leave_after_s"`
	Pause      float64 `json:"pause_after_failure_s"`
}

// Agent is one agent run.
type Agent struct {
	Name       string  `json:"name"`
	Calls      string  `json:"calls"`
	AtOnce     int     `json:"at_once"`
	MaxTurns   int     `json:"max_turns"`
	CallBudget int     `json:"call_budget"` // 0 means the test does not use one
	Start      int     `json:"start_tokens"`
	Grow       int     `json:"grow_tokens"`
	Output     Span    `json:"output_tokens"`
	MaxTokens  int     `json:"max_tokens"`
	Pause      float64 `json:"pause_s"`
	Wait       float64 `json:"wait_after_failure_s"`
}

// loadScenario reads the file and returns its hash. Line endings do not change
// the hash, because Git may convert them on Windows.
func loadScenario(path string) (Scenario, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Scenario{}, "", fmt.Errorf("reading the scenario: %w", err)
	}
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	sum := sha256.Sum256(data)
	var s Scenario
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return Scenario{}, "", fmt.Errorf("scenario file: %w", err)
	}
	return s, hex.EncodeToString(sum[:]), s.validate()
}

func (s Scenario) validate() error {
	var problems []error
	check := func(ok bool, text string) {
		if !ok {
			problems = append(problems, errors.New("scenario: "+text))
		}
	}
	span := func(r Span, low float64) bool { return r[0] >= low && r[1] >= r[0] }
	share := func(v float64) bool { return v >= 0 && v <= 1 }

	check(s.Length > 0 && s.Length <= maxLength.Seconds(), "length_s must be above 0 and at most 120")
	check(s.StopSending > 0 && s.StopSending <= s.Length, "stop_sending_s must be within the run")
	check(s.CountBefore > 0 && s.CountBefore <= s.StopSending, "count_chat_before_s must not be after stop_sending_s")
	check(s.BadReportFrom >= 0 && s.BadReportTo >= s.BadReportFrom, "bad_report_from_s and bad_report_to_s are not a range")
	check(s.Retry.Max >= 0 && s.Retry.Max <= 2, "max_retries must be 0, 1 or 2")
	check(s.Retry.FirstWait > 0 && s.Retry.LongestWait >= s.Retry.FirstWait && share(s.Retry.Jitter), "retry waits are not valid")
	check(s.AfterFailure == knownRules, "after_final_failure describes rules this program does not follow")
	check(s.Chat.Connections > 0 && s.Chat.PerSecond > 0 && s.Chat.PerSecond <= 20, "chat connections and per_second must be above 0")
	check(span(s.Chat.Input, 30) && span(s.Chat.Output, 1) && s.Chat.MaxTokens > 0, "chat sizes are not valid")
	check(share(s.Chat.NoMaxShare) && share(s.Chat.LeaveShare) && span(s.Chat.LeaveAfter, 0), "chat shares are not valid")
	check(s.Batch.Workers >= 0 && span(s.Batch.Input, 30) && s.Batch.Output > 0, "batch sizes are not valid")
	check(share(s.Batch.LeaveShare) && span(s.Batch.LeaveAfter, 0) && s.Batch.Pause >= 0, "batch shares are not valid")

	names := map[string]bool{}
	connections := s.Chat.Connections + s.Batch.Workers
	for _, a := range s.Agents {
		connections += a.AtOnce
		check(a.Name != "" && !names[a.Name], "every agent needs its own name")
		names[a.Name] = true
		check(a.AtOnce > 0 && a.MaxTurns > 0 && a.MaxTurns <= 200, a.Name+": at_once and max_turns must be above 0")
		check(a.Calls == callsSame || a.Calls == callsDifferent || a.Calls == callsFour, a.Name+": unknown calls")
		check(a.Start >= minStartTokens && (a.Grow == 0 || a.Grow >= minGrowTokens), a.Name+": start_tokens or grow_tokens is too small to hold a tool call")
		check(span(a.Output, 1) && a.MaxTokens > 0 && a.Pause >= 0 && a.Wait > 0, a.Name+": sizes or waits are not valid")
	}
	check(connections <= maxConnections, fmt.Sprintf("%d connections, and the limit is %d", connections, maxConnections))
	return errors.Join(problems...)
}

// provide reads one of the provider's settings as a number.
func (s Scenario) provide(name string) (float64, error) {
	if d, err := time.ParseDuration(s.Provider[name]); err == nil {
		return d.Seconds(), nil
	}
	v, err := strconv.ParseFloat(s.Provider[name], 64)
	if err != nil {
		return 0, fmt.Errorf("scenario: provider setting %q is missing or not a number", name)
	}
	return v, nil
}

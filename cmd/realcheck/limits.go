package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/config"
)

const (
	mostCalls  = 20 // that may leave the laptop in one run
	mostAnswer = 64 // tokens that a call may ask for
	// A provider may count a little over the limit. Up to this many tokens that is
	// a finding; above it the run stops.
	stopAboveAnswer = 80
	runDeadline     = 12 * time.Minute
	timeForCalls    = 90 * time.Second // of the run's deadline, for the calls themselves
	window          = time.Minute

	// A token is at least one byte, and AEGIS counts 4 bytes as one token.
	mostTimesEstimate = 4
	// What a provider may add around the messages by itself. A guess.
	addedByProvider = 150
)

// gapBetween is the pause after one call and before the next. With it, fewer
// than half of the requests a minute are used, and never more than 3.
func gapBetween(perMinute int) (time.Duration, error) {
	n := min(3, (perMinute-1)/2)
	if n < 1 {
		return 0, fmt.Errorf("%d requests a minute are too few for this check", perMinute)
	}
	return window/time.Duration(n) + time.Second, nil
}

// pauses gives the pause before each call. Two texts that may use far more than
// their estimate never follow each other within a minute.
func pauses(calls []call, gap time.Duration) []time.Duration {
	list := make([]time.Duration, len(calls))
	for i := range calls {
		switch {
		case i == 0:
		case calls[i].Heavy && calls[i-1].Heavy:
			list[i] = max(gap, window+time.Second)
		default:
			list[i] = gap
		}
	}
	return list
}

// load is the most that falls into any 60 seconds.
type load struct {
	Requests, Estimated, Worst int
	Total                      time.Duration // all pauses
}

func worst(c call) int { return mostTimesEstimate*estimate(c.Body) + c.Limit + addedByProvider }

// busiest counts a call as if it took no time. Real calls take longer, which
// only spreads them out more, because each pause begins when a call has ended.
func busiest(calls []call, wait []time.Duration) load {
	var most load
	for i := range calls {
		var l load
		var after time.Duration
		for j := i; j < len(calls); j++ {
			if j > i {
				after += wait[j]
			}
			if after >= window {
				break
			}
			l.Requests++
			l.Estimated += estimate(calls[j].Body) + calls[j].Limit
			l.Worst += worst(calls[j])
		}
		most.Requests, most.Estimated, most.Worst = max(most.Requests, l.Requests), max(most.Estimated, l.Estimated), max(most.Worst, l.Worst)
	}
	for _, d := range wait {
		most.Total += d
	}
	return most
}

// checkPlan refuses a plan that could go over a limit.
func checkPlan(p provider, calls []call, l limits) (load, []time.Duration, error) {
	gap, err := gapBetween(l.RequestsPerMinute)
	if err != nil {
		return load{}, nil, err
	}
	wait := pauses(calls, gap)
	most := busiest(calls, wait)
	var problems []error
	add := func(bad bool, format string, args ...any) {
		if bad {
			problems = append(problems, fmt.Errorf(format, args...))
		}
	}
	add(len(calls) > mostCalls, "%d calls are planned and at most %d are allowed", len(calls), mostCalls)
	add(len(calls) > l.RequestsPerDay, "%d calls are planned and the provider allows %d a day", len(calls), l.RequestsPerDay)
	add(2*most.Requests >= l.RequestsPerMinute, "%d requests in one minute are not under half of the limit of %d", most.Requests, l.RequestsPerMinute)
	add(2*most.Estimated >= l.TokensPerMinute, "%d estimated tokens in one minute are not under half of the limit of %d", most.Estimated, l.TokensPerMinute)
	add(most.Worst > l.TokensPerMinute, "at %d times the estimate, one minute could take %d tokens, over the limit of %d", mostTimesEstimate, most.Worst, l.TokensPerMinute)
	add(most.Total+timeForCalls > runDeadline, "the pauses alone take %s, too long for a run of %s", most.Total, runDeadline)
	for _, c := range calls {
		if err := checkCall(p, c); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", c.ID, err))
		}
	}
	return most, wait, errors.Join(problems...)
}

// checkCall looks at the bytes that would really be sent. It runs again right
// before each call.
func checkCall(p provider, c call) error {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(c.Body, &in); err != nil {
		return errors.New("the request is not valid JSON")
	}
	limited := false
	for _, name := range []string{fieldOld, fieldNew} {
		text, set := in[name]
		if !set {
			continue
		}
		var n int
		if json.Unmarshal(text, &n) != nil || n < 1 || n > mostAnswer {
			return fmt.Errorf("%s must be from 1 to %d", name, mostAnswer)
		}
		limited = true
	}
	if !limited && (c.Direct || c.RunID == "") {
		return errors.New("it has no answer limit, and AEGIS only adds one to agent runs")
	}
	if _, set := in["n"]; set {
		return errors.New("it must not ask for several answers")
	}
	if _, set := in["models"]; set {
		return errors.New("it must not name a list of models")
	}
	var model string
	if json.Unmarshal(in["model"], &model) != nil || model == "" {
		return errors.New("it names no model")
	}
	if p.OnlyFree && !strings.HasSuffix(model, ":free") {
		return errors.New("the model is not a free one")
	}
	return nil
}

// flow is what AEGIS lets through with a settings file.
type flow struct {
	Tank, Kept      int
	Refill          float64 // tokens a minute
	RequestTank     int
	RequestRefill   float64
	CallsAtOnce     int
	PlacesForChat   int
	TokensAMinute   float64 // tank and refill together
	RequestsAMinute float64
}

func flowOf(cfg config.Config) flow {
	size, refill, _ := cfg.Limits().TokenTank()
	f := flow{Tank: size, Kept: cfg.TokensKeptForChat, Refill: refill, RequestTank: budget.Size(cfg.RequestStock, cfg.LimitMarginPercent),
		RequestRefill: float64(cfg.RequestsPerMinute) * float64(100-cfg.LimitMarginPercent) / 100,
		CallsAtOnce:   cfg.MaxCallsAtOnce, PlacesForChat: cfg.PlacesKeptForChat}
	f.TokensAMinute, f.RequestsAMinute = float64(f.Tank)+f.Refill, float64(f.RequestTank)+f.RequestRefill
	return f
}

// checkSettings makes sure that AEGIS itself cannot go over the limits, and that
// one request is one call.
func checkSettings(p provider, cfg config.Config, l limits) error {
	f := flowOf(cfg)
	var problems []error
	add := func(bad bool, format string, args ...any) {
		if bad {
			problems = append(problems, fmt.Errorf(format, args...))
		}
	}
	add(cfg.ProviderURL != p.URL, "provider_url is not the address of %s", p.Name)
	add(cfg.SecondTry.On, "second_try must be off, so that one request is one call")
	add(cfg.DefaultAnswerTokens != mostAnswer, "default_answer_tokens must be %d", mostAnswer)
	add(cfg.AddedLimitField != p.Field, "added_limit_field must be %s", p.Field)
	add(time.Duration(cfg.PauseWithoutRetryAfter) != time.Minute, "pause_without_retry_after must be 60s")
	add(cfg.TokensPerMinute == 0 || cfg.RequestsPerMinute == 0, "the limits for tokens and requests must both be on")
	add(f.TokensAMinute > float64(l.TokensPerMinute), "a full tank and one minute of refill make %.0f tokens, over the limit of %d", f.TokensAMinute, l.TokensPerMinute)
	add(f.RequestsAMinute > float64(l.RequestsPerMinute), "a full tank and one minute of refill make %.1f requests, over the limit of %d", f.RequestsAMinute, l.RequestsPerMinute)
	return errors.Join(problems...)
}

// checkKey finds a bad paste before the day's run is used up. Its messages never
// show any part of the key.
func checkKey(p provider, key string) error {
	const shortest = 30
	bad := func(what string) error {
		return fmt.Errorf("%s %s; nothing was sent and no run was used", p.KeyName, what)
	}
	switch {
	case key == "":
		return bad("is not set")
	case strings.ContainsFunc(key, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }):
		return bad("contains a space or a line break")
	case strings.ContainsAny(key, "\"'`"):
		return bad("contains a quote")
	case strings.ContainsFunc(key, func(r rune) bool { return r < '!' || r > '~' }):
		return bad("contains a character that no key has")
	case strings.Contains(key, "...") || strings.Contains(key, "*"):
		return bad("looks like a shortened key")
	case len(key) < shortest:
		return bad("is too short to be a whole key")
	}
	for _, start := range p.NotTheirs {
		if strings.HasPrefix(key, start) {
			return bad("looks like the key of another provider")
		}
	}
	return nil
}

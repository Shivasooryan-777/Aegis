package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"
)

// Config holds every setting. The defaults match docs/TARGETS.md, section 3.
type Config struct {
	Port int
	Seed uint64

	// Speed.
	FirstDelay      time.Duration // work before the answer starts
	TokensPerSecond float64
	FullSpeed       int // answers in progress before everyone slows down

	// Limits.
	TokensPerMinute   float64
	TokenStock        float64 // most tokens that can be saved up
	RequestsPerMinute float64 // 0 switches this limit off
	RequestStock      float64
	BytesPerToken     float64

	// Faults. Rates run from 0 (never) to 1 (always).
	BadStart      time.Duration // counted from start-up or the last reset
	BadLength     time.Duration
	BadRate       float64
	ErrorRate     float64
	Random429Rate float64
	SlowRate      float64
	SlowFactor    float64

	// Answer length when the request does not set one.
	AnswerMin int
	AnswerMax int

	// Laptop safety.
	MaxInProgress int
	MaxRecords    int
	MaxBodyBytes  int64
	TimeLimit     time.Duration

	// Settings is every setting by its command-line name, for GET /mock/config.
	Settings map[string]string
}

func parseConfig(args []string, output io.Writer) (Config, error) {
	var c Config
	f := flag.NewFlagSet("mockprovider", flag.ContinueOnError)
	f.SetOutput(output)

	f.IntVar(&c.Port, "port", 8090, "port on 127.0.0.1 (0 picks a free one)")
	f.Uint64Var(&c.Seed, "seed", 1, "seed for faults and answer lengths")

	f.DurationVar(&c.FirstDelay, "first-delay", 500*time.Millisecond, "work before the answer starts")
	f.Float64Var(&c.TokensPerSecond, "tokens-per-second", 100, "answer tokens a second at full speed")
	f.IntVar(&c.FullSpeed, "full-speed", 7, "answers in progress before everyone slows down")

	f.Float64Var(&c.TokensPerMinute, "tokens-per-minute", 120_000, "token limit, refilled continuously")
	f.Float64Var(&c.TokenStock, "token-stock", 10_000, "most tokens that can be saved up; also the starting stock")
	f.Float64Var(&c.RequestsPerMinute, "requests-per-minute", 0, "request limit (0 is off)")
	f.Float64Var(&c.RequestStock, "request-stock", 10, "most requests that can be saved up")
	f.Float64Var(&c.BytesPerToken, "bytes-per-token", 4, "bytes of input counted as one token")

	f.DurationVar(&c.BadStart, "bad-start", 70*time.Second, "when the bad period starts after start-up or a reset")
	f.DurationVar(&c.BadLength, "bad-length", 20*time.Second, "how long the bad period lasts (0 is off)")
	f.Float64Var(&c.BadRate, "bad-rate", 0.8, "share of requests that fail in the bad period")
	f.Float64Var(&c.ErrorRate, "error-rate", 0, "share of requests that fail outside the bad period")
	f.Float64Var(&c.Random429Rate, "random-429-rate", 0, "share of requests refused with a random 429")
	f.Float64Var(&c.SlowRate, "slow-rate", 0, "share of requests that are slow")
	f.Float64Var(&c.SlowFactor, "slow-factor", 3, "how many times more work a slow request is")

	f.IntVar(&c.AnswerMin, "answer-min", 50, "shortest answer when the request does not set a length")
	f.IntVar(&c.AnswerMax, "answer-max", 150, "longest answer when the request does not set a length")

	f.IntVar(&c.MaxInProgress, "max-in-progress", 64, "safety stop: requests handled at once")
	f.IntVar(&c.MaxRecords, "max-records", 10_000, "records kept between resets")
	f.Int64Var(&c.MaxBodyBytes, "max-body-bytes", 2<<20, "largest request body")
	f.DurationVar(&c.TimeLimit, "time-limit", 10*time.Minute, "shut down after this long")

	if err := f.Parse(args); err != nil {
		return Config{}, err
	}
	if f.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	c.Settings = map[string]string{}
	f.VisitAll(func(s *flag.Flag) { c.Settings[s.Name] = s.Value.String() })
	return c, c.validate()
}

func (c Config) validate() error {
	rate := func(r float64) bool { return r >= 0 && r <= 1 }
	checks := []struct {
		ok      bool
		problem string
	}{
		{c.Port >= 0 && c.Port <= 65535, "port must be from 0 to 65535"},
		{c.FirstDelay >= 0, "first-delay must not be negative"},
		{c.TokensPerSecond > 0, "tokens-per-second must be above 0"},
		{c.FullSpeed > 0, "full-speed must be above 0"},
		{c.TokensPerMinute > 0, "tokens-per-minute must be above 0"},
		{c.TokenStock > 0, "token-stock must be above 0"},
		{c.RequestsPerMinute >= 0, "requests-per-minute must not be negative"},
		{c.RequestStock >= 1, "request-stock must be at least 1"},
		{c.BytesPerToken > 0, "bytes-per-token must be above 0"},
		{c.BadStart >= 0 && c.BadLength >= 0, "bad-start and bad-length must not be negative"},
		{rate(c.BadRate) && rate(c.ErrorRate) && rate(c.Random429Rate) && rate(c.SlowRate), "rates must be from 0 to 1"},
		{c.SlowFactor >= 1, "slow-factor must be at least 1"},
		{c.AnswerMin >= 1 && c.AnswerMax >= c.AnswerMin && c.AnswerMax <= maxAnswerTokens, "answer-min and answer-max must be a range from 1 to 100000"},
		{c.MaxInProgress > 0 && c.MaxInProgress <= 1000, "max-in-progress must be from 1 to 1000"},
		{c.MaxRecords > 0 && c.MaxRecords <= 100_000, "max-records must be from 1 to 100000"},
		{c.MaxBodyBytes > 0, "max-body-bytes must be above 0"},
		{c.TimeLimit > 0 && c.TimeLimit <= time.Hour, "time-limit must be above 0 and at most 1h"},
	}
	var problems []error
	for _, check := range checks {
		if !check.ok {
			problems = append(problems, errors.New(check.problem))
		}
	}
	return errors.Join(problems...)
}

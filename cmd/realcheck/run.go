package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

const (
	callTimeout   = 60 * time.Second
	mostAnswerLen = 2 << 20 // bytes
	failuresToEnd = 2       // in a row
)

// checker makes one run. Tests replace the parts that touch the outside.
type checker struct {
	p       provider
	limits  limits
	given   bool // the limits came from the user
	short   bool // the plan for accounts with few requests a day
	key     string
	set     string // settings file
	logs    string // folder for AEGIS's log, not in Git
	store   store
	out     io.Writer
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
	aegis   func(ctx context.Context, settings, logPath string, port int) (*running, error)
	hashes  func(settings string) (hashes, error)
	through http.RoundTripper // to AEGIS
	direct  http.RoundTripper // to the provider
}

// plainTransport ignores proxy settings, so the key goes nowhere else, and asks
// for no compression, as AEGIS does.
func plainTransport() *http.Transport {
	return &http.Transport{DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 25 * time.Second}
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func realHashes(settings string) (hashes, error) {
	program, err := fileHash(programPath(), false)
	if err != nil {
		return hashes{}, fmt.Errorf("AEGIS has to be built before this: %w", err)
	}
	set, err := fileHash(settings, true)
	return hashes{Aegis: program, Settings: set, Same: program == publishedAegis}, err
}

// prepared is a run that has passed every check and has sent nothing.
type prepared struct {
	cfg     config.Config
	all     []call // the whole plan
	calls   []call // those that are missing
	wait    []time.Duration
	busy    load
	earlier []dayFile
}

func (c *checker) prepare() (prepared, error) {
	cfg, err := config.Load(c.set)
	if err != nil {
		return prepared{}, err
	}
	if err := checkSettings(c.p, cfg, c.limits); err != nil {
		return prepared{}, err
	}
	earlier, err := c.store.earlier(c.p.Name)
	if err != nil {
		return prepared{}, err
	}
	r := prepared{cfg: cfg, all: planFor(c.p, c.short), earlier: earlier}
	r.calls = missing(r.all, earlier)
	r.busy, r.wait, err = checkPlan(c.p, r.calls, c.limits)
	return r, err
}

// run makes the day's run. Nothing is sent, and no file is made, before every
// check has passed.
func (c *checker) run(ctx context.Context) (err error) {
	if c.p.AskLimits && !c.given {
		return fmt.Errorf("the docs of %s do not give the limits of your account; add -rpm, -tpm and -rpd with the numbers from its limits page", c.p.Name)
	}
	if err := checkKey(c.p, c.key); err != nil {
		return err
	}
	r, err := c.prepare()
	if err != nil {
		return err
	}
	if len(r.calls) == 0 {
		return errors.New("no call is missing: the runs on " + dates(r.earlier) + " answered all of them")
	}
	if err := mayRun(r.earlier, c.now()); err != nil {
		return err
	}
	sums, err := c.hashes(c.set)
	if err != nil {
		return err
	}
	which := "the program of the published comparison"
	if !sums.Same {
		which = "NOT the program of the published comparison"
	}
	c.say("AEGIS is %s (SHA-256 %.12s...).", which, sums.Aegis)

	ctx, cancel := context.WithTimeout(ctx, runDeadline)
	defer cancel()
	day := c.now().Format(dayForm)
	a, err := c.aegis(ctx, c.set, filepath.Join(c.logs, day+"-"+c.p.Name+"-aegis.log"), r.cfg.Port)
	if err != nil {
		return err
	}
	defer a.stop()
	first, _, err := a.read()
	if err == nil {
		err = checkStartUp(first, flowOf(r.cfg))
	}
	if err != nil {
		return err
	}
	d := &dayFile{Provider: c.p.Name, Day: day, Started: c.now(), Planned: names(r.calls), Limits: c.limits, LimitsFrom: c.limitsFrom(),
		Settings: filepath.Base(c.set), Hashes: sums, StartUp: harmless(first), Calls: []callRecord{}}
	if err := c.store.create(d); err != nil {
		return err
	}

	// This also runs after a crash. The crash text is not shown: it could hold
	// a part of a request.
	defer func() {
		if recover() != nil {
			d.Stopped = "this program crashed at " + crashSite()
			err = errors.New(d.Stopped)
		}
		a.stop()
		end := c.now()
		d.Ended = &end
		err = errors.Join(err, c.store.save(d), c.searchLog(a.log))
	}()
	d.Stopped = c.sendAll(ctx, r, a, d)
	d.Complete = d.Stopped == "" && len(missing(r.all, append(r.earlier, *d))) == 0
	c.say("%d calls sent. Result: %s", d.Sent, c.store.path(d.Provider, d.Day))
	if d.Stopped != "" {
		c.say("STOPPED: %s", d.Stopped)
	}
	return nil
}

func (c *checker) limitsFrom() string {
	if c.given {
		return "given by the user, from the account's page"
	}
	return c.p.LimitsFrom
}

// say prints a line, but never one with the key in it.
func (c *checker) say(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if holds([]byte(text), c.key) {
		text = "(a line was left out, because the key was in it)"
	}
	fmt.Fprintln(c.out, text)
}

func (c *checker) searchLog(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if holds(data, c.key) {
		return errors.New("THE KEY IS IN AEGIS'S LOG: delete " + path + " and make a new key")
	}
	c.say("The key is not in AEGIS's log.")
	return nil
}

// sendAll makes the calls one at a time and says why it stopped early, if it did.
func (c *checker) sendAll(ctx context.Context, r prepared, a *running, d *dayFile) string {
	failures := 0
	var tool toolReply
	for i, k := range r.calls {
		if err := c.sleep(ctx, r.wait[i]); err != nil {
			return whyEnded(err)
		}
		if k.ID == idToolResult {
			if tool.ID == "" {
				c.say("%2d %-16s left out: the model made no complete tool call", k.No, k.ID)
				continue
			}
			k = k.withToolResult(tool)
		}
		if err := checkCall(c.p, k); err != nil { // the bytes that really leave
			return k.ID + ": " + err.Error()
		}
		if d.Sent >= mostCalls {
			return fmt.Sprintf("the limit of %d calls in one run was reached", mostCalls)
		}
		d.Sent++
		d.Calls = append(d.Calls, record(k, c.now()))
		if err := c.store.save(d); err != nil { // counted before it leaves
			d.Sent--
			d.Calls = d.Calls[:len(d.Calls)-1]
			return "the count could not be saved, so the call was not sent"
		}
		rec := &d.Calls[len(d.Calls)-1]
		c.send(ctx, k, a, rec)
		tool = rec.Outcome.tool
		failed, stop := judge(c.p, k, rec, c.limits)
		if err := c.store.save(d); err != nil {
			return "the result could not be saved"
		}
		c.report(rec)
		if stop != "" {
			return k.ID + ": " + stop
		}
		if failures++; !failed {
			failures = 0
		}
		if failures >= failuresToEnd {
			return fmt.Sprintf("%d failures in a row, the last one at %s", failures, k.ID)
		}
		if ctx.Err() != nil {
			return whyEnded(ctx.Err())
		}
	}
	return ""
}

func whyEnded(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "the deadline of the whole run passed"
	}
	return "stopped by hand"
}

func record(k call, now time.Time) callRecord {
	way := "aegis"
	if k.Direct {
		way = "direct"
	}
	return callRecord{No: k.No, ID: k.ID, Text: k.Text, Way: way, Model: k.Model, Field: k.Field, Limit: k.Limit,
		BodyBytes: len(k.Body), Estimate: estimate(k.Body), Started: now.UTC().Format(time.RFC3339)}
}

// send makes one call and fills in the record. It never repeats a call.
func (c *checker) send(ctx context.Context, k call, a *running, rec *callRecord) {
	target, transport := a.url+"/v1/chat/completions", c.through
	if k.Direct {
		transport = c.direct
		target = joined(c.p.URL)
	}
	before := 0
	if _, lines, err := a.read(); err == nil {
		before = len(lines)
	}
	// AEGIS has its own limit of 60 s for a call, so it gets a little longer.
	limited, cancel := context.WithTimeout(ctx, callTimeout+10*time.Second)
	defer cancel()
	o, took := exchange(limited, transport, target, k, c.key)
	rec.Outcome, rec.Ended = &o, true
	rec.ClientMs = float64(took.Microseconds()) / 1000
	rec.CallMs = rec.ClientMs
	if !k.Direct {
		rec.CallMs = 0
		if rec.Aegis = a.lineAfter(ctx, before); rec.Aegis != nil {
			rec.CallMs = float64(rec.Aegis.Time - rec.Aegis.Wait)
		}
	}
	if o.Input != nil && rec.Estimate > 0 {
		ratio := float64(*o.Input) / float64(rec.Estimate)
		rec.Ratio = &ratio
	}
}

func joined(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.JoinPath("chat", "completions").String()
}

// exchange uses the transport directly: Go's usual client would follow a
// redirect and could take the key with it.
func exchange(ctx context.Context, by http.RoundTripper, target string, k call, key string) (outcome, time.Duration) {
	lost := func(err error) outcome {
		why := "the connection failed"
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			why = "no answer in time"
		case ctx.Err() != nil:
			why = "stopped by hand"
		case err == errTooLong:
			why = "the answer is too long"
		}
		return outcome{NoAnswer: why, AnswerEmpty: true} // Go's own error text is not kept
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(k.Body))
	if err != nil {
		return lost(err), 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "realcheck/1.0")
	req.Header.Set("Authorization", "Bearer "+key)
	if !k.Direct {
		req.Header.Set("X-Aegis-Deadline-Ms", strconv.Itoa(int(callTimeout.Milliseconds())))
		req.Header.Set("X-Aegis-Priority", "interactive")
		if k.Agent {
			req.Header.Set("X-Aegis-Priority", "agent")
		}
		if k.RunID != "" {
			req.Header.Set("X-Aegis-Run-Id", k.RunID)
		}
	}
	start := hiresclock.Now()
	res, err := by.RoundTrip(req)
	if err != nil {
		return lost(err), time.Duration(hiresclock.Now() - start)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, mostAnswerLen+1))
	took := time.Duration(hiresclock.Now() - start)
	if err == nil && len(data) > mostAnswerLen {
		err = errTooLong
	}
	if err != nil {
		return lost(err), took
	}
	return readAnswer(res.StatusCode, withoutKey(res.Header, key), bytes.ReplaceAll(data, []byte(key), nil)), took
}

// withoutKey is for a provider that sends the key back. store.save would refuse
// such a result, and then it would be lost.
func withoutKey(h http.Header, key string) http.Header {
	clean := http.Header{}
	for name, values := range h {
		for _, v := range values {
			clean.Add(name, strings.ReplaceAll(v, key, ""))
		}
	}
	return clean
}

var errTooLong = errors.New("too long")

// judge decides what a call means for the rest of the run. stop ends it at once.
func judge(p provider, k call, rec *callRecord, l limits) (failed bool, stop string) {
	o := rec.Outcome
	find := func(format string, args ...any) { rec.Findings = append(rec.Findings, fmt.Sprintf(format, args...)) }

	means := strconv.Itoa(o.Status)
	if o.inside != "" {
		means = o.inside
	}
	if o.ErrorInside {
		find("an error arrived with status %d", o.Status)
	}
	switch means {
	case "429":
		return true, "the provider or AEGIS answered 429"
	case "401", "402", "403":
		return true, "the provider answered " + means + ", so something is wrong with the key or the account"
	}
	if o.Cost != nil && *o.Cost > 0 {
		return false, "the answer reports a cost above 0"
	}
	if o.AnswerAll > k.Limit && k.Limit > 0 {
		find("the answer used %d tokens, thinking included, with a limit of %d", o.AnswerAll, k.Limit)
	}
	if o.AnswerAll > stopAboveAnswer && k.ID != idThinking {
		return false, fmt.Sprintf("the answer used %d tokens, more than %d", o.AnswerAll, stopAboveAnswer)
	}
	if stop := lowerLimit(p, o, l); stop != "" {
		return false, stop
	}
	ok := o.Status >= 200 && o.Status <= 299 && !o.ErrorInside
	if k.ID == idUnknownModel {
		if ok {
			find("a model that does not exist was answered with status %d", o.Status)
		}
		return ok || o.Status < 200 || o.Status > 499, ""
	}
	if ok && o.Input == nil {
		find("the answer has no usable token counts")
		return true, ""
	}
	return !ok, ""
}

// lowerLimit compares the limits that some providers report with every answer.
func lowerLimit(p provider, o *outcome, l limits) string {
	if p.LimitHeader == "" {
		return ""
	}
	if n, err := strconv.Atoi(o.Headers[p.LimitHeader]); err == nil && n < l.TokensPerMinute {
		return fmt.Sprintf("the provider reports a limit of %d tokens a minute, lower than the %d assumed", n, l.TokensPerMinute)
	}
	if n, err := strconv.Atoi(o.Headers["x-ratelimit-limit-requests"]); err == nil && n < l.RequestsPerDay {
		return fmt.Sprintf("the provider reports a limit of %d requests a day, lower than the %d assumed", n, l.RequestsPerDay)
	}
	return ""
}

func (c *checker) report(rec *callRecord) {
	o := rec.Outcome
	number := func(n *int) string {
		if n == nil {
			return "-"
		}
		return strconv.Itoa(*n)
	}
	status := strconv.Itoa(o.Status)
	if o.NoAnswer != "" {
		status = o.NoAnswer
	}
	waited := 0
	if rec.Aegis != nil {
		waited = rec.Aegis.Wait
	}
	c.say("%2d %-16s status %s, estimate %d, real input %s, answer %d of %d, provider call %.0f ms, waited in AEGIS %d ms", rec.No, rec.ID,
		status, rec.Estimate, number(o.Input), o.AnswerAll, rec.Limit, rec.CallMs, waited)
	for _, f := range rec.Findings {
		c.say("   finding: %s", f)
	}
}

// checkStartUp compares AEGIS's own start-up line with the settings file.
func checkStartUp(first map[string]any, f flow) error {
	want := map[string]any{"token_tank_size": float64(f.Tank), "token_refill_per_minute": f.Refill, "tokens_kept_for_chat": float64(f.Kept),
		"max_calls_at_once": float64(f.CallsAtOnce), "places_kept_for_chat": float64(f.PlacesForChat), "second_try_on": false, "breaker_on": false}
	for name, v := range want {
		if first[name] != v {
			return fmt.Errorf("AEGIS's start-up log shows %s = %v, want %v", name, first[name], v)
		}
	}
	return nil
}

// harmless leaves out what says nothing about the settings.
func harmless(first map[string]any) map[string]any {
	kept := map[string]any{}
	for name, v := range first {
		switch name {
		case "time", "level", "msg", "address":
		default:
			kept[name] = v
		}
	}
	return kept
}

// crashSite names the function and line of the crash, and nothing else.
func crashSite() string {
	calls := make([]uintptr, 64)
	frames := runtime.CallersFrames(calls[:runtime.Callers(1, calls)])
	crashed := false
	for {
		f, more := frames.Next()
		if f.Function == "runtime.gopanic" {
			crashed = true
		} else if crashed && !strings.HasPrefix(f.Function, "runtime.") {
			return fmt.Sprintf("%s:%d", filepath.Base(f.Function), f.Line)
		}
		if !more {
			return "an unknown place"
		}
	}
}

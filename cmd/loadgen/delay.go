package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Target 7: the delay that AEGIS adds. This traffic is made for that test alone
// and is never mixed into a run of the frozen scenario.

const (
	delayLongest = 110.0 // seconds that one part may send
	delayAnswer  = 5     // answer tokens; the provider needs 0.55 s for them
	delayRunSize = 25    // calls before a new run ID, far below the budget of 100
	largestStep  = 100 * time.Microsecond
	largeBody    = 1_040_000 // bytes, just under the 1 MiB that AEGIS accepts

	pathDirect  = "direct"
	pathAegis   = "aegis"
	kindsPrefix = "delay-"
)

// delayPart is one kind of request, sent on a fixed timetable.
type delayPart struct {
	name      string
	perSecond float64
	what      string            // for the result file
	provider  map[string]string // the provider's settings that differ from the scenario
	request   func(s Scenario, seed uint64) (Request, error)
}

var delayParts = []delayPart{
	{name: "short", perSecond: 4, what: "chat, 300 tokens in",
		provider: map[string]string{"bad-length": "0s"}, request: shortRequest},
	{name: "long", perSecond: 1, what: "the longest conversation in the load, about 1,542 tokens",
		provider: map[string]string{"bad-length": "0s"}, request: longRequest},
	{name: "large", perSecond: 1, what: "a conversation close to 1 MiB, with raised token limits; an extra without a target",
		provider: map[string]string{"bad-length": "0s", "tokens-per-minute": "6e+07", "token-stock": "2e+06"}, request: largeRequest},
}

func shortRequest(Scenario, uint64) (Request, error) {
	return Request{Tenant: kindChat, Priority: "interactive", Input: 300, Output: delayAnswer,
		Body: body(userMessage("delay", 300), 200)}, nil
}

// longRequest is turn 28 of a healthy agent, the most it reaches at full speed.
func longRequest(s Scenario, seed uint64) (Request, error) {
	for _, a := range s.Agents {
		if a.Calls == callsDifferent && a.Grow > 0 {
			q := agentTurn(a, seed, 28, 1)
			q.Output = delayAnswer
			return q, nil
		}
	}
	return Request{}, errors.New("the scenario has no healthy agent with different tool calls")
}

func largeRequest(_ Scenario, seed uint64) (Request, error) {
	a := Agent{Name: "agent-large", Calls: callsDifferent, Start: 300, Grow: 60, Output: Span{delayAnswer, delayAnswer}, MaxTokens: 100}
	q := agentTurn(a, seed, (largeBody/bytesPerToken-a.Start)/a.Grow, 1)
	return q, nil
}

// delayPlan is a list of pairs: the same request once straight to the provider
// and once through AEGIS. Which one goes ahead changes from pair to pair.
func delayPlan(part delayPart, base Request, seconds float64) []Request {
	var list []Request
	for i := range int(seconds*part.perSecond) / 2 * 2 {
		pair, q := i/2, base
		path := pathDirect
		if i%2 != pair%2 {
			path = pathAegis
		}
		q.At = float64(i) / part.perSecond
		q.Kind = kindsPrefix + path
		q.ID = fmt.Sprintf("%s-%04d", path, pair+1)
		if base.RunID != "" {
			q.RunID = fmt.Sprintf("delay-run-%03d", pair/delayRunSize+1)
		}
		list = append(list, q)
	}
	return list
}

// DelayPath is one way to the provider. All times are in milliseconds.
type DelayPath struct {
	Requests int       `json:"requests"`
	Median   float64   `json:"median_ms"`
	P95      float64   `json:"p95_ms"`
	Slowest  float64   `json:"slowest_ms"`
	Opened   int       `json:"connections_opened"`
	Reused   int       `json:"requests_on_a_reused_connection"`
	Each     []float64 `json:"each_ms"` // in the order they were sent
}

// DelayResult is the result file of one part.
type DelayResult struct {
	Purpose         string               `json:"purpose"`
	Part            string               `json:"part"`
	What            string               `json:"what"`
	Started         string               `json:"started"`
	Seconds         float64              `json:"sending_s"`
	Valid           bool                 `json:"valid"`
	Problems        []string             `json:"problems"`
	ClockStep       float64              `json:"clock_step_ms"`
	BodyBytes       int                  `json:"body_bytes"`
	InputTokens     int                  `json:"input_tokens"`
	Paths           map[string]DelayPath `json:"paths"`
	MostAtOnce      int                  `json:"most_in_progress_at_provider"`
	ProviderSetting map[string]string    `json:"provider_settings"`
	Go              string               `json:"go"`
	System          string               `json:"system"`
	Laptop          string               `json:"laptop"`
	PluggedIn       string               `json:"plugged_in"`
	PowerDuring     string               `json:"plugged_in_during_run"`
}

// clockStep is the usual step between two readings that differ. One reading can
// be late because Windows ran something else, so the middle value is used.
func clockStep(now func() int64) time.Duration {
	var steps []int64
	for range 1000 {
		before, after := now(), int64(0)
		for after = now(); after == before; after = now() {
		}
		steps = append(steps, after-before)
	}
	slices.Sort(steps)
	return time.Duration(steps[len(steps)/2])
}

func measureDelay(ctx context.Context, o options, s Scenario, power func() string, now func() int64) (*DelayResult, error) {
	at := slices.IndexFunc(delayParts, func(p delayPart) bool { return p.name == o.part })
	switch {
	case at < 0:
		return nil, errors.New("-part must be short, long or large")
	case o.target == o.provider:
		return nil, errors.New("-target must be AEGIS: the direct way is measured beside it")
	case o.seconds <= 0 || o.seconds > delayLongest:
		return nil, fmt.Errorf("-seconds must be above 0 and at most %.0f", delayLongest)
	}
	part := delayParts[at]
	step := clockStep(now)
	if step > largestStep {
		return nil, fmt.Errorf("the clock moves in steps of %v, more than %v: target 7 cannot be measured", step, largestStep)
	}
	base, err := part.request(s, o.seed)
	if err != nil {
		return nil, err
	}
	want := maps.Clone(s.Provider)
	maps.Copy(want, part.provider)
	p := newProviderClient(o.provider)
	settings, err := p.checkSettings(ctx, want)
	if err != nil {
		return nil, err
	}
	delete(settings, "port")
	res := &DelayResult{Purpose: o.purpose, Part: part.name, What: part.what, Seconds: o.seconds, Problems: []string{},
		ClockStep: step.Seconds() * 1000, BodyBytes: len(base.Body), InputTokens: base.Input, ProviderSetting: settings,
		Go: runtime.Version(), System: runtime.GOOS + "/" + runtime.GOARCH, Laptop: o.laptop, PluggedIn: power()}
	var begun Totals
	if err := p.ask(ctx, http.MethodPost, fmt.Sprintf("/mock/reset?seed=%d", o.seed), &begun); err != nil {
		return nil, err
	}
	res.Started = time.Now().UTC().Format("2006-01-02 15:04:05 UTC")
	stopWatching := watchPower(time.Second, power)
	defer stopWatching()
	sent := sendDelayPlan(ctx, delayPlan(part, base, o.seconds), o, now)
	res.PowerDuring = stopWatching()

	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	totals, err := p.settle(after, 5*time.Second)
	if err != nil {
		return nil, err
	}
	var records struct {
		Records []Record `json:"records"`
	}
	if err := p.ask(after, http.MethodGet, "/mock/records", &records); err != nil {
		return nil, err
	}
	res.MostAtOnce = totals.MostAtOnce
	res.judge(ctx.Err() != nil, sent, records.Records, totals)
	return res, nil
}

// timed is one request as the client saw it.
type timed struct {
	id, path string
	took     int64 // nanoseconds
	status   int
	reused   bool
}

// sendDelayPlan sends the plan. Both ways are treated alike: each has its own
// set of connections, made by the same function, kept open and used again.
func sendDelayPlan(ctx context.Context, plan []Request, o options, now func() int64) []timed {
	ways := map[string]sender{}
	for path, address := range map[string]string{pathDirect: o.provider, pathAegis: o.target} {
		var open openCounter
		transport := newTransport(&open)
		defer transport.CloseIdleConnections()
		ways[path] = httpSender(transport, address)
	}
	list := make([]timed, len(plan)) // each goroutine writes its own entry
	var wg sync.WaitGroup
	zero := now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for i, q := range plan {
		timer.Reset(time.Duration(int64(q.At*1e9) - (now() - zero)))
		select {
		case <-timer.C:
		case <-ctx.Done():
			wg.Wait()
			return list[:i]
		}
		wg.Go(func() {
			got := timed{id: q.ID, path: q.Kind[len(kindsPrefix):]}
			// httptrace tells whether the connection was already open.
			own := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) { got.reused = c.Reused }})
			before := now()
			got.status = ways[got.path](own, q, 0).Status
			got.took = now() - before
			list[i] = got
		})
	}
	wg.Wait()
	return list
}

// judge works out the delays and lists every reason why they cannot be used.
func (r *DelayResult) judge(stopped bool, sent []timed, records []Record, totals Totals) {
	add := func(bad bool, format string, args ...any) {
		if bad {
			r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
		}
	}
	add(stopped, "stopped by hand")
	add(needsPower(r.Purpose) && r.PowerDuring != "yes", "the laptop was not known to be plugged in for the whole part (seen: %s)", r.PowerDuring)
	byID := map[string]Record{}
	for _, record := range records {
		byID[record.RequestID] = record
	}
	add(len(records) != len(sent), "%d requests were sent but the provider counted %d", len(sent), len(records))
	other, lost := 0, 0
	r.Paths = map[string]DelayPath{pathDirect: {}, pathAegis: {}}
	for _, t := range sent {
		record, there := byID[t.id]
		switch {
		case t.status != http.StatusOK:
			other++
			continue
		case !there:
			lost++
			continue
		}
		path := r.Paths[t.path]
		path.Requests++
		if t.reused {
			path.Reused++
		} else {
			path.Opened++
		}
		path.Each = append(path.Each, float64(t.took-(record.Stop-record.Start))/1e6)
		r.Paths[t.path] = path
	}
	add(other > 0, "%d requests got no answer or another status than 200", other)
	add(lost > 0, "%d answered requests are not in the provider's records", lost)
	add(totals.InProgress > 0, "the provider was still working 5 s after the part")
	for name, path := range r.Paths {
		add(path.Requests == 0, "no request was measured, way: %s", name)
		if path.Requests > 0 {
			path.Median, path.P95 = float64(percentile(path.Each, 0.5)), float64(p95(path.Each))
			path.Slowest = slices.Max(path.Each)
			r.Paths[name] = path
		}
	}
	r.Problems = append(r.Problems, totals.Problems...)
	slices.Sort(r.Problems)
	r.Valid = len(r.Problems) == 0
}

func (r *DelayResult) print(w io.Writer) {
	fmt.Fprintf(w, "%s, part %s: %s, %d bytes\n", r.Purpose, r.Part, r.What, r.BodyBytes)
	fmt.Fprintf(w, "valid: %v %q, plugged in during the part: %s, clock step %.4f ms, most in progress at the provider %d\n",
		r.Valid, r.Problems, r.PowerDuring, r.ClockStep, r.MostAtOnce)
	for _, name := range []string{pathDirect, pathAegis} {
		p := r.Paths[name]
		fmt.Fprintf(w, "%-7s %3d requests: median %.3f ms, p95 %.3f ms, slowest %.3f ms | %d connections opened, %d requests on a reused one\n",
			name, p.Requests, p.Median, p.P95, p.Slowest, p.Opened, p.Reused)
	}
}

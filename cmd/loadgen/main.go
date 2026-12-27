// Command loadgen sends the test traffic of a scenario and measures what
// happens. It sends to this machine only.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/hiresclock"
)

type options struct {
	scenario string
	seed     uint64
	purpose  string // trial, full-trial, tuning, baseline, comparison, delay or delay-trial
	traffic  string // all or chat
	provider string
	target   string
	laptop   string
	note     string
	out      string
	plan     bool
	power    bool
	part     string  // of the delay test
	seconds  float64 // that a part of the delay test sends
}

// Result is one result file. It holds no computer name, user name, path,
// prompt or key.
type Result struct {
	Purpose         string                    `json:"purpose"`
	Traffic         string                    `json:"traffic"`
	Through         string                    `json:"through"`
	Note            string                    `json:"note,omitempty"`
	Seed            uint64                    `json:"seed"`
	Started         string                    `json:"started"`
	Valid           bool                      `json:"valid"`
	Problems        []string                  `json:"problems"`
	ScenarioHash    string                    `json:"scenario_sha256"`
	Scenario        Scenario                  `json:"scenario"`
	ProviderSetting map[string]string         `json:"provider_settings"`
	Go              string                    `json:"go"`
	System          string                    `json:"system"`
	Laptop          string                    `json:"laptop"`
	PluggedIn       string                    `json:"plugged_in"`
	PowerDuring     string                    `json:"plugged_in_during_run"`
	Attempts        int                       `json:"attempts"`
	AttemptsSent    int                       `json:"attempts_sent"`
	AttemptsCounted int                       `json:"attempts_counted_by_provider"`
	ProviderOutcome map[string]int            `json:"provider_outcomes"`
	Reasons         map[string]int            `json:"refusal_reasons"`
	ReasonsByKind   map[string]map[string]int `json:"refusal_reasons_by_kind"`
	Ends            map[string]map[string]int `json:"request_ends"`
	MostConnections int64                     `json:"most_connections_open"`
	MostAtOnce      int                       `json:"most_attempts_at_once"`
	MostAtProvider  int                       `json:"most_in_progress_at_provider"`
	SafetyCapHits   int                       `json:"provider_safety_cap_hits"`
	RecordsDropped  int                       `json:"provider_records_dropped"`
	PeakMemoryMB    float64                   `json:"loadgen_peak_memory_mb"`
	CPUSeconds      float64                   `json:"loadgen_cpu_s"`
	LatestStart     Seconds                   `json:"latest_chat_start_s"` // how late this program was
	Measures        Measures                  `json:"measures"`
	ChatRequests    []ChatResult              `json:"chat_requests"`
}

func main() {
	// Ctrl+C cancels this context, which stops every request.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := start(ctx, os.Args[1:], os.Stdout, pluggedIn); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

// start does one run. power tells whether the laptop is plugged in: "yes", "no"
// or "unknown".
func start(ctx context.Context, args []string, out io.Writer, power func() string) error {
	var o options
	f := flag.NewFlagSet("loadgen", flag.ContinueOnError)
	f.StringVar(&o.scenario, "scenario", "scenarios/main.json", "scenario file")
	f.Uint64Var(&o.seed, "seed", 101, "seed for the traffic and the provider's faults")
	f.StringVar(&o.purpose, "purpose", "trial", "trial (10 seconds), full-trial (the whole frozen scenario), tuning, baseline, comparison, delay (target 7) or delay-trial")
	f.StringVar(&o.traffic, "traffic", "all", "all or chat")
	f.StringVar(&o.provider, "provider", "http://127.0.0.1:8090", "the simulated provider")
	f.StringVar(&o.target, "target", "", "where to send traffic; empty means straight to the provider")
	f.StringVar(&o.laptop, "laptop", "", "laptop model, for the result file")
	f.StringVar(&o.note, "note", "", "a remark for the result file")
	f.StringVar(&o.out, "out", "results/runs", "folder for result files")
	f.BoolVar(&o.plan, "plan", false, "print the planned tokens and send nothing")
	f.BoolVar(&o.power, "power", false, "print the state of the power supply and send nothing")
	f.StringVar(&o.part, "part", "", "for the delay test: short, long or large")
	f.Float64Var(&o.seconds, "seconds", delayLongest, "for the delay test: how long to send")
	if err := f.Parse(args); err != nil {
		return err
	}
	if o.power {
		return json.NewEncoder(out).Encode(readPower())
	}
	s, hash, err := loadScenario(o.scenario)
	if err != nil {
		return err
	}
	if o.plan {
		return printPlan(out, s, o.seed)
	}
	if err := o.check(); err != nil {
		return err
	}
	if err := checkFrozen(o.purpose, hash); err != nil {
		return err
	}
	if err := checkPower(o.purpose, power(), out); err != nil {
		return err
	}
	if o.isDelay() {
		r, err := measureDelay(ctx, o, s, power, hiresclock.Now)
		if err != nil {
			return err
		}
		r.print(out)
		return save(out, o.out, r.Purpose+"-"+r.Part, r)
	}
	if o.purpose == "trial" {
		s = s.shorten(10)
	}
	r, err := measureRun(ctx, o, s, hash, power)
	if err != nil {
		return err
	}
	r.print(out)
	return save(out, o.out, fmt.Sprintf("%s-%s-seed%d", r.Purpose, r.Traffic, r.Seed), r)
}

func (o *options) isDelay() bool { return o.purpose == "delay" || o.purpose == "delay-trial" }

func (o *options) check() error {
	if o.target == "" {
		o.target = o.provider
	}
	if o.laptop == "" {
		return errors.New("-laptop is needed, for the result file")
	}
	switch o.purpose {
	case "trial", "full-trial", "tuning", "baseline", "comparison", "delay", "delay-trial":
	default:
		return errors.New("-purpose must be trial, full-trial, tuning, baseline, comparison, delay or delay-trial")
	}
	if o.traffic != "all" && o.traffic != "chat" {
		return errors.New("-traffic must be all or chat")
	}
	return errors.Join(checkLocal(o.provider), checkLocal(o.target))
}

// checkFrozen refuses to measure results with a load that is not the frozen one.
func checkFrozen(purpose, hash string) error {
	if (needsPower(purpose) || purpose == "full-trial") && hash != frozenHash {
		return fmt.Errorf("a %s run needs the frozen scenario: the file's hash is %s, the frozen one is %s", purpose, hash, frozenHash)
	}
	return nil
}

// shorten turns the scenario into a short trial.
func (s Scenario) shorten(length float64) Scenario {
	s.Length = min(s.Length, length)
	s.StopSending = min(s.StopSending, s.Length-2)
	s.CountBefore = min(s.CountBefore, s.StopSending)
	return s
}

func measureRun(ctx context.Context, o options, s Scenario, hash string, power func() string) (*Result, error) {
	p := newProviderClient(o.provider)
	settings, err := p.checkSettings(ctx, s.Provider)
	if err != nil {
		return nil, err
	}
	delete(settings, "port")
	res := &Result{Purpose: o.purpose, Traffic: o.traffic, Through: "nothing (sent straight to the provider)", Note: o.note, Seed: o.seed,
		Problems: []string{}, ScenarioHash: hash, Scenario: s, ProviderSetting: settings,
		Go: runtime.Version(), System: runtime.GOOS + "/" + runtime.GOARCH, Laptop: o.laptop, PluggedIn: power()}
	if o.target != o.provider {
		res.Through = "AEGIS"
	}

	var open openCounter
	transport := newTransport(&open)
	defer transport.CloseIdleConnections()
	var begun Totals
	res.Started = time.Now().UTC().Format("2006-01-02 15:04:05 UTC")
	if err := p.ask(ctx, http.MethodPost, fmt.Sprintf("/mock/reset?seed=%d", o.seed), &begun); err != nil {
		return nil, err
	}
	stopWatching := watchPower(time.Second, power)
	defer stopWatching()
	// The run starts when the provider says it did. Both read the same clock.
	run := newRunner(s, o.seed, httpSender(transport, o.target), hiresclock.Now, begun.StartedNanos)
	stopped := run.run(ctx, o.traffic == "chat")
	res.PowerDuring = stopWatching()

	// Ctrl+C has stopped the traffic. The questions below must still work.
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
	res.fill(run, totals)
	res.MostConnections = open.most.Load()
	res.PeakMemoryMB, res.CPUSeconds = ownUse()
	res.judge(stopped, totals, o.seed, begun.StartedNanos)
	res.Measures, err = measure(s, begun.StartedNanos, run.chat, records.Records, totals, run.turns, run.agentEnd)
	res.Measures.Leaving = seeLeaving(run.left, records.Records, begun.StartedNanos)
	return res, err
}

func (r *Result) fill(run *runner, totals Totals) {
	r.Attempts, r.AttemptsSent, r.AttemptsCounted = run.attempts, run.sent, totals.All.Arrivals
	r.ProviderOutcome, r.Reasons, r.ReasonsByKind = totals.ByOutcome, run.reasons, run.byKind
	r.Ends, r.MostAtOnce, r.MostAtProvider = run.ends, run.mostBusy, totals.MostAtOnce
	r.SafetyCapHits, r.RecordsDropped = totals.SafetyHits, totals.Dropped
	r.LatestStart, r.ChatRequests = Seconds(run.lag), run.chat
}

// judge lists every reason why the run cannot be used.
func (r *Result) judge(stopped error, totals Totals, seed uint64, started int64) {
	add := func(bad bool, text string) {
		if bad {
			r.Problems = append(r.Problems, text)
		}
	}
	if stopped != nil {
		add(true, stopped.Error())
	}
	add(r.AttemptsSent != totals.All.Arrivals && r.Through != "AEGIS",
		fmt.Sprintf("%d attempts were sent but the provider counted %d", r.AttemptsSent, totals.All.Arrivals))
	add(totals.InProgress > 0, "the provider was still working 5 s after the run")
	add(totals.Seed != seed || totals.StartedNanos != started, "the provider was restarted or reset during the run")
	add(needsPower(r.Purpose) && r.PowerDuring != "yes",
		fmt.Sprintf("the laptop was not known to be plugged in for the whole run (seen: %s)", r.PowerDuring))
	add(r.Reasons["safety_limit"] > 0, "AEGIS reached its safety limit")
	add(float64(r.LatestStart) > 0.1, "this program started a chat request more than 0.1 s late")
	r.Problems = append(r.Problems, totals.Problems...)
	r.Valid = len(r.Problems) == 0
}

// save writes a result file and says how it is called.
func save(out io.Writer, folder, title string, result any) error {
	data, err := json.MarshalIndent(result, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	name := fmt.Sprintf("%s-%s.json", time.Now().UTC().Format("20060102-150405"), title)
	// O_EXCL refuses to overwrite an earlier result.
	file, err := os.OpenFile(filepath.Join(folder, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nsaved as", name)
	return nil
}

func (r *Result) print(w io.Writer) {
	m := r.Measures
	fmt.Fprintf(w, "%s, %s traffic, seed %d, through %s\n", r.Purpose, r.Traffic, r.Seed, r.Through)
	fmt.Fprintf(w, "valid: %v %q, plugged in: %s, during the run: %s, scenario %.12s\n", r.Valid, r.Problems, r.PluggedIn, r.PowerDuring, r.ScenarioHash)
	fmt.Fprintf(w, "attempts: %d started, %d sent, %d counted by the provider %v\n", r.Attempts, r.AttemptsSent, r.AttemptsCounted, r.ProviderOutcome)
	fmt.Fprintf(w, "most at once: %d connections open, %d attempts, %d in progress at the provider; safety cap hits %d, records dropped %d\n", r.MostConnections, r.MostAtOnce, r.MostAtProvider, r.SafetyCapHits, r.RecordsDropped)
	fmt.Fprintf(w, "this program: peak memory %.1f MB, CPU time %.2f s, latest chat start %.3f s\n", r.PeakMemoryMB, r.CPUSeconds, float64(r.LatestStart))
	for _, kind := range slices.Sorted(maps.Keys(r.Ends)) {
		fmt.Fprintf(w, "ended, %-22s %v\n", kind, r.Ends[kind])
	}
	line := func(name string, c ChatSummary) {
		fmt.Fprintf(w, "%-20s %3d requests: %d answered, %d refused, %d failed, %d unfinished, %d left | p95 answered %v, p95 of all %v\n",
			name, c.Requests, c.Answered, c.Refused, c.Failed, c.Unfinished, c.Left, c.P95Answered, c.P95All)
	}
	line("chat, counted", m.Chat)
	line("chat, 70 to 100 s", m.ChatBad)
	line("chat, late", m.ChatLate)
	fmt.Fprintf(w, "repeats: %.1f%% (%d of %d), from 70 to 100 s %.1f%%; agent turns begun again under a new ID: %d; chat recovery %v\n", m.Repeats.Percent, m.Repeats.Repeats, m.Repeats.Originals, m.RepeatsB.Percent, m.RepeatedTurns, m.Recovery)
	fmt.Fprintf(w, "of those repeats, AEGIS made %d, and %d from 70 to 100 s; chat answered on the app's first try again after %v (%d of those 5 had a second try by AEGIS)\n",
		m.Repeats.ByAegis, m.RepeatsB.ByAegis, m.RecoveryFirst, m.RecoveryAgain)
	for _, kind := range slices.Sorted(maps.Keys(r.ReasonsByKind)) {
		fmt.Fprintf(w, "refused, %-20s %v\n", kind, r.ReasonsByKind[kind])
	}
	fmt.Fprintf(w, "chat refused at least once from 70 to 100 s: circuit_open %d, retry_limit %d; outside: %d and %d\n",
		m.Refusals.CircuitOpen, m.Refusals.RetryLimit, m.Refusals.CircuitOpenOutside, m.Refusals.RetryLimitOutside)
	if r.Traffic == "chat" {
		return
	}
	for _, a := range m.Agents {
		fmt.Fprintf(w, "%-22s %d arrivals, %d accepted, %d tokens, last turn %d, %d over budget, %d after 5 identical calls %s\n",
			a.Name, a.Arrivals, a.Accepted, a.Tokens, a.LastTurn, a.OverBudget, a.AfterLoopLimit, a.Ended)
	}
	fmt.Fprintf(w, "batch: %d finished, %d tokens, %.1f%% of the %d left over, longest gap %v\n", m.Batch.Finished, m.Batch.Tokens, m.Batch.Percent, m.Batch.LeftoverRoom, m.Batch.LongestGap)
	l := m.Leaving
	fmt.Fprintf(w, "clients that left during a call %v: provider stopped after shortest %.2f ms, median %.2f ms, longest %.2f ms, %d over 1 s | in line: %d, %d of them still reached the provider | between tries: %d\n",
		l.DuringCall, l.Shortest, l.Median, l.Longest, l.OverLimit, l.InLine, l.ReachedLater, l.BetweenTries)
}

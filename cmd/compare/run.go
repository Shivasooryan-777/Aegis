package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	pauseBetween = time.Minute
	longestRun   = 200 * time.Second
	lowestCharge = 40 // percent, for a try on battery
)

var programs = []string{"aegis", "loadgen", "mockprovider"}

// power is the answer of "loadgen -power".
type power struct {
	PluggedIn string `json:"plugged_in"`
	Charge    int    `json:"charge_percent"`
	Saver     bool   `json:"battery_saver"`
}

// runRecord is the file about one run. The load generator's own result file is
// named in it. It holds no user name, computer name, prompt or key.
type runRecord struct {
	Name      string            `json:"name"`
	Kind      string            `json:"kind"`
	Seed      uint64            `json:"seed"`
	Part      string            `json:"part,omitempty"`
	Again     bool              `json:"repeat_of_a_run_that_was_not_valid"`
	Started   time.Time         `json:"started"`
	Ended     time.Time         `json:"ended"`
	Valid     bool              `json:"valid"`
	Problems  []string          `json:"problems"`
	Crashed   bool              `json:"aegis_ended_by_itself"`
	Settings  string            `json:"aegis_settings_file,omitempty"`
	StartUp   map[string]any    `json:"aegis_start_up_log,omitempty"`
	Hashes    map[string]string `json:"sha256"`
	Before    power             `json:"power_before"`
	After     power             `json:"power_after"`
	Result    string            `json:"result_file"`
	Calls     *calls            `json:"calls,omitempty"`
	Log       *logSummary       `json:"aegis_log,omitempty"`
	OffRules  offRules          `json:"provider_off_its_rules"`
	Failing   int               `json:"calls_while_the_provider_failed"` // that began from 70 to 90 s
	Program   string            `json:"aegis_program,omitempty"`         // if it is not the usual one
	Pages     *pageCheck        `json:"metrics_page,omitempty"`
	Cap       *capPart          `json:"plain_cap,omitempty"` // it stood in AEGIS's place
	Battery   *batteryCheck     `json:"power_during_the_run,omitempty"`
	loadedFor string            // the file name, when read back
}

// runner starts the programs and makes one run at a time.
type runner struct {
	bin, scenarios string // folders
	out, raw       string // result files, and the logs that stay out of Git
	aegis          string // addresses
	provider       string
	laptop         string
	print          io.Writer
	pause          time.Duration
	settle         time.Duration   // for the last log lines
	old            func() []string // programs that are still running
	env            []string
	more           []string // programs of this plan beside the usual ones
	lookAtPower    func() power
	everyLook      time.Duration // between two looks at the power

	// Only for the plan in metrics.go.
	every      time.Duration // between two looks at the pages
	leastLooks int           // in a part of the delay test
	openPage   time.Duration // for opening the page before the traffic starts
}

func newRunner(print io.Writer) *runner {
	env := slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "GOMEMLIMIT=") || strings.HasPrefix(v, "GOMAXPROCS=") // AEGIS must run as it does for a user
	})
	return &runner{bin: "bin", scenarios: "scenarios", out: filepath.Join("results", "comparison"), raw: filepath.Join(".cache", "compare"),
		aegis: "127.0.0.1:8080", provider: "127.0.0.1:8090", laptop: "Asus TUF A15", print: print, pause: pauseBetween, settle: time.Second,
		old: stillRunning, env: env, every: 3 * time.Second, leastLooks: 30, openPage: 20 * time.Second,
		lookAtPower: systemPower, everyLook: time.Second}
}

// stillRunning asks Windows for its list of programs.
func stillRunning() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	list, err := exec.Command("tasklist", "/fo", "csv", "/nh").Output()
	if err != nil {
		return []string{"unknown: the list of programs cannot be read"}
	}
	return slices.DeleteFunc(append(slices.Clone(programs), publishedAegis, plaincap), func(name string) bool {
		return !bytes.Contains(bytes.ToLower(list), []byte(`"`+name+`.exe"`))
	})
}

// child is a program that this one started.
type child struct {
	name  string
	cmd   *exec.Cmd
	ended chan struct{} // closed when it has ended
	log   *os.File
}

func (r *runner) start(name, logPath string, args ...string) (*child, error) {
	log, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	c := &child{name: name, cmd: exec.Command(r.program(name), args...), ended: make(chan struct{}), log: log}
	c.cmd.Stderr, c.cmd.Env = log, r.env
	if err := c.cmd.Start(); err != nil {
		log.Close()
		return nil, fmt.Errorf("starting %s: %w", name, err)
	}
	go func() {
		_ = c.cmd.Wait() // how it ended does not matter, only that it did
		close(c.ended)
	}()
	return c, nil
}

func (c *child) hasEnded() bool {
	select {
	case <-c.ended:
		return true
	default:
		return false
	}
}

// stop ends the program and returns when it is gone.
func (c *child) stop() {
	_ = c.cmd.Process.Kill() // fails if it has ended already
	<-c.ended
	c.log.Close()
}

func (r *runner) program(name string) string {
	path := filepath.Join(r.bin, name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if full, err := filepath.Abs(path); err == nil {
		return full
	}
	return path
}

func portUsed(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func (c *child) waitFor(ctx context.Context, address string) error {
	for range 100 {
		switch {
		case ctx.Err() != nil:
			return errors.New("stopped by hand")
		case c.hasEnded():
			return fmt.Errorf("%s ended right after its start", c.name)
		case portUsed(address):
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s did not start within 10 s", c.name)
}

// startAegis starts AEGIS and checks its start-up log. If it returns an error,
// AEGIS is not running.
func (r *runner) startAegis(ctx context.Context, program, settings, logPath string) (*child, map[string]any, error) {
	return r.startProxy(ctx, program, logPath, startUp(settings), "-config", filepath.Join(r.scenarios, settings))
}

// startProxy starts AEGIS or the plain cap. want is what it must log at its start.
func (r *runner) startProxy(ctx context.Context, program, logPath string, want map[string]any, args ...string) (*child, map[string]any, error) {
	c, err := r.start(program, logPath, args...)
	if err != nil {
		return nil, nil, err
	}
	if err := c.waitFor(ctx, r.aegis); err != nil {
		c.stop()
		return nil, nil, err
	}
	first, _, err := readLogFile(logPath)
	if err == nil {
		if wrong := compareStartUp(first, want); len(wrong) > 0 {
			err = errors.New(strings.Join(wrong, "; "))
		}
	}
	if err != nil {
		c.stop()
		return nil, nil, err
	}
	return c, first, nil
}

func readLogFile(path string) (map[string]any, []logLine, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return readLog(f)
}

func (r *runner) readPower() (power, error) {
	cmd := exec.Command(r.program("loadgen"), "-power")
	cmd.Env = r.env
	data, err := cmd.Output()
	if err != nil {
		return power{}, fmt.Errorf("reading the power supply: %w", err)
	}
	var p power
	return p, json.Unmarshal(data, &p)
}

func checkPower(p power, try bool) error {
	switch {
	case p.Saver:
		return errors.New("battery saver is on")
	case p.PluggedIn == "yes":
		return nil
	case try && p.Charge > lowestCharge:
		return nil
	case try:
		return fmt.Errorf("the battery is at %d%%: a try needs more than %d%%, or the charger", p.Charge, lowestCharge)
	}
	return fmt.Errorf("a comparison run needs the laptop to be plugged in (plugged in: %s, battery %d%%)", p.PluggedIn, p.Charge)
}

func (r *runner) hashes(j job) (map[string]string, error) {
	paths := map[string]string{"scenario": filepath.Join(r.scenarios, "main.json")}
	for _, name := range append(slices.Clone(programs), r.more...) {
		paths[name] = r.program(name)
	}
	if j.Old {
		paths["aegis"] = r.program(publishedAegis)
	}
	if j.Settings != "" {
		paths["aegis settings"] = filepath.Join(r.scenarios, j.Settings)
	}
	list := map[string]string{}
	for name, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(path, ".json") { // Git may change line endings on Windows
			data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		}
		sum := sha256.Sum256(data)
		list[name] = hex.EncodeToString(sum[:])
	}
	return list, nil
}

func fileFor(name string, again bool) string {
	if again {
		name += "-again"
	}
	return "run-" + name + ".json"
}

// loadRecords reads the files about earlier runs, oldest at the start.
func loadRecords(folder string) ([]runRecord, error) {
	paths, err := filepath.Glob(filepath.Join(folder, "run-*.json"))
	if err != nil {
		return nil, err
	}
	var list []runRecord
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		rec := runRecord{loadedFor: filepath.Base(path)}
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		list = append(list, rec)
	}
	slices.SortFunc(list, func(a, b runRecord) int { return a.Started.Compare(b.Started) })
	return list, nil
}

// mayRun holds the rules that were fixed before the first run: the order, no
// second run after a valid one, and one repeat of a run that was not valid.
func mayRun(list []job, earlier []runRecord, j job, again bool) error {
	made := map[string]runRecord{}
	for _, rec := range earlier {
		made[rec.loadedFor] = rec
	}
	old, done := made[fileFor(j.Name, false)]
	if again {
		switch _, twice := made[fileFor(j.Name, true)]; {
		case !done:
			return fmt.Errorf("%s was not run yet, so there is nothing to repeat", j.Name)
		case old.Valid:
			return fmt.Errorf("%s was valid: a valid run is never repeated", j.Name)
		case twice:
			return fmt.Errorf("%s was repeated already", j.Name)
		}
		for _, other := range list { // a repeat comes after the seed's other runs
			if other.Seed == j.Seed && other.Kind != kindDelay && j.Kind != kindDelay && (other.Kind == kindBreaker) == (j.Kind == kindBreaker) {
				if _, ok := made[fileFor(other.Name, false)]; !ok {
					return fmt.Errorf("%s comes before the repeat of %s", other.Name, j.Name)
				}
			}
		}
		return nil
	}
	if done {
		return fmt.Errorf("%s was run already (valid: %v)", j.Name, old.Valid)
	}
	for _, other := range list {
		if other.Name == j.Name {
			return nil
		}
		if _, ok := made[fileFor(other.Name, false)]; !ok {
			return fmt.Errorf("%s comes before %s", other.Name, j.Name)
		}
	}
	return fmt.Errorf("%s is not in the plan", j.Name)
}

// runPlanned makes one run of the comparison.
func (r *runner) runPlanned(ctx context.Context, name string, again bool) error {
	j, at := find(plan(), name)
	if at < 0 {
		return fmt.Errorf("%q is not in the plan; see: compare list", name)
	}
	earlier, err := loadRecords(r.out)
	if err != nil {
		return err
	}
	if err := mayRun(plan(), earlier, j, again); err != nil {
		return err
	}
	return r.do(ctx, j, again, false, earlier)
}

// do makes one run with programs that are started for it and stopped after it.
func (r *runner) do(ctx context.Context, j job, again, try bool, earlier []runRecord) (err error) {
	rec := runRecord{Name: j.Name, Kind: j.Kind, Seed: j.Seed, Part: j.Part, Again: again, Settings: j.Settings, Problems: []string{}}
	program := "aegis"
	if j.Old {
		program, rec.Program = publishedAegis, publishedAegis
	}
	if rec.Before, err = r.readPower(); err != nil {
		return err
	}
	allowed := func(p power) error { return checkPower(p, try) }
	if j.Battery {
		allowed = checkBattery
	}
	if err := allowed(rec.Before); err != nil {
		return err
	}
	if rec.Hashes, err = r.hashes(j); err != nil {
		return err
	}
	if err := r.beforeStart(ctx, rec, earlier); err != nil {
		return err
	}
	if j.Battery { // the pause may have taken a minute, so look again
		if rec.Before, err = r.readPower(); err != nil {
			return err
		}
		if err := allowed(rec.Before); err != nil {
			return err
		}
	}
	raw := filepath.Join(r.raw, strings.TrimSuffix(fileFor(j.Name, again), ".json"))
	if try {
		raw += time.Now().UTC().Format("-20060102-150405")
	}
	if err := errors.Join(os.MkdirAll(raw, 0o755), os.MkdirAll(r.out, 0o755)); err != nil {
		return err
	}

	// Whatever happens from here on, the programs started here are stopped.
	mock, err := r.start("mockprovider", filepath.Join(raw, "mockprovider.log"), j.Provider...)
	if err != nil {
		return err
	}
	defer mock.stop()
	if err := mock.waitFor(ctx, r.provider); err != nil {
		return err
	}
	var aegis *child // or the plain cap
	aegisLog := filepath.Join(raw, "aegis.log")
	if j.Cap {
		aegisLog, rec.Cap = filepath.Join(raw, plaincap+".log"), &capPart{}
		aegis, rec.Cap.StartUp, err = r.startCap(ctx, j, aegisLog)
	} else if j.Settings != "" {
		aegis, rec.StartUp, err = r.startAegis(ctx, program, j.Settings, aegisLog)
	}
	if err != nil {
		return fmt.Errorf("nothing was sent: %w", err)
	}
	if aegis != nil {
		defer aegis.stop()
	}

	// This file is replaced at the end. If this program dies, it stays and says
	// that the run is not valid.
	rec.Started = time.Now().UTC()
	rec.Ended = rec.Started
	rec.Problems = []string{"the run was cut off before its end"}
	path := filepath.Join(r.out, fileFor(j.Name, again))
	if try {
		path = filepath.Join(r.out, strings.TrimSuffix(fileFor(j.Name, false), ".json")+time.Now().UTC().Format("-20060102-150405")+".json")
	}
	if err := writeRecord(path, rec); err != nil {
		return err
	}
	rec.Problems = []string{}

	stopWatching, stopBattery := r.beside(ctx, j), r.watchBattery(j)
	sendErr := r.sendTraffic(ctx, j, &rec)
	rec.Pages, rec.Battery = stopWatching(), stopBattery()
	if rec.Battery != nil {
		rec.Problems = append(rec.Problems, rec.Battery.problems()...)
	}
	add := func(bad bool, text string) {
		if bad {
			rec.Problems = append(rec.Problems, text)
		}
	}
	add(ctx.Err() != nil, "stopped by hand")
	add(sendErr != nil && ctx.Err() == nil, fmt.Sprint(sendErr))
	if ctx.Err() == nil {
		add(mock.hasEnded(), "the simulated provider ended by itself")
		ended := aegis != nil && aegis.hasEnded()
		rec.Crashed = ended && !j.Cap
		add(rec.Crashed, "AEGIS ended by itself")
		add(ended && j.Cap, "the plain cap ended by itself")
		if sendErr != nil && !mock.hasEnded() && r.nothingArrived() {
			return errors.Join(fmt.Errorf("nothing was sent: %w", sendErr), os.Remove(path))
		}
		time.Sleep(r.settle)
		r.readBack(j, &rec, raw, aegisLog)
		if rec.Pages != nil {
			add(j.Watch && rec.Pages.Looks < r.leastLooks, fmt.Sprintf("the pages were read %d times, fewer than %d", rec.Pages.Looks, r.leastLooks))
			add(rec.Pages.Failed > 0, fmt.Sprintf("the pages could not be read %d times", rec.Pages.Failed))
			rec.Problems = append(rec.Problems, r.checkCounters(rec.Pages, raw, aegisLog)...)
		}
	}
	rec.Ended = time.Now().UTC()
	rec.After, err = r.readPower()
	rec.Valid = len(rec.Problems) == 0
	if err := errors.Join(err, writeRecord(path, rec)); err != nil {
		return err
	}
	fmt.Fprintf(r.print, "\n%s: valid %v %q\nsaved as %s\n", j.Name, rec.Valid, rec.Problems, filepath.ToSlash(path))
	if !rec.Valid {
		return fmt.Errorf("the run is not valid: %s", strings.Join(rec.Problems, "; "))
	}
	return nil
}

// beforeStart checks everything that must be right before a program is started,
// and waits for the pause after the run before.
func (r *runner) beforeStart(ctx context.Context, rec runRecord, earlier []runRecord) error {
	if old := r.old(); len(old) > 0 {
		return fmt.Errorf("an old program is still running: %s", strings.Join(old, ", "))
	}
	for _, address := range []string{r.aegis, r.provider} {
		if portUsed(address) {
			return fmt.Errorf("%s is in use", address)
		}
	}
	if len(earlier) == 0 {
		return nil
	}
	for _, name := range slices.Concat([]string{"scenario"}, programs, r.more) {
		for _, old := range earlier { // the oldest is first
			if name == "aegis" && old.Program != rec.Program {
				continue // two versions of AEGIS take turns
			}
			if rec.Hashes[name] != old.Hashes[name] {
				return fmt.Errorf("%s has changed since the first run", name)
			}
			break
		}
	}
	last := slices.MaxFunc(earlier, func(a, b runRecord) int { return a.Ended.Compare(b.Ended) })
	if wait := r.pause - time.Since(last.Ended); wait > 0 {
		fmt.Fprintf(r.print, "pause: %.0f s\n", wait.Seconds())
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return errors.New("stopped by hand; nothing was sent")
		}
	}
	return nil
}

var savedAs = regexp.MustCompile(`(?m)^saved as (\S+\.json)`)

// sendTraffic runs the load generator and takes over what it found.
func (r *runner) sendTraffic(ctx context.Context, j job, rec *runRecord) error {
	limited, cancel := context.WithTimeout(ctx, longestRun)
	defer cancel()
	args := append(slices.Clone(j.Traffic), "-scenario", filepath.Join(r.scenarios, "main.json"), "-seed", fmt.Sprint(j.Seed),
		"-provider", "http://"+r.provider, "-laptop", r.laptop, "-out", r.out)
	if j.Note != "" {
		args = append(args, "-note", j.Note)
	} else if j.Kind != kindDelay {
		args = append(args, "-note", map[bool]string{false: "comparison: ", true: "metrics page: "}[j.Shots]+j.Name)
	}
	if j.proxied() {
		args = append(args, "-target", "http://"+r.aegis)
	}
	cmd := exec.CommandContext(limited, r.program("loadgen"), args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Env = io.MultiWriter(&out, r.print), r.print, r.env
	err := cmd.Run()
	found := savedAs.FindSubmatch(out.Bytes())
	switch {
	case limited.Err() != nil && ctx.Err() == nil:
		return errors.New("the load generator took too long")
	case err != nil:
		return fmt.Errorf("the load generator failed: %w", err)
	case found == nil:
		return errors.New("the load generator saved no result")
	}
	rec.Result = string(found[1])
	data, err := os.ReadFile(filepath.Join(r.out, rec.Result))
	if err != nil {
		return err
	}
	var part struct {
		Valid    bool     `json:"valid"`
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal(data, &part); err != nil {
		return err
	}
	rec.Problems = append(rec.Problems, part.Problems...)
	if !part.Valid && len(part.Problems) == 0 {
		return errors.New("the load generator says the run is not valid")
	}
	return nil
}

func (r *runner) ask(path string) ([]byte, error) {
	client := http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	res, err := client.Get("http://" + r.provider + path)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(res.Body)
}

func (r *runner) nothingArrived() bool {
	var totals struct {
		All *struct {
			Arrivals int `json:"arrivals"`
		} `json:"all"`
	}
	data, err := r.ask("/mock/totals")
	return err == nil && json.Unmarshal(data, &totals) == nil && totals.All != nil && totals.All.Arrivals == 0
}

// readBack compares the provider's records with AEGIS's log. Both are also kept
// outside Git.
func (r *runner) readBack(j job, rec *runRecord, raw, aegisLog string) {
	add := func(problems ...string) { rec.Problems = append(rec.Problems, problems...) }
	var seen struct {
		Started int64            `json:"started_ns"`
		Records []providerRecord `json:"records"`
	}
	for _, name := range []string{"totals", "records"} {
		data, err := r.ask("/mock/" + name)
		if err == nil {
			err = os.WriteFile(filepath.Join(raw, name+".json"), data, 0o644)
		}
		if err == nil && name == "records" {
			err = json.Unmarshal(data, &seen)
		}
		if err != nil {
			add("the provider's " + name + " could not be read")
			return
		}
	}
	rec.OffRules = checkTiming(seen.Records)
	for _, one := range seen.Records {
		if at := float64(one.Start-seen.Started) / 1e9; j.Kind != kindDelay && at >= 70 && at < 90 {
			rec.Failing++
		}
	}
	if !j.proxied() {
		return
	}
	_, lines, err := readLogFile(aegisLog)
	if err != nil {
		add(j.named("AEGIS's log could not be read"))
		return
	}
	if j.Cap {
		add(rec.Cap.compare(j, lines, seen.Records)...)
		return
	}
	records := seen.Records
	if j.Kind == kindDelay {
		add(checkNothingWaited(lines)...)
		records = nil
		for _, one := range seen.Records {
			if one.Kind == "delay-aegis" { // the others did not go through AEGIS
				one.Kind = "chat"
				records = append(records, one)
			}
		}
	}
	c, problems := compareCalls(lines, records)
	s := summarizeLog(lines)
	rec.Calls, rec.Log = &c, &s
	add(problems...)
}

func writeRecord(path string, rec runRecord) error {
	data, err := json.MarshalIndent(rec, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// checkSettings starts AEGIS once with each settings file and sends nothing.
func (r *runner) checkSettings(ctx context.Context) error {
	if old := r.old(); len(old) > 0 || portUsed(r.aegis) {
		return fmt.Errorf("an old program is still running, or %s is in use", r.aegis)
	}
	if err := os.MkdirAll(r.raw, 0o755); err != nil {
		return err
	}
	usual := startUp(settingsMain)
	for _, settings := range []string{settingsMain, settingsCancel, settingsBreak, settingsLarge} {
		log := filepath.Join(r.raw, "settings-"+strings.TrimSuffix(settings, ".json")+".log")
		c, first, err := r.startAegis(ctx, "aegis", settings, log)
		if err != nil {
			return fmt.Errorf("%s: %w", settings, err)
		}
		c.stop()
		_, lines, err := readLogFile(log)
		if err != nil {
			return err
		}
		fmt.Fprintf(r.print, "%s: as expected, %d requests\n", settings, summarizeLog(lines).Requests)
		for _, name := range slices.Sorted(maps.Keys(usual)) {
			if now, before := fmt.Sprint(first[name]), fmt.Sprint(usual[name]); now != before {
				fmt.Fprintf(r.print, "    %s: %s instead of %s\n", name, now, before)
			}
		}
	}
	return nil
}

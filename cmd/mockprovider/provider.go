package main

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const maxAnswerTokens = 100_000

var errBusy = errors.New("requests are still in progress")

// Provider is the simulated provider without its web server.
//
// Many requests run at once and share this data. mu is a lock: whoever holds it
// is the one allowed to touch the fields below it. It is never held while waiting.
type Provider struct {
	cfg    Config
	now    func() int64 // the clock, replaced in tests
	manual bool         // tests move time by hand, so no timers
	log    *slog.Logger

	mu         sync.Mutex
	seed       uint64
	started    int64
	inProgress int
	mostAtOnce int
	safetyStop int
	pool       pool
	tokens     tank
	requests   tank
	book       *book
	timer      *time.Timer
}

func newProvider(cfg Config, now func() int64, log *slog.Logger) *Provider {
	p := &Provider{cfg: cfg, now: now, log: log}
	p.clear(cfg.Seed)
	return p
}

func (p *Provider) clear(seed uint64) {
	now := p.now()
	p.seed, p.started, p.safetyStop, p.mostAtOnce = seed, now, 0, 0
	p.pool = pool{fullSpeed: p.cfg.FullSpeed, last: now}
	p.tokens = newTank(p.cfg.TokenStock, p.cfg.TokensPerMinute, now)
	p.requests = newTank(p.cfg.RequestStock, p.cfg.RequestsPerMinute, now)
	p.book = newBook(p.cfg.MaxRecords)
}

// Reset forgets everything and starts the clock of the bad period again.
func (p *Provider) Reset(seed uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inProgress > 0 {
		return errBusy
	}
	p.clear(seed)
	return nil
}

func (p *Provider) currentSeed() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seed
}

// attempt is one request while it is being handled.
type attempt struct {
	record   Record
	accepted bool
	job      *job
	limit    int // max_tokens, or 0 if the request has none
	reserved int // tokens taken on arrival
	answer   int // tokens the full answer will have
	fails    bool
	slow     float64 // how many times more work than normal
}

// ask is what the provider needs to know about a request's content.
type ask struct {
	InputTokens  int
	MaxTokens    int // 0 means the request did not set it
	AnswerTokens int // 0 means the provider chooses
}

// refusal says why a request was not started.
type refusal struct {
	Status     int
	Outcome    string
	Message    string
	RetryAfter time.Duration // 0 means no Retry-After header
}

// arrive counts a request as soon as it comes in. A refusal here is the safety
// stop. Every attempt without a refusal must be passed to end or refuse.
func (p *Provider) arrive(l Labels) (*attempt, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	a := &attempt{record: Record{Labels: l, StartNanos: now}}
	a.record.Attempt = p.book.arrive(l)
	if p.inProgress >= p.cfg.MaxInProgress {
		p.safetyStop++
		if p.safetyStop == 1 {
			p.log.Error("safety stop: too many requests in progress, this run's results are not valid", "cap", p.cfg.MaxInProgress)
		}
		r := &refusal{Status: http.StatusServiceUnavailable, Outcome: outcomeSafetyCap,
			Message: "the simulated provider's safety cap was reached; this run's results are not valid"}
		p.write(a, r.Outcome, r.Status, now)
		return nil, r
	}
	p.inProgress++
	p.mostAtOnce = max(p.mostAtOnce, p.inProgress)
	return a, nil
}

// start accepts a request and begins the work, or says why not.
func (p *Provider) start(a *attempt, q ask) *refusal {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.advance(now)
	a.record.InputTokens = q.InputTokens
	a.limit = q.MaxTokens
	a.reserved = q.InputTokens + q.MaxTokens

	if r := p.checkLimits(float64(a.reserved)); r != nil {
		return r
	}

	// Accepted. Luck uses this count, so an earlier 429 for lack of tokens
	// does not change a request's luck between runs.
	a.accepted = true
	n := p.book.accept(a.record.RequestID)
	a.record.Accepted = n
	id := a.record.RequestID
	if id == "" {
		id = "unlabelled " + strconv.Itoa(p.book.unlabelled)
	}
	if p.cfg.RequestsPerMinute > 0 {
		p.requests.take(1)
	}
	if luck(p.seed, "429", id, n) < p.cfg.Random429Rate {
		return &refusal{Status: http.StatusTooManyRequests, Outcome: outcomeRandom429,
			Message: "simulated random 429", RetryAfter: time.Second}
	}

	p.plan(a, q, id, n, now)
	p.tokens.take(float64(a.reserved))
	a.job = p.pool.add(p.work(a), func(at int64) { p.settle(a, at) })
	p.schedule()
	return nil
}

func (p *Provider) checkLimits(need float64) *refusal {
	if need > p.cfg.TokenStock {
		return &refusal{Status: http.StatusRequestEntityTooLarge, Outcome: outcomeTooLarge,
			Message: "the request needs more tokens than the limit can ever hold"}
	}
	wait := p.tokens.wait(need)
	if p.cfg.RequestsPerMinute > 0 {
		wait = max(wait, p.requests.wait(1))
	}
	if wait > 0 {
		return &refusal{Status: http.StatusTooManyRequests, Outcome: outcomeRateLimited,
			Message: "rate limit reached", RetryAfter: wait}
	}
	return nil
}

// plan decides the answer length and the faults.
func (p *Provider) plan(a *attempt, q ask, id string, n int, now int64) {
	a.answer = q.AnswerTokens
	if a.answer == 0 {
		choices := float64(p.cfg.AnswerMax - p.cfg.AnswerMin + 1)
		a.answer = p.cfg.AnswerMin + int(luck(p.seed, "length", id, n)*choices)
	}
	if a.limit > 0 {
		a.answer = min(a.answer, a.limit)
	}
	rate := p.cfg.ErrorRate
	age := time.Duration(now - p.started)
	if age >= p.cfg.BadStart && age < p.cfg.BadStart+p.cfg.BadLength {
		rate = p.cfg.BadRate
	}
	a.fails = luck(p.seed, "error", id, n) < rate
	a.slow = 1
	if luck(p.seed, "slow", id, n) < p.cfg.SlowRate {
		a.slow = p.cfg.SlowFactor
	}
}

// work is how long the attempt takes at full speed. A failure stops where the
// answer would have started.
func (p *Provider) work(a *attempt) time.Duration {
	seconds := p.cfg.FirstDelay.Seconds()
	if !a.fails {
		seconds += float64(a.answer) / p.cfg.TokensPerSecond
	}
	return time.Duration(math.Round(seconds * a.slow * float64(time.Second)))
}

// settle corrects the token stock when the work is finished.
func (p *Provider) settle(a *attempt, at int64) {
	if a.fails {
		p.charge(a, 0, 0, at)
		return
	}
	p.charge(a, a.record.InputTokens+a.answer, a.answer, at)
}

func (p *Provider) charge(a *attempt, tokens, output int, at int64) {
	p.tokens.refill(at)
	if tokens <= a.reserved {
		p.tokens.giveBack(float64(a.reserved - tokens))
	} else {
		p.tokens.take(float64(tokens - a.reserved)) // no max_tokens: may go below zero
	}
	a.record.TokensCharged = tokens
	a.record.OutputTokens = output
}

// end closes an attempt that was started. left says that the client is gone.
func (p *Provider) end(a *attempt, left bool) Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.advance(now)
	outcome, status := outcomeFinished, http.StatusOK
	if a.fails {
		outcome, status = outcomeFailed, http.StatusInternalServerError
	}
	if left {
		outcome, status = outcomeCancelled, 0
		if !a.job.finished {
			done := p.pool.remove(a.job)
			output := p.produced(a, done)
			p.charge(a, a.record.InputTokens+output, output, now)
			p.schedule() // the others go faster now
		}
	}
	p.inProgress--
	return p.write(a, outcome, status, now)
}

// produced is how many whole answer tokens an amount of work has made.
func (p *Provider) produced(a *attempt, done time.Duration) int {
	if a.fails {
		return 0
	}
	seconds := done.Seconds()/a.slow - p.cfg.FirstDelay.Seconds()
	// The tiny addition stops rounding from losing a token that is complete.
	tokens := int(math.Floor(seconds*p.cfg.TokensPerSecond + 1e-6))
	return min(max(tokens, 0), a.answer)
}

// refuse closes an attempt that was not started.
func (p *Provider) refuse(a *attempt, r *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inProgress--
	p.write(a, r.Outcome, r.Status, p.now())
}

func (p *Provider) write(a *attempt, outcome string, status int, now int64) Record {
	a.record.Outcome, a.record.Status, a.record.StopNanos = outcome, status, now
	if p.book.end(a.record, a.accepted) {
		p.log.Error("record limit reached: records are now incomplete", "limit", p.cfg.MaxRecords)
	}
	return a.record
}

func (p *Provider) advance(now int64) {
	p.pool.advance(now)
	p.tokens.refill(now)
	p.requests.refill(now)
}

// tick runs when the next answer should be finished.
func (p *Provider) tick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advance(p.now())
	p.schedule()
}

// schedule sets one timer for the next answer to finish. A timer that fires too
// early or too late does no harm, because tick works from the clock.
func (p *Provider) schedule() {
	if p.manual {
		return
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	if len(p.pool.jobs) > 0 {
		p.timer = time.AfterFunc(time.Duration(p.pool.untilNext()), p.tick)
	}
}

// Totals is the answer to GET /mock/totals.
type Totals struct {
	Valid            bool              `json:"valid"`
	Problems         []string          `json:"problems"`
	Complete         bool              `json:"complete"`
	Seed             uint64            `json:"seed"`
	StartedNanos     int64             `json:"started_ns"`
	NowNanos         int64             `json:"now_ns"`
	InProgress       int               `json:"in_progress"`
	MostInProgress   int               `json:"most_in_progress"`
	SafetyCapHits    int               `json:"safety_cap_hits"`
	Unlabelled       int               `json:"unlabelled"`
	RecordsKept      int               `json:"records_kept"`
	RecordsDropped   int               `json:"records_dropped"`
	TokenStock       float64           `json:"token_stock"`
	TokenStockMax    float64           `json:"token_stock_max"`
	TokensPerMinute  float64           `json:"tokens_per_minute"`
	TokensAtStart    float64           `json:"tokens_at_start"`
	TokensRefillable float64           `json:"tokens_refillable"`
	All              Group             `json:"all"`
	ByOutcome        map[string]int    `json:"by_outcome"`
	ByKind           map[string]*Group `json:"by_kind"`
	ByRun            map[string]*Group `json:"by_run"`
}

// Totals returns a copy, so it can be read after the lock is released.
func (p *Provider) Totals() Totals {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.advance(now)
	problems := p.problems()
	return Totals{
		Valid: len(problems) == 0, Problems: problems, Complete: p.book.complete(),
		Seed: p.seed, StartedNanos: p.started, NowNanos: now,
		InProgress: p.inProgress, MostInProgress: p.mostAtOnce, SafetyCapHits: p.safetyStop, Unlabelled: p.book.unlabelled,
		RecordsKept: len(p.book.records), RecordsDropped: p.book.dropped,
		TokenStock: p.tokens.stock, TokenStockMax: p.cfg.TokenStock,
		TokensPerMinute: p.cfg.TokensPerMinute, TokensAtStart: p.cfg.TokenStock,
		TokensRefillable: p.tokens.perSecond * time.Duration(now-p.started).Seconds(),
		All:              p.book.all, ByOutcome: copyCounts(p.book.byOutcome),
		ByKind: copyGroups(p.book.byKind), ByRun: copyGroups(p.book.byRun),
	}
}

func (p *Provider) problems() []string {
	problems := []string{}
	if p.safetyStop > 0 {
		problems = append(problems, "the safety cap on requests in progress was reached")
	}
	if !p.book.complete() {
		problems = append(problems, "the record limit was reached")
	}
	return problems
}

// Records is the answer to GET /mock/records.
type Records struct {
	Valid        bool     `json:"valid"`
	Problems     []string `json:"problems"`
	Complete     bool     `json:"complete"`
	Dropped      int      `json:"records_dropped"`
	Seed         uint64   `json:"seed"`
	StartedNanos int64    `json:"started_ns"`
	Records      []Record `json:"records"`
}

// Records returns a copy of the finished attempts.
func (p *Provider) Records() Records {
	p.mu.Lock()
	defer p.mu.Unlock()
	problems := p.problems()
	return Records{
		Valid: len(problems) == 0, Problems: problems, Complete: p.book.complete(),
		Dropped: p.book.dropped, Seed: p.seed, StartedNanos: p.started,
		Records: append([]Record{}, p.book.records...),
	}
}

func copyCounts(m map[string]int) map[string]int {
	c := make(map[string]int, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func copyGroups(m map[string]*Group) map[string]*Group {
	c := make(map[string]*Group, len(m))
	for k, v := range m {
		g := *v
		c[k] = &g
	}
	return c
}

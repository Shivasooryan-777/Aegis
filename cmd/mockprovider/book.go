package main

// How an attempt ended.
const (
	outcomeFinished    = "finished"
	outcomeFailed      = "failed"       // the provider answered 500
	outcomeCancelled   = "cancelled"    // the client left
	outcomeRateLimited = "rate_limited" // 429, not enough tokens or requests
	outcomeRandom429   = "random_429"
	outcomeTooLarge    = "too_large" // needs more tokens than the stock can hold
	outcomeInvalid     = "invalid"
	outcomeSafetyCap   = "safety_cap" // a laptop safety stop, not provider behavior
)

const (
	maxKinds = 50
	maxRuns  = 1000
	noLabel  = "(none)"
	other    = "(other)"
)

// Labels are what the sender says about a request.
type Labels struct {
	Kind          string `json:"kind"`
	RunID         string `json:"run_id"`
	RequestID     string `json:"request_id"`
	SenderAttempt string `json:"sender_attempt"`
}

// Record describes one attempt. It never holds a prompt, an answer or a key.
type Record struct {
	Labels
	Attempt       int    `json:"attempt"`  // how many times this request ID has arrived
	Accepted      int    `json:"accepted"` // how many times it has been accepted; luck uses this
	StartNanos    int64  `json:"start_ns"`
	StopNanos     int64  `json:"stop_ns"`
	Outcome       string `json:"outcome"`
	Status        int    `json:"status"` // 0 when the client left
	InputTokens   int    `json:"input_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	TokensCharged int    `json:"tokens_charged"`
}

// Group adds up attempts that belong together.
type Group struct {
	Arrivals       int `json:"arrivals"`
	Originals      int `json:"originals"`
	Repeats        int `json:"repeats"`
	Accepted       int `json:"accepted"`
	Finished       int `json:"finished"`
	TokensCharged  int `json:"tokens_charged"`
	LargestRequest int `json:"largest_request_tokens"`
}

func (g *Group) arrive(attempt int) {
	g.Arrivals++
	if attempt == 1 {
		g.Originals++
	} else {
		g.Repeats++
	}
}

func (g *Group) end(r Record, accepted bool) {
	if accepted {
		g.Accepted++
	}
	if r.Outcome == outcomeFinished {
		g.Finished++
	}
	g.TokensCharged += r.TokensCharged
	g.LargestRequest = max(g.LargestRequest, r.TokensCharged)
}

// book keeps the records and totals since the last reset. Everything in it has
// a maximum size. Its caller holds the lock.
type book struct {
	maxRecords int
	records    []Record
	dropped    int
	overflow   bool // a list of names was full, so some totals are lumped together
	unlabelled int
	arrivals   map[string]int
	accepted   map[string]int
	all        Group
	byKind     map[string]*Group
	byRun      map[string]*Group
	byOutcome  map[string]int
}

func newBook(maxRecords int) *book {
	return &book{
		maxRecords: maxRecords,
		arrivals:   map[string]int{},
		accepted:   map[string]int{},
		byKind:     map[string]*Group{},
		byRun:      map[string]*Group{},
		byOutcome:  map[string]int{},
	}
}

func (b *book) complete() bool { return b.dropped == 0 && !b.overflow }

// arrive counts an attempt and returns its number for this request ID.
// A request without an ID cannot be matched to another, so it is an original.
func (b *book) arrive(l Labels) int {
	attempt := 1
	if l.RequestID == "" {
		b.unlabelled++
	} else {
		attempt = b.count(b.arrivals, l.RequestID)
	}
	b.eachGroup(l, func(g *Group) { g.arrive(attempt) })
	return attempt
}

// accept counts an accepted attempt and returns its number.
func (b *book) accept(requestID string) int {
	if requestID == "" {
		return 1
	}
	return b.count(b.accepted, requestID)
}

func (b *book) count(m map[string]int, id string) int {
	if _, known := m[id]; !known && len(m) >= b.maxRecords {
		b.overflow = true
		return 1
	}
	m[id]++
	return m[id]
}

// end stores a finished record. It reports whether this is the record that
// ran out of room, so the caller can warn once.
func (b *book) end(r Record, accepted bool) (justFull bool) {
	b.byOutcome[r.Outcome]++
	b.eachGroup(r.Labels, func(g *Group) { g.end(r, accepted) })
	if len(b.records) >= b.maxRecords {
		b.dropped++
		return b.dropped == 1
	}
	b.records = append(b.records, r)
	return false
}

func (b *book) eachGroup(l Labels, do func(*Group)) {
	do(&b.all)
	do(b.group(b.byKind, l.Kind, maxKinds))
	if l.RunID != "" {
		do(b.group(b.byRun, l.RunID, maxRuns))
	}
}

func (b *book) group(m map[string]*Group, name string, limit int) *Group {
	if name == "" {
		name = noLabel
	}
	if g, ok := m[name]; ok {
		return g
	}
	if len(m) >= limit {
		b.overflow = true
		name = other
		if g, ok := m[name]; ok {
			return g
		}
	}
	g := &Group{}
	m[name] = g
	return g
}

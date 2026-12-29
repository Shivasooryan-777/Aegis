package metrics

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// handClock only moves when a test moves it.
type handClock struct{ now time.Time }

func (c *handClock) Now() time.Time { return c.now }

func newRegistry(named ...string) (*Registry, *handClock) {
	c := &handClock{time.Unix(1_800_000_000, 0)}
	return New(named, c.Now), c
}

// rowsOf reads the text and gives the rows by name and labels.
func rowsOf(t *testing.T, text []byte) map[string]float64 {
	t.Helper()
	list, err := Read(text)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]float64{}
	for _, row := range list {
		key := row.Name
		if row.Labels != "" {
			key += "{" + row.Labels + "}"
		}
		if _, twice := rows[key]; twice {
			t.Errorf("%s is there twice", key)
		}
		rows[key] = row.Value
	}
	return rows
}

func answered(ms int64) Record {
	return Record{Reason: "forwarded", Status: 200, TimeMs: ms, Reserved: 500, Used: 100, Reservation: "used", Tenant: "default",
		Priority: "interactive", NoLabel: true, CallStatus: 200, CallMs: ms, Tries: 1}
}

func TestCount(t *testing.T) {
	for _, tt := range []struct {
		name string
		rec  Record
		want map[string]float64 // rows that are not zero, without the histograms' steps
	}{
		{"answered", answered(700), map[string]float64{
			`aegis_requests_total{priority="interactive",reason="forwarded"}`:     1,
			`aegis_replies_total{priority="interactive",status="2xx"}`:            1,
			`aegis_wait_seconds_count{priority="interactive"}`:                    1,
			`aegis_provider_call_seconds_count{priority="interactive"}`:           1,
			`aegis_provider_call_seconds_sum{priority="interactive"}`:             0.7,
			`aegis_answer_seconds_count{priority="interactive"}`:                  1,
			`aegis_answer_seconds_sum{priority="interactive"}`:                    0.7,
			`aegis_provider_calls_total{priority="interactive",result="2xx"}`:     1,
			`aegis_tokens_total{priority="interactive",kind="reported"}`:          100,
			`aegis_tenant_requests_total{tenant="(no name)",outcome="passed_on"}`: 1,
			`aegis_unlabelled_requests_total{tenant="(no name)"}`:                 1,
		}},
		{"refused before the labels were read", Record{Reason: "unsupported_path", Status: 404}, map[string]float64{
			`aegis_requests_total{priority="unknown",reason="unsupported_path"}`: 1,
			`aegis_replies_total{priority="unknown",status="4xx"}`:               1,
		}},
		{"the first call failed to connect, the second was answered", Record{Reason: "forwarded", Status: 200, TimeMs: 900, Reserved: 500, Used: 100,
			Reservation: "used", Tenant: "agents", Priority: "agent", CallStatus: 200, CallMs: 600, Tries: 2, SecondTry: "sent", FirstFailure: "reset", FirstMs: 5}, map[string]float64{
			`aegis_requests_total{priority="agent",reason="forwarded"}`:        1,
			`aegis_replies_total{priority="agent",status="2xx"}`:               1,
			`aegis_wait_seconds_count{priority="agent"}`:                       1,
			`aegis_provider_call_seconds_count{priority="agent"}`:              1, // the failed one got no answer
			`aegis_provider_call_seconds_sum{priority="agent"}`:                0.6,
			`aegis_answer_seconds_count{priority="agent"}`:                     1,
			`aegis_answer_seconds_sum{priority="agent"}`:                       0.9,
			`aegis_provider_calls_total{priority="agent",result="2xx"}`:        1,
			`aegis_provider_calls_total{priority="agent",result="no_answer"}`:  1,
			`aegis_tokens_total{priority="agent",kind="reported"}`:             100,
			`aegis_tokens_total{priority="agent",kind="kept"}`:                 500,
			`aegis_second_tries_total{outcome="sent"}`:                         1,
			`aegis_connection_failures_total{kind="reset"}`:                    1,
			`aegis_tenant_requests_total{tenant="agents",outcome="passed_on"}`: 1,
		}},
		{"the second try was never sent", Record{Reason: "deadline", Status: 504, WaitMs: 40, Reserved: 500, Reservation: "returned", Tenant: "x",
			Priority: "batch", CallStatus: 500, CallMs: 20, Tries: 1, SecondTry: "deadline", FirstStatus: 500, FirstMs: 20}, map[string]float64{
			`aegis_requests_total{priority="batch",reason="deadline"}`:        1,
			`aegis_replies_total{priority="batch",status="5xx"}`:              1,
			`aegis_wait_seconds_count{priority="batch"}`:                      1,
			`aegis_wait_seconds_sum{priority="batch"}`:                        0.04,
			`aegis_provider_call_seconds_count{priority="batch"}`:             1, // once, though it is named twice
			`aegis_provider_call_seconds_sum{priority="batch"}`:               0.02,
			`aegis_provider_calls_total{priority="batch",result="5xx"}`:       1,
			`aegis_second_tries_total{outcome="deadline"}`:                    1,
			`aegis_tenant_requests_total{tenant="(other)",outcome="refused"}`: 1,
		}},
		{"the client left during a repeat", Record{Reason: "client_left", Reserved: 500, Reservation: "kept", Tenant: "x", Priority: "batch",
			Tries: 1, Repeat: true}, map[string]float64{
			`aegis_requests_total{priority="batch",reason="client_left"}`:         1,
			`aegis_replies_total{priority="batch",status="none"}`:                 1,
			`aegis_wait_seconds_count{priority="batch"}`:                          1,
			`aegis_provider_calls_total{priority="batch",result="no_answer"}`:     1,
			`aegis_tokens_total{priority="batch",kind="kept"}`:                    500,
			`aegis_clients_left_total{priority="batch",when="after_sending"}`:     1,
			`aegis_repeats_total{priority="batch"}`:                               1,
			`aegis_tenant_requests_total{tenant="(other)",outcome="client_left"}`: 1,
		}},
		{"an error in a 200 is no good answer", Record{Reason: "forwarded", Status: 200, Reservation: "kept", Tenant: "x", Priority: "batch",
			CallStatus: 200, ErrorIn200: true, Tries: 1}, map[string]float64{
			`aegis_requests_total{priority="batch",reason="forwarded"}`:          1,
			`aegis_replies_total{priority="batch",status="error_in_200"}`:        1,
			`aegis_wait_seconds_count{priority="batch"}`:                         1,
			`aegis_provider_call_seconds_count{priority="batch"}`:                1,
			`aegis_provider_calls_total{priority="batch",result="error_in_200"}`: 1,
			`aegis_tenant_requests_total{tenant="(other)",outcome="passed_on"}`:  1,
		}},
		{"words that are not in a list", Record{Reason: "new", Status: 500, Tenant: "x", Priority: "batch", SecondTry: "new"}, map[string]float64{
			`aegis_requests_total{priority="batch",reason="other"}`:           1,
			`aegis_replies_total{priority="batch",status="5xx"}`:              1,
			`aegis_second_tries_total{outcome="other"}`:                       1,
			`aegis_tenant_requests_total{tenant="(other)",outcome="refused"}`: 1,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := newRegistry("agents")
			r.Count(tt.rec)
			got := rowsOf(t, r.Text(Now{}))
			for key, n := range got {
				if strings.Contains(key, "_bucket{") || strings.HasPrefix(key, "aegis_start_time") || strings.HasPrefix(key, "aegis_breaker") {
					continue
				}
				if n != tt.want[key] {
					t.Errorf("%s is %v, want %v", key, n, tt.want[key])
				}
				delete(tt.want, key)
			}
			for key := range tt.want {
				t.Errorf("%s is missing", key)
			}
		})
	}
}

// The number of rows and the memory are fixed, whatever callers invent.
func TestNothingGrows(t *testing.T) {
	var many []string
	for i := range 60 {
		many = append(many, fmt.Sprintf("tenant-%02d", i))
	}
	odd := []string{"", "<script>alert(1)</script>", "a\"b\\c\nd", "(other)", strings.Repeat("x", 10_000), "\x00\xff", "Größe", "default"}
	for _, tt := range []struct {
		named []string
		rows  int
	}{{nil, 415}, {many, 615}} { // the numbers in docs/DESIGN.md
		r, clock := newRegistry(tt.named...)
		if got := len(rowsOf(t, r.Text(Now{}))); got != tt.rows {
			t.Errorf("%d rows at the start, want %d", got, tt.rows)
		}
		word := func() string {
			if rand.IntN(2) == 0 {
				return odd[rand.IntN(len(odd))]
			}
			return fmt.Sprint("invented-", rand.Int())
		}
		for range 5000 {
			clock.now = clock.now.Add(100 * time.Millisecond)
			r.Count(Record{Reason: word(), Status: rand.IntN(1200) - 100, TimeMs: rand.Int64N(1e6), WaitMs: rand.Int64N(1e6), Tenant: word(),
				Priority: []string{"interactive", "agent", "batch", word()}[rand.IntN(4)], NoLabel: true, Reservation: word(), Tries: rand.IntN(4),
				Failure: word(), FirstFailure: word(), SecondTry: word(), CallStatus: rand.IntN(1200) - 100})
		}
		text := string(r.Text(Now{}))
		if got := len(rowsOf(t, []byte(text))); got != tt.rows {
			t.Errorf("%d rows after 5000 invented names, want %d", got, tt.rows)
		}
		if strings.Contains(text, "invented") || strings.Contains(text, "script") {
			t.Error("an invented name is in the text")
		}
		if len(r.view(Now{}).Tenants) != min(len(tt.named), MostTenants)+2 {
			t.Error("the page has another number of tenants")
		}
	}

	// All counters lie in one block without pointers. Counting takes no memory.
	r, clock := newRegistry(many...)
	if size := unsafe.Sizeof(*r); size > 24<<10 {
		t.Errorf("the counters take %d bytes", size)
	} else {
		t.Logf("%d bytes: %d since the start, %d for the last minute", size, unsafe.Sizeof(r.total), unsafe.Sizeof(r.recent))
	}
	rec := answered(700)
	if n := testing.AllocsPerRun(1000, func() { clock.now = clock.now.Add(time.Second); r.Count(rec) }); n > 0 {
		t.Errorf("counting one request takes %v new pieces of memory", n)
	}
}

var (
	rowForm  = regexp.MustCompile(`^([a-z_]+)(\{([a-z]+="([^"\\\n]|\\["\\n])*",?)+\})? -?[0-9.]+$`)
	nameForm = regexp.MustCompile(`^aegis_[a-z_]+$`)
)

// The rules of the Prometheus text format.
func TestTextFormat(t *testing.T) {
	r, _ := newRegistry("agents")
	r.named[0] = "a\"b\\c\nd" // the settings refuse such a name; the format must still hold
	for ms := range int64(400) {
		r.Count(answered(ms * ms * 3))
	}
	text := string(r.Text(Now{Tokens: -50, Pause: 1500 * time.Millisecond, Breaker: "open"}))
	if !strings.HasSuffix(text, "\n") || strings.Contains(text, "\r") {
		t.Error("each line must end with one \\n")
	}
	if want := `{tenant="a\"b\\c\nd",outcome="passed_on"}`; !strings.Contains(text, want) {
		t.Errorf("%s is missing", want)
	}
	seen := map[string]bool{}
	var name, kind string
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		if help, ok := strings.CutPrefix(line, "# HELP "); ok {
			var words string
			name, words, _ = strings.Cut(help, " ")
			if !nameForm.MatchString(name) || words == "" || seen[name] || strings.Contains(words, `\`) {
				t.Errorf("line %d: %s", i+1, line)
			}
			seen[name] = true
			kind, ok = strings.CutPrefix(lines[i+1], "# TYPE "+name+" ")
			if !ok || !slices.Contains([]string{"counter", "gauge", "histogram"}, kind) || (kind == "counter") != strings.HasSuffix(name, "_total") {
				t.Errorf("line %d: %s", i+2, lines[i+1])
			}
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			continue
		}
		part := rowForm.FindStringSubmatch(line)
		if part == nil {
			t.Errorf("line %d: %s", i+1, line)
			continue
		}
		own := part[1] == name
		if kind == "histogram" {
			own = slices.Contains([]string{name + "_bucket", name + "_sum", name + "_count"}, part[1])
		}
		if !own {
			t.Errorf("line %d belongs to another metric than %s: %s", i+1, name, line)
		}
	}
	rows := rowsOf(t, []byte(text))
	for key, want := range map[string]float64{"aegis_tokens_in_stock": -50, "aegis_pause_seconds": 1.5, `aegis_breaker_state{state="open"}`: 1,
		`aegis_breaker_state{state="off"}`: 0} {
		if rows[key] != want {
			t.Errorf("%s is %v", key, rows[key])
		}
	}
}

// Each step holds all values up to and including its edge.
func TestHistogramSteps(t *testing.T) {
	r, _ := newRegistry()
	values := []int64{0, 10, 11, 50, 700, 1000, 1001, 300_000, 300_001}
	var sum int64
	for _, ms := range values {
		r.Count(answered(ms))
		sum += ms
	}
	list, _ := Read(r.Text(Now{}))
	before, steps := 0.0, 0
	for _, row := range list {
		if row.Name != "aegis_answer_seconds_bucket" || !strings.HasPrefix(row.Labels, `priority="interactive"`) {
			continue
		}
		steps++
		_, edge, _ := strings.Cut(row.Labels, `le="`)
		want := 0.0
		for _, ms := range values {
			var limit float64
			if _, err := fmt.Sscan(strings.TrimSuffix(edge, `"`), &limit); err != nil {
				t.Fatal(err)
			}
			if float64(ms)/1000 <= limit {
				want++
			}
		}
		if row.Value != want || row.Value < before {
			t.Errorf("up to %s: %v, want %v", edge, row.Value, want)
		}
		before = row.Value
	}
	rows := rowsOf(t, r.Text(Now{}))
	if n := rows[`aegis_answer_seconds_count{priority="interactive"}`]; steps != 22 || n != before || n != float64(len(values)) {
		t.Errorf("%d steps, count %v", steps, n)
	}
	if got := rows[`aegis_answer_seconds_sum{priority="interactive"}`]; got != float64(sum)/1000 {
		t.Errorf("sum %v", got)
	}
}

func TestLastMinute(t *testing.T) {
	r, clock := newRegistry()
	started := clock.now
	inMinute := func(at time.Duration, want int64, covers int) {
		t.Helper()
		clock.now = started.Add(at)
		v := r.view(Now{})
		if got := v.Groups[0].Minute.Requests; got != want || v.Covers != covers {
			t.Errorf("after %v: %d requests in %d s, want %d in %d s", at, got, v.Covers, want, covers)
		}
	}
	inMinute(0, 0, 0)
	r.Count(answered(100)) // at 0 s
	inMinute(5*time.Second, 1, 5)
	clock.now = started.Add(35 * time.Second)
	r.Count(answered(100))
	inMinute(69*time.Second, 2, 69)
	inMinute(70*time.Second, 1, 60)
	inMinute(99*time.Second, 1, 69)
	inMinute(100*time.Second, 0, 60)
	// The same slot is used again much later. Nothing old may be left in it.
	clock.now = started.Add(35*time.Second + 70*time.Second*1000)
	r.Count(answered(100))
	inMinute(clock.now.Sub(started), 1, 65)
	if v := r.view(Now{}); v.Groups[0].Total.Requests != 3 {
		t.Errorf("%d since the start", v.Groups[0].Total.Requests)
	}
}

func TestEstimates(t *testing.T) {
	for _, tt := range []struct {
		name       string
		values     []int64
		half, most string
	}{
		{"none", nil, "", ""},
		{"evenly in one step", []int64{600, 610, 620, 630, 640, 650, 660, 670, 680, 690}, "about 0.62 s", "about 0.74 s"},
		{"above the highest step", []int64{400_000}, "more than 300 s", "more than 300 s"},
		{"one slow one", append(slices.Repeat([]int64{5}, 19), 100_000), "about 0.01 s", "about 0.01 s"},
	} {
		var h histogram
		for _, ms := range tt.values {
			h.add(ms)
		}
		if got := h.estimate(); got != (estimate{tt.half, tt.most}) {
			t.Errorf("%s: %+v", tt.name, got)
		}
	}
	// An estimate is never further off than the step it fell into.
	for range 200 {
		var h histogram
		values := make([]int64, 1+rand.IntN(300))
		for i := range values {
			values[i] = rand.Int64N(int64(1) << rand.IntN(18))
			h.add(values[i])
		}
		slices.Sort(values)
		true95 := values[(len(values)*95+99)/100-1]
		box, _ := slices.BinarySearch(steps[:], true95)
		low := int64(0)
		if box > 0 {
			low = steps[box-1]
		}
		var about float64
		if _, err := fmt.Sscanf(h.below(0.95), "about %f s", &about); err != nil {
			t.Fatal(err)
		}
		if about*1000 < float64(low)-1000 && about < 10 || about*1000 < float64(low)-10 && about < 10 || about*1000 > float64(steps[box])+10 {
			t.Fatalf("estimate %v s, but the value %d ms lies between %d and %d", about, true95, low, steps[box])
		}
	}
}

func TestEveryWordIsExplained(t *testing.T) {
	for _, tt := range []struct {
		list  []string
		words map[string]string
		not   int // shown in another way
	}{{reasons, reasonWords, 2}, {callResults, resultWords, 0}, {seconds, secondWords, 0}, {failures, failureWords, 0}} {
		if len(tt.words) != len(tt.list)-tt.not {
			t.Errorf("%d of %d explained: %v", len(tt.words), len(tt.list), tt.list)
		}
		for word := range tt.words {
			if !slices.Contains(tt.list, word) {
				t.Errorf("%q is explained but not used", word)
			}
		}
	}
	for name, sizes := range map[string][2]int{
		"reasons": {len(reasons), len(core{}.requests[0])}, "replies": {len(replies), len(core{}.replies[0])},
		"calls": {len(callResults), len(core{}.calls[0])}, "seconds": {len(seconds), len(counts{}.seconds)},
		"failures": {len(failures), len(counts{}.failures)}, "priorities": {len(priorities), len(core{}.requests)},
	} {
		if sizes[0] != sizes[1] {
			t.Errorf("%s: %d words for %d numbers", name, sizes[0], sizes[1])
		}
	}
}

// Many requests end while others read. The check on GitHub looks for races here.
func TestCountingWhileReading(t *testing.T) {
	r := New([]string{"agents"}, time.Now)
	var writers, readers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				rows, err := Read(r.Text(Now{}))
				var requests, replies float64
				for _, row := range rows {
					switch row.Name {
					case "aegis_requests_total":
						requests += row.Value
					case "aegis_replies_total":
						replies += row.Value
					}
				}
				if err != nil || requests != replies { // a reader sees all of a request or nothing
					t.Errorf("%v requests and %v replies, %v", requests, replies, err)
					return
				}
				r.view(Now{})
			}
		})
	}
	for range 50 {
		writers.Go(func() {
			for range 200 {
				r.Count(answered(100))
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	if n := rowsOf(t, r.Text(Now{}))[`aegis_requests_total{priority="interactive",reason="forwarded"}`]; n != 10_000 {
		t.Errorf("%v requests, want 10000", n)
	}
}

func BenchmarkCount(b *testing.B) {
	r := New(nil, time.Now)
	rec := answered(700)
	for b.Loop() {
		r.Count(rec)
	}
}

func BenchmarkText(b *testing.B) {
	r := New(nil, time.Now)
	for b.Loop() {
		r.Text(Now{})
	}
}

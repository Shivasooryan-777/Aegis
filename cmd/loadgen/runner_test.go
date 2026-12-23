package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fake plays the provider. work decides the time an attempt takes and its reply.
type fake struct {
	mu   sync.Mutex
	busy map[string]int
	most map[string]int
	log  []string // "seconds id retry"
	zero time.Time
	work func(q Request, retry int, at float64) (time.Duration, reply)
}

func (f *fake) send(ctx context.Context, q Request, retry int) reply {
	at := time.Since(f.zero).Seconds()
	f.mu.Lock()
	f.busy[q.Kind]++
	f.busy["all"]++
	f.most[q.Kind] = max(f.most[q.Kind], f.busy[q.Kind])
	f.most["all"] = max(f.most["all"], f.busy["all"])
	f.log = append(f.log, fmt.Sprintf("%.3f %s %d", at, q.ID, retry))
	took, got := f.work(q, retry, at)
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.busy[q.Kind]--; f.busy["all"]--; f.mu.Unlock() }()
	got.Sent = true
	select {
	case <-time.After(took):
		return got
	case <-ctx.Done():
		return reply{Sent: true}
	}
}

func okAfter(d time.Duration) func(Request, int, float64) (time.Duration, reply) {
	return func(Request, int, float64) (time.Duration, reply) { return d, reply{Status: 200} }
}

// play runs traffic with fake time. It must be called inside synctest.Test.
func play(ctx context.Context, s Scenario, chatOnly bool, change func(*runner), work func(Request, int, float64) (time.Duration, reply)) (*runner, *fake, error) {
	f := &fake{busy: map[string]int{}, most: map[string]int{}, zero: time.Now(), work: work}
	r := newRunner(s, 1, f.send, func() int64 { return time.Now().UnixNano() }, f.zero.UnixNano())
	if change != nil {
		change(r)
	}
	err := r.run(ctx, chatOnly)
	return r, f, err
}

func onlyChat(log []string) []string {
	var list []string
	for _, l := range log {
		if strings.Contains(l, " chat-") {
			list = append(list, l)
		}
	}
	sort.Strings(list)
	return list
}

func TestFullRunWithFakeTime(t *testing.T) {
	s := mainScenario(t)
	var alone, together []string
	synctest.Test(t, func(t *testing.T) {
		_, f, err := play(t.Context(), s, true, nil, okAfter(1500*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		alone = onlyChat(f.log)
	})
	synctest.Test(t, func(t *testing.T) {
		begun := time.Now()
		r, f, err := play(t.Context(), s, false, nil, okAfter(1500*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begun); took > 120*time.Second {
			t.Errorf("the run took %v", took)
		}
		together = onlyChat(f.log)
		if len(r.chat) != len(chatPlan(s, 1)) {
			t.Errorf("%d chat results for %d planned requests", len(r.chat), len(chatPlan(s, 1)))
		}
		ended := 0
		for _, n := range r.ends[kindChat] {
			ended += n
		}
		if ended != len(r.chat) || r.mostBusy != f.most["all"] || r.ends[kindBatch][endAnswered] == 0 {
			t.Errorf("ends %v, most at once %d and %d", r.ends, r.mostBusy, f.most["all"])
		}
		if f.most["all"] > maxConnections || f.most[kindBatch] != 26 || f.most[kindChat] > 17 {
			t.Errorf("most at once: %v", f.most)
		}
		for _, l := range f.log {
			var at float64
			_, _ = fmt.Sscanf(l, "%f", &at)
			if at >= s.StopSending {
				t.Errorf("sent after the stop: %s", l)
			}
		}
	})
	if !reflect.DeepEqual(alone, together) {
		t.Error("chat sent different requests or times when the other traffic was added")
	}
}

func TestChatWaitsForAConnectionWithItsClockRunning(t *testing.T) {
	s := mainScenario(t)
	s.Chat.Connections, s.Chat.LeaveShare = 1, 0
	synctest.Test(t, func(t *testing.T) {
		r, _, _ := play(t.Context(), s, true, nil, okAfter(10*time.Second))
		ends := map[string]int{}
		for _, c := range r.chat {
			ends[c.End]++
		}
		// One at a time, 10 s each: at most 12 can be answered in 120 s.
		if ends[endAnswered] > 12 || ends[endAnswered] < 10 || ends[endAnswered]+ends[endUnfinished] != len(r.chat) {
			t.Errorf("ends: %v", ends)
		}
		// Results come in the order they ended, so look for the third answer.
		answered := 0
		for _, c := range r.chat {
			if c.End == endAnswered {
				if answered++; answered == 3 && c.Seconds < 20 {
					t.Errorf("the third answer took %.1f s, but it waited for two others", c.Seconds)
				}
			}
		}
	})
}

func TestRetries(t *testing.T) {
	q := Request{ID: "x"}
	tests := []struct {
		name     string
		replies  []reply
		wantEnd  string
		wantTime []float64 // when each attempt starts; NaN skips the check
		noRetry  bool
	}{
		{"answered at once", []reply{{Status: 200}}, endAnswered, []float64{0}, false},
		{"waits as told", []reply{{Status: 429, RetryAfter: 3 * time.Second}, {Status: 200}}, endAnswered, []float64{0, 3}, false},
		{"gives up after 2 retries", []reply{{Status: 429, RetryAfter: time.Second}, {Status: 503, RetryAfter: time.Second}, {Status: 429}}, endRefused, []float64{0, 1, 2}, false},
		{"a server error is a failure", []reply{{Status: 500}, {Status: 500}, {Status: 500}}, endFailed, []float64{0, math.NaN(), math.NaN()}, false},
		{"a dropped connection is retried", []reply{{}, {Status: 200}}, endAnswered, []float64{0, math.NaN()}, false},
		{"told not to retry", []reply{{Status: 429, NoRetry: true}}, endRefused, []float64{0}, true},
		{"a bad request is final", []reply{{Status: 400}}, endFailed, []float64{0}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				zero := time.Now()
				var times []float64
				r := newRunner(mainScenario(t), 1, func(_ context.Context, _ Request, retry int) reply {
					if retry != len(times) {
						t.Errorf("retry number %d at attempt %d", retry, len(times)+1)
					}
					times = append(times, time.Since(zero).Seconds())
					return tt.replies[retry]
				}, func() int64 { return time.Now().UnixNano() }, zero.UnixNano())
				got := r.do(t.Context(), q)
				if got.how != tt.wantEnd || got.noRetry != tt.noRetry || len(times) != len(tt.wantTime) {
					t.Fatalf("got %+v after attempts at %v", got, times)
				}
				for i, want := range tt.wantTime {
					if !math.IsNaN(want) && times[i] != want {
						t.Errorf("attempt %d at %v s, want %v", i+1, times[i], want)
					}
				}
			})
		})
	}
}

func TestWaitsGrowAndRepeat(t *testing.T) {
	r := newRunner(mainScenario(t), 1, nil, nil, 0)
	first, second := r.wait("a", 0, 0), r.wait("a", 1, 0)
	if first < 0.375 || first > 0.5 || second < 0.75 || second > 1 {
		t.Errorf("waits %v and %v", first, second)
	}
	if first != r.wait("a", 0, 0) || first == r.wait("b", 0, 0) {
		t.Error("a wait must depend on the request and nothing else")
	}
}

func TestAttemptCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, f, err := play(t.Context(), mainScenario(t), false, func(r *runner) { r.limit = 100 }, okAfter(time.Second))
		if !errors.Is(err, errAttemptCap) || len(f.log) > 100 || r.attempts != 100 {
			t.Errorf("error %v after %d attempts", err, len(f.log))
		}
		if time.Since(f.zero) > 20*time.Second {
			t.Error("the run went on after the cap")
		}
	})
}

func TestStoppedByHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		_, f, err := play(ctx, mainScenario(t), false, nil, okAfter(time.Minute))
		if err == nil || time.Since(f.zero) != 5*time.Second {
			t.Errorf("error %v after %v", err, time.Since(f.zero))
		}
	})
}

func TestAgentsAfterFailure(t *testing.T) {
	s := mainScenario(t)
	s.Chat.PerSecond, s.Batch.Workers = 0.001, 0
	s.Agents = s.Agents[2:3] // one healthy agent
	name := s.Agents[0].Name

	t.Run("comes back to the same turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, f, _ := play(t.Context(), s, false, nil, func(_ Request, _ int, at float64) (time.Duration, reply) {
				if at < 20 {
					return 0, reply{Status: 500}
				}
				return time.Second, reply{Status: 200}
			})
			var ids []string
			for _, l := range f.log {
				if id := strings.Fields(l)[1]; len(ids) == 0 || ids[len(ids)-1] != id {
					ids = append(ids, id)
				}
			}
			if ids[0] != name+"-t001-1" || ids[1] != name+"-t001-2" || !strings.Contains(ids[len(ids)-1], "-t02") {
				t.Errorf("requests: %v", ids)
			}
		})
	})
	t.Run("ends when told not to retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, f, _ := play(t.Context(), s, false, nil, func(q Request, _ int, _ float64) (time.Duration, reply) {
				if q.Turn == 6 {
					return 0, reply{Status: 429, NoRetry: true}
				}
				return time.Second, reply{Status: 200}
			})
			if n := len(f.log) - len(onlyChat(f.log)); n != 6 || r.agentEnd[name] == "" {
				t.Errorf("%d requests, ended %q", n, r.agentEnd[name])
			}
		})
	})
}

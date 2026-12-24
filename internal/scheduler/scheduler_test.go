package scheduler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func newScheduler(t *testing.T, places int, lines ...int) *Scheduler {
	t.Helper()
	s, err := New(Settings{Places: places, Lines: [classes]int(lines)}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// look reads the state under the lock: places in use and requests in line.
func look(s *Scheduler) (inUse int, inLine [classes]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for class, line := range s.lines {
		inLine[class] = len(line)
	}
	return s.inUse, inLine
}

func wantEmpty(t *testing.T, s *Scheduler) {
	t.Helper()
	if inUse, inLine := look(s); inUse != 0 || inLine != [classes]int{} {
		t.Errorf("%d places in use and %v in line, want none", inUse, inLine)
	}
}

func mustEnter(t *testing.T, s *Scheduler, class Class) *Ticket {
	t.Helper()
	ticket, _, err := s.Enter(t.Context(), class)
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

func TestSettings(t *testing.T) {
	for _, set := range []Settings{{}, {Places: -1}, {Places: 1, Lines: [classes]int{0, -1, 0}}} {
		if _, err := New(set, time.Now); err == nil {
			t.Errorf("%+v was accepted", set)
		}
	}
}

func TestFullLineLeavesOthersOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler(t, 1, 1, 1, 2)
		first := mustEnter(t, s, Batch) // takes the place, not a spot in line
		for range 2 {
			go func() {
				if ticket, _, err := s.Enter(t.Context(), Batch); err == nil {
					ticket.Release()
				}
			}()
		}
		synctest.Wait() // until both are waiting
		if _, _, err := s.Enter(t.Context(), Batch); !errors.Is(err, ErrFull) {
			t.Errorf("got %v, want a full line", err)
		}
		for _, class := range []Class{Interactive, Agent} {
			go func() {
				if ticket, _, err := s.Enter(t.Context(), class); err != nil {
					t.Errorf("class %d was refused: %v", class, err)
				} else {
					ticket.Release()
				}
			}()
		}
		synctest.Wait()
		if inUse, inLine := look(s); inUse != 1 || inLine != [classes]int{1, 1, 2} {
			t.Errorf("%d in use, %v in line", inUse, inLine)
		}
		first.Release()
		synctest.Wait()
		wantEmpty(t, s)
	})
}

func TestOrderOfClassesAndWaitingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler(t, 1, 10, 10, 10)
		s.set.AgentShare = 2
		first := mustEnter(t, s, Interactive)
		type start struct {
			class  Class
			waited time.Duration
		}
		started := make(chan start, 10)
		arrivals := []Class{Batch, Agent, Interactive, Batch, Interactive, Agent}
		for _, class := range arrivals {
			go func() {
				ticket, waited, err := s.Enter(t.Context(), class)
				if err != nil {
					t.Error(err)
					return
				}
				started <- start{class, waited}
				time.Sleep(time.Second)
				ticket.Release()
			}()
			synctest.Wait()
		}
		time.Sleep(3 * time.Second)
		first.Release()
		for i, class := range []Class{Interactive, Interactive, Agent, Agent, Batch, Batch} {
			want := start{class, time.Duration(3+i) * time.Second}
			if got := <-started; got != want {
				t.Errorf("start %d is %+v, want %+v", i, got, want)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		wantEmpty(t, s)
	})
}

func TestLeavingTheLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler(t, 1, 10, 10, 10)
		first := mustEnter(t, s, Interactive)
		ctx, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, waited, err := s.Enter(ctx, Batch)
			if waited != 2*time.Second {
				t.Errorf("waited %v, want 2 s", waited)
			}
			left <- err
		}()
		synctest.Wait()
		next := make(chan *Ticket, 1)
		go func() { next <- mustEnter(t, s, Batch) }()
		time.Sleep(2 * time.Second)
		leave()
		if err := <-left; !errors.Is(err, ErrLeft) {
			t.Errorf("got %v", err)
		}
		first.Release()
		(<-next).Release() // the one behind it moves up
		wantEmpty(t, s)
	})
}

// The three orders in which "your turn", "client left" and "stopping" can meet.
// Each step is made by hand, so the exact moment is certain.
func TestTurnMeetsLeavingOrStopping(t *testing.T) {
	tests := []struct {
		name        string
		leave, stop bool
		want        error
		nextStarts  bool
	}{
		{"client leaves with its turn", true, false, ErrLeft, true},
		{"stopping comes after the turn and before the sending", false, true, ErrStopped, false},
		{"both", true, true, ErrLeft, false},
		{"neither", false, false, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScheduler(t, 1, 10, 10, 10)
			first := mustEnter(t, s, Interactive)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			ticket, err := s.join(Interactive)
			if err != nil {
				t.Fatal(err)
			}
			next, err := s.join(Batch)
			if err != nil {
				t.Fatal(err)
			}
			first.Release()
			<-ticket.ready // it has its turn, but has not confirmed
			if tt.leave {
				leave()
			}
			if tt.stop {
				s.Stop()
			}
			if err := s.confirm(ctx, ticket); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if got := next.state == granted; got != tt.nextStarts {
				t.Errorf("next request started: %v, want %v", got, tt.nextStarts)
			}
			wantInUse := 0
			if tt.nextStarts || tt.want == nil {
				wantInUse = 1
			}
			ticket.Release() // does nothing unless the ticket is running
			if tt.want == nil {
				wantInUse = 1 // next has it now
			}
			if inUse, _ := look(s); inUse != wantInUse {
				t.Errorf("%d places in use, want %d", inUse, wantInUse)
			}
		})
	}
}

// Go picks at random when both signals are there, so this runs often enough to
// see both choices.
func TestLeavingAtTheSameMoment(t *testing.T) {
	s := newScheduler(t, 1, 10, 10, 10)
	for range 2000 {
		first := mustEnter(t, s, Interactive)
		ctx, leave := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			if ticket, _, err := s.Enter(ctx, Interactive); err == nil {
				ticket.Release()
			} else if !errors.Is(err, ErrLeft) {
				t.Error(err)
			}
		})
		wg.Go(leave)
		wg.Go(first.Release)
		wg.Wait()
		leave()
		if inUse, inLine := look(s); inUse != 0 || inLine != [classes]int{} {
			t.Fatalf("%d places in use and %v in line", inUse, inLine)
		}
	}
}

func TestReleaseTwice(t *testing.T) {
	s := newScheduler(t, 2, 1, 1, 1)
	a, b := mustEnter(t, s, Agent), mustEnter(t, s, Agent)
	a.Release()
	a.Release()
	if inUse, _ := look(s); inUse != 1 {
		t.Errorf("%d places in use, want 1", inUse)
	}
	b.Release()
	wantEmpty(t, s)
}

func TestStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler(t, 1, 10, 10, 10)
		first := mustEnter(t, s, Interactive)
		ended := make(chan error, 3)
		for class := range classes {
			go func() { _, _, err := s.Enter(t.Context(), class); ended <- err }()
		}
		synctest.Wait()
		s.Stop()
		for range classes {
			if err := <-ended; !errors.Is(err, ErrStopped) {
				t.Errorf("got %v", err)
			}
		}
		if inUse, _ := look(s); inUse != 1 {
			t.Errorf("%d places in use, want 1: a running call goes on", inUse)
		}
		first.Release()
		if _, _, err := s.Enter(t.Context(), Interactive); !errors.Is(err, ErrStopped) {
			t.Errorf("after stopping: %v", err)
		}
		s.Stop() // again does nothing
		wantEmpty(t, s)
	})
}

// Many requests at once, some leaving, then a stop in the middle.
func TestManyAtOnce(t *testing.T) {
	const places = 7
	s := newScheduler(t, places, 50, 50, 50)
	var running, most, stopped atomic.Int64
	var wg sync.WaitGroup
	for i := range 600 {
		wg.Go(func() {
			ctx, leave := context.WithTimeout(t.Context(), time.Duration(i%5+1)*time.Millisecond)
			defer leave()
			before := stopped.Load()
			ticket, _, err := s.Enter(ctx, Class(i%int(classes)))
			if err != nil {
				return
			}
			defer ticket.Release()
			if before == 1 {
				t.Error("a request started after the stop")
			}
			n := running.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(100 * time.Microsecond)
			running.Add(-1)
		})
		if i == 500 {
			s.Stop()
			stopped.Store(1)
		}
	}
	wg.Wait()
	if n := most.Load(); n > places || n < 2 {
		t.Errorf("at most %d calls ran at once, want 2 to %d", n, places)
	}
	wantEmpty(t, s)
}

func TestRetryAfter(t *testing.T) {
	tests := []struct {
		held []time.Duration
		want time.Duration
	}{
		{nil, 2 * time.Second},
		{[]time.Duration{10 * time.Millisecond}, time.Second},
		{[]time.Duration{3 * time.Second}, 3 * time.Second},
		{[]time.Duration{3100 * time.Millisecond}, 4 * time.Second},
		{[]time.Duration{10 * time.Second, 5 * time.Second}, 9 * time.Second}, // 10, then 1/5 of the way to 5
		{[]time.Duration{10 * time.Minute}, time.Minute},
	}
	for _, tt := range tests {
		now := time.Unix(0, 0) // a clock moved by hand
		s, err := New(Settings{Places: 1}, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		for _, held := range tt.held {
			ticket := mustEnter(t, s, Batch)
			now = now.Add(held)
			ticket.Release()
		}
		if got := s.RetryAfter(); got != tt.want {
			t.Errorf("after %v: %v, want %v", tt.held, got, tt.want)
		}
	}
	if !slices.IsSorted([]time.Duration{minRetryAfter, firstRetryAfter, maxRetryAfter}) {
		t.Error("the limits are out of order")
	}
}

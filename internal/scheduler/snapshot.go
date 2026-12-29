package scheduler

import (
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/retry"
)

// Peeker is a stock that can say how many tokens it has without changing.
type Peeker interface {
	Peek(now time.Time) int
}

// Snapshot is what the queue looks like at one moment. The lists are in the
// order of the classes: chat, agents, batch.
type Snapshot struct {
	Waiting [classes]int
	Longest [classes]time.Duration // how long the oldest waiting request has waited
	Running [classes]int           // places held
	Pause   time.Duration          // the rest of a pause after a provider 429
	Tokens  int                    // in stock; 0 if the stock cannot say
	Breaker retry.State            // empty if there is no breaker
}

// Snapshot looks and changes nothing: it starts no request, sets no alarm and
// moves neither the tokens nor the breaker on. It holds the lock only to copy a
// few numbers. How many requests wait makes no difference, because the oldest
// one is at the front of its line.
func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	see := Snapshot{Running: s.running, Pause: max(s.paused.Sub(now), 0)}
	for class, line := range s.lines {
		if see.Waiting[class] = len(line); len(line) > 0 {
			see.Longest[class] = max(now.Sub(line[0].arrived), 0)
		}
	}
	if stock, can := s.set.Tokens.(Peeker); can {
		see.Tokens = stock.Peek(now)
	}
	if s.set.Breaker != nil {
		see.Breaker = s.set.Breaker.Peek(now)
	}
	return see
}

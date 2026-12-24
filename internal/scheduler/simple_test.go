package scheduler

import (
	"context"
	"time"
)

// Enter and join are for tests that do not care about tenants and tokens.
func (s *Scheduler) Enter(ctx context.Context, class Class) (*Ticket, time.Duration, error) {
	return s.Admit(ctx, Request{Class: class})
}

func (s *Scheduler) join(class Class) (*Ticket, error) { return s.add(Request{Class: class}) }

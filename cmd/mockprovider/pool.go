package main

import (
	"math"
	"slices"
	"time"
)

// pool makes answers slow down when many are in progress.
//
// Each answer is an amount of work, measured in nanoseconds at full speed.
// Everyone works at the same speed, so one shared progress number is enough:
// an answer is finished when progress reaches the value stored in the answer.
//
// The pool does not read a clock or lock anything. Its caller does both.
type pool struct {
	fullSpeed int
	last      int64   // time of the latest update
	progress  float64 // work done by an answer that has been here all along
	jobs      []*job
}

type job struct {
	work     float64
	finishAt float64       // the progress value at which this job is finished
	finished bool          // set by the pool
	settle   func(int64)   // called with the time the job finished
	done     chan struct{} // closed when the job finishes
}

// speed is 1 up to the limit. Above it, the same total speed is shared out.
func (p *pool) speed() float64 {
	if len(p.jobs) <= p.fullSpeed {
		return 1
	}
	return float64(p.fullSpeed) / float64(len(p.jobs))
}

// advance moves time forward to now and finishes jobs in order. The speed is
// worked out again after each one, because the others then go faster.
func (p *pool) advance(now int64) {
	for len(p.jobs) > 0 {
		at := p.last + p.untilNext()
		if at > now {
			break
		}
		j := p.jobs[p.soonest()]
		p.last, p.progress = at, j.finishAt
		p.drop(j)
		j.finished = true
		j.settle(at)
		close(j.done)
	}
	if now > p.last {
		p.progress += float64(now-p.last) * p.speed()
		p.last = now
	}
	if len(p.jobs) == 0 {
		p.progress = 0
	}
}

// add starts a job. Call advance before it.
func (p *pool) add(work time.Duration, settle func(int64)) *job {
	j := &job{
		work:     float64(work),
		finishAt: p.progress + float64(work),
		settle:   settle,
		done:     make(chan struct{}),
	}
	p.jobs = append(p.jobs, j)
	return j
}

// remove stops an unfinished job and returns the work it had done.
// Call advance before it.
func (p *pool) remove(j *job) time.Duration {
	p.drop(j)
	return time.Duration(j.work - (j.finishAt - p.progress))
}

// untilNext is the time until the next job finishes at the current speed.
// There must be at least one job.
func (p *pool) untilNext() int64 {
	left := p.jobs[p.soonest()].finishAt - p.progress
	return max(0, int64(math.Round(left/p.speed())))
}

func (p *pool) soonest() int {
	best := 0
	for i, j := range p.jobs {
		if j.finishAt < p.jobs[best].finishAt {
			best = i
		}
	}
	return best
}

func (p *pool) drop(j *job) {
	if i := slices.Index(p.jobs, j); i >= 0 {
		p.jobs = slices.Delete(p.jobs, i, i+1)
	}
}

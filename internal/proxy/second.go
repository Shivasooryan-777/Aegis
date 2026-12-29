package proxy

import (
	"net/http"
	"sync"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
)

// Why there was a second try or not, for the log. Empty means that the first
// one did not fail in a way that another could help.
const (
	secondSent       = "sent"
	secondOff        = "switched_off"
	secondAppRetries = "is_a_repeat" // the app is trying again already
	secondClientLeft = "client_left"
	secondStopping   = "stopping"
	secondTooLate    = "too_close_to_deadline"
	secondDeadline   = "deadline"
	secondOpen       = "circuit_open"
	secondNoRoom     = "too_many_waiting"
	secondNoRepeats  = "no_allowance"
	secondRunBudget  = "run_budget"
	secondQueueFull  = "queue_full"
)

// held is the first failure, kept until the second try is sent. The app gets it
// if there is no second try.
type held struct {
	got *answer
	no  *refusal
}

// forward gets the request to the provider and, if that fails, once more.
func (s *Server) forward(r *http.Request, body []byte, res *result) (*answer, *refusal) {
	res.pass = s.repeats.Original()
	if res.repeat {
		if res.pass = s.repeats.Repeat(isChat(res)); res.pass == nil {
			s.settleRun(nil, res) // it was never sent
			if !s.queue.BreakerClosed() {
				return nil, s.circuitOpen()
			}
			return nil, s.retryLimit(res.request.Priority)
		}
	}
	got, no := s.waitAndCall(r, body, res, s.queue.AdmitBefore, func() {})
	if !worthAnother(got, no) {
		return got, no
	}
	var wait time.Duration
	if got != nil {
		wait = retryAfter(got.header, time.Now())
	}
	wait = retry.Wait(wait, time.Duration(s.cfg.SecondTry.LongestWait), s.random())
	if res.second = s.mayTryAgain(r, res, wait); res.second != "" {
		return got, no
	}
	return s.tryAgain(r, body, res, wait, &held{got, no})
}

// worthAnother tells whether a failure may be gone a moment later.
func worthAnother(got *answer, no *refusal) bool {
	if got == nil {
		return no != nil && no.reason == reasonUnreachable
	}
	switch got.means() {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// mayTryAgain looks at everything that can be known before the wait. It gives
// the reason why not, or nothing.
func (s *Server) mayTryAgain(r *http.Request, res *result, wait time.Duration) string {
	switch {
	case !s.cfg.SecondTry.On:
		return secondOff
	case res.repeat:
		return secondAppRetries
	case r.Context().Err() != nil:
		return secondClientLeft
	case s.isStopping():
		return secondStopping
	case !time.Now().Add(wait).Before(res.deadline):
		return secondTooLate
	case !s.queue.BreakerClosed():
		return secondOpen
	}
	return ""
}

// tryAgain waits outside the lines and sends the request once more. What the
// second try had reserved is given back once, however it ends.
func (s *Server) tryAgain(r *http.Request, body []byte, res *result, wait time.Duration, first *held) (*answer, *refusal) {
	useFirst := func(why string) (*answer, *refusal) {
		res.second = why
		return first.got, first.no
	}
	// Each of these keeps a request and a failed answer in memory. Their number
	// is limited here, because the allowance alone does not do it: it fills up
	// again while they wait.
	if s.between.Add(1) > int64(s.cfg.RepeatLimit.MostSaved) {
		s.between.Add(-1)
		return useFirst(secondNoRoom)
	}
	leaveRoom := sync.OnceFunc(func() { s.between.Add(-1) })
	defer leaveRoom()

	pass := s.repeats.Repeat(isChat(res))
	if pass == nil {
		return useFirst(secondNoRepeats)
	}
	defer pass.Return() // does nothing once the try is sent
	res.retryWait = wait

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.Context().Done():
	case <-s.stopping:
	}
	switch {
	case r.Context().Err() != nil:
		res.second = secondClientLeft
		return nil, clientLeft()
	case s.isStopping():
		res.second = secondStopping
		return nil, stopping()
	}

	before := res.try
	res.firstStatus, res.firstErrorCode, res.firstFailure = before.providerStatus, before.errorCode, before.failure
	res.firstTook = before.took
	res.try = try{call: "not_sent"}
	res.pass = pass
	if res.request.RunID != "" && s.reserveRun(res) != nil {
		res.try = before
		return useFirst(secondRunBudget)
	}
	got, no := s.waitAndCall(r, body, res, s.queue.AdmitAgain, func() {
		leaveRoom()
		first = nil // it is not needed any more, and can be large
	})
	if res.sent {
		res.second = secondSent
		return got, no
	}
	res.try = before // the log shows the try that was sent
	switch no.reason {
	case reasonQueueFull:
		return useFirst(secondQueueFull)
	case reasonCircuitOpen:
		return useFirst(secondOpen)
	case reasonDeadline:
		res.second = secondDeadline
	case reasonStopping:
		res.second = secondStopping
	case reasonClientLeft:
		res.second = secondClientLeft
	}
	return nil, no
}

func (s *Server) isStopping() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// retryLimit is final for chat and batch. An agent may be told to come back
// instead: it would lose its whole run over one call, and the allowance fills up
// again. Its next try is still a repeat and has to be paid for.
func (s *Server) retryLimit(p config.Priority) *refusal {
	no := &refusal{status: http.StatusServiceUnavailable, reason: reasonRetryLimit,
		message: "this is a retry, and retries have used up their share of the traffic"}
	if p == config.Agent {
		no.after = time.Duration(s.cfg.RepeatLimit.AgentRetryAfter)
		no.retry = no.after > 0
	}
	return no
}

func (s *Server) circuitOpen() *refusal {
	after := s.queue.AfterBreaker()
	if most := time.Duration(s.cfg.Breaker.RetryAfterSpread); most > 0 {
		after += retry.Spread(most, s.random())
	}
	return &refusal{status: http.StatusServiceUnavailable, reason: reasonCircuitOpen,
		message: "the provider is failing; AEGIS is waiting for it to recover", retry: true, after: after}
}

// health is what a call says about the provider.
func health(got *answer, call string, sent bool) retry.Outcome {
	switch {
	case !sent:
		return retry.Neither // the provider had no part in it
	case got != nil && got.means() == http.StatusTooManyRequests:
		return retry.Neither // it is all right, only asked too often
	case got != nil && got.means() >= 500:
		return retry.Bad
	case got != nil:
		return retry.Good
	case call == "timed_out" || call == "failed":
		return retry.Bad
	}
	return retry.Neither // cancelled, the app's own deadline, too large, or AEGIS crashed
}

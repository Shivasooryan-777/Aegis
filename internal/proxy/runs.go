package proxy

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/jsonwalk"
	"github.com/Shivasooryan-777/Aegis/internal/runguard"
)

const headerAddedLimit = "X-Aegis-Added-Max-Tokens"

// guardRun refuses an agent that repeats itself, with or without a run ID, and
// a run that is over its budget. Otherwise the call's share of the budget is
// reserved, and waitAndCall settles it.
func (s *Server) guardRun(body []byte, res *result) *refusal {
	if most := s.cfg.IdenticalToolCalls; most > 0 {
		count, err := runguard.Identical(body, most, s.cfg.UserMessageResetsLoop)
		res.identical = count
		res.unread = res.unread || err != nil // then the request goes on
		if count >= most {
			return &refusal{status: http.StatusTooManyRequests, reason: reasonLoop,
				message: "the last " + strconv.Itoa(most) + " tool calls in this conversation are identical"}
		}
	}
	if res.request.RunID == "" {
		return nil
	}
	var err error
	res.run, res.runState, err = s.runs.Reserve(res.request.Tenant, res.request.RunID, res.need)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, runguard.ErrTooMany):
		return &refusal{status: http.StatusServiceUnavailable, reason: reasonTooManyRuns,
			message: "AEGIS is keeping track of as many agent runs as it can", retry: true, after: res.runState.Wait}
	case errors.Is(err, runguard.ErrReserved):
		return &refusal{status: http.StatusTooManyRequests, reason: reasonRunReserved,
			message: "calls that have not ended hold the rest of this run's budget (" + string(res.runState.Limit) + ")",
			retry:   true, after: s.queue.RetryAfter()}
	}
	return &refusal{status: http.StatusTooManyRequests, reason: reasonRunBudget,
		message: "this run has used up its budget (" + string(res.runState.Limit) + ")"}
}

// settleRun corrects the run's budget after its call has ended, before the
// agent gets its reply. So the agent's next call sees the right numbers.
func (s *Server) settleRun(got *answer, res *result) {
	if res.run == nil {
		return
	}
	var e runguard.Ending
	switch res.settled {
	case settledUsed:
		e.Known, e.Used = true, res.used
		_, e.Input, _ = usageParts(got.body)
	case settledReturned:
		e.Refused = true
	}
	res.run.Settle(e)
}

// addLimit gives a request in a run an answer limit if it has none. Without
// one, its reservation would not be a real ceiling.
func (s *Server) addLimit(w http.ResponseWriter, body []byte, res *result) []byte {
	changed, added, err := withLimit(body, s.cfg.AddedLimitField, s.cfg.DefaultAnswerTokens)
	res.unread = err != nil
	if added {
		res.addedLimit = s.cfg.DefaultAnswerTokens
		w.Header().Set(headerAddedLimit, strconv.Itoa(res.addedLimit))
	}
	return changed
}

// withLimit adds field to a request that sets no answer limit. Every other byte
// stays as the app sent it. A limit of null means none, and is filled in, so
// that no field is there twice.
func withLimit(body []byte, field string, limit int) (changed []byte, added bool, err error) {
	null := map[string]int{} // where the null of a field begins
	w := jsonwalk.New(body)
	if !w.Enter('{') {
		return body, false, errors.New("the body is not an object")
	}
	inside := bytes.IndexByte(body, '{') + 1
	set := map[string]bool{}
	for w.More() {
		// Exactly these names. A provider may not know Max_Tokens, and then the
		// answer would have no limit at all.
		i := slices.Index(limitFields, string(w.Name()))
		if i < 0 {
			w.Skip()
			continue
		}
		name, value := limitFields[i], w.Value()
		if set[name] = string(value) != "null"; !set[name] {
			null[name] = w.Start()
		}
	}
	if w.Err() != nil {
		return body, false, errors.New("the body could not be read")
	}
	if set[config.FieldMaxTokens] || set[config.FieldMaxCompletion] {
		return body, false, nil
	}
	number := strconv.Itoa(limit)
	for _, f := range append([]string{field}, limitFields...) { // the chosen field first
		if at, ok := null[f]; ok {
			return slices.Concat(body[:at], []byte(number), body[at+len("null"):]), true, nil
		}
	}
	return slices.Concat(body[:inside], []byte(`"`+field+`":`+number+`,`), body[inside:]), true, nil
}

var limitFields = []string{config.FieldMaxTokens, config.FieldMaxCompletion}

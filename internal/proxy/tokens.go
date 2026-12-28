package proxy

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/budget"
	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/scheduler"
)

const (
	bytesPerToken = 4 // a rough average for text
	// mostTokens is above every stock that can be set. Larger numbers are cut
	// off here, so a sum or product can never wrap around to a small one.
	mostTokens = budget.MaxNumber + 1
)

// whole is a whole number in JSON that may be missing or null.
type whole struct {
	set, bad bool
	n        int64 // at most mostTokens
}

// UnmarshalJSON never fails. The caller looks at bad, so that a strange number
// in an answer does not stop AEGIS from reading the rest.
func (w *whole) UnmarshalJSON(text []byte) error {
	*w = whole{}
	if string(text) == "null" {
		return nil
	}
	w.set = true
	// Written as 100, 100.0 or 1e2. A number too large for a float becomes
	// infinite, which is cut off below.
	f, err := strconv.ParseFloat(string(text), 64)
	if (err != nil && !errors.Is(err, strconv.ErrRange)) || f != math.Trunc(f) {
		w.bad = true
		return nil
	}
	w.n = int64(min(max(f, -1), mostTokens))
	return nil
}

// size is the length of a part of the body, in bytes. It does not keep the part.
type size int

// UnmarshalJSON is called with this part of the body.
func (s *size) UnmarshalJSON(part []byte) error {
	if string(part) != "null" {
		*s = size(len(part))
	}
	return nil
}

// estimate works out how many tokens to reserve: the input, and the most that
// the answer may use. Without a limit in the request, usual stands in for it.
func estimate(body []byte, usual int) (int, error) {
	input, answer, err := estimateParts(body, usual)
	return min(input+answer, mostTokens), err
}

// estimateParts gives the input and the answer. Neither is above mostTokens.
func estimateParts(body []byte, usual int) (input, answer int, err error) {
	var in struct {
		Messages       size  `json:"messages"`
		Tools          size  `json:"tools"`
		Functions      size  `json:"functions"`
		ResponseFormat size  `json:"response_format"` // can hold a large schema
		MaxTokens      whole `json:"max_tokens"`
		MaxCompletion  whole `json:"max_completion_tokens"`
		N              whole `json:"n"` // answers in one request
	}
	if json.Unmarshal(body, &in) != nil {
		return 0, 0, errors.New("the body is not a valid chat request in JSON")
	}
	for name, v := range map[string]whole{"max_tokens": in.MaxTokens, "max_completion_tokens": in.MaxCompletion, "n": in.N} {
		if v.set && (v.bad || v.n < 1) {
			return 0, 0, errors.New(name + " must be a whole number of at least 1")
		}
	}
	each := max(in.MaxTokens.n, in.MaxCompletion.n)
	if each == 0 {
		each = int64(usual)
	}
	size := (int64(in.Messages+in.Tools+in.Functions+in.ResponseFormat) + bytesPerToken - 1) / bytesPerToken
	// Both factors are at most about a billion, so the product fits.
	return int(min(size, mostTokens)), int(min(each*max(in.N.n, 1), mostTokens)), nil
}

// How a reservation was settled, for the log.
const (
	settledUsed       = "used"       // replaced by the usage in the answer
	settledReturned   = "returned"   // the provider refused the call
	settledKept       = "kept"       // no answer that says so, but the provider may have done the work
	settledNoUsage    = "no_usage"   // kept: the answer has no usage that makes sense
	settledUnreadable = "unreadable" // kept: the answer is compressed
	settledNotSent    = "not_sent"   // returned: the call never left
)

// settlement says what to do with the reservation of a call that has ended.
func settlement(got *answer, sent bool) (how string, used int) {
	switch {
	case !sent:
		return settledNotSent, 0
	case got == nil:
		return settledKept, 0
	case got.means() == unknownError: // nobody knows what the provider did
		return settledKept, 0
	case got.means() < 200 || got.means() > 299:
		return settledReturned, 0
	}
	for _, coding := range got.header.Values("Content-Encoding") {
		if coding != "" && !strings.EqualFold(coding, "identity") {
			return settledUnreadable, 0
		}
	}
	if used, ok := usage(got.body); ok {
		return settledUsed, used
	}
	return settledNoUsage, 0
}

// usage reads the tokens that the provider counted. Some providers leave part
// of the work out of one number, so the larger of the total and the sum counts.
func usage(body []byte) (int, bool) {
	used, _, ok := usageParts(body)
	return used, ok
}

// usageParts also gives the input that the provider counted, or 0 if the answer
// does not say.
func usageParts(body []byte) (used, input int, ok bool) {
	var in struct {
		Usage struct {
			Prompt     whole `json:"prompt_tokens"`
			Completion whole `json:"completion_tokens"`
			Total      whole `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &in) != nil {
		return 0, 0, false
	}
	u := in.Usage
	for _, v := range []whole{u.Prompt, u.Completion, u.Total} {
		if v.bad || v.n < 0 {
			return 0, 0, false
		}
	}
	all := max(u.Total.n, u.Prompt.n+u.Completion.n)
	return int(min(all, mostTokens)), int(u.Prompt.n), all > 0
}

// pause is how long nothing may start after a provider's 429.
func pause(h http.Header, now time.Time, cfg config.Config) time.Duration {
	wait := retryAfter(h, now)
	if wait <= 0 { // missing, 0, in the past or not readable
		return time.Duration(cfg.PauseWithoutRetryAfter)
	}
	return min(wait, time.Duration(cfg.LongestProviderPause))
}

// retryAfter reads the header as seconds or as a date. 0 means unknown.
func retryAfter(h http.Header, now time.Time) time.Duration {
	text := strings.TrimSpace(h.Get("Retry-After"))
	if s, err := strconv.ParseFloat(text, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if math.IsNaN(s) {
			return 0
		}
		return time.Duration(min(max(s, 0), 1e6) * float64(time.Second))
	}
	until, err := http.ParseTime(text)
	if err != nil {
		return 0
	}
	// The provider's own clock, if it says what it shows, may differ from ours.
	if theirs, err := http.ParseTime(h.Get("Date")); err == nil {
		now = theirs
	}
	return until.Sub(now)
}

// finish gives the place back and settles the reservation in one step.
func (s *Server) finish(ticket *scheduler.Ticket, got *answer, res *result, how scheduler.Ending) {
	var used int
	res.settled, used = settlement(got, res.sent)
	r := scheduler.Result{Ending: how, NotSent: res.settled == settledNotSent, Health: health(got, res.call, res.sent)}
	switch res.settled {
	case settledUsed:
		r.Settled, r.Used, res.used = true, used, used
	case settledReturned:
		r.Settled = true
	}
	if got != nil && got.means() == http.StatusTooManyRequests {
		r.Pause = pause(got.header, time.Now(), s.cfg)
		res.pause = r.Pause
	}
	res.usageCut = ticket.Finish(r)
}

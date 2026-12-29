// Package budget keeps count of the tokens and requests that the provider
// still allows. It knows nothing about HTTP and is given the time.
//
// It has no lock of its own: the scheduler calls it while holding its lock, so
// that a place and tokens are taken, and given back, in one step.
package budget

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"
)

// MaxNumber is the largest limit or stock that can be set. Every request
// estimate is cut off just above it, so sums can never overflow.
const MaxNumber = 1_000_000_000

// Settings are the provider's limits and how AEGIS uses them.
type Settings struct {
	TokensPerMinute   int // 0 means no token budget
	TokenStock        int // the most tokens that the provider lets you save up
	RequestsPerMinute int // 0 means no request budget
	RequestStock      int
	MarginPercent     int // stay this far below the provider's limits
	StartPercent      int // how full the stock is at the start

	// Debt is how far the token stock may go below zero, as the time it takes to
	// refill. It is never less than one full tank, which is also what 0 means.
	Debt time.Duration
	// CallDebtPercent is the most that one call can add to that debt, in percent
	// of a full tank. 0 means no limit of its own.
	CallDebtPercent int
}

// Budget holds the two tanks.
type Budget struct {
	tokens, requests *tank // nil if switched off
}

// New prepares a Budget.
func New(set Settings, now time.Time) (*Budget, error) {
	if set.MarginPercent < 0 || set.MarginPercent > 90 || set.StartPercent < 0 || set.StartPercent > 100 {
		return nil, errors.New("the margin must be from 0 to 90 percent and the starting stock from 0 to 100 percent")
	}
	tokens, err := newTank(set.TokensPerMinute, set.TokenStock, set, now)
	if err != nil {
		return nil, fmt.Errorf("tokens: %w", err)
	}
	requests, err := newTank(set.RequestsPerMinute, set.RequestStock, set, now)
	if err != nil {
		return nil, fmt.Errorf("requests: %w", err)
	}
	if set.Debt < 0 || set.Debt > time.Hour || set.CallDebtPercent < 0 || set.CallDebtPercent > 1000 {
		return nil, errors.New("the debt must be from 0 to 1h, and from 0 to 1000 percent for one call")
	}
	if tokens != nil {
		tokens.lowest = -set.deepest()
		tokens.perCall = tokens.most * int64(set.CallDebtPercent) / 100
	}
	return &Budget{tokens: tokens, requests: requests}, nil
}

// deepest is the largest debt of the token tank, in tokens.
func (s Settings) deepest() int64 {
	refill := float64(s.TokensPerMinute) * float64(100-s.MarginPercent) / 100 * s.Debt.Minutes()
	return max(int64(math.Round(refill)), int64(Size(s.TokenStock, s.MarginPercent)))
}

// LongestDebt is how long the token tank needs to refill from its lowest level
// to zero. Nothing can start meanwhile, not even live chat.
func (s Settings) LongestDebt() time.Duration {
	if s.TokensPerMinute < 1 || s.MarginPercent > 99 {
		return 0
	}
	perMinute := float64(s.TokensPerMinute) * float64(100-s.MarginPercent) / 100
	return time.Duration(min(float64(s.deepest())/perMinute*float64(time.Minute), math.MaxInt64/2))
}

// TokenTank describes the token tank for the log: its size, what flows in every
// minute and the lowest level it can reach. All are 0 without a token budget.
func (s Settings) TokenTank() (size int, perMinute float64, floor int64) {
	if s.TokensPerMinute == 0 {
		return 0, 0, 0
	}
	return Size(s.TokenStock, s.MarginPercent), float64(s.TokensPerMinute) * float64(100-s.MarginPercent) / 100, -s.deepest()
}

// Size is the most of a stock that AEGIS uses.
func Size(stock, marginPercent int) int { return stock * (100 - marginPercent) / 100 }

// Largest is the largest reservation that can ever be made if keep tokens must
// be left. Larger requests must be refused before they get in line.
func (b *Budget) Largest(keep int) int {
	if b.tokens == nil {
		return math.MaxInt
	}
	return int(b.tokens.most) - keep
}

// Take reserves n tokens and one request if at least keep tokens are left
// afterwards. Otherwise it takes nothing and says how long to wait.
func (b *Budget) Take(now time.Time, n, keep int) (bool, time.Duration) {
	wait := max(b.tokens.wait(now, int64(n)+int64(keep)), b.requests.wait(now, 1))
	if wait > 0 {
		return false, wait
	}
	b.tokens.change(-int64(n))
	b.requests.change(-1)
	return true, 0
}

// Return gives everything back for a request that was never sent.
func (b *Budget) Return(n int) {
	b.tokens.change(int64(n))
	b.requests.change(1)
}

// Settle replaces a reservation by what the call really used. The stock may go
// below zero, because the tokens are spent already, but only as far as the
// settings allow: one absurd number must not block AEGIS for days. cut tells
// that a limit was reached. The request itself still counts.
func (b *Budget) Settle(now time.Time, reserved, used int) (cut bool) {
	if b.tokens == nil {
		return false
	}
	b.tokens.refill(now)
	by := int64(reserved) - int64(used)
	if most := b.tokens.perCall; most > 0 && by < -most {
		by, cut = -most, true
	}
	return b.tokens.change(by) || cut
}

// Level is the number of whole tokens in stock.
func (b *Budget) Level(now time.Time) int {
	if b.tokens == nil {
		return 0
	}
	b.tokens.refill(now)
	return int(b.tokens.level)
}

// Peek is Level for someone who only looks: it works on a copy, so nothing about
// the budget changes.
func (b *Budget) Peek(now time.Time) int {
	if b.tokens == nil {
		return 0
	}
	seen := *b.tokens
	seen.refill(now)
	return int(seen.level)
}

// tank refills steadily up to its size. It only stores a level and a time, and
// works out the refill when someone looks. All methods accept a nil tank, which
// is one without a limit.
//
// It counts in whole numbers: level is whole tokens and part is a fraction of
// one, in units of 1/perToken. So many small refills add up to exactly the same
// as one large refill.
type tank struct {
	level, most int64
	lowest      int64 // the level never goes below this
	perCall     int64 // the most debt that one call can add; 0 means no limit
	part        uint64
	speed       uint64 // units a nanosecond
	last        time.Time
}

// perToken is the nanoseconds in a minute, times 100 for the percentage.
const perToken = uint64(time.Minute) * 100

func newTank(perMinute, stock int, set Settings, now time.Time) (*tank, error) {
	if perMinute == 0 {
		return nil, nil
	}
	if perMinute < 0 || perMinute > MaxNumber || stock > MaxNumber {
		return nil, fmt.Errorf("the limit and the stock must be from 0 to %d", MaxNumber)
	}
	most := Size(stock, set.MarginPercent)
	if most < 1 {
		return nil, errors.New("the stock is too small: less than 1 is left after the margin")
	}
	return &tank{level: int64(most * set.StartPercent / 100), most: int64(most), lowest: -int64(most),
		speed: uint64(perMinute) * uint64(100-set.MarginPercent), last: now}, nil
}

func (t *tank) refill(now time.Time) {
	if t == nil || !now.After(t.last) {
		return
	}
	// Mul64 and Div64 work with 128 bits, so a pause of years cannot overflow.
	high, low := bits.Mul64(uint64(now.Sub(t.last)), t.speed)
	low, carry := bits.Add64(low, t.part, 0)
	tokens, part := bits.Div64(high+carry, low, perToken)
	t.last = now
	if tokens >= uint64(t.most-t.level) {
		t.level, t.part = t.most, 0 // what does not fit is lost
		return
	}
	t.level, t.part = t.level+int64(tokens), part
}

// change adds to the level, or takes from it. cut tells that the level would
// have gone below the lowest one.
func (t *tank) change(by int64) (cut bool) {
	if t == nil {
		return false
	}
	t.level += by
	switch {
	case t.level >= t.most:
		t.level, t.part = t.most, 0
	case t.level < t.lowest:
		t.level, cut = t.lowest, true
	}
	return cut
}

// wait is how long it takes until there are n, or 0 if there are now.
func (t *tank) wait(now time.Time, n int64) time.Duration {
	if t == nil {
		return 0
	}
	t.refill(now)
	if t.level >= n {
		return 0
	}
	high, low := bits.Mul64(uint64(n-t.level), perToken)
	low, borrow := bits.Sub64(low, t.part, 0)
	low, carry := bits.Add64(low, t.speed-1, 0) // round up
	high = high - borrow + carry
	if high >= t.speed {
		return math.MaxInt64
	}
	ns, _ := bits.Div64(high, low, t.speed)
	return time.Duration(min(ns, math.MaxInt64))
}

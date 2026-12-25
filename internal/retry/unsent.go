package retry

import (
	"container/list"
	"errors"
	"sync"
	"time"
)

// Hash is a fingerprint of a request.
type Hash [32]byte

// Unsent remembers for a short time which requests were never sent to the
// provider. A retry of one of them is not a repeat.
type Unsent struct {
	keep time.Duration
	most int
	now  func() time.Time

	mu     sync.Mutex
	byHash map[Hash]*list.Element
	byAge  *list.List // of *entry; the oldest is first
}

type entry struct {
	hash  Hash
	count int // two users can send the same text
	last  time.Time
}

// NewUnsent keeps at most this many hashes, each for a limited time.
func NewUnsent(keep time.Duration, most int, now func() time.Time) (*Unsent, error) {
	if keep <= 0 || most < 1 {
		return nil, errors.New("the memory of unsent requests needs a time and a size above 0")
	}
	return &Unsent{keep: keep, most: most, now: now, byHash: map[Hash]*list.Element{}, byAge: list.New()}, nil
}

// Add remembers one request that ended without being sent.
func (u *Unsent) Add(h Hash) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	u.forget(now)
	if e := u.byHash[h]; e != nil {
		found := e.Value.(*entry)
		found.count++
		found.last = now
		u.byAge.MoveToBack(e)
		return
	}
	if len(u.byHash) >= u.most {
		u.drop(u.byAge.Front())
	}
	u.byHash[h] = u.byAge.PushBack(&entry{hash: h, count: 1, last: now})
}

// Take tells whether a request with this hash was never sent, and uses up one.
func (u *Unsent) Take(h Hash) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.forget(u.now())
	e := u.byHash[h]
	if e == nil {
		return false
	}
	found := e.Value.(*entry)
	if found.count--; found.count == 0 {
		u.drop(e)
	}
	return true
}

// Empty saves the work of making a hash when nothing could match it.
func (u *Unsent) Empty() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.forget(u.now())
	return len(u.byHash) == 0
}

func (u *Unsent) forget(now time.Time) {
	for e := u.byAge.Front(); e != nil && now.Sub(e.Value.(*entry).last) >= u.keep; e = u.byAge.Front() {
		u.drop(e)
	}
}

func (u *Unsent) drop(e *list.Element) {
	delete(u.byHash, e.Value.(*entry).hash)
	u.byAge.Remove(e)
}

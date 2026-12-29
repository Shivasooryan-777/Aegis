package retry

import (
	"reflect"
	"testing"
	"time"
)

// Someone who only looks sees what State would say, and moves nothing on.
func TestPeek(t *testing.T) {
	b, c := newBreaker(t)
	look := func(when string, want State) {
		t.Helper()
		before := *b
		if got := b.Peek(c.now); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
		if !reflect.DeepEqual(*b, before) {
			t.Errorf("%s: looking changed the breaker", when)
		}
	}
	look("at the start", Closed)
	for b.State(c.now) == Closed {
		b.End(c.now, b.Start(c.now), Bad)
	}
	look("after failures", Open)
	c.advance(b.set.OpenFor - time.Millisecond)
	look("just before the tests", Open)
	c.advance(time.Millisecond)
	look("when the tests may begin", Testing)
	if b.state != Open || b.State(c.now) != Testing {
		t.Error("only State may begin the tests")
	}
	look("after they began", Testing)
	b.Start(c.now)
	c.advance(b.set.HandOver + time.Second)
	look("a test that hangs", Testing)
}

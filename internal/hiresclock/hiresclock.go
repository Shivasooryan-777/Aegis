// Package hiresclock reads a fine-grained clock.
//
// Go's normal clock on Windows can move in steps that are too large to measure
// a delay of a few milliseconds. Now returns nanoseconds from a counter that is
// shared by every program on the machine, so the load generator and the
// simulated provider can compare their times. The value is not a date.
package hiresclock

// ticksToNanos converts a counter reading to nanoseconds. Whole seconds are
// converted separately because ticks*1e9 would overflow after a few minutes.
func ticksToNanos(ticks, perSecond int64) int64 {
	const nanos = 1_000_000_000
	return ticks/perSecond*nanos + ticks%perSecond*nanos/perSecond
}

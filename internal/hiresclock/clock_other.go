//go:build !windows

package hiresclock

import "time"

// Now returns the system clock in nanoseconds. Outside Windows it is already
// fine-grained. It can jump if the system time is corrected, which is
// acceptable here because measurements are taken on Windows.
func Now() int64 {
	return time.Now().UnixNano()
}

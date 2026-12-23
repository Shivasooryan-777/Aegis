package hiresclock

import (
	"syscall"
	"unsafe"
)

// The _windows ending in this file's name tells Go to build it on Windows only.

var (
	kernel32  = syscall.NewLazyDLL("kernel32.dll")
	counter   = kernel32.NewProc("QueryPerformanceCounter")
	frequency = kernel32.NewProc("QueryPerformanceFrequency")
	perSecond = read(frequency) // fixed while Windows is running
)

// Now returns the Windows high-resolution counter in nanoseconds.
func Now() int64 {
	return ticksToNanos(read(counter), perSecond)
}

func read(proc *syscall.LazyProc) int64 {
	var value int64
	// Windows writes the answer into value. These calls cannot fail on
	// Windows XP or later, so a failure means something is badly wrong.
	if ok, _, err := proc.Call(uintptr(unsafe.Pointer(&value))); ok == 0 {
		panic("hiresclock: " + proc.Name + ": " + err.Error())
	}
	return value
}

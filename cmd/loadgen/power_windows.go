package main

import (
	"syscall"
	"unsafe"
)

var getSystemPowerStatus = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemPowerStatus")

// readPower asks Windows directly about the power supply. It starts no other
// program, so asking every second does not disturb a run.
func readPower() Power {
	var status struct {
		ACLine, Battery, Percent, Saver byte
		Life, FullLife                  uint32
	}
	if ok, _, _ := getSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status))); ok == 0 {
		return Power{PluggedIn: "unknown"}
	}
	p := Power{PluggedIn: "unknown", Charge: int(status.Percent), Saver: status.Saver == 1}
	switch status.ACLine {
	case 0:
		p.PluggedIn = "no"
	case 1:
		p.PluggedIn = "yes"
	}
	return p
}

// ownUse returns this program's peak memory in MB and its CPU time in seconds.
func ownUse() (memoryMB, cpuSeconds float64) {
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, 0
	}
	var created, exited, kernel, user syscall.Filetime
	if syscall.GetProcessTimes(self, &created, &exited, &kernel, &user) == nil {
		// These two hold a length of time in steps of 100 ns, not a date.
		steps := func(f syscall.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
		cpuSeconds = float64(steps(kernel)+steps(user)) / 1e7
	}
	var m struct {
		Size, PageFaults uint32
		PeakWorkingSet   uintptr
		Others           [7]uintptr
	}
	m.Size = uint32(unsafe.Sizeof(m))
	call := syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")
	if ok, _, _ := call.Call(uintptr(self), uintptr(unsafe.Pointer(&m)), uintptr(m.Size)); ok != 0 {
		memoryMB = float64(m.PeakWorkingSet) / (1 << 20)
	}
	return memoryMB, cpuSeconds
}

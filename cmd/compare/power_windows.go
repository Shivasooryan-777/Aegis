package main

import (
	"syscall"
	"unsafe"
)

var getSystemPowerStatus = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemPowerStatus")

// systemPower asks Windows directly, as the load generator does. It starts no
// other program, so asking every second does not disturb a run.
func systemPower() power {
	var status struct {
		ACLine, Battery, Percent, Saver byte
		Life, FullLife                  uint32
	}
	if ok, _, _ := getSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status))); ok == 0 {
		return power{PluggedIn: "unknown"}
	}
	p := power{PluggedIn: "unknown", Charge: int(status.Percent), Saver: status.Saver == 1}
	switch status.ACLine {
	case 0:
		p.PluggedIn = "no"
	case 1:
		p.PluggedIn = "yes"
	}
	return p
}

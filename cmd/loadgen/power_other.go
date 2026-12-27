//go:build !windows

package main

func readPower() Power { return Power{PluggedIn: "unknown"} }

// ownUse is measured on Windows alone.
func ownUse() (memoryMB, cpuSeconds float64) { return 0, 0 }

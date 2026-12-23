//go:build !windows

package main

func pluggedIn() string { return "unknown" }

// ownUse is measured on Windows alone.
func ownUse() (memoryMB, cpuSeconds float64) { return 0, 0 }

//go:build !windows

package main

func systemPower() power { return power{PluggedIn: "unknown"} }

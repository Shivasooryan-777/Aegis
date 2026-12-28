//go:build !windows

package proxy

import "syscall"

// systemFailure names the errors of the system that have a word of their own.
func systemFailure(e syscall.Errno) string {
	switch e {
	case syscall.ETIMEDOUT:
		return failedTimeout
	case syscall.ECONNREFUSED:
		return failedRefused
	case syscall.ECONNRESET, syscall.EPIPE: // EPIPE: writing after the other side has gone
		return failedReset
	case syscall.ECONNABORTED:
		return failedAborted
	}
	return ""
}

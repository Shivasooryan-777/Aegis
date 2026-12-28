package proxy

import "syscall"

// systemFailure names the errors of Windows that have a word of their own. Go
// knows two of these numbers by name.
func systemFailure(e syscall.Errno) string {
	switch e {
	case 10060: // WSAETIMEDOUT
		return failedTimeout
	case 10061: // WSAECONNREFUSED
		return failedRefused
	case syscall.WSAECONNRESET:
		return failedReset
	case syscall.WSAECONNABORTED:
		return failedAborted
	}
	return ""
}

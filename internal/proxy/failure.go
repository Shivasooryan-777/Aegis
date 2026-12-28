package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http/httptrace"
	"sync"
	"syscall"
	"time"
)

// Why a connection to the provider failed, for the log. It is always one of
// these words. Go's own error text is never logged: it can hold an address.
const (
	failedTimeout     = "timeout"
	failedReset       = "reset"        // the other side ended it at once
	failedAborted     = "aborted"      // this computer gave the connection up
	failedRefused     = "refused"      // nobody listens there
	failedNameLookup  = "name_lookup"  // the host name has no address
	failedCertificate = "certificate"  // the other side could not prove who it is
	failedClosedEarly = "closed_early" // closed before the whole answer arrived
	failedOther       = "other"
)

// connectionFailure finds the word for an error of a call. It is only asked
// about calls that nobody ended on purpose.
func connectionFailure(err error) string {
	var lookup *net.DNSError
	var certificate *tls.CertificateVerificationError
	var system syscall.Errno // the operating system's own number
	var slow net.Error
	switch {
	case errors.As(err, &lookup): // before the timeouts: a lookup can be slow too
		return failedNameLookup
	case errors.As(err, &certificate):
		return failedCertificate
	case errors.As(err, &system) && systemFailure(system) != "":
		return systemFailure(system)
	case errors.As(err, &slow) && slow.Timeout():
		return failedTimeout
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), err.Error() == closedWhileIdle:
		return failedClosedEarly
	}
	return failedOther
}

// closedWhileIdle is the text of an error that Go does not export. It is only
// compared, never logged.
const closedWhileIdle = "http: server closed idle connection"

// connection notes which connection Go used for a call. Go may call the hook
// from another goroutine, even after the call has ended, so a lock guards it and
// the request only ever gets a copy.
type connection struct {
	mu     sync.Mutex
	reused bool
	idle   time.Duration // before this call; 0 for a new connection
}

// watch returns a context that makes Go report to c.
func (c *connection) watch(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.reused, c.idle = got.Reused, got.IdleTime
	}})
}

func (c *connection) seen() (reused bool, idle time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reused, c.idle
}

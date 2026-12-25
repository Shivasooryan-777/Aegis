package proxy

import (
	"fmt"
	"net/http"
	"path"
	"runtime"
	"strings"
)

const ownCode = "github.com/Shivasooryan-777/Aegis/"

// trackedWriter remembers whether a reply has begun. Once it has, its status
// can no longer be changed.
type trackedWriter struct {
	http.ResponseWriter
	started bool
}

func (t *trackedWriter) WriteHeader(status int) {
	t.ResponseWriter.WriteHeader(status)
	t.started = true
}

func (t *trackedWriter) Write(p []byte) (int, error) {
	t.started = true
	return t.ResponseWriter.Write(p)
}

// Unwrap lets Go's ResponseController reach the real writer.
func (t *trackedWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// afterCrash notes where AEGIS crashed and, if it still can, says so to the app.
func (s *Server) afterCrash(w *trackedWriter, res *result, site string) {
	res.reason, res.crashedAt = reasonInternal, site
	s.remember(res)
	if w.started {
		res.cutOff = true
		return
	}
	clear(w.Header()) // parts of another reply may be in it
	no := refusal{status: http.StatusInternalServerError, reason: reasonInternal, message: "AEGIS had an internal error"}
	res.status = no.status
	s.limitReply(w)
	res.cutOff = no.write(w) != nil
}

// crashSite finds the function and line that crashed: the nearest one in
// AEGIS's own code, or failing that the nearest one outside Go's runtime. It
// must be called while the crash is being handled. File paths are left out.
func crashSite() string {
	calls := make([]uintptr, 64)
	frames := runtime.CallersFrames(calls[:runtime.Callers(1, calls)])
	crashed, nearest := false, "unknown"
	for {
		f, more := frames.Next()
		inRuntime := strings.HasPrefix(f.Function, "runtime.")
		site := fmt.Sprintf("%s:%d", path.Base(f.Function), f.Line)
		switch {
		case f.Function == "runtime.gopanic": // the frames after this one led to the crash
			crashed = true
		case crashed && strings.HasPrefix(f.Function, ownCode):
			return site
		case crashed && !inRuntime && nearest == "unknown":
			nearest = site
		}
		if !more {
			return nearest
		}
	}
}

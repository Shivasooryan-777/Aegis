package metrics

import (
	"crypto/sha256"
	_ "embed" // lets the line above page put a file into the program
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	pathText = "/metrics"
	pathPage = "/status"
	pathData = "/status/data"

	mostReaders = 4               // that are answered at once
	readerTime  = 2 * time.Second // shorter than the time AEGIS waits for requests when it stops
)

//go:embed page.html
var pageFile string

// page has the line ends that a browser makes of it before it checks the
// fingerprints below. Git may have changed them on Windows.
var page = strings.ReplaceAll(pageFile, "\r\n", "\n")

// policy tells the browser what the page may do: run its own script and style,
// known by their fingerprints, and ask AEGIS for numbers. Nothing else, and no
// other website may show it inside a frame.
var policy = "default-src 'none'; script-src '" + fingerprint("script") + "'; style-src '" + fingerprint("style") +
	"'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// fingerprint is the hash of the one script or style in the page.
func fingerprint(tag string) string {
	_, rest, _ := strings.Cut(page, "<"+tag+">")
	inside, _, _ := strings.Cut(rest, "</"+tag+">")
	sum := sha256.Sum256([]byte(inside))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}

// Pages answers those who read the numbers. Nothing can be changed through it.
type Pages struct {
	registry *Registry
	now      func() Now
	reading  chan struct{} // holds one item for each reader that is being answered
}

// NewPages serves the numbers of r. It calls now for each answer.
func NewPages(r *Registry, now func() Now) *Pages {
	return &Pages{registry: r, now: now, reading: make(chan struct{}, mostReaders)}
}

// Has tells whether a path belongs to the pages. All others belong to apps.
func (p *Pages) Has(path string) bool {
	return path == pathText || path == pathPage || path == pathData
}

// ServeHTTP answers one reader. A crash in here ends with a short error for the
// reader, and touches no request of an app.
func (p *Pages) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A reader that sends or takes nothing loses its connection.
	until := time.Now().Add(readerTime)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(until)
	_ = rc.SetWriteDeadline(until)

	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", policy)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	switch {
	case !ownHost(r.Host):
		http.Error(w, "use 127.0.0.1 or localhost as the address", http.StatusForbidden)
		return
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "this page can only be read", http.StatusMethodNotAllowed)
		return
	}
	select {
	case p.reading <- struct{}{}:
		defer func() { <-p.reading }()
	default:
		h.Set("Retry-After", "1")
		http.Error(w, "too many readers at once", http.StatusServiceUnavailable)
		return
	}
	kind, body, ok := p.make(r.URL.Path)
	if !ok {
		http.Error(w, "the numbers could not be put together", http.StatusInternalServerError)
		return
	}
	h.Set("Content-Type", kind)
	_, _ = w.Write(body)
}

// ownHost checks the name that the browser was told to visit. A website can make
// its own name point to this computer, and its scripts could then read the page
// as if it were theirs. The browser still sends that name here.
func ownHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

// make puts the whole answer together before anything is sent.
func (p *Pages) make(path string) (kind string, body []byte, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	switch path {
	case pathText:
		return textType, p.registry.Text(p.now()), true
	case pathData:
		body, err := json.Marshal(p.registry.view(p.now()))
		return "application/json", body, err == nil
	}
	return "text/html; charset=utf-8", []byte(page), true
}

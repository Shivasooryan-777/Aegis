package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Shivasooryan-777/Aegis/internal/config"
)

var errAnswerTooLarge = errors.New("the provider's answer is too large")

// answer is a provider's whole answer.
type answer struct {
	status int
	header http.Header
	body   []byte

	// Some providers send an error with status 200. The app still gets the 200.
	errorIn200 bool
	errorCode  int // of that error; 0 if it has no usable one
}

// unknownError stands for an error in a 200 without a usable code. It is a
// failure, but no status that is tried again.
const unknownError = 999

// means is the status that AEGIS acts on: the one of the answer, or the one that
// an error inside a 200 stands for.
func (a *answer) means() int {
	switch {
	case !a.errorIn200:
		return a.status
	case a.errorCode == 0:
		return unknownError
	}
	return a.errorCode
}

// errorInside looks for an error in an answer with status 200. It counts only if
// the answer has no choices. The code counts only if it is a number that could
// have been the status of an error.
func errorInside(status int, body []byte) (inside bool, code int) {
	if status != http.StatusOK || !bytes.Contains(body, []byte(`"error"`)) {
		return false, 0 // nearly every answer ends here, without being read twice
	}
	set := func(v json.RawMessage) bool { return len(v) > 0 && string(v) != "null" }
	var in map[string]json.RawMessage
	if json.Unmarshal(body, &in) != nil || !set(in["error"]) || set(in["choices"]) {
		return false, 0
	}
	var problem map[string]json.RawMessage
	if json.Unmarshal(in["error"], &problem) != nil {
		return true, 0 // the error is only a text, for example
	}
	n, err := strconv.ParseFloat(string(problem["code"]), 64) // fails for a text, with its quotes
	if err != nil || n != math.Trunc(n) || n < 400 || n > 599 {
		return true, 0
	}
	return true, int(n)
}

// newTransport sets up the connections to the provider. Several of Go's
// defaults would change the traffic, so they are switched off.
func newTransport(cfg config.Config) *http.Transport {
	return &http.Transport{
		// No Proxy: a proxy named in the system's settings would see the keys.
		Proxy: nil,
		// Go would otherwise ask for compressed answers and unpack them.
		DisableCompression: true,
		// Go keeps 2 unused connections by default. Opening new ones is slow.
		MaxIdleConns:        cfg.MaxIdleConnections,
		MaxIdleConnsPerHost: cfg.MaxIdleConnections,
		// Close unused connections before the provider is likely to.
		IdleConnTimeout:        time.Duration(cfg.IdleConnectionTimeout),
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 256 << 10,
	}
}

// send makes one call and reads the whole answer. It uses the transport
// directly because Go's usual client would follow redirects, and could then
// send the key to another address.
func (s *Server) send(ctx context.Context, r *http.Request, body []byte, res *result) (*answer, error) {
	target := *s.target
	target.RawQuery = r.URL.RawQuery
	var used connection
	ctx = used.watch(ctx)
	defer func() { res.reused, res.idle = used.seen() }()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	out.Header = forwardedHeaders(r.Header)
	// AEGIS has to read the usage in the answer, so it must not be compressed.
	// An app that did not ask for compression gets no header added.
	if _, asked := out.Header["Accept-Encoding"]; asked {
		out.Header.Set("Accept-Encoding", "identity")
	}
	if out.Header.Get("Idempotency-Key") != "" || out.Header.Get("X-Idempotency-Key") != "" {
		// Go may silently send such a request twice if the connection drops.
		// Without GetBody it cannot, so every repeat is one we can count.
		out.GetBody = nil
	}

	res.sent, res.everSent = true, true // from here on the provider may do the work
	res.tries++
	res.run.Sent()
	res.pass.Sent()
	in, err := s.sender.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	defer in.Body.Close()
	// Read one byte past the limit, to tell "exactly full" from "too large".
	data, err := io.ReadAll(io.LimitReader(in.Body, s.cfg.MaxAnswerBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > s.cfg.MaxAnswerBytes {
		return nil, errAnswerTooLarge
	}
	got := &answer{status: in.StatusCode, header: in.Header, body: data}
	got.errorIn200, got.errorCode = errorInside(got.status, data)
	return got, nil
}

func (a *answer) write(w http.ResponseWriter) error {
	h := w.Header()
	copyHeaders(h, a.header)
	if _, ok := h[headerContentType]; !ok {
		h[headerContentType] = nil // stops Go from guessing one
	}
	if a.status != http.StatusNoContent && a.status != http.StatusNotModified {
		h.Set(headerContentLength, strconv.Itoa(len(a.body)))
	}
	w.WriteHeader(a.status)
	_, err := w.Write(a.body)
	return err
}

func forwardedHeaders(in http.Header) http.Header {
	out := http.Header{}
	copyHeaders(out, in)
	for name := range out {
		if strings.HasPrefix(name, "X-Aegis-") {
			delete(out, name)
		}
	}
	if _, ok := out["User-Agent"]; !ok {
		out["User-Agent"] = []string{""} // stops Go from adding its own
	}
	return out
}

// connectionHeaders describe one connection, not the message, so they must not
// be passed to the next one. Go writes its own Content-Length.
var connectionHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Expect", headerContentLength,
}

func copyHeaders(to, from http.Header) {
	for name, values := range from {
		to[name] = append([]string(nil), values...)
	}
	// The Connection header can name more headers that belong to it.
	for _, line := range from["Connection"] {
		for name := range strings.SplitSeq(line, ",") {
			delete(to, textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name)))
		}
	}
	for _, name := range connectionHeaders {
		delete(to, name)
	}
}

func targetURL(cfg config.Config) (*url.URL, error) {
	u, err := url.Parse(cfg.ProviderURL)
	if err != nil {
		return nil, errors.New("provider_url is not valid")
	}
	return u.JoinPath("chat", "completions"), nil
}

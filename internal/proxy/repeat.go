package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Shivasooryan-777/Aegis/internal/config"
	"github.com/Shivasooryan-777/Aegis/internal/retry"
)

// headerRetryCount is what the OpenAI SDK adds: 0, then 1 for the first retry.
const headerRetryCount = "X-Stainless-Retry-Count"

func isChat(res *result) bool { return res.request.Priority == config.Interactive }

// edit is the change that AEGIS made to a body: text stands where cut was. So
// the body can be fingerprinted as the app sent it, without keeping a copy.
type edit struct {
	at        int
	cut, text string
}

// fingerprinter turns a tenant and a body into a hash. The secret is new at
// every start, so nobody can test a guessed prompt against the hashes.
type fingerprinter struct{ secret [32]byte }

func newFingerprinter() *fingerprinter {
	f := &fingerprinter{}
	_, _ = rand.Read(f.secret[:]) // it never fails: Go ends the program instead
	return f
}

func (f *fingerprinter) hash(tenant string, body []byte, change edit) (h retry.Hash) {
	mac := hmac.New(sha256.New, f.secret[:])
	// The length first, or tenant "ab" with body "c" would be like "a" with "bc".
	_ = binary.Write(mac, binary.LittleEndian, uint64(len(tenant)))
	_, _ = io.WriteString(mac, tenant)
	_, _ = mac.Write(body[:change.at])
	_, _ = io.WriteString(mac, change.cut)
	_, _ = mac.Write(body[change.at+len(change.text):])
	mac.Sum(h[:0])
	return h
}

// recognise finds out whether a request is a repeat. Only the app's own mark
// counts: two users can honestly ask the same thing.
func (s *Server) recognise(h http.Header, body []byte, res *result) {
	if !s.cfg.RepeatLimit.On {
		return
	}
	res.body = body // so that it can be remembered if it is never sent
	n, err := strconv.Atoi(strings.TrimSpace(h.Get(headerRetryCount)))
	if err != nil || n < 1 {
		return
	}
	// Making a hash takes time, so not when nothing could match it.
	res.repeat = s.unsent.Empty() || !s.unsent.Take(s.prints.hash(res.request.Tenant, body, res.edit))
}

// remember notes a request that ends without ever having been sent, so that its
// retry is not taken for a repeat. It must run before the app gets its reply,
// because the retry can follow at once. It also lets go of the body.
func (s *Server) remember(res *result) {
	if res.body != nil && !res.everSent && !res.repeat {
		s.unsent.Add(s.prints.hash(res.request.Tenant, res.body, res.edit))
	}
	res.body = nil
}

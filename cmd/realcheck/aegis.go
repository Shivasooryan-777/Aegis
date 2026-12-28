package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// publishedAegis is the hash of the AEGIS program that made the results in
// results/comparison. Any other build may be checked too. The result file has the
// hash of the program that was used and says whether it was this one.
const publishedAegis = "727187862f0733d975374c3f3619b9c4d34c3927ef96ce937c1d34990ff8bd43"

// aegisLine is what is kept of AEGIS's log line about one request.
type aegisLine struct {
	Reason      string `json:"reason"`
	Status      int    `json:"status"`
	Time        int    `json:"time_ms"`
	Wait        int    `json:"wait_ms"`
	WaitPlace   int    `json:"wait_for_place_ms"`
	WaitTokens  int    `json:"wait_for_tokens_ms"`
	WaitPause   int    `json:"wait_for_pause_ms"`
	Reserved    int    `json:"tokens_reserved"`
	Used        int    `json:"tokens_used"`
	Reservation string `json:"reservation"`
	Pause       int    `json:"provider_pause_ms"`
	RunCalls    int    `json:"run_calls"`
	Added       int    `json:"max_tokens_added"`
	Call        string `json:"provider_call"`
	Provider    int    `json:"provider_status"`
	Tries       int    `json:"tries"`
	Second      string `json:"second_try"`
	CrashedAt   string `json:"crashed_at"`
}

// readLog returns the start-up line and the lines about requests.
func readLog(from io.Reader) (first map[string]any, lines []aegisLine, err error) {
	s := bufio.NewScanner(from)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		var l struct {
			Msg string `json:"msg"`
			aegisLine
		}
		if json.Unmarshal(s.Bytes(), &l) != nil {
			continue // half written, or not a line of the log
		}
		switch l.Msg {
		case "aegis started":
			if err := json.Unmarshal(s.Bytes(), &first); err != nil {
				return nil, nil, err
			}
		case "request":
			lines = append(lines, l.aegisLine)
		}
	}
	return first, lines, s.Err()
}

// running is an AEGIS that this program started.
type running struct {
	url  string
	log  string // path of its log
	stop func() // returns when it is gone
}

func (a *running) read() (map[string]any, []aegisLine, error) {
	f, err := os.Open(a.log)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return readLog(f)
}

// lineAfter waits for the line of the call that has just ended. AEGIS writes it
// right after its reply.
func (a *running) lineAfter(ctx context.Context, before int) *aegisLine {
	for range 100 {
		if _, lines, err := a.read(); err == nil && len(lines) > before {
			return &lines[before]
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

func portUsed(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func programPath() string {
	name := "aegis"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join("bin", name)
}

// startAegis runs the real program. It gets none of the keys: the key reaches it
// only inside a request, as from any app.
func startAegis(ctx context.Context, settings, logPath string, port int) (*running, error) {
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if portUsed(address) {
		return nil, fmt.Errorf("something is running on %s already; stop it and try again", address)
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	log, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	program, err := filepath.Abs(programPath())
	if err != nil {
		return nil, errors.Join(err, log.Close())
	}
	cmd := exec.Command(program, "-config", settings)
	cmd.Stderr, cmd.Env = log, withoutKeys(os.Environ())
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(fmt.Errorf("starting AEGIS: %w", err), log.Close())
	}
	ended := make(chan struct{}) // closed when the program is gone
	go func() {
		_ = cmd.Wait() // how it ended does not matter, only that it did
		close(ended)
	}()
	a := &running{url: "http://" + address, log: logPath, stop: func() {
		_ = cmd.Process.Kill() // fails if it has ended already
		<-ended
		_ = log.Close() // closing twice only gives an error
	}}
	for range 100 {
		select {
		case <-ctx.Done():
			a.stop()
			return nil, errors.New("stopped by hand")
		case <-ended:
			a.stop()
			return nil, fmt.Errorf("AEGIS ended right after its start; see %s", logPath)
		case <-time.After(100 * time.Millisecond):
		}
		if portUsed(address) {
			return a, nil
		}
	}
	a.stop()
	return nil, errors.New("AEGIS did not start within 10 s")
}

// withoutKeys also leaves out two settings of scripts/go.ps1, so that AEGIS runs
// as it does for a user.
func withoutKeys(env []string) []string {
	drop := []string{"GOMEMLIMIT", "GOMAXPROCS"}
	for _, p := range providers() {
		drop = append(drop, p.KeyName)
	}
	return slices.DeleteFunc(env, func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return slices.ContainsFunc(drop, func(d string) bool { return strings.EqualFold(d, name) })
	})
}

// fileHash is the SHA-256 of a file. For settings, Windows line endings are
// read as plain ones, because Git may change them.
func fileHash(path string, text bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if text {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

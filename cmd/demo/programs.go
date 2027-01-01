package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

// The two programs, named like their folders in cmd/.
const (
	nameAegis    = "aegis"
	nameProvider = "mockprovider"
)

// address is on this computer only. Nothing here talks to another machine.
func address(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }

// checkPort fails if another program uses the port. Dialing finds programs that
// listen on every address, which Windows would let us share by mistake.
func checkPort(who, flag string, port int) error {
	host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if conn, err := net.DialTimeout("tcp", host, 300*time.Millisecond); err == nil {
		conn.Close()
		return fmt.Errorf("port %d is in use, and %s needs it. Stop the other program, or choose another port with %s", port, who, flag)
	}
	listener, err := net.Listen("tcp", host)
	if err != nil {
		return fmt.Errorf("port %d cannot be used for %s. Choose another port with %s (%w)", port, who, flag, err)
	}
	return listener.Close()
}

func programPath(folder, name string) string {
	path := filepath.Join(folder, name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	return path
}

// build makes a program from the code in this folder. -buildvcs=false keeps Go
// from running git, which the demo does not need.
func build(ctx context.Context, folder, name string) error {
	text, err := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", programPath(folder, name), "./cmd/"+name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("building %s: %w\n%s", name, err, text)
	}
	return nil
}

// program is a program that the demo started.
type program struct {
	cmd   *exec.Cmd
	log   *os.File
	ended chan struct{} // closed when the program has ended
}

func start(folder, name string, args ...string) (*program, error) {
	path, err := filepath.Abs(programPath(folder, name))
	if err != nil {
		return nil, err
	}
	log, err := os.Create(filepath.Join(folder, name+".log"))
	if err != nil {
		return nil, err
	}
	p := &program{cmd: exec.Command(path, args...), log: log, ended: make(chan struct{})}
	p.cmd.Stderr = log
	if err := p.cmd.Start(); err != nil {
		log.Close()
		return nil, fmt.Errorf("starting %s: %w", name, err)
	}
	// Wait blocks until the program ends, so it has a goroutine of its own.
	// Closing the channel tells everyone who listens on it.
	go func() {
		_ = p.cmd.Wait() // how it ended does not matter, only that it did
		close(p.ended)
	}()
	return p, nil
}

func (p *program) hasEnded() bool {
	select {
	case <-p.ended:
		return true
	default:
		return false
	}
}

// stop ends the program and returns when it is gone.
func (p *program) stop() {
	_ = p.cmd.Process.Kill() // fails if it has ended already, which is fine
	<-p.ended
	p.log.Close()
}

// startProvider starts the simulated provider with its usual limits and speed,
// but without the outage of the measured runs. It ends by itself after 4
// minutes, in case nobody is left to stop it.
func startProvider(ctx context.Context, o options) (*program, error) {
	return startAndWait(ctx, o.folder, nameProvider, address(o.providerPort)+"/mock/totals",
		"-port", strconv.Itoa(o.providerPort), "-bad-length", "0s", "-time-limit", "4m")
}

// startAegis starts AEGIS with its default settings, apart from the addresses.
func startAegis(ctx context.Context, o options) (*program, error) {
	settings, err := json.Marshal(map[string]any{"port": o.aegisPort, "provider_url": address(o.providerPort) + "/v1"})
	if err != nil {
		return nil, err
	}
	path := filepath.Join(o.folder, nameAegis+".json")
	if err := os.WriteFile(path, settings, 0o644); err != nil {
		return nil, err
	}
	return startAndWait(ctx, o.folder, nameAegis, address(o.aegisPort)+"/status/data", "-config", path)
}

// startAndWait returns when the program answers at url. If it returns an error,
// the program is not running.
func startAndWait(ctx context.Context, folder, name, url string, args ...string) (*program, error) {
	p, err := start(folder, name, args...)
	if err != nil {
		return nil, err
	}
	for range 100 {
		if p.hasEnded() {
			break
		}
		if getJSON(ctx, url, &struct{}{}) == nil {
			return p, nil
		}
		if !sleep(ctx, 100*time.Millisecond) {
			p.stop()
			return nil, ctx.Err()
		}
	}
	p.stop()
	return nil, fmt.Errorf("%s did not start; its log is %s", name, filepath.ToSlash(p.log.Name()))
}

// control asks the two programs for their numbers. It uses no system proxy and
// keeps no connection open.
var control = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

func getJSON(ctx context.Context, url string, into any) error {
	return call(ctx, http.MethodGet, url, into)
}

func call(ctx context.Context, method, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	res, err := control.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", url, res.StatusCode)
	}
	return json.NewDecoder(res.Body).Decode(into)
}

// sleep waits, and reports false if ctx was cancelled meanwhile.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

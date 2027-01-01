//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Each signal goes to the demo alone, so the demo has to stop the two programs.
// A terminal would also send Ctrl+C and the closing of its window to them.
func TestSignals(t *testing.T) {
	for name, sig := range map[string]os.Signal{"Ctrl+C": os.Interrupt, "asked to end": syscall.SIGTERM, "window closed": syscall.SIGHUP} {
		t.Run(name, func(t *testing.T) {
			folder, aegis, provider := t.TempDir(), freePort(t), freePort(t)
			demo := exec.Command(os.Args[0], "-test.run=^TestHold$")
			demo.Env = append(os.Environ(), "AEGIS_DEMO_HOLD="+folder, "AEGIS_DEMO_PORTS="+strconv.Itoa(aegis)+","+strconv.Itoa(provider))
			if err := demo.Start(); err != nil {
				t.Fatal(err)
			}
			o := options{aegisPort: aegis, providerPort: provider}
			for range 600 {
				if getJSON(t.Context(), address(aegis)+"/status/data", &struct{}{}) == nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if err := demo.Process.Signal(sig); err != nil {
				t.Error(err)
			}
			began := time.Now()
			_ = demo.Wait() // stopping in the middle counts as a failed TestHold
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("it took %v to stop", took)
			}
			checkGone(t, o)
		})
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests start real programs without needing the real ones: this test
// program is copied under their names, and each copy sees by its own name which
// part it has to play.
func TestMain(m *testing.M) {
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "mockprovider":
		playProvider()
	case "aegis":
		playAegis()
	case "loadgen":
		playLoadgen()
	default:
		os.Exit(m.Run())
	}
}

func serve(address string, h http.Handler) {
	time.AfterFunc(30*time.Second, func() { os.Exit(3) }) // never outlives a test for long
	fmt.Fprintln(os.Stderr, http.ListenAndServe(address, h))
}

func playProvider() {
	mux := http.NewServeMux()
	mux.HandleFunc("/mock/totals", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"all":{"arrivals":%s}}`, os.Getenv("FAKE_ARRIVALS"))
	})
	mux.HandleFunc("/mock/records", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"started_ns":0,"records":[{"kind":"chat","start_ns":0,"stop_ns":1500000000,"outcome":"finished","status":200,"output_tokens":100}]}`)
	})
	serve(os.Getenv("FAKE_PROVIDER"), mux)
}

func playAegis() {
	first := maps.Clone(startUp(filepath.Base(os.Args[2])))
	first["msg"], first["level"], first["time"], first["address"] = "aegis started", "INFO", "now", "here"
	if os.Getenv("FAKE_MODE") == "wrong settings" {
		first["max_calls_at_once"] = 8
	}
	line, _ := json.Marshal(first)
	fmt.Fprintf(os.Stderr, "%s\n", line)
	fmt.Fprintln(os.Stderr, `{"msg":"request","reason":"forwarded","status":200,"tenant":"chat","provider_call":"finished","provider_status":200,"tries":1,"turn":"chat"}`)
	serve(os.Getenv("FAKE_AEGIS"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { os.Exit(2) }))
}

func playLoadgen() {
	if slices.Contains(os.Args, "-power") {
		fmt.Println(os.Getenv("FAKE_POWER"))
		return
	}
	valid := true
	switch os.Getenv("FAKE_MODE") {
	case "hangs":
		time.Sleep(25 * time.Second)
	case "fails":
		os.Exit(1)
	case "aegis crashes":
		_, _ = http.Get("http://" + os.Getenv("FAKE_AEGIS"))
	case "not valid":
		valid = false
	}
	folder := os.Args[slices.Index(os.Args, "-out")+1]
	problems := map[bool]string{true: "", false: `"the cap on attempts was reached"`}[valid]
	_ = os.WriteFile(filepath.Join(folder, "result.json"), fmt.Appendf(nil, `{"valid":%v,"problems":[%s]}`, valid, problems), 0o600)
	fmt.Println("saved as result.json")
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// fakeRunner is a runner whose programs are the stand-ins above.
func fakeRunner(t *testing.T, mode string, arrivals int, state power) *runner {
	t.Helper()
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, name := range programs {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), self, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := newRunner(io.Discard)
	r.bin, r.scenarios, r.out, r.raw = bin, filepath.Join("..", "..", "scenarios"), t.TempDir(), t.TempDir()
	r.aegis, r.provider, r.pause, r.settle = freeAddress(t), freeAddress(t), 0, 0
	r.old = func() []string { return nil }
	now, _ := json.Marshal(state)
	r.env = append(os.Environ(), "FAKE_MODE="+mode, "FAKE_AEGIS="+r.aegis, "FAKE_PROVIDER="+r.provider,
		"FAKE_POWER="+string(now), fmt.Sprintf("FAKE_ARRIVALS=%d", arrivals))
	return r
}

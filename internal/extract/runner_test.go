package extract

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"golang.org/x/sys/unix"
)

// fakeChild misbehaves in one way per mode, so each bound can be shown
// ending it. Modes that stand for the real child confine themselves and
// run its watchdog first.
func fakeChild(mode string) int {
	_, _ = io.Copy(io.Discard, io.LimitReader(os.Stdin, MaxInput+maxLine))
	switch mode {
	case "spin":
		confine()
		go watchdog()
		for {
		}
	case "cpu":
		confine()
		_ = unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: 1, Max: 2})
		for {
		}
	case "grow":
		confine()
		go watchdog()
		grow()
	case "huge":
		confine()
		go watchdog()
		b := make([]byte, 8<<30)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
	case "unwatched":
		// No watchdog and no confinement: only the parent's resident-size
		// check can end it.
		grow()
	case "flood":
		fmt.Printf("{\"size\":%d}\n", MaxText)
		chunk := strings.Repeat("x", 1<<20)
		for {
			if _, err := io.WriteString(os.Stdout, chunk); err != nil {
				return 1
			}
		}
	case "lie":
		fmt.Printf("{\"size\":%d}\n", MaxText+1)
		return 0
	case "silent":
		time.Sleep(time.Hour)
	case "net":
		confine()
		if _, err := net.DefaultResolver.LookupHost(context.Background(), "example.com"); err == nil {
			return 1
		}
		return 0
	}
	return 9
}

var sink [][]byte

// grow touches 16 MiB at a time until something stops it.
func grow() {
	for {
		b := make([]byte, 16<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		sink = append(sink, b)
	}
}

func fakeRunner(t *testing.T, mode string, timeout time.Duration) *Runner {
	r := testRunner(t)
	r.args = []string{"extract-fake", mode}
	r.timeout = timeout
	return r
}

func limitBound(t *testing.T, err error) string {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("got %v, want an *Error", err)
	}
	if e.Kind != "limit" {
		t.Fatalf("got kind %q (%v), want limit", e.Kind, err)
	}
	return e.Bound
}

// Each bound the parent and the child enforce ends a child that runs
// into it, and the error names it.
func TestEachBoundEndsTheChild(t *testing.T) {
	cases := []struct {
		mode, bound string
		timeout     time.Duration
	}{
		{"spin", "deadline", 2 * time.Second},
		{"silent", "deadline", 2 * time.Second},
		{"cpu", "cpu", time.Minute},
		{"grow", "memory", time.Minute},
		{"unwatched", "memory", time.Minute},
		{"flood", "output", time.Minute},
		{"lie", "output", time.Minute},
	}
	if runtime.GOOS == "darwin" {
		// macOS enforces no memory rlimit, so a single huge allocation
		// is ended by the watchdog; on Linux RLIMIT_DATA refuses it
		// outright (TestHugeAllocation).
		cases = append(cases, struct {
			mode, bound string
			timeout     time.Duration
		}{"huge", "memory", time.Minute})
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			_, err := fakeRunner(t, c.mode, c.timeout).Extract(context.Background(), "text/plain", []byte("x"))
			if got := limitBound(t, err); got != c.bound {
				t.Errorf("ended by %q, want %q: %v", got, c.bound, err)
			}
		})
	}
}

// On Linux the data-size limit refuses a huge allocation: the child
// dies at once, which the parent reports without storing anything.
func TestHugeAllocation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("RLIMIT_DATA is enforced on Linux only")
	}
	_, err := fakeRunner(t, "huge", time.Minute).Extract(context.Background(), "text/plain", []byte("x"))
	var e *Error
	if !errors.As(err, &e) || e.Kind != "limit" && e.Kind != "failed" {
		t.Fatalf("got %v", err)
	}
}

func TestChildHasNoNetwork(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "extract-fake", "net")
	cmd.Stdin = strings.NewReader("")
	if err := cmd.Run(); err != nil {
		t.Fatalf("the confined child resolved a name: %v", err)
	}
}

// Nothing in the extractor can make an HTTP request: neither it nor
// anything it imports links net/http or crypto/tls.
func TestExtractImportsNoHTTP(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep == "net/http" || dep == "crypto/tls" || strings.HasPrefix(dep, "net/http/") {
			t.Errorf("internal/extract depends on %s", dep)
		}
	}
}

func TestChildRefusesAnotherBuild(t *testing.T) {
	r := testRunner(t)
	r.build = "another-build"
	_, err := r.Extract(context.Background(), "text/plain", []byte("hello"))
	var e *Error
	if !errors.As(err, &e) || e.Kind != "invalid" || !strings.Contains(e.Message, "restart the server") {
		t.Fatalf("got %v", err)
	}
}

func TestUnsupportedTypesStartNoChild(t *testing.T) {
	r := testRunner(t)
	r.started = func(int) { t.Error("a child started") }
	for _, mt := range []string{"image/png", "application/octet-stream", "text/html; charset", ""} {
		if _, err := r.Extract(context.Background(), mt, []byte("x")); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: got %v", mt, err)
		}
	}
	if _, err := r.Extract(context.Background(), "text/plain", make([]byte, MaxInput+1)); err == nil {
		t.Error("input over MaxInput was accepted")
	}
}

// One child runs at a time; a caller that can't get the slot in time
// fails as busy, which says nothing about its input.
func TestOneChildAtATime(t *testing.T) {
	r := testRunner(t)
	r.slotWait = 200 * time.Millisecond
	r.slot <- struct{}{}
	defer func() { <-r.slot }()
	_, err := r.Extract(context.Background(), "text/plain", []byte("x"))
	var e *Error
	if !errors.As(err, &e) || e.Kind != "busy" {
		t.Fatalf("got %v", err)
	}
}

// A caller that gives up stops its child and is told so, not blamed for
// its input.
func TestCancelStopsTheChild(t *testing.T) {
	r := fakeRunner(t, "silent", time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	r.started = func(int) { cancel() }
	_, err := r.Extract(ctx, "text/plain", []byte("x"))
	var e *Error
	if !errors.As(err, &e) || e.Kind != "canceled" {
		t.Fatalf("got %v", err)
	}
}

func TestCacheDirMustBePrivate(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunner(exe, testBuild, ""); err == nil {
		t.Error("an empty cache directory was accepted")
	}
	open := t.TempDir()
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunner(exe, testBuild, open); err == nil {
		t.Error("a cache directory others can read was accepted")
	}
	made := filepath.Join(t.TempDir(), "cache")
	if _, err := NewRunner(exe, testBuild, made); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(made); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("made %v, %v", info.Mode(), err)
	}
}

func TestEmptyInputIsEmptyText(t *testing.T) {
	for _, mt := range []string{"text/html", "text/plain", "text/markdown", "application/pdf"} {
		if got, err := run(mt, nil, ""); err != nil || got.Text != "" {
			t.Errorf("%s: %q, %v", mt, got.Text, err)
		}
	}
}

func TestRunnerExtractsEachType(t *testing.T) {
	plainBuildOnly(t)
	r := testRunner(t)
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	pdf, err := os.ReadFile("testdata/pages/pdf-go-core.pdf")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		mediaType string
		data      []byte
		want      string
		pages     int
	}{
		{"text/plain", []byte("one\n#two\n"), "one\n\\#two", 0},
		{"text/markdown; charset=utf-8", []byte("# Title\n\nbody\n"), "# Title\nbody", 0},
		{"application/json", []byte(`{"a": 1}`), `{"a": 1}`, 0},
		{"text/html", []byte("<title>t</title><h2>Head</h2><p>Para</p>"), "## Head\nPara", 0},
		{"application/pdf", pdf, "Library extends opening hours after survey", 2},
	}
	for _, c := range cases {
		got, err := r.Extract(context.Background(), c.mediaType, c.data)
		if err != nil {
			t.Errorf("%s: %v", c.mediaType, err)
			continue
		}
		if !strings.HasPrefix(got.Text, c.want) || got.Pages != c.pages {
			t.Errorf("%s: got %q (%d pages)", c.mediaType, got.Text, got.Pages)
		}
	}
}

// loopForever is a WebAssembly module exporting f, which never returns:
// (module (func (export "f") (loop (br 0)))).
var loopForever = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type: () -> ()
	0x03, 0x02, 0x01, 0x00, // one function of type 0
	0x07, 0x05, 0x01, 0x01, 'f', 0x00, 0x00, // export "f"
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x03, 0x40, 0x0c, 0x00, 0x0b, 0x0b} // loop br 0 end end

// PDFium's runtime stops a guest that never returns once its context
// ends; without that, the guest would hold off the garbage collector and,
// with it, the child's own bounds.
func TestPDFRuntimeStopsALoopingGuest(t *testing.T) {
	rc, err := pdfRuntimeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, rc)
	defer rt.Close(ctx)
	mod, err := rt.Instantiate(ctx, loopForever)
	if err != nil {
		t.Fatal(err)
	}
	call, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := mod.ExportedFunction("f").Call(call)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the looping guest returned without an error")
		}
	case <-time.After(time.Minute):
		t.Fatal("the looping guest kept running after its context ended")
	}
}

// Warm runs beside the request slot: a request made while it compiles
// isn't kept waiting behind it.
func TestWarmLeavesTheSlotFree(t *testing.T) {
	r := fakeRunner(t, "silent", time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	r.started = func(int) { close(started) }
	done := make(chan error, 1)
	go func() { done <- r.Warm(ctx) }()
	<-started
	if len(r.slot) != 0 {
		t.Fatal("Warm holds the request slot")
	}
	cancel()
	var e *Error
	if err := <-done; !errors.As(err, &e) || e.Kind != "canceled" {
		t.Fatalf("Warm ended with %v", err)
	}
}

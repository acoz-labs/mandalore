package extract

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Limits the parent enforces from outside the child.
const (
	// Timeout is one child's wall-clock bound, from its start; the parent
	// kills it by PID past it.
	Timeout = 10 * time.Second
	// SlotWait is how long a caller waits for the one child slot before
	// failing with Kind "busy", which says nothing about its own input.
	SlotWait = 10 * time.Second
	// maxRSS is the child's resident size at which the parent kills it,
	// sampled every rssEvery: a bound that holds even if the child's own
	// watchdog never runs.
	maxRSS   = 768 << 20
	rssEvery = 250 * time.Millisecond
	// warmTimeout bounds Warm, which compiles PDFium once (seconds, more
	// under load) so later extractions load it from the cache.
	warmTimeout = 2 * time.Minute
	warmCPU     = 110 // seconds
	// rssFailures is how many resident-size samples in a row may fail
	// before the parent stops the child: an unmeasurable child isn't
	// left unbounded.
	rssFailures = 4
)

// Error is a failed extraction. Kind is "unsupported" (no extraction for
// the type), "encrypted", "invalid" (the child could not read the input),
// "limit" (a bound ended the child, or a PDF was over its size; Bound
// names it), "busy" (the child slot stayed taken), "canceled" (the
// caller's context ended) or "failed" (the child crashed or broke the
// protocol). Only "invalid", "encrypted" and "limit" say anything about
// the input.
type Error struct {
	Kind string
	// Bound names the limit, for Kind "limit": "deadline", "memory",
	// "cpu", "system" or "output" when the child was stopped, or "size"
	// for a PDF over MaxPages or MaxText, which yields no text at all.
	Bound   string
	Message string
}

func (e *Error) Error() string {
	if e.Bound != "" {
		return "extract: " + e.Kind + " (" + e.Bound + "): " + e.Message
	}
	return "extract: " + e.Kind + ": " + e.Message
}

// Is lets errors.Is match ErrUnsupported, ErrEncrypted and ErrPDFLimit.
func (e *Error) Is(target error) bool {
	return target == ErrUnsupported && e.Kind == "unsupported" || target == ErrEncrypted && e.Kind == "encrypted" ||
		target == ErrPDFLimit && e.Kind == "limit" && e.Bound == "size"
}

// Runner extracts text in a child process, one at a time.
type Runner struct {
	exe      string
	args     []string
	build    string
	cacheDir string
	timeout  time.Duration
	slotWait time.Duration
	slot     chan struct{}
	// started, if set, is called with each child's PID (tests).
	started func(pid int)
}

// NewRunner returns a runner that starts exe as `exe extract`. exe is
// started by path, so after an atomic swap an old server starts the new
// binary; the child then refuses, because build must equal the child's
// own build string. cacheDir keeps PDFium's compiled code between
// children: wazero loads it as machine code, so it must be a directory
// this user owns that no one else can read or write (NewRunner creates it
// 0700, or refuses an existing one that isn't).
func NewRunner(exe, build, cacheDir string) (*Runner, error) {
	if err := privateDir(cacheDir); err != nil {
		return nil, err
	}
	return &Runner{exe: exe, args: []string{"extract"}, build: build, cacheDir: cacheDir, timeout: Timeout, slotWait: SlotWait, slot: make(chan struct{}, 1)}, nil
}

// privateDir makes dir 0700 if it's missing, and refuses one that another
// user owns or that others may read or write. It removes temporary files a
// killed child left mid-write.
func privateDir(dir string) error {
	if dir == "" {
		return errors.New("extract: the cache directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("extract: %s must be a directory owned by this user with mode 0700", dir)
	}
	stale, _ := filepath.Glob(filepath.Join(dir, "*", "*.tmp"))
	for _, f := range stale {
		_ = os.Remove(f)
	}
	return nil
}

// Extract returns the text of data, of the given media type, or an
// *Error. Unsupported types fail at once without a child.
func (r *Runner) Extract(ctx context.Context, mediaType string, data []byte) (Text, error) {
	if !Supported(mediaType) {
		return Text{}, &Error{Kind: "unsupported", Message: mediaType}
	}
	if len(data) > MaxInput {
		return Text{}, &Error{Kind: "invalid", Message: fmt.Sprintf("input is %d bytes; the limit is %d", len(data), MaxInput)}
	}
	return r.extract(ctx, mediaType, data, r.timeout, childCPU, true)
}

// Warm runs one PDF extraction with a long deadline, so PDFium is
// compiled into the cache before a capture needs it. It runs beside the
// one request slot, not in it, so requests made while it compiles aren't
// kept waiting behind it; at most two children ever run, and only while
// Warm does.
func (r *Runner) Warm(ctx context.Context) error {
	_, err := r.extract(ctx, "application/pdf", minimalPDF, warmTimeout, warmCPU, false)
	return err
}

func (r *Runner) extract(ctx context.Context, mediaType string, data []byte, timeout time.Duration, cpu int, slotted bool) (Text, error) {
	if slotted {
		wait := time.NewTimer(r.slotWait)
		defer wait.Stop()
		select {
		case r.slot <- struct{}{}:
			defer func() { <-r.slot }()
		case <-wait.C:
			return Text{}, &Error{Kind: "busy", Message: "the extractor stayed busy"}
		case <-ctx.Done():
			return Text{}, &Error{Kind: "canceled", Message: ctx.Err().Error()}
		}
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	head, _ := json.Marshal(request{Protocol: protocol, Build: r.build, MediaType: mediaType, Size: len(data), CacheDir: r.cacheDir, CPU: cpu})
	cmd := exec.Command(r.exe, r.args...)
	cmd.Env = []string{"GOMAXPROCS=2"}
	cmd.Stdin = io.MultiReader(bytes.NewReader(append(head, '\n')), bytes.NewReader(data))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Text{}, &Error{Kind: "failed", Message: err.Error()}
	}
	stderr := &capped{max: 4096}
	cmd.Stderr = stderr
	cmd.SysProcAttr = childAttrs()
	if err := cmd.Start(); err != nil {
		return Text{}, &Error{Kind: "failed", Message: err.Error()}
	}
	pid := cmd.Process.Pid
	if r.started != nil {
		r.started(pid)
	}
	var mu sync.Mutex
	bound := ""
	kill := func(why string) {
		mu.Lock()
		if bound == "" {
			bound = why
		}
		mu.Unlock()
		_ = cmd.Process.Kill()
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(rssEvery)
		defer ticker.Stop()
		failures := 0
		for {
			select {
			case <-done:
				return
			case <-deadline.C:
				kill("deadline")
				return
			case <-ctx.Done():
				kill("canceled")
				return
			case <-ticker.C:
				n, err := residentSize(pid)
				switch {
				case err != nil:
					if failures++; failures >= rssFailures {
						kill("memory")
						return
					}
				case n > maxRSS:
					kill("memory")
					return
				default:
					failures = 0
				}
			}
		}
	}()
	text, readErr := readResponse(stdout)
	var overflow *outputError
	if errors.As(readErr, &overflow) {
		kill("output")
	}
	waitErr := cmd.Wait()
	close(done)
	mu.Lock()
	why := bound
	mu.Unlock()
	if why == "" {
		why = exitBound(waitErr, stderr)
	}
	var refused *Error
	switch {
	case errors.As(readErr, &refused):
		return Text{}, refused
	case why == "canceled":
		return Text{}, &Error{Kind: "canceled", Message: ctx.Err().Error()}
	case why != "" && (readErr != nil || waitErr != nil):
		return Text{}, &Error{Kind: "limit", Bound: why, Message: "the extraction was stopped at its bound"}
	case readErr != nil:
		return Text{}, &Error{Kind: "failed", Message: readErr.Error() + stderr.tail()}
	case waitErr != nil:
		return Text{}, &Error{Kind: "failed", Message: waitErr.Error() + stderr.tail()}
	}
	return text, nil
}

// readResponse reads the child's answer through a bound: the header line
// and at most MaxText bytes of text, then the end of the stream.
func readResponse(stdout io.Reader) (Text, error) {
	br := bufio.NewReaderSize(io.LimitReader(stdout, maxLine+MaxText+1), maxLine)
	line, err := br.ReadSlice('\n')
	if err != nil {
		return Text{}, fmt.Errorf("no response line: %w", err)
	}
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		return Text{}, fmt.Errorf("bad response line: %w", err)
	}
	if resp.Error != "" {
		return Text{}, &Error{Kind: resp.Kind, Bound: resp.Bound, Message: resp.Error}
	}
	if resp.Size < 0 || resp.Size > MaxText {
		return Text{}, &outputError{"response text over the limit"}
	}
	buf := make([]byte, resp.Size)
	if _, err := io.ReadFull(br, buf); err != nil {
		return Text{}, fmt.Errorf("short response text: %w", err)
	}
	if n, _ := br.Read(make([]byte, 1)); n != 0 {
		return Text{}, &outputError{"response longer than declared"}
	}
	return Text{Text: string(buf), Pages: resp.Pages, Truncated: resp.Truncated}, nil
}

// exitBound names the bound behind a child's exit: the watchdog's status,
// or the kernel's CPU-limit signals.
func exitBound(err error, stderr *capped) string {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return ""
	}
	switch ee.ExitCode() {
	case exitMemory:
		return "memory"
	case exitCPU:
		return "cpu"
	case 2:
		// Go's runtime exits 2 when an allocation fails, as RLIMIT_DATA
		// makes it on Linux.
		if strings.Contains(stderr.tail(), "out of memory") || strings.Contains(stderr.tail(), "cannot allocate memory") {
			return "memory"
		}
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		switch ws.Signal() {
		case syscall.SIGXCPU:
			return "cpu"
		case syscall.SIGKILL:
			return "system" // the CPU limit's hard step, or the system's out-of-memory killer
		}
	}
	return ""
}

// outputError is a child that wrote more than the protocol allows.
type outputError struct{ message string }

func (e *outputError) Error() string { return e.message }

// capped keeps the last bytes a child writes to stderr, for the error.
type capped struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.b = append(c.b, p...)
	if len(c.b) > c.max {
		c.b = c.b[len(c.b)-c.max:]
	}
	return len(p), nil
}

func (c *capped) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.b) == 0 {
		return ""
	}
	return ": " + string(bytes.TrimSpace(c.b))
}

// minimalPDF is a one-page PDF with no text, for Warm.
var minimalPDF = []byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 10 10]>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF\n")

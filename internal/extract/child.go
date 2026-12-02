package extract

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"runtime/metrics"
	"syscall"
	"time"
)

// The child's protocol: the parent writes one JSON request line and then
// exactly Size bytes of input; the child writes one JSON response line and
// then exactly Size bytes of text. A child refuses a request from a
// different protocol or build, so after a binary swap the old server's
// requests fail until it restarts, instead of running a binary it didn't
// test against.
const protocol = 1

// Limits inside the child. The parent enforces its own outside it.
const (
	// MaxInput is the most input one extraction reads (note 12's fetch cap).
	MaxInput = 10 << 20
	// childMemory is where the child's watchdog exits: the memory the Go
	// runtime has mapped, which a single huge allocation shows as soon as
	// it is made. The Go memory limit sits below it.
	childMemory   = 512 << 20
	childGoLimit  = 384 << 20
	childCPU      = 10 // seconds of CPU time
	watchdogEvery = 10 * time.Millisecond
	// exitMemory and exitCPU are the child's exit status when its
	// watchdog or its CPU limit ends it.
	exitMemory = 3
	exitCPU    = 4
	maxLine    = 4096
)

type request struct {
	Protocol  int    `json:"protocol"`
	Build     string `json:"build"`
	MediaType string `json:"media_type"`
	Size      int    `json:"size"`
	CacheDir  string `json:"cache_dir,omitempty"`
	// CPU is the child's CPU limit in seconds: childCPU, or more for Warm,
	// whose first compile of PDFium may need it on slow hardware.
	CPU int `json:"cpu,omitempty"`
}

type response struct {
	Pages     int    `json:"pages"`
	Truncated bool   `json:"truncated"`
	Size      int    `json:"size"`
	Error     string `json:"error,omitempty"`
	Kind      string `json:"kind,omitempty"`  // "unsupported", "encrypted", "limit" or "invalid"
	Bound     string `json:"bound,omitempty"` // "size", for a PDF over MaxPages or MaxText
}

// Child runs one extraction as the child process: the hidden `mandalore
// extract` command. It returns the process's exit status.
func Child(in io.Reader, out io.Writer, build string) int {
	confine()
	go watchdog()
	debug.SetMemoryLimit(childGoLimit)
	r := bufio.NewReaderSize(io.LimitReader(in, maxLine+MaxInput), maxLine)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return refuse(out, "invalid", "no request line")
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return refuse(out, "invalid", "not an extraction request; this command is started only by the server")
	}
	if req.Protocol != protocol || req.Build != build {
		return refuse(out, "invalid", "this extractor serves a different build; restart the server")
	}
	if req.Size < 0 || req.Size > MaxInput {
		return refuse(out, "invalid", "input too large")
	}
	if req.CPU > 0 {
		setCPU(min(req.CPU, warmCPU))
	}
	data := make([]byte, req.Size)
	if _, err := io.ReadFull(r, data); err != nil {
		return refuse(out, "invalid", "input shorter than declared")
	}
	text, err := run(req.MediaType, data, req.CacheDir)
	switch {
	case errors.Is(err, ErrUnsupported):
		return refuse(out, "unsupported", err.Error())
	case errors.Is(err, ErrEncrypted):
		return refuse(out, "encrypted", err.Error())
	case errors.Is(err, ErrPDFLimit):
		head, _ := json.Marshal(response{Error: err.Error(), Kind: "limit", Bound: "size"})
		fmt.Fprintf(out, "%s\n", head)
		return 2
	case err != nil:
		return refuse(out, "invalid", err.Error())
	}
	head, _ := json.Marshal(response{Pages: text.Pages, Truncated: text.Truncated, Size: len(text.Text)})
	if _, err := fmt.Fprintf(out, "%s\n%s", head, text.Text); err != nil {
		return 1
	}
	return 0
}

func refuse(out io.Writer, kind, message string) int {
	head, _ := json.Marshal(response{Error: message, Kind: kind})
	fmt.Fprintf(out, "%s\n", head)
	return 2
}

// run extracts in this process. Only the child and tests call it.
func run(mediaType string, data []byte, cacheDir string) (Text, error) {
	k, params := kind(mediaType)
	if k != "" && len(data) == 0 {
		return Text{}, nil
	}
	switch k {
	case "html":
		return htmlText(data, mediaType)
	case "pdf":
		return pdfText(data, cacheDir)
	case "markdown":
		return plainText(data, params, true), nil
	case "plain":
		return plainText(data, params, false), nil
	}
	return Text{}, ErrUnsupported
}

// confine makes the resolver refuse every name and sets the CPU limit,
// plus the data-size limit where the system enforces one
// (confine_linux.go). The resolver is a second layer only: what keeps the
// child off the network is that its parsers are pure Go and a WebAssembly
// module with no sockets, and nothing in the package links net/http
// (TestExtractImportsNoHTTP).
func confine() {
	refused := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("extract: no network in the extraction child")
	}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: refused}
	// Go ignores SIGXCPU unless asked, and macOS keeps sending it at the
	// hard limit rather than killing, so the child exits on it itself.
	xcpu := make(chan os.Signal, 1)
	signal.Notify(xcpu, syscall.SIGXCPU)
	go func() {
		<-xcpu
		os.Exit(exitCPU)
	}()
	setLimits()
}

// watchdog exits the process once the Go runtime has mapped more than
// childMemory. Pure-Go code allocates only through the runtime, and
// PDFium's linear memory is a Go allocation too, so nothing escapes it.
func watchdog() {
	sample := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
	for {
		metrics.Read(sample)
		if sample[0].Value.Uint64() > childMemory {
			os.Exit(exitMemory)
		}
		time.Sleep(watchdogEvery)
	}
}

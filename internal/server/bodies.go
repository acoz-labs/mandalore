package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Request bodies (docs/changes/330-chain-codes/plan.md, "Large request
// bodies"; 05-mcp-surface.md, "Large uploads"). Every MCP request body is
// read here, after authentication, never by anything before it:
//
//   - the first 64 KiB under a 30 s deadline, with at most 8 requests in
//     flight per device;
//   - more only for a tools/call of attachment_save or chaincode_capture
//     from a client offered them, holding the device's one large-body slot
//     (never waited for) and then the server's one (waited for 10 s), both
//     kept until the response is written;
//   - the rest, up to 11 MiB in all, under a 120 s deadline;
//
// and the SDK then reads that one buffer.
const (
	// maxLargeBody carries 8 MiB of file as base64 (10.67 MiB) and the
	// rest of the request.
	maxLargeBody      = 11 << 20
	prefixDeadline    = 30 * time.Second
	largeDeadline     = 120 * time.Second
	perDeviceInFlight = 8
)

// largeSlotWait is how long a large request waits for the server's slot;
// a variable so tests can shorten it.
var largeSlotWait = 10 * time.Second

// largeTools are the tools whose calls may carry a large body.
var largeTools = map[string]bool{"attachment_save": true, "chaincode_capture": true}

// largeAllowed says whether a client is offered a large-body tool: write
// access, and not the droid, which writes only through its report.
func largeAllowed(c Client) bool { return c.CanWrite() && !c.Droid() }

// bodyGate counts requests in flight per device and holds the large-body
// slots, server-wide.
type bodyGate struct {
	mu       sync.Mutex
	inflight map[string]int
	large    map[string]bool
	global   chan struct{}
	// waited, if set, is called while a large request waits for the
	// server's slot (tests).
	waited func()
}

func newBodyGate() *bodyGate {
	return &bodyGate{inflight: map[string]int{}, large: map[string]bool{}, global: make(chan struct{}, 1)}
}

// enter admits one more request for a device, or reports it has
// perDeviceInFlight already.
func (g *bodyGate) enter(device string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight[device] >= perDeviceInFlight {
		return nil, false
	}
	g.inflight[device]++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.inflight[device]--; g.inflight[device] == 0 {
			delete(g.inflight, device)
		}
	}, true
}

// takeLarge takes the device's large-body slot at once or fails, then the
// server's within largeSlotWait.
func (g *bodyGate) takeLarge(ctx context.Context, device string) (func(), error) {
	g.mu.Lock()
	if g.large[device] {
		g.mu.Unlock()
		return nil, errLargeBusy
	}
	g.large[device] = true
	g.mu.Unlock()
	releaseDevice := func() {
		g.mu.Lock()
		delete(g.large, device)
		g.mu.Unlock()
	}
	if g.waited != nil {
		g.waited()
	}
	wait := time.NewTimer(largeSlotWait)
	defer wait.Stop()
	select {
	case g.global <- struct{}{}:
		return func() { <-g.global; releaseDevice() }, nil
	case <-wait.C:
	case <-ctx.Done():
	}
	releaseDevice()
	return nil, errLargeBusy
}

var errLargeBusy = errors.New("another large upload is in progress")

// largeCall reads, from a body's first bytes, whether it is a single
// JSON-RPC tools/call of a large-body tool. method and params.name must
// both come before the prefix ends; it stops reading once it has both,
// so the large arguments after them are never parsed here.
func largeCall(prefix []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	var method, name string
	done := func() bool { return method != "" && name != "" }
	for dec.More() && !done() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		switch key {
		case "method":
			if dec.Decode(&method) != nil {
				return false
			}
		case "params":
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				return false
			}
			for dec.More() && !done() {
				pkey, err := dec.Token()
				if err != nil {
					return false
				}
				if pkey == "name" {
					if dec.Decode(&name) != nil {
						return false
					}
				} else if !skipValue(dec) {
					return false
				}
			}
			if !done() {
				if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
					return false
				}
			}
		default:
			if !skipValue(dec) {
				return false
			}
		}
	}
	return method == "tools/call" && largeTools[name]
}

func skipValue(dec *json.Decoder) bool {
	var raw json.RawMessage
	return dec.Decode(&raw) == nil
}

// earlyRefusal answers before the body is read in full, closing the
// connection so the server doesn't drain the rest.
func earlyRefusal(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Connection", "close")
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	http.Error(w, message, code)
}

// readBody reads a POST's body under the rules above and replaces it with
// the bytes read. It returns a release for the slots it took, or false
// once it has answered the request itself.
func (s *Server) readBody(c Client, w http.ResponseWriter, r *http.Request) (func(), bool) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(prefixDeadline))
	prefix, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		earlyRefusal(w, http.StatusRequestTimeout, "the request body didn't arrive")
		return nil, false
	}
	body := prefix
	release := func() {}
	if len(prefix) > maxMCPBodyBytes {
		if !largeAllowed(c) || !largeCall(prefix) {
			earlyRefusal(w, http.StatusRequestEntityTooLarge, "a request over 64 KiB must be one tools/call of attachment_save or chaincode_capture, with method and params.name first")
			return nil, false
		}
		if r.ContentLength > maxLargeBody {
			earlyRefusal(w, http.StatusRequestEntityTooLarge, "the request is over 11 MiB")
			return nil, false
		}
		var err error
		if release, err = s.bodies.takeLarge(r.Context(), c.device()); err != nil {
			earlyRefusal(w, http.StatusServiceUnavailable, err.Error())
			return nil, false
		}
		_ = rc.SetReadDeadline(time.Now().Add(largeDeadline))
		var buf bytes.Buffer
		if r.ContentLength > 0 {
			buf.Grow(int(r.ContentLength))
		}
		buf.Write(prefix)
		n, err := io.Copy(&buf, io.LimitReader(r.Body, int64(maxLargeBody-len(prefix)+1)))
		switch {
		case err != nil:
			release()
			earlyRefusal(w, http.StatusRequestTimeout, "the request body didn't arrive in time")
			return nil, false
		case int(n)+len(prefix) > maxLargeBody:
			release()
			earlyRefusal(w, http.StatusRequestEntityTooLarge, "the request is over 11 MiB")
			return nil, false
		}
		body = buf.Bytes()
	}
	// The body is in: a late deadline mustn't cancel the save it carries.
	_ = rc.SetReadDeadline(time.Time{})
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return release, true
}

// closeOnRefusal closes the connection after any refusal (4xx or 5xx), so
// net/http never drains a refused request's body to reuse the connection:
// an unauthenticated client's body is read by no one (acceptance 8), and
// a slow one can't hold the connection while it's drained.
type closeOnRefusal struct {
	http.ResponseWriter
}

func (c *closeOnRefusal) WriteHeader(code int) {
	if code >= 400 {
		c.Header().Set("Connection", "close")
	}
	c.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the server's writer.
func (c *closeOnRefusal) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// Flush passes through for event streams.
func (c *closeOnRefusal) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

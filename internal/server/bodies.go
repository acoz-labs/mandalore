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
	"sync/atomic"
	"time"
)

// Request bodies (docs/changes/330-chain-codes/plan.md, "Large request
// bodies"; 05-mcp-surface.md, "Large uploads"). Every MCP request body is
// read here, after authentication, never by anything before it:
//
//   - the first 64 KiB under a 30 s deadline, with at most 8 bodies being
//     read at once per device;
//   - more only for a tools/call of attachment_save or chaincode_capture
//     from a client offered them, holding the device's one large-body slot
//     (never waited for) and then the server's one (waited for 10 s), both
//     kept until the response is written;
//   - the rest, up to 11 MiB in all and declared by Content-Length, under
//     a deadline of 30 s plus 1 s per 256 KiB;
//
// and the SDK then reads that one buffer.
//
// The owner's page edits (puckEdits) are read under largeDeadline too.
// Each first takes a place, server-wide and never waited for, kept until
// its reply is written (#345, docs/changes/346-edit-reply-bounds/plan.md):
// one of maxLargeEdits slots for a body over 64 KiB, or chunked, and one
// of maxSmallEdits places for any other; a small edit whose reply is over
// 64 KiB takes a large slot as well.
const (
	// maxLargeBody carries 8 MiB of file as base64 (10.67 MiB) and the
	// rest of the request.
	maxLargeBody      = 11 << 20
	perDeviceInFlight = 8
	// maxLargeEdits and maxSmallEdits bound the memory page edits hold at
	// once: a large one's body and reply up to maxEditBytes each, a small
	// one's up to 64 KiB each.
	maxLargeEdits = 4
	maxSmallEdits = 16
)

// prefixDeadline bounds the first 64 KiB of any body; a variable so tests
// can shorten it.
var prefixDeadline = 30 * time.Second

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
	edits    chan struct{} // the large page-edit slots
	small    chan struct{} // the small page-edit places
	// waited, if set, is called while a large request waits for the
	// server's slot (tests).
	waited func()
}

func newBodyGate() *bodyGate {
	return &bodyGate{inflight: map[string]int{}, large: map[string]bool{}, global: make(chan struct{}, 1), edits: make(chan struct{}, maxLargeEdits), small: make(chan struct{}, maxSmallEdits)}
}

// takeEdit takes one of the large page-edit slots, or reports none free.
func (g *bodyGate) takeEdit() (func(), bool) { return takePlace(g.edits) }

// takeSmallEdit takes one of the small page-edit places, or reports none
// free.
func (g *bodyGate) takeSmallEdit() (func(), bool) { return takePlace(g.small) }

func takePlace(places chan struct{}) (func(), bool) {
	select {
	case places <- struct{}{}:
		return func() { <-places }, true
	default:
		return nil, false
	}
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

// prefixFields reads, from a body's first bytes, a single JSON-RPC
// object's method and, for tools/call, its params.name. A key seen twice
// (at the top or in params) anywhere in the prefix makes it fail: parsers
// differ on which copy wins. Where the prefix ends inside a value (the
// large arguments), it stops with what it has; the tool call is then
// pinned to the name read here (signet.call), so a duplicate past the
// prefix can't redirect it. ok is false for a batch, malformed JSON, or a
// prefix that ends before method (and, for tools/call, name).
func prefixFields(prefix []byte) (method, name string, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", "", false
	}
	done := func() bool { return method != "" && (method != "tools/call" || name != "") }
	// cut is where the prefix ended: fine once the fields are in.
	cut := func() (string, string, bool) { return method, name, done() }
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return cut()
		}
		key, isKey := tok.(string)
		if !isKey || seen[key] {
			return "", "", false
		}
		seen[key] = true
		switch key {
		case "method":
			if dec.Decode(&method) != nil {
				return cut()
			}
		case "params":
			if tok, err := dec.Token(); err != nil {
				return cut()
			} else if tok != json.Delim('{') {
				return "", "", false
			}
			pseen := map[string]bool{}
			for dec.More() {
				ptok, err := dec.Token()
				if err != nil {
					return cut()
				}
				pkey, isKey := ptok.(string)
				if !isKey || pseen[pkey] {
					return "", "", false
				}
				pseen[pkey] = true
				if pkey == "name" {
					if dec.Decode(&name) != nil {
						return cut()
					}
				} else if !skipValue(dec) {
					return cut()
				}
			}
			if _, err := dec.Token(); err != nil {
				return cut()
			}
		default:
			if !skipValue(dec) {
				return cut()
			}
		}
	}
	return cut()
}

// largeCall is whether a prefix is a tools/call of a large-body tool.
func largeCall(prefix []byte) (string, bool) {
	method, name, ok := prefixFields(prefix)
	return name, ok && method == "tools/call" && largeTools[name]
}

func skipValue(dec *json.Decoder) bool {
	var raw json.RawMessage
	return dec.Decode(&raw) == nil
}

// largeToolKey carries, in a large request's context, the tool its prefix
// named; the tool call must be that one (signet.call).
type largeToolKey struct{}

// earlyRefusal answers before the body is read in full, closing the
// connection so the server doesn't drain the rest.
func earlyRefusal(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Connection", "close")
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	http.Error(w, message, code)
}

// bodyRead is a POST whose body readBody has read: the request carrying
// it, the release for its slots, and its JSON-RPC method when the prefix
// showed one.
type bodyRead struct {
	request *http.Request
	release func()
	method  string
}

// largeRate is the slowest a large body may arrive, after largeGrace: a
// deadline of largeGrace plus Content-Length at this rate (74 s for
// 11 MiB), so a slow sender gives the server's slot back. A variable so
// tests can shorten the deadline.
var largeRate int64 = 256 << 10

// largeGrace is the large body's deadline before its size is counted.
var largeGrace = 30 * time.Second

// largeDeadline is the read deadline of a body declaring n bytes. The
// owner's page edits (puckEdits) get it too, and their replies it as a
// write deadline.
func largeDeadline(n int64) time.Duration {
	return largeGrace + time.Duration(n)*time.Second/time.Duration(largeRate)
}

// readDeadline sets a request's read deadline d from now, or clears it
// when d is 0. A writer that can't set one would leave the read unbounded:
// it refuses the request instead and returns false.
func readDeadline(w http.ResponseWriter, rc *http.ResponseController, d time.Duration) bool {
	var at time.Time
	if d > 0 {
		at = time.Now().Add(d)
	}
	if err := rc.SetReadDeadline(at); err != nil {
		earlyRefusal(w, http.StatusInternalServerError, "cannot bound this request's read")
		return false
	}
	return true
}

// readBody reads a POST's body under the rules above, or answers the
// request itself and returns false.
func (s *Server) readBody(c Client, w http.ResponseWriter, r *http.Request) (bodyRead, bool) {
	rc := http.NewResponseController(w)
	deadline := func(d time.Duration) bool { return readDeadline(w, rc, d) }
	if !deadline(prefixDeadline) {
		return bodyRead{}, false
	}
	prefix, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		earlyRefusal(w, http.StatusRequestTimeout, "the request body didn't arrive")
		return bodyRead{}, false
	}
	out := bodyRead{request: r, release: func() {}}
	out.method, _, _ = prefixFields(prefix)
	body := prefix
	if len(prefix) > maxMCPBodyBytes {
		name, ok := largeCall(prefix)
		if !largeAllowed(c) || !ok {
			earlyRefusal(w, http.StatusRequestEntityTooLarge, "a request over 64 KiB must be one tools/call of attachment_save or chaincode_capture, with method and params.name first and no key twice")
			return bodyRead{}, false
		}
		// A large body declares its length: the buffer is made once, and
		// the deadline counts its size.
		if r.ContentLength <= maxMCPBodyBytes {
			earlyRefusal(w, http.StatusLengthRequired, "a request over 64 KiB needs Content-Length")
			return bodyRead{}, false
		}
		if r.ContentLength > maxLargeBody {
			earlyRefusal(w, http.StatusRequestEntityTooLarge, "the request is over 11 MiB")
			return bodyRead{}, false
		}
		release, err := s.bodies.takeLarge(r.Context(), c.device())
		if err != nil {
			earlyRefusal(w, http.StatusServiceUnavailable, err.Error())
			return bodyRead{}, false
		}
		if !deadline(largeDeadline(r.ContentLength)) {
			release()
			return bodyRead{}, false
		}
		buf := make([]byte, r.ContentLength)
		copy(buf, prefix)
		if _, err := io.ReadFull(r.Body, buf[len(prefix):]); err != nil {
			release()
			earlyRefusal(w, http.StatusRequestTimeout, "the request body didn't arrive in time")
			return bodyRead{}, false
		}
		body, out.release = buf, release
		out.request = r.WithContext(context.WithValue(r.Context(), largeToolKey{}, name))
	}
	// The body is in: a late deadline mustn't cancel the save it carries.
	if !deadline(0) {
		out.release()
		return bodyRead{}, false
	}
	out.request.Body = io.NopCloser(bytes.NewReader(body))
	out.request.ContentLength = int64(len(body))
	out.request.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return out, true
}

// closeOnRefusal closes the connection after a refusal (4xx or 5xx) of a
// request whose body nobody read to its end, so net/http never drains that
// body to reuse the connection: an unauthenticated client's body is read
// by no one (acceptance 8), a slow one can't hold the connection while
// it's drained, and the rest of a body refused part-read (too large, too
// slow) stays unread (#387). A refusal after the whole body was read, or
// of a request with no body, keeps the connection (#336 review L2).
//
// The refusal's reply is held until the handler returns and then sent
// whole, framed by Content-Length: net/http writes a chunked reply's last
// chunk only after the handler, too late for a connection taken over to
// close it, and a proxy turns that cut-off reply into a 502, so a client
// never saw its 401 (#387).
type closeOnRefusal struct {
	http.ResponseWriter
	body    *readMark
	hasBody bool
	refused bool
	started bool // the reply's header went out
	code    int
	reply   bytes.Buffer
}

// maxRefusalBytes bounds a held refusal's body; the server's own refusals
// are a line or a small JSON envelope. More is dropped, the reply still
// framed.
const maxRefusalBytes = 64 << 10

// refusalWriteDeadline bounds sending a refusal to a peer that doesn't
// read it, and refusalLinger how long its connection stays half-closed
// for the peer to read the reply before it is closed. A variable so tests
// can shorten them.
var (
	refusalWriteDeadline = 10 * time.Second
	refusalLinger        = 500 * time.Millisecond
)

func (c *closeOnRefusal) WriteHeader(code int) {
	if c.refused {
		return
	}
	if code >= 400 && !c.started && c.hasBody && !c.body.ended.Load() {
		c.refused, c.code = true, code
		c.Header().Set("Connection", "close")
		// net/http otherwise reads up to 256 KiB of an unread body after
		// the reply to keep the connection, Connection: close or not;
		// full duplex skips that read.
		_ = http.NewResponseController(c.ResponseWriter).EnableFullDuplex()
		return
	}
	if code >= 200 {
		c.started = true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *closeOnRefusal) Write(p []byte) (int, error) {
	if !c.refused {
		c.started = true
		return c.ResponseWriter.Write(p)
	}
	n := min(len(p), maxRefusalBytes-c.reply.Len())
	c.reply.Write(p[:n])
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// Unwrap lets http.ResponseController reach the server's writer.
func (c *closeOnRefusal) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// finish runs after the handler and sends a held refusal. If the body
// still isn't read to its end, it then takes the connection over and
// closes it: net/http would otherwise close the request body, which reads
// up to 256 KiB of it to keep the connection. It closes as net/http does:
// the write side first, so the peer reads the whole reply rather than a
// reset caused by the unread body, and the connection after
// refusalLinger, with no wait here and nothing read.
func (c *closeOnRefusal) finish() {
	if !c.refused {
		return
	}
	// The handler has returned, so the body can't be read further now.
	closing := !c.body.ended.Load()
	rc := http.NewResponseController(c.ResponseWriter)
	if closing {
		// Before the first write: past net/http's buffers, a write to a
		// peer that doesn't read would otherwise block for good.
		_ = rc.SetWriteDeadline(time.Now().Add(refusalWriteDeadline))
	}
	c.Header().Set("Content-Length", strconv.Itoa(c.reply.Len()))
	c.Header().Del("Transfer-Encoding")
	c.ResponseWriter.WriteHeader(c.code)
	_, _ = c.ResponseWriter.Write(c.reply.Bytes())
	if !closing {
		return
	}
	sent := rc.Flush() == nil
	conn, _, err := rc.Hijack()
	if err != nil {
		return
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); sent && ok && cw.CloseWrite() == nil {
		time.AfterFunc(refusalLinger, func() { _ = conn.Close() })
		return
	}
	_ = conn.Close()
}

// readMark notes whether a request's body was read to its end.
type readMark struct {
	io.ReadCloser
	ended atomic.Bool
}

func (m *readMark) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		m.ended.Store(true)
	}
	return n, err
}

// Flush passes through for event streams.
func (c *closeOnRefusal) Flush() {
	if c.refused {
		return
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

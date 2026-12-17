package server

import (
	"errors"
	"io"
	"net/http"
	"time"
)

// Read bounds for requests no credential admits yet (#337). The server
// sets no whole-request read timeout: it would also cut off the
// authenticated large uploads and the owner's page edits, which set their
// own deadlines (bodies.go, puckEdits), and the long-lived event streams.
// Instead:
//
//   - every request's header gets headerDeadline, server-wide, and an idle
//     connection is closed after idleDeadline (httpServer);
//   - every request without a credential (the OAuth and owner endpoints,
//     the health check, and a page request with no owner session) gets a
//     read deadline of unauthBodyDeadline from its handler's start until
//     its body ends, and a body of at most maxFormBytes
//     (boundUnauthenticated). The deadline also bounds net/http's own read
//     of a body left unread after a reply that isn't a refusal; a refusal's
//     connection is closed with the rest unread (closeOnRefusal).
//
// MCP requests are bounded by bodies.go once authenticated; a refused one
// has its connection closed unread.
var (
	headerDeadline     = 5 * time.Second
	idleDeadline       = 60 * time.Second
	unauthBodyDeadline = 10 * time.Second
)

// maxHeaderBytes bounds a request's header block.
const maxHeaderBytes = 16384

// httpServer is the server Run listens with.
func (s *Server) httpServer() *http.Server { return newHTTPServer(s.Handler()) }

// newHTTPServer bounds one of Run's listeners.
func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: headerDeadline, IdleTimeout: idleDeadline, MaxHeaderBytes: maxHeaderBytes}
}

// boundUnauthenticated gives a request without a credential its read
// deadline and size cap, or refuses it when the connection can't take a
// deadline, and then returns false. The deadline ends when the body does:
// net/http then reads the connection in the background, and a deadline
// passing there would cancel the request's context while the handler
// still works (bodies.go clears its deadline for the same reason). A
// request with no body gets none: there's nothing to read.
func boundUnauthenticated(w http.ResponseWriter, r *http.Request) bool {
	// Zero is no body; a chunked one is -1.
	if r.ContentLength == 0 {
		return true
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(unauthBodyDeadline)); err != nil {
		w.Header().Set("Connection", "close")
		http.Error(w, "cannot bound this request's read", http.StatusInternalServerError)
		return false
	}
	// http.MaxBytesReader marks the connection to close only through
	// net/http's own writer, under any wrapper; closeOnRefusal then also
	// sends the refusal whole and closes the connection, as the body
	// wasn't read to its end.
	base := w
	for {
		u, ok := base.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		base = u.Unwrap()
	}
	r.Body = &deadlineBody{ReadCloser: http.MaxBytesReader(base, r.Body, maxFormBytes), rc: rc}
	return true
}

// deadlineBody clears the read deadline once its body is in.
type deadlineBody struct {
	io.ReadCloser
	rc  *http.ResponseController
	end bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && !b.end {
		b.end = true
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

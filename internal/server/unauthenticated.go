package server

import (
	"net/http"
	"time"
)

// Read bounds for requests no credential admits yet (#337). The server
// sets no whole-request read timeout: it would also cut off the
// authenticated large uploads, which set their own deadlines (bodies.go),
// and the long-lived event streams. Instead:
//
//   - every request's header gets headerDeadline, server-wide, and an idle
//     connection is closed after idleDeadline (httpServer);
//   - every request without a credential (the OAuth and owner endpoints,
//     the health check, and a page request with no owner session) gets a
//     read deadline of unauthBodyDeadline from its handler's start and a
//     body of at most maxFormBytes (boundUnauthenticated). The deadline
//     also bounds net/http's own read of an unread body after the reply.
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
func (s *Server) httpServer() *http.Server {
	return &http.Server{Handler: s.Handler(), ReadHeaderTimeout: headerDeadline, IdleTimeout: idleDeadline, MaxHeaderBytes: maxHeaderBytes}
}

// boundUnauthenticated gives a request without a credential its read
// deadline and size cap, or refuses it when the connection can't take a
// deadline, and then returns false.
func boundUnauthenticated(w http.ResponseWriter, r *http.Request) bool {
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(unauthBodyDeadline)); err != nil {
		w.Header().Set("Connection", "close")
		http.Error(w, "cannot bound this request's read", http.StatusInternalServerError)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	return true
}

package holotable

import "sync"

// Stream limits: at most MaxStreamsPerSession open event streams per owner
// session and MaxStreams per server; a new one past either closes the
// oldest it competes with.
const (
	MaxStreamsPerSession = 8
	MaxStreams           = 64
)

// Hub wakes every open page's event stream after a write. A woken stream
// reads what changed on its own puck, so a write needs to say nothing
// about what it changed and no stream can miss one.
type Hub struct {
	mu     sync.Mutex
	subs   []*Stream // oldest first
	closed bool      // the server is shutting down
}

// Stream is one open event stream's subscription.
type Stream struct {
	// Wake is signalled after a write; it holds at most one signal.
	Wake chan struct{}
	// Done is closed when the hub closes the stream to make room.
	Done    chan struct{}
	session string
	closed  bool
}

// Subscribe opens a stream for a session, closing the session's oldest
// stream past MaxStreamsPerSession and the server's oldest past MaxStreams.
func (h *Hub) Subscribe(session string) *Stream {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.subs {
		if s.session == session {
			n++
		}
	}
	if n >= MaxStreamsPerSession {
		for _, s := range h.subs {
			if s.session == session {
				h.closeLocked(s)
				break
			}
		}
	}
	if len(h.subs) >= MaxStreams {
		h.closeLocked(h.subs[0])
	}
	s := &Stream{Wake: make(chan struct{}, 1), Done: make(chan struct{}), session: session}
	if h.closed {
		s.closed = true
		close(s.Done)
		return s
	}
	h.subs = append(h.subs, s)
	return s
}

// Unsubscribe ends a stream.
func (h *Hub) Unsubscribe(s *Stream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closeLocked(s)
}

func (h *Hub) closeLocked(s *Stream) {
	for i, x := range h.subs {
		if x == s {
			h.subs = append(h.subs[:i], h.subs[i+1:]...)
			break
		}
	}
	if !s.closed {
		s.closed = true
		close(s.Done)
	}
}

// CloseAll ends every stream, and any opened later, so a shutdown doesn't
// wait on pages left open.
func (h *Hub) CloseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for len(h.subs) > 0 {
		h.closeLocked(h.subs[0])
	}
}

// Notify wakes every stream.
func (h *Hub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.subs {
		select {
		case s.Wake <- struct{}{}:
		default:
		}
	}
}

// Open is how many streams are open.
func (h *Hub) Open() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

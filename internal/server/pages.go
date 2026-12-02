package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"html/template"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/holotable"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The owner's puck pages (docs/design/3.0/07-pucks-and-holotable.md; the
// plan's PR 4): /p/<puck> and its events and edits, /b/<sha256> for
// stored files, /h/<digest>/<file> for the page's assets. Every path is
// matched exactly and needs the owner's passkey session; only a page path
// answers an unsigned request with the sign-in page.
var (
	puckRoute  = regexp.MustCompile(`^/p/(puck-[0-9a-hjkmnp-tv-z]{26})(/events|/edits|/render\.svg|/render\.png)?$`)
	blobRoute  = regexp.MustCompile(`^/b/([0-9a-f]{64})$`)
	chainRoute = regexp.MustCompile(`^/c/(chc-[0-9a-hjkmnp-tv-z]{26})$`)
	assetRoute = regexp.MustCompile(`^/h/([0-9a-f]{16})/([A-Za-z0-9_-][A-Za-z0-9._-]*(?:/[A-Za-z0-9_-][A-Za-z0-9._-]*)*)$`)
)

// pagePath reports whether a path belongs to the pages.
func pagePath(p string) bool {
	return strings.HasPrefix(p, "/p/") || strings.HasPrefix(p, "/b/") || strings.HasPrefix(p, "/h/") || strings.HasPrefix(p, "/c/")
}

// Limits on the edit endpoint and the event stream.
const (
	maxEditBytes = 12 << 20 // up to two 5 MiB images as base64, with elements
	maxEditOps   = 50
)

// heartbeat is how often an idle event stream sends a comment, so proxies
// keep it open; a variable so tests can shorten it.
var heartbeat = 25 * time.Second

// pagePolicy is a puck page's content security policy (the plan's
// "Script in the owner's signed-in origin", layer 2).
func pagePolicy(nonce string) string {
	return "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'self' 'nonce-" + nonce + "'; font-src 'self'; img-src 'self' data: blob:; " +
		"connect-src 'self'; frame-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
}

// Hooks the opt-in browser test replaces, from _test.go only, to show each
// layer alone (the plan's layer-failure runs): pageHTML is an html block's
// HTML as served, pagePolicyFor a page's policy ("" sends none).
var (
	pageHTML = func(g *signet, stored string) string {
		res, err := g.sanitizer.Sanitize(stored)
		if err != nil {
			return ""
		}
		return holotable.LabelLinks(res.HTML)
	}
	pagePolicyFor = pagePolicy
)

// filePolicy is a stored file's or an asset's: nothing runs, even opened
// directly.
const filePolicy = "default-src 'none'; sandbox"

func (s *Server) servePages(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Content-Type-Options", "nosniff")
	if s.oauth == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	session := s.oauth.session(r)
	if session == nil && !boundUnauthenticated(w, r) {
		return
	}
	if m := puckRoute.FindStringSubmatch(r.URL.Path); m != nil {
		switch m[2] {
		case "":
			s.puckPage(w, r, session, m[1])
		case "/events":
			s.puckEvents(w, r, session, m[1])
		case "/edits":
			s.puckEdits(w, r, session, m[1])
		case "/render.svg":
			s.puckRenderPage(w, r, session, m[1], "svg")
		case "/render.png":
			s.puckRenderPage(w, r, session, m[1], "png")
		}
		return
	}
	if m := chainRoute.FindStringSubmatch(r.URL.Path); m != nil {
		s.chaincodePage(w, r, session, m[1])
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if m := blobRoute.FindStringSubmatch(r.URL.Path); m != nil {
		s.blob(w, r, m[1])
		return
	}
	if m := assetRoute.FindStringSubmatch(r.URL.Path); m != nil && m[1] == s.assets.Digest {
		if a, ok := s.assets.Files[m[2]]; ok {
			h.Set("Content-Type", a.ContentType)
			h.Set("Content-Security-Policy", filePolicy)
			h.Set("Cross-Origin-Resource-Policy", "same-origin")
			h.Set("Cache-Control", "private, max-age=31536000, immutable, no-transform")
			_, _ = w.Write(a.Data)
			return
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}

// errDuplicatePuck is a puck ID found in more than one served signet.
var errDuplicatePuck = errors.New("duplicate puck")

// findPuck finds the signet that holds a puck. Puck IDs are random, so
// the page link has one form whatever the number of signets; an ID found
// in two (an imported copy served beside its original) is refused, never
// guessed, and a health line names both.
func (s *Server) findPuck(id string) (*signet, error) { return s.findItem(id, "puck") }

// findItem finds the one signet that holds an item of a type, as findPuck.
func (s *Server) findItem(id, kind string) (*signet, error) {
	var found []*signet
	for _, g := range s.signets {
		types, err := g.memory.ItemTypes(id)
		if err != nil {
			return nil, err
		}
		for _, t := range types {
			if t == kind {
				found = append(found, g)
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	if s.upkeep != nil {
		_ = s.upkeep.SetHealth(context.Background(), "server", kind+" links", serverdb.HealthWarn,
			fmt.Sprintf("a %s ID is in signets %s and %s, as when an imported copy is served beside its original; its page link is refused", kind, found[0].config.Slug, found[1].config.Slug),
			time.Now().UnixNano())
	}
	return nil, errDuplicatePuck
}

// puckPage serves a puck's page, or the sign-in page at the same URL to an
// unsigned request, which looks the same whether or not the puck exists.
func (s *Server) puckPage(w http.ResponseWriter, r *http.Request, session *ownerSession, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		s.oauth.page(w, http.StatusOK, loginPage{})
		return
	}
	g, err := s.findPuck(id)
	switch {
	case errors.Is(err, errDuplicatePuck):
		http.Error(w, "this puck ID is in more than one signet this server serves; its page can't be chosen", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case g == nil:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	c, err := g.memory.PuckChangesSince(id, 0)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	p := holotable.Page{Nonce: secret(), CSRF: session.csrf, AssetBase: s.assets.Base(), PuckID: id, Title: c.Title, Archived: c.Archived, Seq: c.Seq}
	for _, b := range c.Blocks {
		p.Blocks = append(p.Blocks, g.pageBlock(c.Scope, b))
	}
	var body bytes.Buffer
	if err := holotable.Render(&body, p); err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	if policy := pagePolicyFor(p.Nonce); policy != "" {
		h.Set("Content-Security-Policy", policy)
	}
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	_, _ = w.Write(body.Bytes())
}

// pageBlock is a block as the page shows it: an html block's HTML
// sanitized again (stored HTML is cut to the current allowlist) with its
// external links' hosts labelled; a record or todos block's live view.
func (g *signet) pageBlock(scope memory.Scope, b memory.Block) holotable.Block {
	out := holotable.Block{ID: b.BlockID, Type: b.Type, Version: b.VersionID, Position: b.Position}
	switch b.Type {
	case "html":
		if b.HTML != nil {
			out.HTML = template.HTML(holotable.CiteLinks(pageHTML(g, *b.HTML), g.cited(b.VersionID)))
		}
	case "record":
		if b.RecordID != nil {
			if v, err := g.memory.RecordView(*b.RecordID); err == nil {
				out.Record = &v
			}
		}
	case "todos":
		if t, err := g.memory.OpenTodos(scope); err == nil {
			out.Todos = t
		}
	case "board":
		if els, err := g.memory.BoardElements(b.BlockID, 0, false); err == nil {
			out.Elements = len(els)
		}
	}
	return out
}

// blockEvent is a sequenced block change as an event stream sends it.
type blockEvent struct {
	BlockID   string `json:"block_id"`
	Type      string `json:"type"`
	VersionID string `json:"version_id"`
	Position  string `json:"position"`
	Removed   bool   `json:"removed,omitempty"`
	HTML      string `json:"html,omitempty"`
}

// puckEvents streams a puck's changes. Sequenced events (block and title
// changes) carry the puck's sequence number and resume from Last-Event-ID
// (or ?since= on a first connect) with nothing missed or repeated. On
// every connect and reconnect, and whenever a write changes one, the
// stream sends each live block's full state (record and todos), which a
// page can apply twice safely, so a revision or a tick while it was away
// is never missed (plan review round 2).
func (s *Server) puckEvents(w http.ResponseWriter, r *http.Request, session *ownerSession, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	g, err := s.findPuck(id)
	if err != nil || g == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	since := int64(0)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("since"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	}
	if since < 0 {
		since = 0
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	sub := s.pages.Subscribe(session.csrf)
	defer s.pages.Unsubscribe(sub)
	ctx := r.Context()
	expiry := time.NewTimer(time.Until(session.expires))
	defer expiry.Stop()
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	live := map[string]string{} // block → the state last sent
	send := func(event, idField string, data any) bool {
		raw, err := json.Marshal(data)
		if err != nil {
			return false
		}
		if event == "elements" && pageEventHeld != nil {
			pageEventHeld()
		}
		var b strings.Builder
		if idField != "" {
			b.WriteString("id: " + idField + "\n")
		}
		b.WriteString("event: " + event + "\ndata: ")
		b.Write(raw)
		b.WriteString("\n\n")
		if _, err := io.WriteString(w, b.String()); err != nil {
			return false
		}
		return true
	}
	update := func(first bool) bool {
		// One read: the changes and the live blocks come from one snapshot,
		// so a block's live state never goes out before the block does.
		// A connect gets each board's whole scene; later updates, the
		// elements set after the stream's sequence number.
		elementsSince := since
		if first {
			elementsSince = 0
		}
		snap, err := g.memory.Snapshot(id, elementsSince)
		if err != nil {
			return false
		}
		c := snap.PuckChanges
		if first && since > c.Seq {
			since = c.Seq // a resume point from the future resumes now
		}
		// A stream that names no sequence number starts from the current
		// one; one that does gets every change after it: blocks, then
		// boards' elements, then the puck's own state, the last carrying
		// the new sequence number.
		sequenced := since > 0 && c.Seq > since
		if sequenced {
			for _, b := range c.Blocks {
				if b.Seq <= since {
					continue
				}
				ev := blockEvent{BlockID: b.BlockID, Type: b.Type, VersionID: b.VersionID, Position: b.Position, Removed: b.Removed}
				if b.Type == "html" && !b.Removed {
					ev.HTML = string(g.pageBlock(c.Scope, b).HTML)
				}
				if !send("block", "", ev) {
					return false
				}
			}
		}
		for _, b := range c.Blocks {
			els, ok := snap.Elements[b.BlockID]
			if !ok || !first && len(els) == 0 {
				continue
			}
			raws := make([]json.RawMessage, len(els))
			for i, e := range els {
				raws[i] = e.Element()
			}
			files := map[string]string{}
			for f, hash := range snap.Files[b.BlockID] {
				files[f] = "/b/" + hash
			}
			event := "elements"
			if first {
				event = "scene"
			}
			if !send(event, "", map[string]any{"block_id": b.BlockID, "elements": raws, "files": files}) {
				return false
			}
		}
		if sequenced {
			if !send("puck", strconv.FormatInt(c.Seq, 10), map[string]any{"title": c.Title, "archived": c.Archived}) {
				return false
			}
		}
		since = max(since, c.Seq)
		// Live blocks: every one on a connect, then whichever changed.
		for _, b := range c.Blocks {
			if b.Removed {
				continue
			}
			var event string
			var data any
			switch b.Type {
			case "record":
				event, data = "record", map[string]any{"block_id": b.BlockID, "view": g.pageBlock(c.Scope, b).Record}
			case "todos":
				event, data = "todos", map[string]any{"block_id": b.BlockID, "todos": g.pageBlock(c.Scope, b).Todos}
			default:
				continue
			}
			raw, _ := json.Marshal(data)
			if !first && live[b.BlockID] == string(raw) {
				continue
			}
			live[b.BlockID] = string(raw)
			if !send(event, "", data) {
				return false
			}
		}
		flusher.Flush()
		return true
	}
	if !update(true) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Done:
			return
		case <-expiry.C:
			return
		case <-beat.C:
			if s.oauth.session(r) == nil {
				return // revoked
			}
			// A write by another process (an admin command) wakes no
			// stream; the heartbeat reads the puck again, so it shows
			// within one beat.
			if !update(false) {
				return
			}
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-sub.Wake:
			if s.oauth.session(r) == nil {
				return
			}
			if !update(false) {
				return
			}
		}
	}
}

// editRequest is the page's edits: to-do ticks and html block text.
type editRequest struct {
	EditID string   `json:"edit_id"`
	Ops    []editOp `json:"ops"`
}

type editOp struct {
	Op          string `json:"op"` // tick, html or elements
	BlockID     string `json:"block_id"`
	TodoID      string `json:"todo_id,omitempty"`
	BaseVersion string `json:"base_version"`
	HTML        string `json:"html,omitempty"`
	// elements: the page's changed board elements with Excalidraw's own
	// versions, and new images by fileId as data URLs.
	Elements []json.RawMessage `json:"elements,omitempty"`
	Files    map[string]string `json:"files,omitempty"`
}

// puckEdits takes the page's edits, written as the owner with via = 'page'.
// JSON only, with the session's CSRF token in a header and an Origin that
// is the server's own.
func (s *Server) puckEdits(w http.ResponseWriter, r *http.Request, session *ownerSession, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Origin") != s.config.origin() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(session.csrf)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	// The body must arrive within a deadline counting its declared size,
	// as a large MCP body does (bodies.go); a chunked one, which the page
	// doesn't send but a proxy might, counts as the most an edit may be.
	// The deadline ends once the body is in, so it can't cancel the write.
	size := r.ContentLength
	if size > maxEditBytes {
		earlyRefusal(w, http.StatusRequestEntityTooLarge, "the edit is over 12 MiB")
		return
	}
	if size < 0 {
		size = maxEditBytes
	}
	// Every edit takes a place before its body is read, and keeps it until
	// its reply is written (#345): one of the few large slots for a large
	// body, one of the small places for any other.
	large := size > maxMCPBodyBytes
	take := s.bodies.takeSmallEdit
	if large {
		take = s.bodies.takeEdit
	}
	release, ok := take()
	if !ok {
		earlyRefusal(w, http.StatusServiceUnavailable, "too many edits are in progress")
		return
	}
	defer release()
	rc := http.NewResponseController(w)
	if !readDeadline(w, rc, largeDeadline(size)) {
		return
	}
	// Read as it arrives, not into a buffer of the declared size: a body
	// that never comes costs nothing.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEditBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		// End the read now: net/http would otherwise drain the rest of a
		// chunked body, until its deadline, before the reply goes out.
		_ = rc.SetReadDeadline(time.Now())
		earlyRefusal(w, http.StatusRequestEntityTooLarge, "the edit is over 12 MiB")
		return
	}
	if err != nil {
		earlyRefusal(w, http.StatusRequestTimeout, "the edit didn't arrive in time")
		return
	}
	if !readDeadline(w, rc, 0) {
		return
	}
	var in editRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || len(in.EditID) < 16 || len(in.EditID) > 128 || len(in.Ops) == 0 || len(in.Ops) > maxEditOps {
		http.Error(w, "invalid edit", http.StatusBadRequest)
		return
	}
	g, err := s.findPuck(id)
	if err != nil || g == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	reply, releaseReply := s.applyEdits(g, session, id, in, large)
	defer releaseReply()
	if editReplyHeld != nil {
		editReplyHeld()
	}
	writeEditReply(w, rc, reply)
}

// editReplyHeld, if set, runs after an edit is applied and the signet's
// lock released, before its reply is written: tests hold the reply there
// so the edit's own event reaches the page first. Nil in production.
var editReplyHeld func()

// pageEventHeld, if set, runs before a page's event stream sends changed
// board elements: the browser test holds them there so the page sends an
// edit without knowing a newer stored copy. Nil in production.
var pageEventHeld func()

// The most an edit's reply may be, stale copies and omitted IDs together:
// smallReplyCap for an edit without a large slot, largeReplyCap with one.
// Variables so tests can lower them.
var (
	smallReplyCap = maxMCPBodyBytes
	largeReplyCap = maxEditBytes
)

// staleEntry is an element the page sent that lost to the stored one, in
// op order: its stored copy (raw, once written) and that copy's size.
type staleEntry struct {
	block, id string
	size      int
	raw       json.RawMessage
}

// replyEmpty is the size of {"stale":{},"omitted":{}} and its newline.
const replyEmpty = 26

func quotedLen(s string) int {
	q, _ := json.Marshal(s)
	return len(q)
}

// replyFit is how many of losers, in op order, come back whole under
// stale (the rest by ID only, under omitted), and the reply's size: an
// upper bound on its encoding, at most limit unless the first is forced
// in. The first comes back whole if it fits, or always when force is set.
// An element is at most 48 KiB, under every cap, so each round the page
// sends lands at least one loser.
func replyFit(losers []staleEntry, limit int, force bool) (whole, size int) {
	size = replyEmpty
	blocks := map[string]bool{}
	for _, l := range losers {
		if !blocks[l.block] {
			// The block's key, its brackets, colon and comma, in each map.
			blocks[l.block] = true
			size += 2 * (quotedLen(l.block) + 4)
		}
		size += quotedLen(l.id) + 1
	}
	for _, l := range losers {
		next := size - quotedLen(l.id) - 1 + l.size + 1
		if next > limit && !(whole == 0 && force) {
			break
		}
		size, whole = next, whole+1
	}
	return whole, size
}

// staleReply encodes a 200: the first whole losers' stored copies under
// stale, the rest's IDs under omitted, by block.
func staleReply(losers []staleEntry, whole int) []byte {
	var b bytes.Buffer
	section := func(key string, from, to int, item func(staleEntry)) {
		b.WriteString(`"` + key + `":{`)
		for i := from; i < to; i++ {
			l := losers[i]
			if i == from || losers[i-1].block != l.block {
				if i > from {
					b.WriteString("],")
				}
				q, _ := json.Marshal(l.block)
				b.Write(q)
				b.WriteString(":[")
			} else {
				b.WriteByte(',')
			}
			item(l)
		}
		if to > from {
			b.WriteByte(']')
		}
		b.WriteByte('}')
	}
	b.WriteByte('{')
	section("stale", 0, whole, func(l staleEntry) { b.Write(l.raw) })
	if whole < len(losers) {
		b.WriteByte(',')
		section("omitted", whole, len(losers), func(l staleEntry) {
			q, _ := json.Marshal(l.id)
			b.Write(q)
		})
	}
	b.WriteString("}\n")
	return b.Bytes()
}

// editReply is an edit's answer: made while the signet's lock is held and
// written after it's released (#346), so a client that stops reading
// can't hold the lock. body is the 200's JSON; text an error's message.
type editReply struct {
	code  int
	text  string
	body  []byte
	retry bool // a 503 the page should retry: sends Retry-After
}

func editError(code int, text string) editReply { return editReply{code: code, text: text} }

// writeEditReply writes an edit's answer under a write deadline counting
// its size, as the body's read deadline does, so a client that stops
// reading gives the edit's slot back.
func writeEditReply(w http.ResponseWriter, rc *http.ResponseController, r editReply) {
	if r.code == http.StatusNoContent {
		w.WriteHeader(r.code)
		return
	}
	body := r.body
	if body == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		body = []byte(r.text + "\n")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if r.retry {
		w.Header().Set("Retry-After", "10")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	// The read deadline was set through the same writer, so this one can
	// be too.
	_ = rc.SetWriteDeadline(time.Now().Add(largeDeadline(int64(len(body)))))
	w.WriteHeader(r.code)
	_, _ = w.Write(body)
	// Flushed under the deadline; cleared only once the reply is out, so
	// the connection's next request doesn't inherit it.
	if rc.Flush() == nil {
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

// applyEdits checks and writes an edit under the signet's lock and
// returns its answer, unwritten, and the release of any large slot it took
// for that answer (large says whether the edit holds one already).
func (s *Server) applyEdits(g *signet, session *ownerSession, id string, in editRequest, large bool) (editReply, func()) {
	release := func() {}
	// A panic gives back a large slot taken for the answer.
	defer func() {
		if p := recover(); p != nil {
			release()
			panic(p)
		}
	}()
	reply := s.applyEditsLocked(g, session, id, in, large, &release)
	return reply, release
}

func (s *Server) applyEditsLocked(g *signet, session *ownerSession, id string, in editRequest, large bool, release *func()) editReply {
	// The signet's writes queue on its mutex, as agents' tool calls do
	// (dispatch), rather than race for the store's try-lock.
	g.mu.Lock()
	defer g.mu.Unlock()
	// takeLarge takes a large slot for a large answer, if one is free.
	takeLarge := func() bool {
		if large {
			return true
		}
		r, ok := s.bodies.takeEdit()
		if ok {
			large, *release = true, r
		}
		return ok
	}
	m, err := g.pageAuthor()
	if err != nil {
		return editError(http.StatusServiceUnavailable, "unavailable")
	}
	c, err := g.memory.PuckChangesSince(id, 0)
	if err != nil {
		return editError(http.StatusServiceUnavailable, "unavailable")
	}
	block := func(bid string) *memory.Block {
		for i := range c.Blocks {
			if c.Blocks[i].BlockID == bid {
				return &c.Blocks[i]
			}
		}
		return nil
	}
	// Every op is checked before any is written. A stale version found
	// while writing stops the batch there; the ops written before it stay
	// (each tick is its own write).
	var html []memory.BlockWrite
	var ticks []editOp
	type boardEdit struct {
		block    string
		elements []memory.BoardElement
		files    []memory.BoardFile
	}
	var boards []boardEdit
	boardOps := map[string]bool{}
	for i, op := range in.Ops {
		b := block(op.BlockID)
		switch {
		case op.Op == "tick" && b != nil && b.Type == "todos":
			if op.TodoID == "" || op.BaseVersion == "" {
				return editError(http.StatusBadRequest, fmt.Sprintf("ops[%d]: a tick needs todo_id and base_version", i))
			}
			ticks = append(ticks, op)
		case op.Op == "html" && b != nil && b.Type == "html":
			res, err := g.sanitizer.Sanitize(op.HTML)
			if err != nil {
				return editError(http.StatusUnprocessableEntity, fmt.Sprintf("ops[%d]: %v", i, err))
			}
			if err := readable(res.HTML); err != nil {
				return editError(http.StatusRequestEntityTooLarge, fmt.Sprintf("ops[%d]: %v", i, err))
			}
			text := res.HTML
			var removed []memory.Removal
			for _, r := range res.Removed {
				removed = append(removed, memory.Removal{What: r.What, Count: r.Count})
			}
			raw := op.HTML
			html = append(html, memory.BlockWrite{BlockID: op.BlockID, BaseVersion: op.BaseVersion, HTML: &text, RawHTML: &raw, Sanitized: removed})
		case op.Op == "elements" && b != nil && b.Type == "board":
			// One op per board: losers would otherwise come back once per
			// op. The page never sends two.
			if boardOps[op.BlockID] {
				return editError(http.StatusBadRequest, fmt.Sprintf("ops[%d]: block listed twice", i))
			}
			boardOps[op.BlockID] = true
			elements, files, status, msg := s.pageBoard(g, op)
			if status != 0 {
				return editError(status, fmt.Sprintf("ops[%d]: %s", i, msg))
			}
			boards = append(boards, boardEdit{op.BlockID, elements, files})
		default:
			return editError(http.StatusBadRequest, fmt.Sprintf("ops[%d]: not an edit this page can make", i))
		}
	}
	// Before anything is written: the answer's size, from the losers the
	// writes would find. One over the small cap needs a large slot; none
	// free is 503 with nothing written, so the page's retry can't meet a
	// tick it already made.
	var expected []staleEntry
	for _, be := range boards {
		losers, err := g.memory.BoardLosers(be.block, be.elements)
		if err != nil {
			return editFailure(err)
		}
		for _, l := range losers {
			expected = append(expected, staleEntry{block: be.block, id: l.ID, size: l.Bytes})
		}
	}
	if _, size := replyFit(expected, largeReplyCap, false); size > smallReplyCap && !takeLarge() {
		return editReply{code: http.StatusServiceUnavailable, text: "too many edits with large answers are in progress", retry: true}
	}
	for _, op := range ticks {
		if _, err := m.TickTodo(c.Scope, op.TodoID, op.BaseVersion); err != nil {
			g.wrote()
			return editFailure(err)
		}
	}
	if len(html) > 0 {
		key := signetdb.RequestKey("page", session.csrf, in.EditID)
		if _, err := m.SavePuckIdempotent(key, memory.PuckWrite{PuckID: id, Blocks: html}); err != nil {
			g.wrote()
			return editFailure(err)
		}
	}
	// Board edits merge by Excalidraw's version rule, so a batch sent
	// twice changes nothing the second time.
	// Elements the page sent that lost (the stored one won) come back in
	// the response with their stored form, for the page to adopt: nothing
	// changed on the server, so no event carries them.
	var losers []staleEntry
	for _, be := range boards {
		r, err := m.ApplyBoardEdits(id, be.block, be.elements, be.files)
		if err != nil {
			g.wrote()
			return editFailure(err)
		}
		for i, raw := range r.Current {
			losers = append(losers, staleEntry{block: be.block, id: r.Stale[i], size: len(raw), raw: raw})
		}
	}
	g.wrote()
	if len(losers) == 0 {
		return editReply{code: http.StatusNoContent}
	}
	// Within the cap the edit's slots allow. Another writer (the CLI) may
	// have changed a board since the check: a small edit whose first loser
	// then doesn't fit takes a large slot if one is free, and is otherwise
	// written anyway, at most one element (48 KiB) and the omitted IDs over
	// the small cap.
	limit := smallReplyCap
	if large {
		limit = largeReplyCap
	}
	whole, _ := replyFit(losers, limit, false)
	if whole == 0 && !large && takeLarge() {
		limit = largeReplyCap
		whole, _ = replyFit(losers, limit, false)
	}
	if whole == 0 {
		whole, _ = replyFit(losers, limit, true)
	}
	return editReply{code: http.StatusOK, body: staleReply(losers, whole)}
}

// pageBoard checks the page's board elements and images. Images arrive as
// data URLs of a raster type.
func (s *Server) pageBoard(g *signet, op editOp) ([]memory.BoardElement, []memory.BoardFile, int, string) {
	var elements []memory.BoardElement
	for j, raw := range op.Elements {
		e, err := board.Check(raw, g.sanitizer)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, board.ErrTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			return nil, nil, status, fmt.Sprintf("elements[%d] (%s): %v", j, elementID(raw), err)
		}
		elements = append(elements, memory.BoardElement{ID: e.ID, Version: e.Version, Nonce: e.Nonce, IsDeleted: e.IsDeleted, FileID: e.FileID, JSON: string(e.JSON), Normalized: e.Normalized})
	}
	ids := make([]string, 0, len(op.Files))
	for id := range op.Files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var files []memory.BoardFile
	for _, id := range ids {
		_, payload, ok := strings.Cut(op.Files[id], ";base64,")
		data, err := base64.StdEncoding.DecodeString(payload)
		if !ok || err != nil || !fileIDPattern.MatchString(id) || !strings.HasPrefix(op.Files[id], "data:image/") {
			return nil, nil, http.StatusBadRequest, "files: each is a fileId and a base64 image data URL"
		}
		if _, err := board.CheckFile(data); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, board.ErrTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			return nil, nil, status, "files: " + err.Error()
		}
		files = append(files, memory.BoardFile{FileID: id, Data: data})
	}
	return elements, files, 0, ""
}

func editFailure(err error) editReply {
	switch {
	case errors.Is(err, memory.ErrLimitExceeded):
		return editError(http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, memory.ErrItemStale):
		return editError(http.StatusConflict, "changed since it was read")
	case errors.Is(err, memory.ErrInvalidInput), errors.Is(err, memory.ErrRequestMismatch):
		return editError(http.StatusBadRequest, err.Error())
	case errors.Is(err, memory.ErrWriterBusy):
		return editError(http.StatusServiceUnavailable, "busy; retry")
	default:
		return editError(http.StatusInternalServerError, "not saved")
	}
}

// pageAuthor is the owner writing from a page: the server's own device,
// the owner's name, via 'page'.
func (g *signet) pageAuthor() (*memory.Service, error) {
	return g.memory.As(memory.Authorship{DeviceID: g.device, Actor: g.owner, Harness: "mandalore-page", Via: signetdb.ViaPage})
}

// blob serves a stored file by its hash from whichever signet holds it
// (they are the same bytes). PNG, JPEG, WebP and GIF, judged by their own
// bytes, are shown inline; anything else, SVG included, is a download.
func (s *Server) blob(w http.ResponseWriter, r *http.Request, hash string) {
	var data []byte
	removed := false
	for _, g := range s.signets {
		b, err := g.memory.Blob(hash)
		if err == nil {
			data = b
			break
		}
		removed = removed || errors.Is(err, signetdb.ErrSnapshotRemoved)
	}
	if data == nil && removed {
		// A removed chain code's snapshot, until the sweep deletes it.
		http.Error(w, "this snapshot was removed", http.StatusGone)
		return
	}
	if data == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", filePolicy)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if t := imageType(data); t != "" {
		h.Set("Content-Type", t)
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", `attachment; filename="`+hash[:16]+`"`)
	}
	_, _ = w.Write(data)
}

// imageType is a raster image's type from its magic bytes, or "".
func imageType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// elementID is a refused element's id, for the page to hold it aside;
// only an id of the element pattern's characters is echoed.
func elementID(raw json.RawMessage) string {
	var e struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &e) != nil || !fileIDPattern.MatchString(e.ID) {
		return ""
	}
	return e.ID
}

// cited maps each chain code a block version cites to its first citation
// of it, for the page's cite links; nil if none or unreadable (the cites
// then show unlinked, as before chain codes).
func (g *signet) cited(versionID string) map[string]string {
	cs, err := g.memory.BlockCitations(versionID)
	if err != nil || len(cs) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, c := range cs {
		if _, ok := out[c.ChaincodeID]; !ok {
			out[c.ChaincodeID] = c.CitationID
		}
	}
	return out
}

// chaincodePage serves /c/<chaincode-id>: the chain code's metadata,
// captures and text as escaped text, with the range of ?cit=<citation-id>
// marked when that citation is of this chain code, and its snapshot's
// download link. Owner session required; no script runs on it.
func (s *Server) chaincodePage(w http.ResponseWriter, r *http.Request, session *ownerSession, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		s.oauth.page(w, http.StatusOK, loginPage{})
		return
	}
	g, err := s.findItem(id, "chaincode")
	switch {
	case errors.Is(err, errDuplicatePuck):
		http.Error(w, "this chain code ID is in more than one signet this server serves; its page can't be chosen", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case g == nil:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v, err := g.memory.GetChaincode(id, 50, 0, memory.MaxChaincodeTextBytes)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	p := holotable.ChaincodePage{AssetBase: s.assets.Base(), ChaincodeID: id, Title: v.Title, Kind: v.Kind, Origin: v.Origin,
		Removed: v.Removed, CaptureCount: v.CaptureCount, TextSource: v.TextSource}
	if v.OriginURL != nil {
		p.OriginURL = *v.OriginURL
	}
	if v.SHA256 != nil && !v.Removed {
		p.Download = "/b/" + *v.SHA256
	}
	for _, c := range v.Captures {
		line := holotable.ChaincodeCapture{At: c.At, Claimed: c.Claimed}
		if c.URL != nil {
			line.URL = *c.URL
		}
		if c.Status != nil {
			line.Status = *c.Status
		}
		p.Claimed = p.Claimed || (c.Claimed && line.URL == p.OriginURL)
		p.Captures = append(p.Captures, line)
	}
	if v.Text != nil {
		p.HasText, p.After = true, *v.Text
		if cit := r.URL.Query().Get("cit"); cit != "" && len(cit) <= 64 {
			if c, err := g.memory.CitationByID(cit); err == nil && c.ChaincodeID == id && c.Locator.Start != nil {
				runes := []rune(*v.Text)
				if start, end := *c.Locator.Start, *c.Locator.End; start >= 0 && start < end && end <= len(runes) {
					p.Before, p.Marked, p.After = string(runes[:start]), string(runes[start:end]), string(runes[end:])
					if c.Quote != nil {
						p.Quote = *c.Quote
					}
				}
			}
		}
	}
	var body bytes.Buffer
	if err := renderChaincode(&body, p); err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	if policy := chaincodePolicyFor(); policy != "" {
		h.Set("Content-Security-Policy", policy)
	}
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	_, _ = w.Write(body.Bytes())
}

// renderChaincode writes the page; a hook the browser test replaces with
// one that doesn't escape the text, to show the policy holds alone.
var renderChaincode = holotable.RenderChaincode

// chaincodePolicyFor is the chain-code page's policy: the puck page's, with
// no script at all. A hook the browser test replaces to show escaping holds
// alone.
var chaincodePolicyFor = func() string {
	return "default-src 'none'; script-src 'none'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'none'; frame-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
}

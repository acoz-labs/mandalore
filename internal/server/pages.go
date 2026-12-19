package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The owner's pages: /b/<sha256> for stored files and /c/<chain code> for
// sources. Every path is matched exactly and needs the owner's passkey
// session; only a source page answers an unsigned request with the sign-in
// page.
var (
	blobRoute  = regexp.MustCompile(`^/b/([0-9a-f]{64})$`)
	chainRoute = regexp.MustCompile(`^/c/(chc-[0-9a-hjkmnp-tv-z]{26})$`)
)

// pagePath reports whether a path belongs to the pages.
func pagePath(p string) bool {
	return strings.HasPrefix(p, "/b/") || strings.HasPrefix(p, "/c/")
}

// ownerPath reports whether a path is the owner's: the pages, passkey
// enrollment and sign-in, and /creed.
func ownerPath(p string) bool {
	return pagePath(p) || strings.HasPrefix(p, "/owner/") || p == "/creed"
}

// admitOwner admits a request for an owner path under loopback-trust, or
// answers it and returns false. Like MCP there, the pages take only direct
// loopback requests: one a proxy relayed isn't the local user's.
func (s *Server) admitOwner(w http.ResponseWriter, r *http.Request) bool {
	if !directLoopback(r) {
		http.Error(w, "forbidden: with auth loopback-trust, owner pages take only direct requests from this machine", http.StatusForbidden)
		return false
	}
	if !s.sameServer(w, r) {
		return false
	}
	if s.owner == nil {
		http.Error(w, "not found: owner pages need a passkey, which needs public_url to be "+s.config.localhostURL(), http.StatusNotFound)
		return false
	}
	// A passkey works only on the owner origin's host, so a page opened on
	// another loopback name goes there. The parsed path and query follow the
	// configured origin; the raw request target could name another host.
	own, _ := url.Parse(s.config.pagesOrigin())
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !strings.EqualFold(r.Host, own.Host) {
		to := s.config.pagesOrigin() + r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, to, http.StatusFound)
		return false
	}
	if s.config.PagesURL != "" {
		http.Error(w, "forbidden: the owner's pages are at "+s.config.PagesURL, http.StatusForbidden)
		return false
	}
	return true
}

// sameServer refuses a request for a Host this server doesn't have, or from
// another origin.
func (s *Server) sameServer(w http.ResponseWriter, r *http.Request) bool {
	if !s.hosts[strings.ToLower(r.Host)] {
		http.Error(w, "not found", http.StatusNotFound)
		return false
	}
	if origins := r.Header.Values("Origin"); len(origins) > 1 || (len(origins) == 1 && !s.origins[origins[0]]) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// linkNote says why the owner can't open a page link yet, or is empty when
// they can: under loopback-trust, where agents work before any passkey
// exists (#428). Tool results carry it beside their links. One call reads
// server.db's state once, reloaded only when it changed.
func (s *Server) linkNote() string {
	if s.config.auth() != AuthLoopbackTrust {
		return ""
	}
	const enroll = "run `mandalore server owner enroll --config FILE` on the server's machine and open the link it prints"
	if s.owner == nil {
		return "This link can't open yet: the page needs owner enrollment, and a passkey needs a host name. Set public_url to " + s.config.localhostURL() + " and restart the server, then " + enroll + ". Then ask for the page's link again: its host changes."
	}
	here, elsewhere, unknown, err := s.owner.enrolled()
	switch {
	case err != nil || here || (unknown && s.config.PagesURL == ""):
		return ""
	case unknown:
		return "This link may not open yet: the owner's passkey doesn't record which host it is for. If it doesn't work there, " + enroll + " to add one for this host."
	case elsewhere:
		return "This link can't open yet: the owner's passkey was enrolled for another host name. To add one for this host, " + enroll + "."
	}
	return "This link can't open yet: the page needs owner enrollment. To enroll a passkey, " + enroll + "."
}

// filePolicy is a stored file's: nothing runs, even opened directly.
const filePolicy = "default-src 'none'; sandbox"

func (s *Server) servePages(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Content-Type-Options", "nosniff")
	if s.owner == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	session := s.owner.session(r)
	if session == nil && !boundUnauthenticated(w, r) {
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
	http.Error(w, "not found", http.StatusNotFound)
}

// errDuplicateItem is an item ID found in more than one served signet.
var errDuplicateItem = errors.New("duplicate item")

// findItem finds the one signet that holds an item of a type. Item IDs are
// random, so a page link has one form whatever the number of signets; an ID
// found in two (an imported copy served beside its original) is refused,
// never guessed, and a health line names both.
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
	return nil, errDuplicateItem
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
	if t := signetdb.ImageType(data); t != "" {
		h.Set("Content-Type", t)
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", `attachment; filename="`+hash[:16]+`"`)
	}
	_, _ = w.Write(data)
}

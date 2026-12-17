package server

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// The owner's pages at one private https address (#433,
// docs/changes/433-private-owner-address/plan.md). A proxy on this machine,
// such as Tailscale Serve, relays pages_url to pages_listen, a loopback port
// that serves the owner's paths and nothing else. listen, where MCP needs no
// token, never serves that address.

// ErrPagesListen is Run's error when pages_listen can't be opened: another
// program may hold the port and be answering at pages_url.
var ErrPagesListen = errors.New("cannot listen on pages_listen")

// funnelHeader marks a request from the public internet through Tailscale
// Funnel. It was never tested against a real Funnel, so nothing relies on it.
const funnelHeader = "Tailscale-Funnel-Request"

// pagesHandler serves pages_listen. It has no route to MCP, ingest, /healthz
// or OAuth, so no Host, header or proxy mode reaches them through it.
func (s *Server) pagesHandler() http.Handler {
	pages, _ := url.Parse(s.config.PagesURL)
	return bounded(func(w http.ResponseWriter, r *http.Request) {
		if strings.ToLower(r.Host) != pages.Host {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		origins := r.Header.Values("Origin")
		if !loopbackPeer(r) || len(r.Header.Values(funnelHeader)) > 0 || len(origins) > 1 || (len(origins) == 1 && origins[0] != s.config.PagesURL) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if fromAnotherSite(r) || speculative(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if pagePath(r.URL.Path) {
			s.servePages(w, r)
			return
		}
		endpoint := s.owner.endpoints[r.URL.Path]
		if endpoint == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if boundUnauthenticated(w, r) {
			endpoint.ServeHTTP(w, r)
		}
	})
}

// fromAnotherSite reports whether another site's page made the browser send
// this, other than by opening a link. Other tailnet hosts are the same site,
// so the owner's cookie comes with it; the page could read nothing, but could
// close the owner's event streams and hold a render place agents share. A
// frame's load is a navigation too, told apart by its destination. Browsers
// set these headers, and page script can't.
func fromAnotherSite(r *http.Request) bool {
	site, dest := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Sec-Fetch-Dest")
	opened := r.Header.Get("Sec-Fetch-Mode") == "navigate" && (dest == "document" || dest == "")
	return site != "" && site != "same-origin" && site != "none" && !opened
}

// speculative reports whether the browser is loading a page before anyone
// opens it. Another site's page can ask for that, and Chrome then sends the
// owner's cookie with Sec-Fetch-Site: none, as for a typed address. Refused,
// the page loads afresh when the owner does open it.
func speculative(r *http.Request) bool {
	return strings.Contains(strings.ToLower(strings.Join(r.Header.Values("Sec-Purpose"), ",")), "prefetch")
}

// besidePages admits a request on listen while pages_url is set, or answers
// 404 and returns false. It refuses pages_url's own host in any spelling, so
// a proxy aimed at the wrong port shows no pages, and any relayed request
// that MCP and the owner's paths don't refuse themselves: a proxy passes on
// whatever Host a peer sends, localhost among them.
func (s *Server) besidePages(w http.ResponseWriter, r *http.Request) bool {
	pages, _ := url.Parse(s.config.PagesURL)
	_, mcp := s.signets[r.URL.Path]
	if hostName(r.Host) == pages.Hostname() || len(r.Header.Values(funnelHeader)) > 0 ||
		(!directLoopback(r) && !mcp && !ownerPath(r.URL.Path)) {
		http.Error(w, "not found", http.StatusNotFound)
		return false
	}
	return true
}

// hostName is a Host's name alone: lower case, with no port or trailing dot.
func hostName(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

package server

import (
	"cmp"
	"errors"
	"net"
	"net/http"
	"strings"
)

type Scope string

const (
	ScopeRead      Scope = "read"
	ScopeReadWrite Scope = "read-write"
)

func (s Scope) valid() bool { return s == ScopeRead || s == ScopeReadWrite }

// Client is one approved identity. Name labels its enrolled device and
// defaults to ID; Kind is recorded as the harness of its writes.
type Client struct {
	ID   string
	Name string
	Kind string
	// Installation names the approved copy when several share ID, as every
	// installation of a metadata-document client does. It is empty when ID
	// names one installation.
	Installation string
	Scope        Scope
	// Harness is recorded on the client's writes. It is empty for local and
	// test clients, which record their kind.
	Harness string
	// Role is the installation's role: "droid" for the droid
	// (11-droid.md), otherwise an agent.
	Role string
}

// device is the key of the client's enrolled device: its installation when
// it shares its ID, so each installation's writes carry their own authorship.
func (c Client) device() string { return cmp.Or(c.Installation, c.ID) }

func (c Client) CanWrite() bool { return c.Scope == ScopeReadWrite }

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("client not authorized for this signet")
)

// Authenticator identifies the client of a request to one signet. It returns
// ErrForbidden for a known client without access to that signet.
type Authenticator interface {
	Authenticate(r *http.Request) (Client, error)
}

// newTestAuthenticator builds the insecure-test authenticator. Only test
// builds of this package set it, so release binaries refuse insecure-test.
var newTestAuthenticator func(clients []TestClient, slug string) Authenticator

// forwardingHeaders mark a request relayed by a proxy or tunnel. A relayed
// request is not the local user, even when the proxy runs on this host. Any
// header whose name contains "forwarded" counts too, so variants fail closed.
var forwardingHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Original-Forwarded-For", "X-Real-Ip", "Cf-Connecting-Ip", "Cf-Ray", "True-Client-Ip", "X-Client-Ip", "Client-Ip", "Fastly-Client-Ip", "X-Cluster-Client-Ip", "X-Envoy-External-Address", "Tailscale-User-Login", "Via"}

func forwarded(h http.Header) bool {
	for name := range h {
		if strings.Contains(strings.ToLower(name), "forwarded") {
			return true
		}
	}
	for _, name := range forwardingHeaders {
		if len(h.Values(name)) > 0 {
			return true
		}
	}
	return false
}

// loopbackPeer reports a request whose connection comes from this host: from
// a local process, or from a proxy here that may be relaying anyone's.
func loopbackPeer(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(peer)
	return err == nil && ip != nil && ip.IsLoopback()
}

// directLoopback reports a request from a process on this host that no proxy
// relayed.
func directLoopback(r *http.Request) bool {
	return loopbackPeer(r) && !forwarded(r.Header)
}

// loopbackTrust accepts a direct loopback peer addressing the server by a
// loopback name as the single client "local". Any local process can use it;
// a request carrying proxy forwarding headers is refused.
type loopbackTrust struct{ scope Scope }

func (a loopbackTrust) Authenticate(r *http.Request) (Client, error) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if !directLoopback(r) || (host != "127.0.0.1" && host != "localhost") {
		return Client{}, ErrUnauthenticated
	}
	return Client{ID: "local", Kind: "local", Scope: a.scope}, nil
}

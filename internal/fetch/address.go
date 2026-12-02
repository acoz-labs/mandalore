// Package fetch gets a URL for chain-code capture without letting the URL
// point the server at anything but the public internet
// (docs/design/3.0/12-chain-codes.md, "Fetching a URL safely").
//
// Every check is an allow-list: a host must parse as a public name or a
// canonical address, every address it resolves to must be public, and the
// connection goes to the address that was checked, never to the name
// again. The socket's Control hook checks the address once more as the
// connection is made, so a later change that dials some other way can't
// reach a private address either.
package fetch

import (
	"net/netip"
	"strconv"
	"strings"
)

// The IPv4 blocks IANA's special-purpose registry lists, none of which are
// public destinations, and the multicast and reserved space above them.
var specialV4 = prefixes(
	"0.0.0.0/8",       // this network
	"10.0.0.0/8",      // private
	"100.64.0.0/10",   // shared address space (carrier NAT)
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local
	"172.16.0.0/12",   // private
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation
	"192.31.196.0/24", // AS112
	"192.52.193.0/24", // AMT
	"192.88.99.0/24",  // 6to4 relay anycast
	"192.168.0.0/16",  // private
	"192.175.48.0/24", // direct delegation AS112
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, and the broadcast address
)

// IPv6 is public only inside global unicast, 2000::/3, and outside these.
// Forms that embed an IPv4 address (mapped, compatible, NAT64) all lie
// outside 2000::/3 and are refused by that alone; 6to4 and Teredo lie
// inside it and are listed.
var (
	globalV6  = netip.MustParsePrefix("2000::/3")
	specialV6 = prefixes(
		"2001::/23",         // IETF protocol assignments: Teredo, benchmarking, ORCHID and the rest
		"2001:db8::/32",     // documentation
		"2002::/16",         // 6to4
		"2620:4f:8000::/48", // AS112
		"3fff::/20",         // documentation
	)
)

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, p := range list {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// Public says whether the server may connect to a.
func Public(a netip.Addr) bool {
	if !a.IsValid() || a.Zone() != "" {
		return false
	}
	if a.Is4() {
		for _, p := range specialV4 {
			if p.Contains(a) {
				return false
			}
		}
		return true
	}
	if a.Is4In6() || !globalV6.Contains(a) {
		return false
	}
	for _, p := range specialV6 {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// hostKind classifies a URL's host before anything resolves it.
type hostKind int

const (
	hostName hostKind = iota // a DNS name to resolve
	hostAddr                 // a canonical IPv4 or a bracketed IPv6 address
)

// checkHost refuses a host that names this machine or looks like an
// address in a form resolvers disagree about. Following the WHATWG URL
// standard, a host whose last label is all digits or 0x-hex is an IPv4
// address; only the canonical dotted quad is accepted, so 2130706433,
// 0x7f.1, 127.1 and 0177.0.0.1 never reach a resolver that might read them
// as 127.0.0.1 or 177.0.0.1.
func checkHost(host string) (hostKind, netip.Addr, string) {
	if host == "" {
		return 0, netip.Addr{}, "the URL has no host"
	}
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") {
			return 0, netip.Addr{}, "malformed IPv6 host"
		}
		inner := host[1 : len(host)-1]
		if strings.Contains(inner, "%") {
			return 0, netip.Addr{}, "an IPv6 address with a zone"
		}
		a, err := netip.ParseAddr(inner)
		if err != nil || !a.Is6() {
			return 0, netip.Addr{}, "malformed IPv6 host"
		}
		return hostAddr, a, ""
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if name == "" || strings.HasSuffix(name, ".") {
		return 0, netip.Addr{}, "malformed host"
	}
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return 0, netip.Addr{}, "a local name"
	}
	labels := strings.Split(name, ".")
	if numeric(labels[len(labels)-1]) {
		a, err := netip.ParseAddr(name)
		if err != nil || !a.Is4() || !canonicalV4(name) {
			return 0, netip.Addr{}, "an IPv4 address in a non-canonical form"
		}
		return hostAddr, a, ""
	}
	return hostName, netip.Addr{}, ""
}

func numeric(label string) bool {
	if label == "" {
		return false
	}
	if l := strings.ToLower(label); strings.HasPrefix(l, "0x") {
		_, err := strconv.ParseUint(l[2:]+"0", 16, 64)
		return err == nil
	}
	for _, r := range label {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// canonicalV4 is four decimal parts, 0–255, with no leading zeros.
func canonicalV4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 1 && p[0] == '0' {
			return false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n > 255 {
			return false
		}
	}
	return true
}

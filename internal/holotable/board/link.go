package board

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Links is the link rule board elements follow, for one server: an
// absolute http or https URL on another host, a puck page, /creed, or a
// record ID, rebuilt from its parts. It was the HTML sanitizer's link
// rule until 3.5 removed html blocks (#419); a link to the server's own
// host is refused, since a link that leaves the page for the server's own
// paths is one only the forms above may make.
type Links struct {
	own map[string]bool // host names: lower case, no port, no trailing dot
}

// NewLinks returns the link rule for a server at publicURL, and at any
// other address of its own.
func NewLinks(publicURL string, others ...string) (*Links, error) {
	z := &Links{own: map[string]bool{}}
	for _, v := range append([]string{publicURL}, others...) {
		u, err := url.Parse(v)
		if err != nil || u.Hostname() == "" {
			return nil, errors.New("board: public URL needs a host")
		}
		z.own[ownName(u.Hostname())] = true
	}
	return z, nil
}

func ownName(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

// idAlphabet is a new typed ID's body: 26 digits of lowercase Crockford
// base32 (internal/signetdb/ids.go).
const idAlphabet = `[0-9a-hjkmnp-tv-z]{26}`

var (
	puckPath = regexp.MustCompile(`^/p/puck-` + idAlphabet + `$`)
	// recordID is a record a link opens in the page's preview: a 3.x ID,
	// or a 2.x one a migration kept (the store's identifier shape, at
	// most 128 bytes).
	recordID = regexp.MustCompile(`^(rec-` + idAlphabet + `|record-[a-z0-9-]{1,121})$`)
	// absolute is the shape an absolute link must have before Go parses
	// it, so Go's parser and a browser's can't read it differently:
	// printable ASCII, the scheme followed by exactly "//", no backslash.
	absolute = regexp.MustCompile(`^(?i:https?)://[!-~]+$`)
	hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*\.?$`)
)

// Link checks v by the rule and returns it rebuilt from its parts.
func (z *Links) Link(v string) (string, bool) {
	v = strings.Trim(v, " \t\n\f\r")
	if v == "/creed" || puckPath.MatchString(v) || recordID.MatchString(v) {
		return v, true
	}
	if !absolute.MatchString(v) || strings.ContainsRune(v, '\\') {
		return "", false
	}
	u, err := url.Parse(v)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		if !strings.Contains(host, ":") || strings.ContainsAny(host, "%") {
			return "", false
		}
	} else if !hostName.MatchString(host) || !plainIPv4(host) {
		return "", false
	}
	if z.own[ownName(host)] {
		return "", false // the server's own paths: only the forms above
	}
	if p := u.Port(); p != "" && !inRange(p, 5, 0, 65535) {
		return "", false
	}
	if u.Port() == "" && strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	rebuilt := url.URL{Scheme: scheme, Host: strings.ToLower(u.Host), Path: u.Path, RawPath: u.RawPath,
		RawQuery: u.RawQuery, Fragment: u.Fragment, RawFragment: u.RawFragment, ForceQuery: u.ForceQuery}
	out := rebuilt.String()
	if !absolute.MatchString(out) || strings.ContainsRune(out, '\\') {
		return "", false
	}
	return out, true
}

// plainIPv4 refuses a host a browser would read as an IPv4 address in an
// unusual form (2130706433, 0x7f.1, 0177.0.0.1): a host whose last label
// is a number must be four decimal parts, 0–255, without leading zeros.
func plainIPv4(host string) bool {
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	last := strings.ToLower(labels[len(labels)-1])
	numeric := last != "" && strings.Trim(last, "0123456789") == ""
	if strings.HasPrefix(last, "0x") {
		numeric = strings.Trim(last[2:], "0123456789abcdef") == ""
	}
	if !numeric {
		return true
	}
	if len(labels) != 4 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 1 && l[0] == '0' || !inRange(l, 3, 0, 255) {
			return false
		}
	}
	return true
}

// inRange reports whether s is at most most decimal digits for a number
// in lo..hi.
func inRange(s string, most, lo, hi int) bool {
	if s == "" || len(s) > most || strings.Trim(s, "0123456789") != "" {
		return false
	}
	v, err := strconv.Atoi(s)
	return err == nil && v >= lo && v <= hi
}

// IsRecordID reports whether s is a record ID a board link can name: the
// record preview's path takes exactly these (#419).
func IsRecordID(s string) bool { return recordID.MatchString(s) }

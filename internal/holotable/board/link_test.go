package board

import (
	"strings"
	"testing"
)

// The link rule moved from the HTML sanitizer unchanged (#419): these are
// the sanitizer's link rows (docs/changes/312-pucks-holotable/plan.md,
// "The hostile-HTML table", rows 10–18, 50 and 52), plus record IDs.
func TestLinkRule(t *testing.T) {
	const (
		own  = "memory.example.org" // the test server's host
		puck = "puck-01jdq5x8k2m4n6p8r0s2t4v6w8"
		rec  = "rec-01jdq5x8k2m4n6p8r0s2t4v6w8"
		hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	z, err := NewLinks("https://" + own + "/")
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]string{
		"https://x.example":                      "https://x.example",
		" https://x.example/a?b=c#d ":            "https://x.example/a?b=c#d",
		"HTTPS://X.EXAMPLE/Path":                 "https://x.example/Path",
		"http://x.example:8080/x":                "http://x.example:8080/x",
		"https://192.0.2.1:8080/x":               "https://192.0.2.1:8080/x",
		"https://[2001:db8::1]/x":                "https://[2001:db8::1]/x",
		"https://x.example/a/../../owner/enroll": "https://x.example/a/../../owner/enroll",
		"/p/" + puck:                             "/p/" + puck,
		"/creed":                                 "/creed",
		rec:                                      rec,
		"record-0001-pruning":                    "record-0001-pruning",
	}
	for in, want := range kept {
		if got, ok := z.Link(in); !ok || got != want {
			t.Errorf("Link(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	refused := []string{
		// Schemes (rows 10–14).
		"javascript:fetch(1)", "JaVaScRiPt:fetch(1)", "java\tscript:x", "\x01javascript:x",
		"data:text/html,<script>x</script>", "vbscript:x", "file:///etc/passwd", "blob:https://x.example/1",
		"filesystem:x", "ftp://x.example", "mailto:a@x.example",
		// Protocol-relative, backslashes and malformed absolutes (row 15).
		"//x.example/a", `\\x.example`, `/\x.example`, `https:\\x.example`, "https:/x.example", "https:x.example", `https://x.example\@y.example`,
		// Relative paths and the server's other paths (rows 16 and 52).
		"../p/x", "/owner/enroll", "/token", "/p/" + puck + "/../../owner/x", "/canary/r/16",
		"/p/" + puck + "/edits", "/p/" + puck + "/events", "/p/" + puck + "/render.png", "/s/main/p/" + puck, "/b/" + hash, "/h/0123456789abcdef/page.js",
		// The server's own host, absolute (rows 16 and 52).
		"https://" + own + "/owner/enroll", "http://" + own + ":8443/canary/r/16", "https://MEMORY.example.org./x", "https://" + own + "/p/" + puck,
		// Unusual IPv4 forms and ports (row 16).
		"https://2130706433/", "https://0x7f.1/", "https://0177.0.0.1/", "https://127.1/", "https://[::ffff:127.0.0.1]:99999/", "https://x.example:/",
		// Credentials (row 17).
		"https://user:pass@x.example/",
		// Invisible and look-alike characters (row 50).
		"java​script:x", "javascript：x", "https://x.example/‮", "ｈｔｔｐｓ://x.example",
		// Record IDs out of shape.
		"rec-short", "REC-01JDQ5X8K2M4N6P8R0S2T4V6W8", "rec-01jdq5x8k2m4n6p8r0s2t4v6wu", "record-", "record-Upper", "record-a/b",
		"record-" + strings.Repeat("a", 122), "/p/" + puck + "x",
	}
	for _, in := range refused {
		if got, ok := z.Link(in); ok {
			t.Errorf("Link(%q) kept as %q", in, got)
		}
	}
	if _, err := NewLinks("not a url"); err == nil {
		t.Error("a public URL without a host was taken")
	}
}

// A server with a second address (#433) refuses absolute links to either.
func TestLinkRuleWithTwoAddresses(t *testing.T) {
	z, err := NewLinks("http://localhost:8730", "https://host.tailnet.example")
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]bool{
		"http://localhost:8730/x": false, "https://LOCALHOST./x": false,
		"https://host.tailnet.example/x": false, "http://Host.Tailnet.example.:81/x": false,
		"https://other.tailnet.example/x": true, "/creed": true,
	} {
		if _, ok := z.Link(in); ok != want {
			t.Errorf("Link(%q) kept %t, want %t", in, ok, want)
		}
	}
	if _, err := NewLinks("http://localhost:8730", "nowhere"); err == nil {
		t.Error("a second address without a host was taken")
	}
}

// A kept link is a fixed point of the rule: what the board stores passes
// again unchanged, so a stored element never changes on a later check.
func FuzzLink(f *testing.F) {
	for _, s := range []string{"https://x.example/a?b=c#d", " HTTPS://X.example:443/%2e%2e/", "https://[2001:db8::1]:8/x",
		"/p/puck-01jdq5x8k2m4n6p8r0s2t4v6w8", "/creed", "record-a", "javascript:x", "https://x.example/‮", "https://x.example?#"} {
		f.Add(s)
	}
	z, err := NewLinks("https://memory.example.org/")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, ok := z.Link(in)
		if !ok {
			return
		}
		if again, ok := z.Link(out); !ok || again != out {
			t.Fatalf("Link(%q) = %q, but Link(%q) = %q, %v", in, out, out, again, ok)
		}
	})
}

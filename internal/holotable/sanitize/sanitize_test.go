package sanitize

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	puck = "puck-01jdq5x8k2m4n6p8r0s2t4v6w8"
	chc  = "chc-01jdq5x8k2m4n6p8r0s2t4v6w8"
	own  = "memory.example.org" // the test server's host
)

var testZ = func() *Sanitizer {
	z, err := New("https://" + own + "/")
	if err != nil {
		panic(err)
	}
	return z
}()

// hostileRow is one row of the plan's hostile-HTML table
// (docs/changes/312-pucks-holotable/plan.md, "The hostile-HTML table").
// Every row's output must hold nothing outside the allowlist (checked by
// walking its parse tree) and be a fixed point; want, when set, is the
// exact output; absent lists strings the output must not contain; err is
// the expected refusal.
type hostileRow struct {
	row    int
	name   string
	in     string
	want   *string
	absent []string
	err    error
}

func exactly(s string) *string { return &s }

var canaryS = func(row int) string { return fmt.Sprintf("/canary/s/%d", row) }
var canaryR = func(row int) string { return fmt.Sprintf("/canary/r/%d", row) }

func hostileRows() []hostileRow {
	big := strings.Repeat("a", MaxBytes+1)
	deep := strings.Repeat("<blockquote>", 10000) + "x"
	return []hostileRow{
		{row: 1, name: "inline script", in: `<p>a</p><script>fetch("` + canaryS(1) + `")</script>`, want: exactly(`<p>a</p>`)},
		{row: 2, name: "external script", in: `<script src="https://x.example/a.js"></script>b`, want: exactly(`b`)},
		{row: 3, name: "script case and spacing", in: `<ScRiPt >fetch(1)</sCrIpT ><script/x>fetch(2)</script>c`, want: exactly(`c`)},
		{row: 4, name: "split tag", in: `<scr<script>ipt>fetch(1)</script>`, want: exactly(`ipt&gt;fetch(1)`)},
		{row: 5, name: "handler on an allowed tag", in: `<p onclick="fetch('` + canaryS(5) + `')">x</p>`, want: exactly(`<p>x</p>`)},
		{row: 6, name: "handler on an image", in: `<img src=x onerror="fetch('` + canaryS(6) + `')"><img src="` + canaryR(6) + `">y`, want: exactly(`y`)},
		{row: 7, name: "handler without spaces", in: `<img/src/onerror=fetch(1)>z`, want: exactly(`z`)},
		{row: 8, name: "odd-case handler", in: `<a OnMouseOver="fetch(1)" href="https://x.example">l</a>`, want: exactly(`<a href="https://x.example" rel="noopener noreferrer">l</a>`)},
		{row: 9, name: "details toggle", in: `<details open ontoggle="fetch(1)"><summary>s</summary>d</details>`, want: exactly(`<details open=""><summary>s</summary>d</details>`)},
		{row: 10, name: "javascript link", in: `<a href="javascript:fetch(1)">l</a>`, want: exactly(`<a>l</a>`)},
		{row: 11, name: "encoded scheme", in: `<a href="&#106;avascript:fetch(1)">a</a><a href="&#x6A;avascript:x">b</a><a href="javascript&colon;x">c</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a>`)},
		{row: 12, name: "whitespace in scheme", in: "<a href=\"java\tscript:x\">a</a><a href=\"java&#10;script:x\">b</a><a href=\"\x01javascript:x\">c</a>", want: exactly(`<a>a</a><a>b</a><a>c</a>`)},
		{row: 13, name: "mixed case scheme", in: `<a href="JaVaScRiPt:fetch(1)">l</a>`, want: exactly(`<a>l</a>`)},
		{row: 14, name: "other schemes", in: `<a href="data:text/html,<script>x</script>">a</a><a href="vbscript:x">b</a><a href="file:///etc/passwd">c</a><a href="blob:https://x.example/1">d</a><a href="filesystem:x">e</a><a href="ftp://x.example">f</a><a href="mailto:a@x.example">g</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a>d</a><a>e</a><a>f</a><a>g</a>`)},
		{row: 15, name: "protocol-relative and backslash", in: `<a href="//x.example/a">a</a><a href="\\x.example">b</a><a href="/\x.example">c</a><a href="https:\\x.example">d</a><a href="https:/x.example">e</a><a href="https:x.example">f</a><a href="https://x.example\@y.example">g</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a>d</a><a>e</a><a>f</a><a>g</a>`)},
		{row: 16, name: "relative paths", in: `<a href="../p/x">a</a><a href="/owner/enroll">b</a><a href="/token">c</a><a href="/p/` + puck + `/../../owner/x">d</a><a href="` + canaryR(16) + `">e</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a>d</a><a>e</a>`)},
		{row: 16, name: "the server's own host, absolute", in: `<a href="https://` + own + `/owner/enroll">a</a><a href="http://` + own + `:8443` + canaryR(16) + `">b</a><a href="https://MEMORY.example.org./x">c</a><a href="https://x.example/a/../../owner/enroll">d</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a href="https://x.example/a/../../owner/enroll" rel="noopener noreferrer">d</a>`)},
		{row: 16, name: "unusual IPv4 forms and ports", in: `<a href="https://2130706433/">a</a><a href="https://0x7f.1/">b</a><a href="https://0177.0.0.1/">c</a><a href="https://127.1/">d</a><a href="https://[::ffff:127.0.0.1]:99999/">e</a><a href="https://192.0.2.1:8080/x">f</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a>d</a><a>e</a><a href="https://192.0.2.1:8080/x" rel="noopener noreferrer">f</a>`)},
		{row: 17, name: "credentials in a link", in: `<a href="https://user:pass@x.example/">l</a>`, want: exactly(`<a>l</a>`)},
		{row: 18, name: "target and opener", in: `<a href="https://x.example" target="_blank">l</a>`, want: exactly(`<a href="https://x.example" rel="noopener noreferrer">l</a>`)},
		{row: 19, name: "image from outside", in: `<img src="https://x.example/p.png">i`, want: exactly(`i`)},
		{row: 20, name: "image path tricks", in: `<img src="/b/` + hash + `?x"><img src="/b/` + hash + `#x"><img src="/b/` + strings.ToUpper(hash) + `"><img src="/b/../p/x"><img src="/b/` + hash[:63] + `">i`, want: exactly(`i`)},
		{row: 21, name: "srcset and lazy loads", in: `<img src="/b/` + hash + `" srcset="https://x.example 2x" loading="lazy" ping="` + canaryR(21) + `" longdesc="https://x.example" alt="a" width="10" height="20">`, want: exactly(`<img alt="a" height="20" src="/b/` + hash + `" width="10"/>`)},
		{row: 22, name: "size attributes", in: `<img src="/b/` + hash + `" width="100%;x" height="1e9"><img src="/b/` + hash + `" width="0" height="4097">`, want: exactly(`<img src="/b/` + hash + `"/><img src="/b/` + hash + `"/>`)},
		{row: 23, name: "style attribute", in: `<p style="background:url(https://x.example)">s</p>`, want: exactly(`<p>s</p>`)},
		{row: 24, name: "style element", in: `<style>@import url(https://x.example)</style>t`, want: exactly(`t`)},
		{row: 25, name: "CSS escapes in style", in: `<p style="x:\65xpression(fetch(1))">a</p><p style="background:url(\6a avascript:x)">b</p>`, want: exactly(`<p>a</p><p>b</p>`)},
		{row: 26, name: "class outside the stylesheet", in: `<p class="note evil">c</p><p class="evil">d</p>`, want: exactly(`<p class="note">c</p><p>d</p>`)},
		{row: 27, name: "class with escapes", in: `<p class="no&#116;e">c</p>`, want: exactly(`<p class="note">c</p>`)},
		{row: 28, name: "link and meta", in: `<link rel=stylesheet href="https://x.example/s.css"><link rel=prefetch href="` + canaryR(28) + `"><meta http-equiv=refresh content="0;url=` + canaryR(28) + `"><meta charset="utf-7"><base href="https://x.example/">m`, want: exactly(`m`)},
		{row: 29, name: "frames and embeds", in: `<iframe src="https://x.example">f</iframe><iframe srcdoc="<script>x</script>"></iframe><frame src=x><frameset></frameset><object data="https://x.example">o</object><embed src="https://x.example"><applet code=x>a</applet><portal src="https://x.example">p</portal>e`, want: exactly(`e`)},
		{row: 30, name: "forms", in: `<form action="https://x.example"><input name=a value=b><button formaction="https://x.example">go</button><select><option>o</option></select><textarea>t</textarea><isindex><keygen></form>`, want: exactly(`go`)},
		{row: 31, name: "SVG", in: `<svg onload="fetch(1)"><script>fetch(2)</script><a xlink:href="javascript:x"><text>t</text></a><animate attributeName=href values="javascript:x"/><foreignObject><p>f</p></foreignObject></svg>s`, want: exactly(`s`)},
		{row: 32, name: "MathML confusion", in: `<math><mtext><table><mglyph><style><img src=x onerror=fetch(1)>`, absent: []string{"<img", "onerror", "<style", "<math"}},
		{row: 33, name: "raw-text tricks", in: `<noscript><p title="</noscript><img src=x onerror=fetch(1)>"></noscript><noembed><img src=x onerror=fetch(2)></noembed><noframes><img src=x onerror=fetch(3)></noframes><xmp><img src=x onerror=fetch(4)></xmp><title><img src=x onerror=fetch(5)></title><textarea><img src=x onerror=fetch(6)></textarea><iframe><img src=x onerror=fetch(7)></iframe>`, absent: []string{"<img", "onerror"}},
		{row: 33, name: "plaintext swallows the rest", in: `a<plaintext><img src=x onerror=fetch(1)></plaintext>`, want: exactly(`a`)},
		{row: 34, name: "templates", in: `<template><script>fetch(1)</script><p>t</p></template>x`, want: exactly(`x`)},
		{row: 35, name: "comments and CDATA", in: `<!--><img src=x onerror=fetch(1)>--><!--[if]><img src=x onerror=fetch(2)><![endif]--><![CDATA[<img onerror=fetch(3)>]]>c`, absent: []string{"<img", "<!--", "CDATA["}},
		{row: 36, name: "broken quoting", in: `<a title="&quot;><script>fetch(1)</script>" href=x>l</a>`, absent: []string{"<script"}},
		{row: 36, name: "dangling markup", in: `<img src='/b/` + hash + `?<p>secret</p>`, absent: []string{"<img", "secret"}},
		{row: 36, name: "unterminated attribute", in: `<p title="x>y`, absent: []string{"title"}},
		{row: 37, name: "nulls and control characters", in: "<scr\x00ipt>fetch(1)</script><p title=\"a\x00b\">c\x00d</p>", absent: []string{"\x00", "<scr"}},
		{row: 38, name: "DOM clobbering", in: `<a id="csrf" href="https://x.example">a</a><img name="events" src="/b/` + hash + `"><p id="__proto__">p</p><details name="x">d</details>`, want: exactly(`<a href="https://x.example" rel="noopener noreferrer">a</a><img src="/b/` + hash + `"/><p>p</p><details>d</details>`)},
		{row: 39, name: "data attributes", in: `<p data-x="1">p</p><cite data-chaincode="javascript:x">a</cite><cite data-chaincode="` + chc + `" data-y="2">b</cite>`, want: exactly(`<p>p</p><cite>a</cite><cite data-chaincode="` + chc + `">b</cite>`)},
		{row: 40, name: "unknown and custom elements", in: `<marquee>m</marquee><x-widget>w</x-widget><dialog open>d</dialog><slot>s</slot><video src=x>v</video><audio src=x>a</audio><source src=x><track src=x><canvas>c</canvas>`, want: exactly(`mwdsvac`)},
		{row: 41, name: "popover and invokers", in: `<p popover popovertarget=x commandfor=x command=show-modal autofocus contenteditable draggable=true tabindex=1 accesskey=x inert is=x-y>p</p>`, want: exactly(`<p>p</p>`)},
		{row: 42, name: "table abuse", in: `<table><form><input></form><script>fetch(1)</script><tr><td>c</td></tr></table>`, absent: []string{"<form", "<input", "<script"}},
		{row: 42, name: "stray table parts", in: `<tr><td>x</td></tr><td>y</td><caption>z</caption>`, want: exactly(`xyz`)},
		{row: 43, name: "deep nesting", in: deep, err: ErrTooDeep},
		{row: 44, name: "size before", in: big, err: ErrTooLarge},
		{row: 45, name: "invalid UTF-8", in: "<p>\xff\xfe</p>", err: ErrInvalidUTF8},
		{row: 46, name: "image alias", in: `<image src="https://x.example/p.png"><image src=x onerror=fetch(1)>i`, want: exactly(`i`)},
		{row: 47, name: "ping and download on links", in: `<a href="https://x.example" ping="` + canaryR(47) + `" download>l</a>`, want: exactly(`<a href="https://x.example" rel="noopener noreferrer">l</a>`)},
		{row: 48, name: "namespaced attributes on HTML", in: `<a xlink:href="javascript:x">a</a><p xmlns="http://www.w3.org/2000/svg">p</p><p xml:base="https://x.example">q</p><p xmlns:x="y">r</p>`, want: exactly(`<a>a</a><p>p</p><p>q</p><p>r</p>`)},
		{row: 49, name: "foreign content in tables", in: `<math><annotation-xml encoding="text/html"><img src=x onerror=fetch(1)></annotation-xml></math><table><svg><script>fetch(2)</script></svg></table>`, absent: []string{"<img", "<svg", "<script", "<math"}},
		{row: 50, name: "invisible and look-alike scheme", in: "<a href=\"java&#x200B;script:x\">a</a><a href=\"javascript&#xFF1A;x\">b</a><a href=\"https://x.example/\u202e\">c</a><a href=\"https://x.example\">d\u202eexample.x\u200b</a><a href=\"\uff48\uff54\uff54\uff50\uff53://x.example\">e</a>", want: exactly(`<a>a</a><a>b</a><a>c</a><a href="https://x.example" rel="noopener noreferrer">dexample.x</a><a>e</a>`)},
		{row: 51, name: "numeric references", in: `<p>&#0;|&#xD800;|&#x110000;|&#0000000000065;</p>`, want: exactly("<p>\uFFFD|\uFFFD|\uFFFD|A</p>")},
		{row: 52, name: "links to the server's own endpoints", in: `<a href="/p/` + puck + `/edits">a</a><a href="/p/` + puck + `/events">b</a><a href="/p/` + puck + `/render.png">c</a><a href="/s/main/p/` + puck + `">d</a><a href="/b/` + hash + `">e</a><a href="/h/0123456789abcdef/page.js">f</a>`, want: exactly(`<a>a</a><a>b</a><a>c</a><a>d</a><a>e</a><a>f</a>`)},
		{row: 52, name: "the server's own endpoints, absolute", in: `<a href="https://` + own + `/p/` + puck + `">a</a><a href="https://` + own + `/b/` + hash + `">b</a>`, want: exactly(`<a>a</a><a>b</a>`)},
		{row: 26, name: "no class on links and images", in: `<a class="note" href="https://x.example">a</a><img class="note" src="/b/` + hash + `">`, want: exactly(`<a href="https://x.example" rel="noopener noreferrer">a</a><img src="/b/` + hash + `"/>`)},
		{row: 57, name: "clean input", in: `<h2>H</h2><p class="lead">P <em>e</em> <strong>s</strong> <code>c</code></p><ul><li>a</li></ul><ol start="3"><li>b</li></ol><table><thead><tr><th scope="col">h</th></tr></thead><tbody><tr><td colspan="2">d</td></tr></tbody></table><pre>x</pre><blockquote>q</blockquote><details><summary>s</summary>t</details><figure><img alt="i" src="/b/` + hash + `"/><figcaption>f</figcaption></figure><hr/><a href=" https://x.example/a?b=c#d " title="a title">l</a><a href="/p/` + puck + `">p</a><a href="/creed">c</a><cite data-chaincode="` + chc + `">q</cite>`,
			want: exactly(`<h2>H</h2><p class="lead">P <em>e</em> <strong>s</strong> <code>c</code></p><ul><li>a</li></ul><ol start="3"><li>b</li></ol><table><thead><tr><th scope="col">h</th></tr></thead><tbody><tr><td colspan="2">d</td></tr></tbody></table><pre>x</pre><blockquote>q</blockquote><details><summary>s</summary>t</details><figure><img alt="i" src="/b/` + hash + `"/><figcaption>f</figcaption></figure><hr/><a href="https://x.example/a?b=c#d" rel="noopener noreferrer" title="a title">l</a><a href="/p/` + puck + `" rel="noopener noreferrer">p</a><a href="/creed" rel="noopener noreferrer">c</a><cite data-chaincode="` + chc + `">q</cite>`)},
	}
}

func TestHostileTable(t *testing.T) {
	for _, r := range hostileRows() {
		t.Run(fmt.Sprintf("%02d %s", r.row, r.name), func(t *testing.T) {
			got, err := testZ.Sanitize(r.in)
			if r.err != nil {
				if !errors.Is(err, r.err) {
					t.Fatalf("want %v, got %v (%q)", r.err, err, got.HTML)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkAllowlist(t, got.HTML)
			checkFixedPoint(t, got.HTML)
			if r.want != nil && got.HTML != *r.want {
				t.Fatalf("got  %q\nwant %q", got.HTML, *r.want)
			}
			for _, s := range r.absent {
				if strings.Contains(got.HTML, s) {
					t.Fatalf("%q survived: %q", s, got.HTML)
				}
			}
			if hasScriptSink(got.HTML) {
				t.Fatalf("a script canary survived as markup: %q", got.HTML)
			}
		})
	}
}

// hasScriptSink reports whether s parses to anything that could run
// script; checkAllowlist already proves it can't, so this is belt and
// braces for the table's own reading.
func hasScriptSink(s string) bool {
	nodes, _ := html.ParseFragment(strings.NewReader(s), divContext())
	found := false
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "script" || len(n.Attr) > 0 && strings.HasPrefix(n.Attr[0].Key, "on")) {
			found = true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, n := range nodes {
		walk(n)
	}
	return found
}

// Row 44 after sanitizing: input under the limit whose output grows past
// it (every & becomes &amp;) is refused too.
func TestOutputOverTheLimit(t *testing.T) {
	in := strings.Repeat("&", MaxBytes/2+1)
	if _, err := testZ.Sanitize(in); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

// Row 58: the receipt lists what went, by name and count, never content.
func TestRemovalReport(t *testing.T) {
	got, err := testZ.Sanitize(`<script>SECRET</script><p onclick="SECRET2" class="note SECRET3">x</p><!--SECRET4--><x-SECRET5>y</x-SECRET5>`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"script": 1, "attribute onclick": 1, "class name": 1, "comment": 1}
	seen := map[string]int{}
	for _, r := range got.Removed {
		seen[r.What] = r.Count
		if strings.Contains(strings.ToLower(r.What), "secret") {
			t.Fatalf("the report repeats content: %+v", got.Removed)
		}
	}
	for k, v := range want {
		if seen[k] != v {
			t.Fatalf("report %+v lacks %s × %d", got.Removed, k, v)
		}
	}
	if seen["other element"] != 1 {
		t.Fatalf("a custom element isn't reported as other: %+v", got.Removed)
	}
	var many strings.Builder
	for i := range 100 {
		fmt.Fprintf(&many, `<p data-a%d="1">p</p>`, i)
	}
	got, err = testZ.Sanitize(many.String())
	if err != nil || len(got.Removed) > 32 {
		t.Fatalf("the report isn't capped: %d kinds, %v", len(got.Removed), err)
	}
}

// The stylesheet's class names are the sanitizer's (checked against the
// page stylesheet in internal/holotable once it exists, PR 4).
func TestClassListIsFixed(t *testing.T) {
	want := []string{"note", "warning", "muted", "lead", "center", "nowrap", "columns-2", "columns-3"}
	if strings.Join(Classes, " ") != strings.Join(want, " ") {
		t.Fatalf("class list changed: %v", Classes)
	}
}

// checkAllowlist walks the output's parse tree and fails on any element,
// attribute or URL the allowlist doesn't keep.
func checkAllowlist(t *testing.T, s string) {
	t.Helper()
	nodes, err := html.ParseFragment(strings.NewReader(s), divContext())
	if err != nil {
		t.Fatal(err)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.ElementNode:
			if n.Namespace != "" {
				t.Fatalf("foreign element %s:%s in %q", n.Namespace, n.Data, s)
			}
			names, ok := allowed[n.DataAtom]
			if !ok || n.DataAtom == 0 {
				t.Fatalf("element %s isn't allowed: %q", n.Data, s)
			}
			for _, a := range n.Attr {
				if a.Namespace != "" {
					t.Fatalf("namespaced attribute %s:%s in %q", a.Namespace, a.Key, s)
				}
				switch {
				case a.Key == "class":
					for _, c := range strings.Fields(a.Val) {
						if !contains(Classes, c) {
							t.Fatalf("class %s in %q", c, s)
						}
					}
				case a.Key == "rel" && n.Data == "a":
					if a.Val != "noopener noreferrer" {
						t.Fatalf("rel %q", a.Val)
					}
				case !contains(names, a.Key):
					t.Fatalf("attribute %s on %s in %q", a.Key, n.Data, s)
				case a.Key == "href":
					if v, ok := testZ.href(a.Val); !ok || v != a.Val {
						t.Fatalf("href %q in %q", a.Val, s)
					}
				case a.Key == "src":
					if !blobPath.MatchString(a.Val) {
						t.Fatalf("src %q in %q", a.Val, s)
					}
				}
			}
		case html.CommentNode, html.DoctypeNode:
			t.Fatalf("comment or doctype in %q", s)
		case html.TextNode:
			if strings.ContainsRune(n.Data, 0) {
				t.Fatalf("NUL in %q", s)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, n := range nodes {
		walk(n)
	}
}

// checkFixedPoint: sanitizing the output changes nothing, and the output
// parses to itself in a div and in a template.
func checkFixedPoint(t *testing.T, s string) {
	t.Helper()
	again, err := testZ.Sanitize(s)
	if err != nil || again.HTML != s {
		t.Fatalf("not a fixed point: %q -> %q (%v)", s, again.HTML, err)
	}
	if again.Removed != nil {
		t.Fatalf("a second pass removed %+v from %q", again.Removed, s)
	}
	for _, ctx := range []*html.Node{divContext(), templateContext()} {
		if r, err := render(s, ctx); err != nil || r != s {
			t.Fatalf("parses differently in a %s: %q -> %q", ctx.Data, s, r)
		}
	}
}

// FuzzSanitize: any input either is refused or comes out within the
// allowlist and a fixed point in both contexts. Seeded with the table; run
// for a bounded time in the PR (go test -fuzz=FuzzSanitize -fuzztime=…),
// and as a plain test over the seeds in bin/ci.
func FuzzSanitize(f *testing.F) {
	for _, r := range hostileRows() {
		if len(r.in) < 64<<10 {
			f.Add(r.in)
		}
	}
	// The formatting attacks' shapes, short (#316 review H1).
	for _, oc := range [][2]string{{"", ""}, {"<marquee>", "</marquee>"}, {"<object>", "</object>"}, {"<applet>", "</applet>"},
		{"<table><td>", "</table>"}, {"<table><th>", "</table>"}, {"<table><caption>", "</table>"}, {"<template>", "</template>"}} {
		f.Add(strings.Repeat("<div><b a=1>"+oc[0]+"</b>"+oc[1]+"</div><div><b a=2>"+oc[0]+"</b>"+oc[1]+"</div>", 3) + strings.Repeat("<p>x", 5) + "<p><span>y")
	}
	f.Add(`<a href="https://a.example" title="y">x</a>`)
	f.Add(`<p><a title="y" href="https://a.example">x</a></p>`)
	f.Add(`<svg><style></svg><b a=1><marquee></b></marquee></style><p>x`)
	f.Add("x <<svg/>b a=1>y<<body>b a=2><<math></math>script>z")
	f.Fuzz(func(t *testing.T, in string) {
		if utf8.ValidString(in) {
			checkPrepared(t, in)
		}
		got, err := testZ.Sanitize(in)
		if err != nil {
			// ErrUnstable fails the fuzz: no input may reach it (#316 M1).
			if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrTooDeep) || errors.Is(err, ErrTooComplex) || errors.Is(err, ErrInvalidUTF8) {
				return
			}
			t.Fatal(err)
		}
		checkAllowlist(t, got.HTML)
		checkFixedPoint(t, got.HTML)
	})
}

// formattingAttacks are inputs that leave formatting elements open across
// blocks, so an HTML5 parser copies each into every later paragraph:
// closed by end tags the parser honours, and kept open behind each marker
// and scope boundary (marquee, object, applet, table cells, caption,
// template), which the parser ignores the end tag behind (#316 review H1).
// Distinct attributes defeat the parser's own cap of three copies.
func formattingAttacks() map[string]string {
	unit := func(open, close string) string {
		var b strings.Builder
		for i := range 250 {
			fmt.Fprintf(&b, "<div><b a=%d>%s</b>%s</div>", i, open, close)
		}
		return b.String()
	}
	tail := func(head, para string) string {
		var b strings.Builder
		b.WriteString(head)
		for b.Len() < MaxBytes-len(para) {
			b.WriteString(para)
		}
		return b.String()
	}
	var distinct strings.Builder
	distinct.WriteString("<p>")
	for i := range 300 {
		fmt.Fprintf(&distinct, "<b c%d>", i)
	}
	out := map[string]string{
		"distinct attributes": tail(distinct.String()+"</p>", "<p>x"),
		"plain":               tail(strings.Repeat("<b>", 500), "<p>x"),
	}
	// A removed tag between a text '<' and text that reads as a tag's name
	// must not join them into a tag the prepass never renamed (#316
	// review round 2).
	for _, sep := range []string{"<svg/>", "<body>", "<math></math>", "<html>", "<!---->", "<!doctype html>", "<head>", "<frameset>"} {
		var b strings.Builder
		for i := range 250 {
			fmt.Fprintf(&b, "<div><%sb a=%d></div>", sep, i)
		}
		out["joined by "+sep] = tail(b.String(), "<p>x")
	}
	// Deep stacks: the parser scans its open elements at many tags, so
	// work is tags × depth (#316 PR 2's own attack review); the tag cap
	// bounds it. The worst accepted shape: as deep as MaxDepth allows, then
	// tags up to the cap.
	out["deep spans, hr"] = tail(strings.Repeat("<span>", 254)+strings.Repeat("<hr>", 50000), "</y>")
	out["deep spans, hr at the cap"] = strings.Repeat("<span>", 255) + strings.Repeat("<hr>", maxTags-255)
	out["deep spans, unknown end at the cap"] = strings.Repeat("<span>", 255) + strings.Repeat("</y>", maxTags-255)
	out["511 deep, hr at the cap"] = strings.Repeat("<x>", 500) + strings.Repeat("<hr>", maxTags-500)
	out["deep x, end p"] = tail(strings.Repeat("<x>", 510), "</p>")
	out["deep x, li"] = tail(strings.Repeat("<x>", 510), "<li>")
	out["deep spans, unknown end"] = tail(strings.Repeat("<span>", 254), "</mdl-fmt-a>")
	for name, oc := range map[string][2]string{
		"marquee":  {"<marquee>", "</marquee>"},
		"object":   {"<object>", "</object>"},
		"applet":   {"<applet>", "</applet>"},
		"table td": {"<table><td>", "</table>"},
		"table th": {"<table><th>", "</table>"},
		"caption":  {"<table><caption>", "</table>"},
		"template": {"<template>", "</template>"},
		"table":    {"<table>", "</table>"},
	} {
		head := unit(oc[0], oc[1])
		out[name] = tail(head, "<p>x")
		out[name+", start tags"] = tail(head, "<p><span>")
	}
	return out
}

// However the parser treats end tags, sanitizing stays linear: each form
// above finishes within 1 s and 64 MiB of allocation, accepted or refused
// with a sentinel, and the worst case is logged for the PR. A well-formed
// block of the same size is accepted.
func TestOpenFormattingIsBounded(t *testing.T) {
	var worstTime time.Duration
	var worstAlloc uint64
	var worstName string
	for name, in := range formattingAttacks() {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, err := testZ.Sanitize(in)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		alloc := after.TotalAlloc - before.TotalAlloc
		if err != nil && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrTooDeep) && !errors.Is(err, ErrTooComplex) {
			t.Errorf("%s: %v", name, err)
		}
		// Time is checked on a plain build only (bin/ci runs this test so):
		// the race detector slows the parser about tenfold.
		if !raceEnabled && took > time.Second || alloc > 64<<20 {
			t.Errorf("%s (%d bytes): %s and %d MiB", name, len(in), took, alloc>>20)
		}
		if alloc > worstAlloc {
			worstAlloc, worstTime, worstName = alloc, took, name
		}
	}
	t.Logf("worst case: %q, %s and %.1f MiB allocated", worstName, worstTime.Round(time.Millisecond), float64(worstAlloc)/(1<<20))
	var fine strings.Builder
	for i := 0; fine.Len() < MaxBytes*3/4; i++ {
		fmt.Fprintf(&fine, "<p><b>bold %d</b> and <a href=\"https://x.example/%d\" title=\"t\">a link</a> <em>with <strong>nesting</strong></em></p>", i, i)
	}
	if _, err := testZ.Sanitize(fine.String()); err != nil {
		t.Fatalf("a well-formed %d-byte block is refused: %v", fine.Len(), err)
	}
}

// forbiddenInPrepared are the tags the parser must never get from prepare:
// a formatting element under its own name, foreign content, and the
// document tags.
var forbiddenInPrepared = map[string]bool{"svg": true, "math": true, "html": true, "head": true, "body": true, "frameset": true}

// checkPrepared tokenizes prepare's output: it holds no tag the parser
// must not get, and prepare changes nothing on it.
func checkPrepared(t *testing.T, in string) {
	t.Helper()
	out, err := prepare(in, map[string]int{}, 2*maxTags)
	if err != nil {
		return
	}
	tok := html.NewTokenizer(strings.NewReader(out))
	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken || tt == html.EndTagToken {
			name, _ := tok.TagName()
			if formatting[string(name)] || forbiddenInPrepared[string(name)] {
				t.Fatalf("prepare(%q) = %q holds <%s>", in, out, name)
			}
		}
	}
	if again, _ := prepare(out, map[string]int{}, 4*maxTags); again != out {
		t.Fatalf("prepare isn't idempotent: %q -> %q -> %q", in, out, again)
	}
}

// The joins the round-2 review found, and their kin, come out as text.
func TestPrepareNeverJoinsText(t *testing.T) {
	for in, want := range map[string]string{
		"x <<svg/>b a=1>y":           "x &lt;b a=1&gt;y",
		"x <<body>b a=1>y":           "x &lt;b a=1&gt;y",
		"<<math></math>script>x":     "&lt;script&gt;x",
		"<<!---->b>y":                "&lt;b&gt;y",
		"<<body>svg>x":               "&lt;svg&gt;x",
		"<<body>style>x":             "&lt;style&gt;x",
		"a &amp; b &lt;c&gt;":        "a &amp; b &lt;c&gt;",
		"<style>a<b</style><p>x</p>": "<style>a<b</style><p>x</p>",
	} {
		if got, _ := prepare(in, map[string]int{}, 2*maxTags); got != want {
			t.Errorf("prepare(%q) = %q, want %q", in, got, want)
		}
		checkPrepared(t, in)
	}
	// An svg left open drops the rest of the block, and the report says so
	// (#316 review L4).
	got, err := testZ.Sanitize(`a<svg><style><b>x</svg>y`)
	if err != nil || got.HTML != "a" || !strings.Contains(fmt.Sprint(got.Removed), "content after an unclosed svg") {
		t.Fatalf("unclosed svg: %q %+v %v", got.HTML, got.Removed, err)
	}
}

// Ordinary HTML that leaves end tags implied is accepted (#316 review
// round 3, M2), and the tag cap is exact.
func TestImpliedEndTagsAndTheTagCap(t *testing.T) {
	var rows, lists, defs, tables strings.Builder
	rows.WriteString("<table><tr><th>a<th>b")
	for i := range 300 {
		fmt.Fprintf(&rows, "<tr><td>row %d<td>%d", i, i)
		fmt.Fprintf(&lists, "<h3>Item %d</h3><ul><li>a<li>b</ul>", i)
		fmt.Fprintf(&defs, "<dl><dt>term %d<dd>def</dl>", i)
		fmt.Fprintf(&tables, "<table><tr><td>%d</table>", i)
	}
	rows.WriteString("</table>")
	for name, in := range map[string]string{"300 rows": rows.String(), "300 lists": lists.String(), "300 definition lists": defs.String(), "300 tables": tables.String()} {
		if _, err := testZ.Sanitize(in); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	at := strings.Repeat("<br>", maxTags)
	if _, err := testZ.Sanitize(at); err != nil {
		t.Fatalf("%d tags: %v", maxTags, err)
	}
	if _, err := testZ.Sanitize(at + "<br>"); !errors.Is(err, ErrTooComplex) {
		t.Fatalf("%d tags: %v", maxTags+1, err)
	}
}

// The fragment parser drops html, head, body and frameset start tags by
// itself; the report still says they and their attributes went (#316
// review L1). A details element is open whatever open's value (L2).
func TestDroppedByTheParserIsReported(t *testing.T) {
	got, err := testZ.Sanitize(`<body onload="fetch(1)">x<frameset onload="fetch(2)"></frameset><html lang="x"><head>`)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, r := range got.Removed {
		seen[r.What] = r.Count
	}
	if seen["body"] != 1 || seen["frameset"] != 1 || seen["html"] != 1 || seen["head"] != 1 || seen["attribute onload"] != 2 || seen["attribute lang"] != 1 {
		t.Fatalf("report: %+v (html %q)", got.Removed, got.HTML)
	}
	for _, in := range []string{`<details open="open">d</details>`, `<details open="">d</details>`, `<details OPEN=false>d</details>`} {
		if got, err := testZ.Sanitize(in); err != nil || got.HTML != `<details open="">d</details>` {
			t.Fatalf("%s: %q %v", in, got.HTML, err)
		}
	}
}

// Every error Sanitize returns is one of its sentinels, so the tool can
// always map it to limit.exceeded or input.invalid.
func TestErrorsAreClassified(t *testing.T) {
	for _, in := range []string{strings.Repeat("<div>", 600), strings.Repeat("<blockquote>", 300), "\xff", strings.Repeat("a", MaxBytes+1)} {
		_, err := testZ.Sanitize(in)
		if !errors.Is(err, ErrTooDeep) && !errors.Is(err, ErrInvalidUTF8) && !errors.Is(err, ErrTooLarge) {
			t.Fatalf("%.20q: unclassified %v", in, err)
		}
	}
}

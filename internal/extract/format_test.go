package extract

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Content can't forge structure: a line starting with '#' or '\' is
// escaped, and a form feed or other control character becomes a space.
func TestContentCannotForgeStructure(t *testing.T) {
	var w builder
	w.heading(2, "Real heading")
	w.line("# not a heading")
	w.line(`\# already escaped`)
	w.line("a\fb")
	w.line("tab\there\x00nul sep")
	got := w.result().Text
	want := "## Real heading\n\\# not a heading\n\\\\# already escaped\na b\ntab here nul sep"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if h := Headings(got); len(h) != 1 || h[0].Title != "Real heading" || h[0].Level != 2 {
		t.Fatalf("headings %+v", h)
	}
}

func TestHeadingsCarryOffsetsAndPages(t *testing.T) {
	var w builder
	w.page()
	w.heading(1, "Café")
	w.line("é")
	w.page()
	w.heading(2, "Second")
	got := Headings(w.result().Text)
	want := []Heading{{Level: 1, Title: "Café", Offset: 0, Page: 1}, {Level: 2, Title: "Second", Offset: 9, Page: 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if r := w.result(); r.Pages != 2 || strings.Count(r.Text, "\f") != 1 {
		t.Fatalf("pages %d text %q", r.Pages, r.Text)
	}
}

// Text stops at MaxText on a line boundary, or within a line too long for
// the rest at a rune boundary, and says it was cut.
func TestTextStopsAtMaxText(t *testing.T) {
	var w builder
	line := strings.Repeat("é", 1000)
	for !w.full {
		w.line(line)
	}
	r := w.result()
	if !r.Truncated || len(r.Text) > MaxText || !utf8.ValidString(r.Text) {
		t.Fatalf("truncated %v, %d bytes, valid %v", r.Truncated, len(r.Text), utf8.ValidString(r.Text))
	}
	var one builder
	one.line(strings.Repeat("ü", MaxText))
	if r := one.result(); !r.Truncated || len(r.Text) == 0 || len(r.Text) > MaxText || !utf8.ValidString(r.Text) {
		t.Fatalf("one long line: truncated %v, %d bytes", r.Truncated, len(r.Text))
	}
}

func TestPlainAndMarkdown(t *testing.T) {
	md := "# Title #\n\n```\n# inside a fence\n```\n#hashtag\n  ## Indented\n####### seven\n"
	got := plainText([]byte(md), nil, true).Text
	want := "# Title\n```\n\\# inside a fence\n```\n\\#hashtag\n## Indented\n\\####### seven"
	if got != want {
		t.Fatalf("markdown: got %q\nwant %q", got, want)
	}
	if got := plainText([]byte("# no headings in plain text"), nil, false).Text; got != `\# no headings in plain text` {
		t.Fatalf("plain: %q", got)
	}
	latin1 := []byte("caf\xe9")
	if got := plainText(latin1, map[string]string{"charset": "iso-8859-1"}, false).Text; got != "café" {
		t.Fatalf("charset: %q", got)
	}
	if got := plainText([]byte("\xef\xbb\xbfbom"), nil, false).Text; got != "bom" {
		t.Fatalf("bom: %q", got)
	}
	if got := plainText([]byte("bad \xff byte"), nil, false).Text; got != "bad � byte" {
		t.Fatalf("invalid utf-8: %q", got)
	}
}

func TestHTMLKeepsStructure(t *testing.T) {
	page := `<body><nav>menu</nav><article><h1>Title</h1><p>One <b>bold</b> line</p>
<pre>a
b</pre><ul><li>item</li></ul><table><tr><td>x</td><td>y</td></tr></table>
<script>evil()</script><div class="share">share me</div></article><footer>foot</footer></body>`
	got, err := htmlText([]byte(page), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	want := "# Title\nOne bold line\na\nb\n- item\nx y"
	if got.Text != want {
		t.Fatalf("got %q\nwant %q", got.Text, want)
	}
}

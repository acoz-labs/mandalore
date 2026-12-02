package holotable

import (
	"bytes"
	"html/template"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/holotable/sanitize"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// The stylesheet's ".content ." selectors are exactly the class names the
// sanitizer keeps.
func TestStylesheetClassesAreTheSanitizers(t *testing.T) {
	a, err := LoadAssets()
	if err != nil {
		t.Fatal(err)
	}
	css := string(a.Files["page.css"].Data)
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`\.content \.([a-z0-9-]+)`).FindAllStringSubmatch(css, -1) {
		seen[m[1]] = true
	}
	var got []string
	for c := range seen {
		got = append(got, c)
	}
	want := append([]string(nil), sanitize.Classes...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("stylesheet classes %v, sanitizer classes %v", got, want)
	}
}

// Every asset's type comes from the table; the digest names them all and
// changes with any byte.
func TestAssets(t *testing.T) {
	a, err := LoadAssets()
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Digest) != 16 || a.Base() != "/h/"+a.Digest+"/" {
		t.Fatalf("digest %q", a.Digest)
	}
	for name, f := range a.Files {
		if f.ContentType != contentTypes[path.Ext(name)] || f.ContentType == "" {
			t.Errorf("%s: %q", name, f.ContentType)
		}
	}
	for _, need := range []string{"page.js", "page.css"} {
		if _, ok := a.Files[need]; !ok {
			t.Errorf("no %s", need)
		}
	}
	// The page script builds no selector, URL or markup from content.
	js := string(a.Files["page.js"].Data)
	for _, bad := range []string{"eval(", "new Function", "insertAdjacentHTML", "outerHTML =", "document.write", "setTimeout(\"", "innerHTML = b", "innerHTML = data", "location ="} {
		if strings.Contains(js, bad) {
			t.Errorf("page.js uses %q", bad)
		}
	}
	if strings.Count(js, ".innerHTML =") != 1 || !strings.Contains(js, `t.innerHTML = html; // sanitized on the server; a template runs nothing`) {
		t.Error("page.js puts HTML in anywhere but a template")
	}
}

// A stream past the per-session limit closes the session's oldest; past
// the server's, the server's oldest; CloseAll ends every one and any
// opened after it.
func TestHubLimits(t *testing.T) {
	var h Hub
	var first []*Stream
	for range MaxStreamsPerSession {
		first = append(first, h.Subscribe("s1"))
	}
	extra := h.Subscribe("s1")
	select {
	case <-first[0].Done:
	default:
		t.Fatal("the session's oldest stream stayed open")
	}
	if h.Open() != MaxStreamsPerSession {
		t.Fatalf("open %d", h.Open())
	}
	for i := 0; h.Open() < MaxStreams; i++ {
		h.Subscribe("s" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	h.Subscribe("late")
	select {
	case <-first[1].Done:
	default:
		t.Fatal("the server's oldest stream stayed open")
	}
	h.Notify()
	select {
	case <-extra.Wake:
	default:
		t.Fatal("Notify didn't wake a stream")
	}
	h.CloseAll()
	if h.Open() != 0 {
		t.Fatalf("open after CloseAll: %d", h.Open())
	}
	select {
	case <-h.Subscribe("after").Done:
	default:
		t.Fatal("a stream opened after CloseAll stayed open")
	}
}

// External links get their host as text after them; the server's own
// paths don't.
func TestLabelLinks(t *testing.T) {
	got := LabelLinks(`<p><a href="https://x.example/a" rel="noopener noreferrer">bank.example</a> and <a href="/p/puck-01jdq5x8k2m4n6p8r0s2t4v6w8" rel="noopener noreferrer">here</a></p>`)
	want := `<p><a href="https://x.example/a" rel="noopener noreferrer">bank.example</a><span class="host-label">x.example</span> and <a href="/p/puck-01jdq5x8k2m4n6p8r0s2t4v6w8" rel="noopener noreferrer">here</a></p>`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// The template escapes every piece of signet text; only a block's
// sanitized HTML goes in as markup.
func TestPageEscapesSignetText(t *testing.T) {
	x := `<script>alert(1)</script>`
	notes := x
	var b bytes.Buffer
	err := Render(&b, Page{Nonce: "n", CSRF: `"><script>`, AssetBase: "/h/0123456789abcdef/", PuckID: "puck-x", Title: x, Blocks: []Block{
		{ID: x, Type: "record", Record: &memory.RecordView{State: "visible", Heads: []memory.RecordHead{{Summary: x, Body: x, Actor: x, Harness: x, At: x}}}},
		{ID: "b", Type: "todos", Todos: []memory.Todo{{TodoID: x, VersionID: x, Title: x, Notes: &notes}}},
		{ID: "c", Type: "html", HTML: template.HTML("<p>kept</p>")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.Count(out, "<script") != 1 || !strings.Contains(out, `<p>kept</p>`) {
		t.Fatalf("page: %s", out)
	}
}

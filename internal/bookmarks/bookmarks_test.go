package bookmarks

import (
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A synthetic export in the Netscape format, as browsers and bookmark
// managers write it.
const export = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
    <DT><H3 ADD_DATE="1700000000">Orchard</H3>
    <DL><p>
        <DT><A HREF="https://Example.COM/Pruning/" ADD_DATE="1700000001" TAGS="pruning, winter">Pruning &amp; training</A>
        <DD>Cut back to an outward bud.
        <DT><H3>Grafting</H3>
        <DL><p>
            <DT><A HREF="http://example.org:80/whip">Whip graft</A>
        </DL><p>
        <DT><A HREF="https://example.com/Pruning">A duplicate</A>
        <DT><A HREF="javascript:alert(1)">Bookmarklet</A>
        <DT><A HREF="data:text/html,hi">Data</A>
        <DT><A HREF="file:///etc/hosts">File</A>
        <DT><A HREF="https://user:secret@example.com/private">With a password</A>
        <DT><A HREF="https://">No host</A>
    </DL><p>
    <DT><A HREF="https://example.com/">The root</A>
    <DT><A HREF="https://example.com/untitled"></A>
</DL><p>
`

func TestParseExport(t *testing.T) {
	r, err := Parse(strings.NewReader(export))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Bookmarks) != 4 {
		t.Fatalf("bookmarks %+v", r.Bookmarks)
	}
	first := r.Bookmarks[0]
	if first.URL != "https://example.com/Pruning" || first.Title != "Pruning & training" || strings.Join(first.Folder, "/") != "Orchard" ||
		strings.Join(first.Tags, "|") != "pruning|winter" || first.Note != "Cut back to an outward bud." {
		t.Fatalf("first %+v", first)
	}
	if first.Text() != "https://example.com/Pruning\nFolder: Orchard\nTags: pruning, winter\nCut back to an outward bud." {
		t.Fatalf("text %q", first.Text())
	}
	if g := r.Bookmarks[1]; g.URL != "http://example.org/whip" || strings.Join(g.Folder, "/") != "Orchard/Grafting" || g.Note != "" {
		t.Fatalf("nested %+v", g)
	}
	if root := r.Bookmarks[2]; root.URL != "https://example.com" || len(root.Folder) != 0 {
		t.Fatalf("root %+v", root)
	}
	if u := r.Bookmarks[3]; u.Title != "https://example.com/untitled" {
		t.Fatalf("untitled %+v", u)
	}
	if r.Duplicates != 1 || r.Skipped["scheme"] != 3 || r.Skipped["user info"] != 1 || r.Skipped["invalid"] != 1 {
		t.Fatalf("counts %d %v", r.Duplicates, r.Skipped)
	}
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"HTTPS://Example.COM:443/A/b/":  "https://example.com/A/b",
		"http://example.com:8080/x?q=1": "http://example.com:8080/x?q=1",
		"https://[2001:DB8::1]:443/":    "https://[2001:db8::1]",
		"https://example.com/a#Part":    "https://example.com/a#Part",
		"https://example.com/a%2F":      "https://example.com/a%2F",
		"https://example.com/a%2F/":     "https://example.com/a%2F",
	} {
		if got, reason := Normalize(in); got != want || reason != "" {
			t.Errorf("%s: %q %q", in, got, reason)
		}
	}
	for in, reason := range map[string]string{"ftp://example.com/": "scheme", "https://u@example.com/": "user info", "%zz": "invalid", "": "invalid",
		"https://example.com/" + strings.Repeat("a", MaxURLBytes): "invalid"} {
		if _, got := Normalize(in); got != reason {
			t.Errorf("%q: %q, want %q", in, got, reason)
		}
	}
}

// Hostile input stays within the parser's bounds, or is refused whole.
func TestParseBounds(t *testing.T) {
	deep := strings.Repeat("<DL><p>", MaxDepth+1)
	if _, err := Parse(strings.NewReader(deep)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("depth %d: %v", MaxDepth+1, err)
	}
	if _, err := Parse(strings.NewReader(strings.Repeat("<DL><p>", MaxDepth))); err != nil {
		t.Errorf("depth %d: %v", MaxDepth, err)
	}
	var many strings.Builder
	for i := range MaxBookmarks + 1 {
		many.WriteString(`<DT><A HREF="https://example.com/` + strconv.Itoa(i) + `">b</A>` + "\n")
	}
	if _, err := Parse(strings.NewReader(many.String())); !errors.Is(err, ErrTooLarge) {
		t.Errorf("%d bookmarks: %v", MaxBookmarks+1, err)
	}
	if r, err := Parse(strings.NewReader(strings.Repeat(`<DT><A HREF="https://example.com/same">b</A>`, MaxBookmarks+1))); err != nil || len(r.Bookmarks) != 1 || r.Duplicates != MaxBookmarks {
		t.Errorf("duplicates don't count against the cap: %v", err)
	}
	if _, err := Parse(strings.NewReader(strings.Repeat(" ", MaxFileBytes+1))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a file over %d bytes: %v", MaxFileBytes, err)
	}
	if _, err := Parse(strings.NewReader(`<A HREF="https://example.com/` + strings.Repeat("a", 2<<20) + `">`)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a 2 MiB tag: %v", err)
	}
	long := `<DT><A HREF="https://example.com/x">` + strings.Repeat("é", 1000) + "‮\x07</A><DD>" + strings.Repeat("n", 9000)
	r, err := Parse(strings.NewReader(long))
	if err != nil || len(r.Bookmarks[0].Title) > MaxTitleBytes || len(r.Bookmarks[0].Note) > MaxNoteBytes || strings.ContainsAny(r.Bookmarks[0].Title, "‮\x07") {
		t.Fatalf("cut: %v %d %d", err, len(r.Bookmarks[0].Title), len(r.Bookmarks[0].Note))
	}
}

// The package can't reach the network: it imports no network package.
func TestImportsNoNetworkPackage(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			name, _ := strconv.Unquote(spec.Path.Value)
			if name == "net" || strings.HasPrefix(name, "net/") && name != "net/url" || name == "os/exec" || strings.HasPrefix(name, "github.com/acoz-labs/") {
				t.Errorf("%s imports %s", f, name)
			}
		}
	}
}

// A deep folder chain doesn't multiply into every bookmark: the folder
// line keeps the innermost folders within its cap.
func TestDeepFoldersStayBounded(t *testing.T) {
	var b strings.Builder
	for i := range MaxDepth - 1 {
		b.WriteString("<DT><H3>" + strconv.Itoa(i) + strings.Repeat("f", 500) + "</H3><DL><p>")
	}
	for i := range 100 {
		b.WriteString(`<DT><A HREF="https://example.com/` + strconv.Itoa(i) + `">b</A>`)
	}
	r, err := Parse(strings.NewReader(b.String()))
	if err != nil || len(r.Bookmarks) != 100 {
		t.Fatalf("%v %d", err, len(r.Bookmarks))
	}
	text := r.Bookmarks[0].Text()
	if len(text) > MaxTextBytes || len(text) > 2048 || !strings.Contains(text, strconv.Itoa(MaxDepth-2)+"fff") {
		t.Fatalf("text of %d bytes, innermost folder kept %v", len(text), strings.Contains(text, strconv.Itoa(MaxDepth-2)+"fff"))
	}
}

// An unclosed link's text doesn't spill into the next folder's name, and
// entities are decoded once.
func TestParserState(t *testing.T) {
	r, err := Parse(strings.NewReader(`<DL><p><DT><A HREF="https://example.com/a">one<DT><H3>Folder</H3><DL><p><DT><A HREF="https://example.com/b">&amp;lt;b&amp;gt;</A></DL></DL>`))
	if err != nil || len(r.Bookmarks) != 2 {
		t.Fatalf("%v %+v", err, r.Bookmarks)
	}
	if r.Bookmarks[0].Title != "one" || strings.Join(r.Bookmarks[1].Folder, "/") != "Folder" || r.Bookmarks[1].Title != "&lt;b&gt;" {
		t.Fatalf("%+v", r.Bookmarks)
	}
}

// A read error says the file can't be read, never its path.
func TestUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := Parse(f); !errors.Is(err, ErrUnreadable) || strings.Contains(err.Error(), dir) {
		t.Fatalf("%v", err)
	}
}

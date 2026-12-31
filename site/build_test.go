package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func notes(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "docs", "releases")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func section(date string, entries ...string) string {
	text := "# Notes\n\nWords.\n\n" + releaseHeading + "\n\n"
	if date != "" {
		text += "Published: " + date + "\n\n"
	}
	return text + "- " + strings.Join(entries, "\n- ") + "\n"
}

func TestTheRepositorysPage(t *testing.T) {
	s, err := buildSite("..")
	if err != nil {
		t.Fatal(err)
	}
	again, err := buildSite("..")
	if err != nil || !reflect.DeepEqual(s.files, again.files) {
		t.Fatalf("two builds of one checkout differ: %v", err)
	}
	if got := sum([]byte(setupPrompt)); got != "c676889046e35ba6df899cf4903e765371af1a49b3a6edaa7461e7b9ed43e365" {
		t.Errorf("the setup prompt changed: sha256 %s", got)
	}
	html := string(s.files["/index.html"])
	current := s.releases[0].Version
	for _, want := range []string{
		"sh install.sh " + current,
		"/releases/download/v" + current + "/install.sh",
		`<link rel="canonical" href="https://mandalore.acoz.dev/" />`,
		`content="https://mandalore.acoz.dev/mandalore/social.png"`,
		`<a href="https://acoz.dev">by Acoz Labs</a>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if n := strings.Count(html, "Current release"); n != 1 {
		t.Errorf("%d releases are marked current", n)
	}
	if n := strings.Count(html, `<article class="release-entry"`); n != len(s.releases) {
		t.Errorf("the page has %d releases of %d", n, len(s.releases))
	}
	for _, id := range []string{"story", "install", "hyperdrive", "step-by-step", "changelog", "from-2x"} {
		if strings.Count(html, ` id="`+id+`"`) != 1 {
			t.Errorf("the page doesn't have one #%s", id)
		}
	}
	// What a release removed is named only in the changelog.
	start := strings.Index(html, `id="changelog"`)
	end := start + strings.Index(html[start:], "</section>")
	if gone := regexp.MustCompile(`(?i)canvas|\bboards?\b|whiteboard|puck|excalidraw|holotable`).FindString(html[:start] + html[end:]); gone != "" {
		t.Errorf("%q is named outside the changelog", gone)
	}
	body := html[strings.Index(html, "<body"):start]
	if gone := regexp.MustCompile(`Codex|\bPi\b|Git[- ]backed|Razor Crest|mandalore menu|Hyperdrive`).FindString(body); gone != "" {
		t.Errorf("%q is named before the changelog", gone)
	}
	// Every local address the page or its styles use is a file of the build.
	for _, text := range []string{html, string(s.files["/404.html"]), string(s.files["/mandalore.css"])} {
		for _, before := range []string{`href="/`, `src="/`, `url('/`, `url("/`, `url(/`} {
			for _, rest := range strings.Split(text, before)[1:] {
				name := "/" + rest[:strings.IndexAny(rest, `"')`)]
				if _, ok := s.files[name]; !ok && name != "/" {
					t.Errorf("the page uses %s, which the build doesn't have", name)
				}
			}
		}
	}
}

func TestReleasesComeFromTheirNotes(t *testing.T) {
	root := notes(t, map[string]string{
		"4.9.0.md": section("2026-02-01", "Nine."), "4.10.0.md": section("2026-03-01", "Ten & <more>."),
		"4.11.0.md": section("", "Not out yet."), "5.0.0.md": "# Notes only\n",
		"unreleased.md": "- not read", "4.10.0-notes.md": "not read",
	})
	s, err := buildSite(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.releases[0].Version != "4.10.0" || len(s.releases) != 2 || !reflect.DeepEqual(s.undated, []string{"4.11.0", "5.0.0"}) {
		t.Fatalf("releases %v, undated %v", s.releases, s.undated)
	}
	html := string(s.files["/index.html"])
	if strings.Contains(html, "Not out yet") || strings.Contains(html, "4.11.0") {
		t.Error("the page shows an unpublished release")
	}
	if !strings.Contains(html, "Ten &amp; &lt;more&gt;.") || !strings.Contains(html, "March 1, 2026") {
		t.Error("an entry or a date isn't shown as written")
	}
}

func TestBadNotesAreRefused(t *testing.T) {
	for name, text := range map[string]string{
		"not a day":        section("2026-02-30", "A."),
		"other date form":  section("1 March 2026", "A."),
		"no entry":         "x\n\n" + releaseHeading + "\n\nPublished: 2026-01-01\n",
		"loose text":       section("2026-01-01", "A.") + "A stray line.\n",
		"wrapped entry":    section("2026-01-01", "A line\n  that goes on."),
		"two dates":        section("2026-01-01", "A.") + "Published: 2026-01-02\n",
		"section twice":    section("2026-01-01", "A.") + "\n" + releaseHeading + "\n\n- B.\n",
		"text after it":    section("2026-01-01", "A.") + "\n## More\n",
		"no dated release": "# Notes\n",
	} {
		if _, err := buildSite(notes(t, map[string]string{"1.0.0.md": text})); err == nil {
			t.Errorf("%s: built", name)
		}
	}
	if _, err := buildSite(notes(t, map[string]string{"01.0.0.md": section("2026-01-01", "A.")})); err == nil {
		t.Error("a file name that isn't a version: built")
	}
}

func TestCompareReleases(t *testing.T) {
	dated := []release{{Version: "4.0.0", Date: "2026-01-02"}, {Version: "3.0.0", Date: "2026-01-01"}}
	github := []published{{Version: "4.0.0", Date: "2026-01-02"}, {Version: "3.0.0", Date: "2026-01-01"}}
	if got := compareReleases(dated, nil, github); got != nil {
		t.Fatalf("equal lists: %v", got)
	}
	for name, c := range map[string]struct {
		dated   []release
		undated []string
		github  []published
		want    []string
	}{
		"published, undated here":  {dated, []string{"4.1.0"}, append([]published{{Version: "4.1.0", Date: "2026-02-01"}}, github...), []string{"4.1.0 is published but undated here", "Published: 2026-02-01"}},
		"published, no file here":  {dated, nil, append([]published{{Version: "2.5.2", Date: "2026-02-01"}}, github...), []string{"2.5.2 is published but has no notes here", "v2.5.2", "2.x branch"}},
		"dated, not on GitHub":     {append([]release{{Version: "4.1.0", Date: "2026-02-01"}}, dated...), nil, github, []string{"4.1.0 has a publication date here"}},
		"published on another day": {dated, nil, []published{{Version: "4.0.0", Date: "2026-01-03"}, github[1]}, []string{"4.0.0 was published on 2026-01-03"}},
	} {
		got := compareReleases(c.dated, c.undated, c.github)
		if len(got) != 1 {
			t.Errorf("%s: %v", name, got)
			continue
		}
		for _, want := range c.want {
			if !strings.Contains(got[0], want) {
				t.Errorf("%s: %q lacks %q", name, got[0], want)
			}
		}
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	if got := latestPublished([]published{{Version: "4.0.0", at: day(1)}, {Version: "2.5.2", at: day(2)}}); got.Version != "2.5.2" {
		t.Errorf("latest published: %s", got.Version)
	}
}

// The sample is the end of the old page as a browser got it on 2026-12-30,
// with only its site token replaced.
func TestOnlyCloudflaresScriptIsAllowed(t *testing.T) {
	tail, err := os.ReadFile("testdata/live-tail.html")
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.Index(tail, []byte("</body>"))
	tag := string(tail[:end])
	build := "<body><p>Page</p>\n  </body>\n</html>\n"
	with := func(added string) []byte { return []byte(strings.Replace(build, "</body>", added+"</body>", 1)) }
	if rest, script := withoutAnalytics(with(tag)); string(rest) != build || script != strings.TrimSpace(tag) {
		t.Fatalf("the real sample isn't recognised: %q", rest)
	}
	if rest, script := withoutAnalytics([]byte(build)); string(rest) != build || script != "" {
		t.Error("a page without the script changed")
	}
	id := tag[strings.Index(tag, "beacon.min.js/")+len("beacon.min.js/") : strings.Index(tag, `" integrity`)]
	for name, bad := range map[string]string{
		"twice":              tag + tag,
		"another host":       strings.Replace(tag, "static.cloudflareinsights.com", "static.cloudflareinsights.com.example", 1),
		"another file":       strings.Replace(tag, "beacon.min.js", "other.js", 1),
		"dots in the path":   strings.Replace(tag, id, "..", 1),
		"escaped dots":       strings.Replace(tag, id, "%2e%2e", 1),
		"a query":            strings.Replace(tag, id, id+"?x=1", 1),
		"a fragment":         strings.Replace(tag, id, id+"#x", 1),
		"a deeper path":      strings.Replace(tag, id, id+"/x", 1),
		"two sources":        strings.Replace(tag, ` src=`, ` src="https://example.com/x.js" src=`, 1),
		"a source after":     strings.Replace(tag, ` crossorigin=`, ` src="https://example.com/x.js" crossorigin=`, 1),
		"no integrity":       tag[:strings.Index(tag, " integrity=")] + tag[strings.Index(tag, " data-cf-beacon"):],
		"another attribute":  strings.Replace(tag, ` crossorigin=`, ` onload="x()" crossorigin=`, 1),
		"content":            strings.Replace(tag, "></script>", ">x()</script>", 1),
		"a quote in options": strings.Replace(tag, `"r":1`, `"r":1}' onload='x()`, 1),
		"no newline":         strings.TrimSuffix(tag, "\n"),
		"text after it":      tag + " ",
	} {
		if bad == tag {
			t.Fatalf("%s: the case changes nothing", name)
		}
		if rest, _ := withoutAnalytics(with(bad)); string(rest) == build {
			t.Errorf("%s: accepted", name)
		}
	}
	elsewhere := strings.Replace(build, "<p>", tag+"<p>", 1)
	if rest, _ := withoutAnalytics([]byte(elsewhere)); string(rest) != elsewhere {
		t.Error("a script elsewhere in the page: accepted")
	}
}

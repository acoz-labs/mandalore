package extract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// page is one page of a synthetic set with its expected text.
type page struct {
	name, mediaType string
	data            []byte
	want            string
}

func loadSet(t *testing.T, dir string) []page {
	t.Helper()
	types := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, "pages.json")); err == nil {
		if err := json.Unmarshal(b, &types); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.*"))
	if err != nil {
		t.Fatal(err)
	}
	var out []page
	for _, f := range files {
		ext := filepath.Ext(f)
		mt := map[string]string{".html": "text/html", ".pdf": "application/pdf"}[ext]
		if mt == "" {
			continue
		}
		if v := types[filepath.Base(f)]; v != "" {
			mt = v
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(strings.TrimSuffix(f, ext) + ".want.md")
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page{filepath.Base(f), mt, data, string(want)})
	}
	if len(out) == 0 {
		t.Fatal("no pages in " + dir)
	}
	return out
}

func headingTitles(text string) []string {
	var out []string
	for _, h := range Headings(text) {
		out = append(out, h.Title)
	}
	return out
}

// TestPageSet holds the chosen extractors to their score on the
// synthetic page set (note 12's build decisions; mean precision 0.990 and
// recall 1.000 when chosen): every page's recall stays at least 0.99,
// HTML precision at least 0.85 per page and 0.97 on average, PDF
// precision at least 0.99, every expected heading is found, and every
// PDF has its pages.
func TestPageSet(t *testing.T) {
	plainBuildOnly(t)
	var sumP, sumR float64
	pages := loadSet(t, "testdata/pages")
	for _, p := range pages {
		got, err := run(p.mediaType, p.data, cacheDir)
		if err != nil {
			t.Errorf("%s: %v", p.name, err)
			continue
		}
		precision, recall := score(got.Text, p.want)
		sumP += precision
		sumR += recall
		t.Logf("%-32s precision %.2f recall %.2f", p.name, precision, recall)
		floor := 0.85
		if p.mediaType == "application/pdf" {
			floor = 0.99
			if want := strings.Count(p.want, "\f") + 1; got.Pages != want {
				t.Errorf("%s: %d pages, want %d", p.name, got.Pages, want)
			}
		}
		if recall < 0.99 || precision < floor {
			t.Errorf("%s: precision %.2f recall %.2f\n%s", p.name, precision, recall, got.Text)
		}
		for _, h := range headingTitles(p.want) {
			if !slices.Contains(headingTitles(got.Text), h) {
				t.Errorf("%s: heading %q not found", p.name, h)
			}
		}
	}
	if mean := sumP / float64(len(pages)); mean < 0.97 {
		t.Errorf("mean precision %.3f, below 0.97", mean)
	}
	t.Logf("mean precision %.3f recall %.3f over %d pages", sumP/float64(len(pages)), sumR/float64(len(pages)), len(pages))
}

// TestHeldOutPages scores the HTML extractor on pages written after it,
// which it was never tuned on. It keeps everything (recall 1.00 when
// chosen) and lets some boilerplate in (mean precision 0.80); the floors
// catch a change that loses content or lets in much more.
func TestHeldOutPages(t *testing.T) {
	plainBuildOnly(t)
	var sumP, sumR float64
	pages := loadSet(t, "testdata/heldout")
	for _, p := range pages {
		got, err := run(p.mediaType, p.data, cacheDir)
		if err != nil {
			t.Fatalf("%s: %v", p.name, err)
		}
		precision, recall := score(got.Text, p.want)
		sumP += precision
		sumR += recall
		t.Logf("%-32s precision %.2f recall %.2f", p.name, precision, recall)
		if recall < 0.99 {
			t.Errorf("%s: recall %.2f\n%s", p.name, recall, got.Text)
		}
	}
	if mean := sumP / float64(len(pages)); mean < 0.75 {
		t.Errorf("mean precision %.3f, below 0.75", mean)
	}
	t.Logf("mean precision %.3f recall %.3f over %d pages", sumP/float64(len(pages)), sumR/float64(len(pages)), len(pages))
}

package memory

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func bookmarkItems(n int) []BookmarkImport {
	out := make([]BookmarkImport, n)
	for i := range out {
		out[i] = BookmarkImport{URL: fmt.Sprintf("https://example.com/b/%d", i), Title: fmt.Sprintf("Bookmark %d", i)}
	}
	out[0].Text = "Folder: Orchard › Grafting\nTags: whip"
	return out
}

// An import makes a bookmark chain code per URL and one record citing
// them all; a second import reuses them, and a removed one is replaced.
func TestImportBookmarks(t *testing.T) {
	s := sqliteService(t).Typed()
	items := bookmarkItems(25)
	first, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-02", items)
	if err != nil {
		t.Fatal(err)
	}
	if first.Created != 25 || first.Reused != 0 {
		t.Fatalf("first %+v", first)
	}
	cites := citesOf(t, s, first.RevisionID)
	if len(cites) != 25 || cites[0].Locator.Start != nil || cites[0].Quote != nil {
		t.Fatalf("the record cites %d", len(cites))
	}
	view, err := s.GetChaincode(cites[0].ChaincodeID, 5, 0, 4096)
	if err != nil || view.Kind != "bookmark" || view.SHA256 != nil || view.Origin != "imported" || len(view.Captures) != 1 || !view.Captures[0].Claimed || view.Text == nil {
		t.Fatalf("bookmark %+v %v", view, err)
	}
	if hits, err := s.SearchChaincodes("grafting whip", 5); err != nil || len(hits) != 1 {
		t.Fatalf("search %+v %v", hits, err)
	}
	removeChaincode(t, s, cites[1].ChaincodeID)
	again, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-03", items)
	if err != nil || again.Created != 1 || again.Reused != 24 || again.RecordID == first.RecordID {
		t.Fatalf("again %+v %v", again, err)
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check %+v %v", check, err)
	}
	indexExact(t, s)
	if _, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-03", nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty: %v", err)
	}
}

// 20,000 bookmarks import in one transaction within a measured bound.
func TestImportTwentyThousandBookmarks(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	s := sqliteService(t).Typed()
	start := time.Now()
	r, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-02", bookmarkItems(20000))
	took := time.Since(start)
	if err != nil || r.Created != 20000 {
		t.Fatalf("%+v %v", r, err)
	}
	t.Logf("20,000 bookmarks imported in %v", took)
	if took > 60*time.Second {
		t.Fatalf("20,000 bookmarks took %v, over 60 s", took)
	}
	start = time.Now()
	again, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-03", bookmarkItems(20000))
	t.Logf("re-imported in %v", time.Since(start))
	if err != nil || again.Reused != 20000 {
		t.Fatalf("%+v %v", again, err)
	}
}

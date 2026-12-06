package memory

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

func assertNotEmbedded(t *testing.T, s *Service, class string) {
	t.Helper()
	var queued int
	if err := s.store.db.db.Reader().QueryRow(`SELECT count(*) FROM embed_queue q JOIN search_items i ON i.item_id = q.item_id WHERE i.class = ?`, class).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Fatalf("%d %s pieces queued for embedding", queued, class)
	}
}

func saveAttachment(t *testing.T, s *Service, key string, w AttachmentWrite, text Extracted) AttachmentReceipt {
	t.Helper()
	r, err := s.SaveAttachmentIdempotent(key, w, text)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

func extracted(s string) Extracted { return Extracted{Text: &s} }

// attachment_save's contract: text stored once per content, kept across
// renames and returns to earlier bytes, archive and restore, stale, names.
func TestAttachmentSave(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	md := "text/markdown"
	first := []byte("# Plan\nPlant the hedge in March.")
	a := saveAttachment(t, s, "att-1", AttachmentWrite{Scope: &orchard, Name: str("notes/plan.md"), MediaType: &md, Content: first}, extracted("# Plan\nPlant the hedge in March."))
	if a.Text != "extracted" || a.Size != len(first) || a.SHA256 == nil {
		t.Fatalf("created %+v", a)
	}
	hits, err := s.SearchAttachments("hedge", &orchard, 10)
	if err != nil || len(hits) != 1 || hits[0].AttachmentID != a.AttachmentID || hits[0].Where != "notes/plan.md › Plan" {
		t.Fatalf("search %+v %v", hits, err)
	}
	// A rename keeps the text without copying it.
	b := saveAttachment(t, s, "att-2", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: a.VersionID, Name: str("notes/hedge.md")}, Extracted{})
	if b.Text != "kept" {
		t.Fatalf("rename %+v", b)
	}
	// New bytes get new text; going back to the first bytes reads the first text again.
	c := saveAttachment(t, s, "att-3", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: b.VersionID, Content: []byte("Prune in winter.")}, extracted("Prune in winter."))
	if c.Text != "extracted" {
		t.Fatalf("new content %+v", c)
	}
	if hits, _ := s.SearchAttachments("March", &orchard, 10); len(hits) != 0 {
		t.Fatalf("old text still searchable: %+v", hits)
	}
	if needs, err := s.AttachmentNeedsText(a.AttachmentID, *a.SHA256); err != nil || needs {
		t.Fatalf("the first bytes need text again: %v %v", needs, err)
	}
	d := saveAttachment(t, s, "att-4", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: c.VersionID, Content: first}, Extracted{})
	if d.Text != "kept" {
		t.Fatalf("back to the first bytes %+v", d)
	}
	var rows int
	if err := s.store.db.db.Reader().QueryRow("SELECT count(*) FROM attachment_text WHERE attachment_id = ?", a.AttachmentID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("attachment_text rows %d %v", rows, err)
	}
	// Archive: no pieces, not in prime's list; restoring needs content.
	e := saveAttachment(t, s, "att-5", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: d.VersionID, Archived: boolPtr(true)}, Extracted{})
	if !e.Archived || e.SHA256 != nil || e.Text != "none" {
		t.Fatalf("archived %+v", e)
	}
	if hits, _ := s.SearchAttachments("March", &orchard, 10); len(hits) != 0 {
		t.Fatalf("an archived attachment is searchable: %+v", hits)
	}
	if list, _ := s.BountyAttachments(orchard, 20); len(list) != 0 {
		t.Fatalf("an archived attachment is listed: %+v", list)
	}
	if _, err := s.SaveAttachmentIdempotent("att-6", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: e.VersionID, Archived: boolPtr(false)}, Extracted{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("restore without content: %v", err)
	}
	// Stale.
	if _, err := s.SaveAttachmentIdempotent("att-7", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: a.VersionID, Note: str("late")}, Extracted{}); !errors.Is(err, ErrItemStale) {
		t.Fatalf("stale: %v", err)
	}
	// A failed extraction stores no text and says so; saving the same bytes again tries again.
	f := saveAttachment(t, s, "att-8", AttachmentWrite{Scope: &orchard, Name: str("scan.pdf"), MediaType: str("application/pdf"), Content: []byte("%PDF-1.4 x")}, Extracted{Reason: "extract: limit (deadline)"})
	if f.Text != "failed" || !strings.Contains(f.TextReason, "deadline") {
		t.Fatalf("failed extraction %+v", f)
	}
	if needs, _ := s.AttachmentNeedsText(f.AttachmentID, *f.SHA256); !needs {
		t.Fatal("bytes whose extraction failed don't need text")
	}
	view, err := s.GetAttachment(a.AttachmentID, 0, 10, 0, 1024)
	if err != nil || view.VersionCount != 5 || !view.Archived || view.Text != nil {
		t.Fatalf("get %+v %v", view, err)
	}
	for _, name := range []string{"", "/abs", "../up", "a//b", "a/./b", "back\\slash", "tab\tname", strings.Repeat("n", MaxAttachmentNameBytes+1)} {
		if _, err := s.SaveAttachmentIdempotent("bad-"+name, AttachmentWrite{Scope: &orchard, Name: &name, MediaType: &md, Content: []byte("x")}, Extracted{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("name %q: %v", name, err)
		}
	}
	if _, err := s.SaveAttachmentIdempotent("bad-mt", AttachmentWrite{Scope: &orchard, Name: str("x"), MediaType: str("not a type"), Content: []byte("x")}, Extracted{}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("media type: %v", err)
	}
	if _, err := s.SaveAttachmentIdempotent("big", AttachmentWrite{Scope: &orchard, Name: str("x"), MediaType: &md, Content: make([]byte, MaxAttachmentBytes+1)}, Extracted{}); !errors.Is(err, ErrLimitExceeded) {
		t.Errorf("over 8 MiB: %v", err)
	}
	assertNotEmbedded(t, s, searchindex.ClassAttachment)
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check %+v %v", check, err)
	}
}

func boolPtr(b bool) *bool { return &b }

// Text pages stay on rune boundaries.
func TestTextPage(t *testing.T) {
	text := "aé" + strings.Repeat("ü", 10)
	p := textPage(text, 2, 3)
	if p.offset != 1 || p.text != "é" {
		t.Fatalf("%+v", p)
	}
	if p := textPage(text, 99, 4); p.text != "" || p.offset != len(text) {
		t.Fatalf("past the end %+v", p)
	}
}

// CheckDB finds misattributed text or a live todos block, which no save
// can make but an import or a damaged file could.
func TestItemRulesFindBrokenRows(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	p, err := s.SavePuckIdempotent("puck-1", PuckWrite{Scope: &orchard, Title: str("Page"), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>")}}})
	if err != nil {
		t.Fatal(err)
	}
	md := "text/markdown"
	at := saveAttachment(t, s, "att-1", AttachmentWrite{Scope: &orchard, Name: str("a.md"), MediaType: &md, Content: []byte("a")}, extracted("a"))
	other := saveAttachment(t, s, "att-2", AttachmentWrite{Scope: &orchard, Name: str("b.md"), MediaType: &md, Content: []byte("b")}, extracted("b"))
	err = s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('blk-todos', ?, 'todos', ?)`, p.PuckID, tx.WriteID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO block_versions (version_id, block_id, parent_id, position, removed, seq, write_id) VALUES ('bv-todos', 'blk-todos', NULL, 'z', 0, 99, ?)`, tx.WriteID); err != nil {
			return err
		}
		_, err = tx.ExecContext(bg, `INSERT INTO attachment_text (attachment_id, blob_sha256, version_id, text) VALUES (?, 'ff', ?, 'wrong')`, at.AttachmentID, other.VersionID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	check, err := CheckDB(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(check.Items, "\n")
	if check.OK() || !strings.Contains(joined, "blk-todos") || !strings.Contains(joined, at.AttachmentID) {
		t.Fatalf("broken rows not found: %+v", check.Items)
	}
}

// An attachment save's cost doesn't grow with the signet: changing one
// in a signet of 2,000 costs at most 2× as much as in one of 100. Single-goroutine, so it runs on a plain build in bin/ci's
// write-scaling step.
func TestItemSaveCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{100, 2000}
	services := make([]*Service, len(sizes))
	type target struct{ att, attVersion string }
	targets := make([]target, len(sizes))
	md := "text/markdown"
	for i, n := range sizes {
		s := scalingService(t).Typed()
		nameBounty(t, s, orchard)
		services[i] = s
		seedRecords(t, s, n/10)
		seedItems(t, s, n)
		at := saveAttachment(t, s, "target-att", AttachmentWrite{Scope: &orchard, Name: str("t.md"), MediaType: &md, Content: []byte("target")}, extracted("target"))
		targets[i] = target{at.AttachmentID, at.VersionID}
	}
	edit := func(i, round int) {
		tg := &targets[i]
		at, err := services[i].SaveAttachmentIdempotent(fmt.Sprintf("edit-att-%d-%06d", i, round), AttachmentWrite{AttachmentID: tg.att, BaseVersion: tg.attVersion, Note: str(fmt.Sprintf("note %d", round))}, Extracted{})
		if err != nil {
			t.Fatal(err)
		}
		tg.attVersion = at.VersionID
	}
	for i := range services {
		for k := range 3 {
			edit(i, 1000+k)
		}
	}
	const rounds, per = 9, 5
	each := make([][]time.Duration, len(sizes))
	for r := range rounds {
		for i := range services {
			start := time.Now()
			for k := range per {
				edit(i, r*per+k)
			}
			each[i] = append(each[i], time.Since(start)/per)
		}
	}
	medians := make([]time.Duration, len(sizes))
	for i, d := range each {
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		medians[i] = d[len(d)/2]
	}
	ratio := float64(medians[1]) / float64(medians[0])
	t.Logf("an attachment save at 2,000 costs %.2f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("an attachment save at 2,000 costs %.1f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// Saving the same bytes again stores text an earlier save couldn't
// extract, under a new version; with nothing to add it changes nothing.
func TestSavingTheSameBytesAgainAddsText(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	md := "text/markdown"
	body := []byte("# Notes\nGrafting wax")
	a := saveAttachment(t, s, "retry-1", AttachmentWrite{Scope: &orchard, Name: str("n.md"), MediaType: &md, Content: body}, Extracted{Reason: "extract: busy"})
	if a.Text != "failed" {
		t.Fatalf("first save %+v", a)
	}
	b := saveAttachment(t, s, "retry-2", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: a.VersionID, Content: body}, extracted("# Notes\nGrafting wax"))
	if b.Text != "extracted" {
		t.Fatalf("retry %+v", b)
	}
	if hits, _ := s.SearchAttachments("grafting", &orchard, 10); len(hits) != 1 {
		t.Fatalf("search after the retry %+v", hits)
	}
	if _, err := s.SaveAttachmentIdempotent("retry-3", AttachmentWrite{AttachmentID: a.AttachmentID, BaseVersion: b.VersionID, Content: body}, extracted("x")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a save that adds nothing: %v", err)
	}
	// An empty file and no content are different requests under one key.
	empty := saveAttachment(t, s, "empty-1", AttachmentWrite{Scope: &orchard, Name: str("e.md"), MediaType: &md, Content: []byte{}}, Extracted{})
	if _, err := s.SaveAttachmentIdempotent("empty-1", AttachmentWrite{Scope: &orchard, Name: str("e.md"), MediaType: &md}, Extracted{}); !errors.Is(err, ErrRequestMismatch) && !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("no content under the empty file's key: %v", err)
	}
	_ = empty
	for _, name := range []string{"invoice‮fdp.exe", "zero​width", "c1\u0085control"} {
		if _, err := s.SaveAttachmentIdempotent("spoof-"+name, AttachmentWrite{Scope: &orchard, Name: &name, MediaType: &md, Content: []byte("x")}, Extracted{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("name %q: %v", name, err)
		}
	}
	for _, mt := range []string{"foo", "text/plain; title*=utf-8''" + strings.Repeat("%E2%82%AC", 30)} {
		if _, err := s.SaveAttachmentIdempotent("mt-"+mt[:3], AttachmentWrite{Scope: &orchard, Name: str("x"), MediaType: &mt, Content: []byte("x")}, Extracted{}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("media type %q: %v", mt, err)
		}
	}
}

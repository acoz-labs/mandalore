package adoption

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

var bg = context.Background()

// testWriter sends a runner's log to the test's log.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

type fixture struct {
	path  string
	svc   *memory.Service
	store *memory.Store
	run   *Runner
}

var owner = memory.Authorship{DeviceID: "device-server", Actor: "Owner", Harness: "test"}

func newFixture(t *testing.T, sources ...string) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := memory.CreateDB(path, memory.CreateDBInput{Name: "Example", DeviceID: "device-server", DeviceLabel: "Server"})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	svc, err := memory.OpenServiceDB(path, owner, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	store, err := svc.Store()
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) == 0 {
		sources = []string{"docs"}
	}
	for _, id := range sources {
		if err := store.AddAdoptionSource(memory.AdoptionSource{ID: id, Name: "Docs " + id, Description: "Synthetic documents",
			Adapter: "push", Mode: "canon", State: "active", InContext: true}, owner); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{path: path, svc: svc, store: store}
	f.run = f.runner(t)
	return f
}

func (f *fixture) runner(t *testing.T) *Runner {
	t.Helper()
	r, err := Open(f.store, f.path+".local", DefaultLimits, log.New(testWriter{t}, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	r.Sleep = func(time.Duration) {}
	return r
}

func doc(id, text string) Item {
	return Item{ExternalID: id, Kind: "document", Title: "Title " + id, Text: text, Topic: "garden"}
}

// fullReplace runs a whole full replace of items for a source.
func (f *fixture) fullReplace(t *testing.T, source string, items ...Item) memory.AdoptionCounts {
	t.Helper()
	run, err := f.run.Begin(bg, source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, items, 0); err != nil {
		t.Fatal(err)
	}
	c, err := f.run.Commit(bg, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// dump is every adopted row a reader sees: items, their search pieces,
// their full-text entries and their item IDs, in a fixed order.
func (f *fixture) dump(t *testing.T) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var b strings.Builder
	for _, q := range []string{
		"SELECT item_id, source_id, external_id, kind, title, body, coalesce(source_scope, ''), content_sha256, generation FROM adopted_items ORDER BY item_id",
		"SELECT item_id, owner_id, summary, body FROM search_items WHERE class = 'adopted' ORDER BY item_id",
		"SELECT i.item_id FROM search_fts JOIN search_items i ON i.rowid = search_fts.rowid WHERE i.class = 'adopted' ORDER BY i.item_id",
		"SELECT id FROM item_ids WHERE type = 'adopted' ORDER BY id",
		"SELECT item_id FROM embed_queue ORDER BY item_id",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, vals...)
		}
		rows.Close()
		b.WriteString("--\n")
	}
	return b.String()
}

func (f *fixture) runState(t *testing.T, runID string) (state, code string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var e sql.NullString
	if err := db.QueryRow("SELECT state, error FROM adoption_runs WHERE run_id = ?", runID).Scan(&state, &e); err != nil {
		t.Fatal(err)
	}
	return state, e.String
}

func (f *fixture) search(t *testing.T, query string) []string {
	t.Helper()
	hits, err := searchindex.Keyword(bg, f.store.DB().Reader(), query, searchindex.Filter{Classes: []string{searchindex.ClassAdopted}, AllScopes: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range hits {
		out = append(out, h.OwnerID)
	}
	return out
}

// A full replace stores every item, and the next one applies an edit, a
// deletion and an unchanged item: acceptance 1's sync contract.
func TestFullReplaceStoresEditsAndDeletes(t *testing.T) {
	f := newFixture(t)
	c := f.fullReplace(t, "docs", doc("a.md", "apple orchard notes"), doc("b.md", "birch loop route"), doc("c.md", "cedar fence"))
	if c.Upserted != 3 || c.Unchanged != 0 || c.Deleted != 0 {
		t.Fatalf("first sync: %+v", c)
	}
	if got := f.search(t, "birch"); len(got) != 1 || got[0] != ItemID("docs", "b.md") {
		t.Fatalf("search birch: %v", got)
	}
	c = f.fullReplace(t, "docs", doc("a.md", "apple orchard notes"), doc("b.md", "beech loop route"))
	if c.Upserted != 1 || c.Unchanged != 1 || c.Deleted != 1 {
		t.Fatalf("second sync: %+v", c)
	}
	if got := f.search(t, "birch"); len(got) != 0 {
		t.Fatalf("the edited item still matches its old text: %v", got)
	}
	if got := f.search(t, "beech"); len(got) != 1 {
		t.Fatalf("the edit isn't searchable: %v", got)
	}
	if got := f.search(t, "cedar"); len(got) != 0 {
		t.Fatalf("the deleted item is still searchable: %v", got)
	}
	if strings.Contains(f.dump(t), ItemID("docs", "c.md")) {
		t.Fatal("a row still names the deleted item")
	}
}

// Acceptance 7: a full replace that ends before commit, by explicit abort,
// an error or a timeout, leaves the previous generation exactly as it was.
func TestAbortedFullReplaceKeepsThePreviousGeneration(t *testing.T) {
	for _, end := range []string{"abort", "error", "timeout", "over-limit"} {
		t.Run(end, func(t *testing.T) {
			f := newFixture(t)
			f.fullReplace(t, "docs", doc("a.md", "apple"), doc("b.md", "birch"))
			before := f.dump(t)
			now := time.Now()
			f.run.Now = func() time.Time { return now }
			run, err := f.run.Begin(bg, "docs", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.run.Stage(bg, run.RunID, []Item{doc("a.md", "apple changed"), doc("z.md", "zinnia")}, 0); err != nil {
				t.Fatal(err)
			}
			var wantState, wantCode string
			switch end {
			case "abort":
				if err := f.run.Abort(bg, run.RunID, "aborted", CodeAborted, nil); err != nil {
					t.Fatal(err)
				}
				wantState, wantCode = "aborted", CodeAborted
			case "error":
				err := f.run.Stage(bg, run.RunID, []Item{{ExternalID: "bad", Kind: "spell", Title: "x"}}, 0)
				var inv *InvalidError
				if !errors.As(err, &inv) || inv.Field != "kind" {
					t.Fatalf("got %v", err)
				}
				wantState, wantCode = "failed", CodeInternal
			case "timeout":
				f.run.Now = func() time.Time { return now.Add(DefaultLimits.PullDeadline + time.Second) }
				if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, ErrDeadline) {
					t.Fatalf("got %v", err)
				}
				wantState, wantCode = "failed", CodeDeadline
			case "over-limit":
				f.run.limits.ItemsPerSource = 2
				var le *LimitError
				if err := f.run.Stage(bg, run.RunID, []Item{doc("y.md", "yew")}, 0); !errors.As(err, &le) {
					t.Fatalf("got %v", err)
				}
				wantState, wantCode = "failed", CodeLimit
			}
			if got := f.dump(t); got != before {
				t.Fatalf("the previous generation changed:\nbefore\n%s\nafter\n%s", before, got)
			}
			if state, code := f.runState(t, run.RunID); state != wantState || code != wantCode {
				t.Fatalf("run: %s %s", state, code)
			}
			if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, ErrNoRun) {
				t.Fatalf("an ended run committed: %v", err)
			}
			if runs, _ := f.run.stage.runs(bg); len(runs) != 0 {
				t.Fatalf("staging kept %d runs", len(runs))
			}
		})
	}
}

func manyDocs(prefix string, n int, text string) []Item {
	out := make([]Item, n)
	for i := range out {
		out[i] = doc(fmt.Sprintf("%s-%05d.md", prefix, i), fmt.Sprintf("%s %s %d", text, prefix, i))
	}
	return out
}

// A change larger than a slice commits in slices; a slice that fails is
// retried, and one that keeps failing leaves the run committing, finished
// from staging by Finish or at the next open, never a mix at rest.
func TestSlicedCommitFinishesFromStaging(t *testing.T) {
	for _, how := range []string{"retry", "finish", "reopen"} {
		t.Run(how, func(t *testing.T) {
			f := newFixture(t)
			f.run.SliceItems = 10 // small slices keep the race run short
			f.fullReplace(t, "docs", manyDocs("old", 15, "zephyr")...)
			next := append(manyDocs("old", 10, "quasar"), manyDocs("new", 12, "quasar")...)
			// 22 changed items (3 upsert slices) and 5 unseen (1 deletion slice).
			run, err := f.run.Begin(bg, "docs", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.run.Stage(bg, run.RunID, next, 0); err != nil {
				t.Fatal(err)
			}
			fails := 1
			if how != "retry" {
				fails = 100
			}
			f.run.SliceFault = func(n int) error {
				if n == 1 && fails > 0 {
					fails--
					return errors.New("injected slice failure")
				}
				return nil
			}
			c, err := f.run.Commit(bg, run.RunID)
			switch how {
			case "retry":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, ErrCommitPending) {
					t.Fatalf("got %v", err)
				}
				if state, _ := f.runState(t, run.RunID); state != "running" {
					t.Fatalf("a pending commit's run is %s", state)
				}
				if id, ok, err := f.run.Pending(bg, "docs"); err != nil || !ok || id != run.RunID {
					t.Fatalf("pending: %v %v %v", id, ok, err)
				}
				fails = 0
				if how == "finish" {
					c, err = f.run.Finish(bg, run.RunID)
				} else {
					r := f.runner(t)
					r.SliceItems = 10
					err = r.Recover(bg)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if how != "reopen" && (c.Upserted != 22 || c.Deleted != 5 || c.Unchanged != 0) {
				t.Fatalf("counts: %+v", c)
			}
			if _, last, err := f.store.AdoptionSummary("docs"); err != nil || last.Counts == nil || last.Counts.Upserted != 22 || last.Counts.Deleted != 5 || last.Counts.Unchanged != 0 {
				t.Fatalf("the run's recorded counts: %+v %v", last, err)
			}
			if state, _ := f.runState(t, run.RunID); state != "done" {
				t.Fatalf("run is %s", state)
			}
			have, err := hashes(f.store, "docs")
			if err != nil {
				t.Fatal(err)
			}
			if len(have) != len(next) {
				t.Fatalf("%d items, want %d", len(have), len(next))
			}
			for _, it := range next {
				v, _ := Validate("docs", it, DefaultLimits.TextPerItem)
				if have[it.ExternalID] != v.SHA256 {
					t.Fatalf("%s isn't the staged generation's", it.ExternalID)
				}
			}
			if got := f.search(t, "zephyr"); len(got) != 0 {
				t.Fatalf("old text still searchable: %d hits", len(got))
			}
			if runs, _ := f.run.stage.runs(bg); len(runs) != 0 {
				t.Fatalf("staging holds %d runs", len(runs))
			}
		})
	}
}

// Removal deletes every item and its derived rows in one step, ends a
// running run, and refuses the run's next slice.
func TestRemoveSourceInOneStep(t *testing.T) {
	f := newFixture(t, "docs", "other")
	f.fullReplace(t, "docs", doc("a.md", "apple"), doc("b.md", "birch"))
	f.fullReplace(t, "other", doc("a.md", "apple elsewhere"))
	run, err := f.run.Begin(bg, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, []Item{doc("c.md", "cedar")}, 0); err != nil {
		t.Fatal(err)
	}
	n, err := f.store.RemoveAdoptionSource("docs", owner)
	if err != nil || n != 2 {
		t.Fatalf("removed %d: %v", n, err)
	}
	if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, memory.ErrRunEnded) {
		t.Fatalf("a run committed into a removed source: %v", err)
	}
	d := f.dump(t)
	for _, id := range []string{ItemID("docs", "a.md"), ItemID("docs", "b.md"), ItemID("docs", "c.md")} {
		if strings.Contains(d, id) {
			t.Fatalf("a row still names %s:\n%s", id, d)
		}
	}
	if !strings.Contains(d, ItemID("other", "a.md")) {
		t.Fatal("removal touched another source")
	}
	src, err := f.store.AdoptionSourceByID("docs")
	if err != nil || src.State != "removed" {
		t.Fatalf("source: %+v %v", src, err)
	}
	if state, _ := f.runState(t, run.RunID); state != "aborted" {
		t.Fatalf("run is %s", state)
	}
	if _, err := f.run.Begin(bg, "docs", false); !errors.Is(err, memory.ErrSourceInactive) {
		t.Fatalf("a removed source began a run: %v", err)
	}
	if err := f.store.AddAdoptionSource(memory.AdoptionSource{ID: "docs", Name: "Again", Description: "x", Adapter: "push", Mode: "canon", State: "active"}, owner); !errors.Is(err, memory.ErrSourceExists) {
		t.Fatalf("a removed source's ID was added again: %v", err)
	}
}

// A batch upserts and deletes in place; an oversized item is refused and
// counted, a malformed one refuses the batch, and the item limit holds.
func TestBatch(t *testing.T) {
	f := newFixture(t)
	big := doc("big.md", strings.Repeat("x", DefaultLimits.TextPerItem+1))
	c, err := f.run.Batch(bg, "docs", []Item{doc("a.md", "apple"), doc("b.md", "birch"), big}, nil)
	if err != nil || c.Upserted != 2 || c.Refused != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = f.run.Batch(bg, "docs", []Item{doc("a.md", "apple")}, []string{"b.md", "never.md"})
	if err != nil || c.Unchanged != 1 || c.Deleted != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	before := f.dump(t)
	var inv *InvalidError
	if _, err := f.run.Batch(bg, "docs", []Item{doc("c.md", "cedar"), {ExternalID: "../x\x00", Kind: "document", Title: "t"}}, nil); !errors.As(err, &inv) {
		t.Fatalf("got %v", err)
	}
	f.run.limits.ItemsPerSource = 1
	var le *LimitError
	if _, err := f.run.Batch(bg, "docs", []Item{doc("c.md", "cedar")}, nil); !errors.As(err, &le) {
		t.Fatalf("got %v", err)
	}
	if got := f.dump(t); got != before {
		t.Fatal("a refused batch changed items")
	}
	ops := make([]string, MaxBatchOps+1)
	if _, err := f.run.Batch(bg, "docs", nil, ops); !errors.As(err, &le) {
		t.Fatalf("got %v", err)
	}
}

// A run left running by a restart is failed as interrupted at open, and
// its staging dropped.
func TestRecoverFailsInterruptedRuns(t *testing.T) {
	f := newFixture(t)
	f.fullReplace(t, "docs", doc("a.md", "apple"))
	before := f.dump(t)
	run, err := f.run.Begin(bg, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, []Item{doc("b.md", "birch")}, 0); err != nil {
		t.Fatal(err)
	}
	r := f.runner(t)
	if err := r.Recover(bg); err != nil {
		t.Fatal(err)
	}
	if state, code := f.runState(t, run.RunID); state != "failed" || code != CodeInterrupted {
		t.Fatalf("run: %s %s", state, code)
	}
	if got := f.dump(t); got != before {
		t.Fatal("recovery changed items")
	}
	if runs, _ := r.stage.runs(bg); len(runs) != 0 {
		t.Fatalf("staging kept %d runs", len(runs))
	}
}

func TestValidate(t *testing.T) {
	ok := doc("notes/a.md", "text")
	if _, err := Validate("docs", ok, 10); err != nil {
		t.Fatal(err)
	}
	for name, it := range map[string]Item{
		"external_id": {Kind: "document", Title: "t"},
		"title":       {ExternalID: "a", Kind: "document", Title: "line\nbreak"},
		"kind":        {ExternalID: "a", Kind: "spell", Title: "t"},
		"text":        {ExternalID: "a", Kind: "document", Title: "t", Text: "nul\x00"},
		"at":          {ExternalID: "a", Kind: "document", Title: "t", At: "yesterday"},
		"topic":       {ExternalID: "a", Kind: "document", Title: "t", Topic: strings.Repeat("x", MaxTopic+1)},
	} {
		var inv *InvalidError
		if _, err := Validate("docs", it, 10); !errors.As(err, &inv) || inv.Field != name {
			t.Errorf("%s: got %v", name, err)
		}
	}
	for _, id := range []string{"../x", "a/../b", "/etc/passwd", "a//b", "./a", "a\\b", "line\u2028sep", "bidi\u202eoverride", "soft\u00adhyphen", "zero\u200bwidth"} {
		var inv *InvalidError
		if _, err := Validate("docs", Item{ExternalID: id, Kind: "document", Title: "t"}, 10); !errors.As(err, &inv) || inv.Field != "external_id" {
			t.Errorf("external_id %q: got %v", id, err)
		}
	}
	for _, at := range []string{"3000-01-01T00:00:00Z", "1600-01-01T00:00:00Z"} {
		if _, err := Validate("docs", Item{ExternalID: "a", Kind: "document", Title: "t", At: at}, 10); err == nil {
			t.Errorf("at %s was accepted", at)
		}
	}
	for name, it := range map[string]Item{} {
		var inv *InvalidError
		if _, err := Validate("docs", it, 10); !errors.As(err, &inv) || inv.Field != name {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if _, err := Validate("docs", doc("a", "12345678901"), 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	if ItemID("a", "bc") == ItemID("ab", "c") {
		t.Fatal("item IDs collide across the field boundary")
	}
	if id := ItemID("docs", "a.md"); len(id) != 30 || !strings.HasPrefix(id, "adp-") {
		t.Fatalf("item ID %q", id)
	}
	a, _ := Validate("docs", doc("a", "x"), 10)
	b, _ := Validate("docs", Item{ExternalID: "a", Kind: "document", Title: "Title a", Text: "x", Topic: "gard", Author: "en"}, 10)
	if a.SHA256 == b.SHA256 {
		t.Fatal("content hashes collide across the field boundary")
	}
}

// A source with a commit to finish, or a run in progress, takes no new run
// or batch: a newer generation can't be overwritten by the older one when
// the pending commit finishes (#349 PR 1 review).
func TestNoNewRunWhileOneIsPendingOrRunning(t *testing.T) {
	f := newFixture(t)
	f.run.SliceItems = 10
	f.fullReplace(t, "docs", manyDocs("old", 15, "zephyr")...)
	run, err := f.run.Begin(bg, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.run.Begin(bg, "docs", false); !errors.Is(err, memory.ErrRunActive) {
		t.Fatalf("a second run began beside a running one: %v", err)
	}
	if _, err := f.run.Batch(bg, "docs", []Item{doc("x.md", "x")}, nil); !errors.Is(err, memory.ErrRunActive) {
		t.Fatalf("a batch ran beside a running full replace: %v", err)
	}
	if err := f.run.Stage(bg, run.RunID, manyDocs("new", 25, "quasar"), 0); err != nil {
		t.Fatal(err)
	}
	f.run.SliceFault = func(n int) error {
		if n == 1 {
			return errors.New("injected slice failure")
		}
		return nil
	}
	if _, err := f.run.Commit(bg, run.RunID); !errors.Is(err, ErrCommitPending) {
		t.Fatalf("got %v", err)
	}
	if _, err := f.run.Begin(bg, "docs", false); !errors.Is(err, ErrCommitPending) {
		t.Fatalf("a run began while a commit is pending: %v", err)
	}
	if _, err := f.run.Batch(bg, "docs", []Item{doc("x.md", "x")}, nil); !errors.Is(err, ErrCommitPending) {
		t.Fatalf("a batch ran while a commit is pending: %v", err)
	}
	f.run.SliceFault = nil
	r := f.runner(t)
	r.SliceItems = 10
	if err := r.Recover(bg); err != nil {
		t.Fatal(err)
	}
	if n, _, err := f.store.AdoptionSummary("docs"); err != nil || n != 25 {
		t.Fatalf("%d items: %v", n, err)
	}
	f.fullReplace(t, "docs", doc("only.md", "the newest generation"))
	if n, _, _ := f.store.AdoptionSummary("docs"); n != 1 {
		t.Fatalf("%d items after the newest full replace", n)
	}
}

// A run whose source is removed has its next step refused: staging takes
// nothing more, and the staged rows go.
func TestStagingStopsAfterRemoval(t *testing.T) {
	f := newFixture(t)
	run, err := f.run.Begin(bg, "docs", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RemoveAdoptionSource("docs", owner); err != nil {
		t.Fatal(err)
	}
	if err := f.run.Stage(bg, run.RunID, []Item{doc("a.md", "apple")}, 0); !errors.Is(err, memory.ErrRunEnded) {
		t.Fatalf("staging after removal: %v", err)
	}
	if runs, _ := f.run.stage.runs(bg); len(runs) != 0 {
		t.Fatalf("staging kept %d runs", len(runs))
	}
}

// Records saved from a source's items keep their evidence when the source
// is removed.
func TestRemovalKeepsEvidence(t *testing.T) {
	f := newFixture(t)
	f.fullReplace(t, "docs", doc("a.md", "apple"))
	db, err := sql.Open("sqlite", "file:"+f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var write string
	if err := db.QueryRow("SELECT write_id FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&write); err != nil {
		t.Fatal(err)
	}
	origin := fmt.Sprintf(`{"adoption_source_id":"docs","item_id":%q,"external_id":"a.md","content_sha256":"%s"}`, ItemID("docs", "a.md"), strings.Repeat("a", 64))
	if _, err := db.Exec("INSERT INTO evidence_sources (source_ref, kind, summary, external_origin, write_id) VALUES ('source-derived', 'document', 'Derived', ?, ?)", origin, write); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RemoveAdoptionSource("docs", owner); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.QueryRow("SELECT external_origin FROM evidence_sources WHERE source_ref = 'source-derived'").Scan(&got); err != nil || got != origin {
		t.Fatalf("evidence after removal: %q %v", got, err)
	}
}

func hashes(store *memory.Store, source string) (map[string]string, error) {
	out := map[string]string{}
	return out, store.EachAdoptedHash(source, func(id, sha string) error { out[id] = sha; return nil })
}

// The staging database is as durable as signet.db (synchronous FULL), so a
// power loss can't roll back the committing mark or staged items behind
// slices already applied (#354 review round 1). Power loss can't be
// simulated here; the setting is the proof.
func TestStagingIsDurable(t *testing.T) {
	f := newFixture(t)
	var mode int
	if err := f.run.stage.db.QueryRow("PRAGMA synchronous").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode < 2 { // 0 OFF, 1 NORMAL, 2 FULL, 3 EXTRA
		t.Fatalf("staging synchronous = %d, want FULL (2) or more", mode)
	}
}

// One source's runs ending while another source's pending commit is looked
// up never fail the lookup (#434). The runs begin and end straight in
// staging: through Begin and Abort, writes to signet.db come between, and
// most lookups miss the race. Staging has one connection, so the lookups
// and the runs take turns on it: a reused run ID, or a pending run of the
// asking source, settles into an order that never shows the race.
func TestPendingWhileAnotherSourcesRunsEnd(t *testing.T) {
	const lookups = 100
	f := newFixture(t)
	stop, stopped := make(chan struct{}), make(chan error, 1)
	var ended atomic.Int64
	go func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			id := fmt.Sprintf("run-%06d", n)
			err := f.run.stage.begin(bg, stagedRun{RunID: id, SourceID: "ending", Generation: 1})
			if err == nil {
				err = f.run.stage.drop(bg, id)
			}
			if err != nil {
				stopped <- err
				return
			}
			ended.Add(1)
		}
	}()
	for ended.Load() == 0 && len(stopped) == 0 {
		time.Sleep(time.Millisecond)
	}
	before, failed := ended.Load(), 0
	var first error
	for range lookups {
		id, pending, err := f.run.Pending(bg, "asking")
		if err == nil && pending {
			err = fmt.Errorf("run %s is pending", id)
		}
		if err != nil {
			if failed++; first == nil {
				first = err
			}
		}
	}
	during := ended.Load() - before
	close(stop)
	if err := <-stopped; err != nil {
		t.Fatalf("ending the other source's runs: %v", err)
	}
	if failed > 0 {
		t.Fatalf("%d of %d lookups failed while %d runs of another source ended; first: %v", failed, lookups, during, first)
	}
	if during == 0 {
		t.Fatalf("no run ended during %d lookups", lookups)
	}
	t.Logf("%d lookups while %d runs of another source ended", lookups, during)
}

// The sweep reads a listed run again under its source's lock (#434): what
// happens between its listing and the lock decides. Sweep reads the clock
// in between, so the test's clock runs that step.
func TestSweepReadsTheRunAgainUnderTheLock(t *testing.T) {
	sweep := func(t *testing.T, f *fixture, between func()) error {
		t.Helper()
		f.run.Now = func() time.Time {
			f.run.Now = time.Now
			between()
			return time.Now().Add(DefaultLimits.PullDeadline + time.Minute)
		}
		err := f.run.Sweep(bg)
		unlock, ok := f.run.TryLock("docs")
		if !ok {
			t.Fatal("the sweep kept the source's lock")
		}
		unlock()
		return err
	}
	begin := func(t *testing.T) (*fixture, string) {
		t.Helper()
		f := newFixture(t)
		f.fullReplace(t, "docs", doc("a.md", "apple"), doc("b.md", "banana"))
		run, err := f.run.Begin(bg, "docs", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.run.Stage(bg, run.RunID, []Item{doc("a.md", "apricot"), doc("b.md", "blueberry")}, 0); err != nil {
			t.Fatal(err)
		}
		return f, run.RunID
	}

	t.Run("a commit left pending", func(t *testing.T) {
		f, id := begin(t)
		f.run.SliceItems = 1
		f.run.SliceFault = func(n int) error {
			if n > 0 {
				return errors.New("disk full")
			}
			return nil
		}
		if err := sweep(t, f, func() {
			unlock, ok := f.run.TryLock("docs")
			if !ok {
				t.Fatal("the source is locked")
			}
			defer unlock()
			if _, err := f.run.Commit(bg, id); !errors.Is(err, ErrCommitPending) {
				t.Fatalf("commit: %v, want it left pending", err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if got := [2]int{len(f.search(t, "apricot")), len(f.search(t, "blueberry"))}; got != [2]int{1, 0} {
			t.Fatalf("new items found %v, want the first slice only", got)
		}
		if state, code := f.runState(t, id); state != "running" {
			t.Fatalf("the sweep ended a half-applied commit: %s %s", state, code)
		}
		f.run.SliceFault = nil
		if _, err := f.run.Finish(bg, id); err != nil {
			t.Fatal(err)
		}
		if state, _ := f.runState(t, id); state != "done" || len(f.search(t, "blueberry")) != 1 || len(f.search(t, "banana")) != 0 {
			t.Fatalf("after finishing: %s, %s", state, f.dump(t))
		}
	})
	// The run turns committing only once the sweep has the lock: until then
	// a transaction holds staging's one connection, so a read before the
	// lock waits for it and the lock is never seen.
	t.Run("a commit marked just before the lock", func(t *testing.T) {
		f, id := begin(t)
		marked := make(chan error, 1)
		if err := sweep(t, f, func() {
			tx, err := f.run.stage.db.BeginTx(bg, nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer tx.Rollback()
				locked := func() bool {
					f.run.mu.Lock()
					defer f.run.mu.Unlock()
					return f.run.locks["docs"]
				}
				for deadline := time.Now().Add(10 * time.Second); !locked(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						marked <- errors.New("the sweep read the run before it took the source's lock")
						return
					}
				}
				_, err := tx.Exec("UPDATE runs SET committing = 1 WHERE run_id = ?", id)
				marked <- errors.Join(err, tx.Commit())
			}()
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-marked; err != nil {
			t.Fatal(err)
		}
		if state, code := f.runState(t, id); state != "running" {
			t.Fatalf("the sweep ended a committing run: %s %s", state, code)
		}
	})
	t.Run("a run that ended", func(t *testing.T) {
		f, id := begin(t)
		if err := sweep(t, f, func() {
			if err := f.run.Abort(bg, id, "aborted", CodeAborted, nil); err != nil {
				t.Fatal(err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if state, code := f.runState(t, id); state != "aborted" || code != CodeAborted {
			t.Fatalf("%s %s", state, code)
		}
	})
	t.Run("staging can't be read", func(t *testing.T) {
		f, id := begin(t)
		if err := sweep(t, f, func() { f.run.stage.close() }); err == nil {
			t.Fatal("the sweep hid a failed read")
		}
		if state, _ := f.runState(t, id); state != "running" {
			t.Fatalf("the run is %s", state)
		}
	})
}

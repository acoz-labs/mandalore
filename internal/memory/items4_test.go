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

func saveTodo(t *testing.T, s *Service, key string, w TodoWrite) TodoReceipt {
	t.Helper()
	r, err := s.SaveTodoIdempotent(key, w)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

func todoOrder(t *testing.T, s *Service, scope Scope) []string {
	t.Helper()
	open, err := s.OpenTodos(scope)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, td := range open {
		out = append(out, td.Title)
	}
	return out
}

// todo_save's contract: create, change, order, state, stale, replay.
func TestTodoSave(t *testing.T) {
	s := sqliteService(t).Typed()
	a := saveTodo(t, s, "todo-a", TodoWrite{Scope: &orchard, Title: str("Prune the pear")})
	b := saveTodo(t, s, "todo-b", TodoWrite{Scope: &orchard, Title: str("Order netting"), Notes: str("Two rolls")})
	saveTodo(t, s, "todo-c", TodoWrite{Scope: &orchard, Title: str("First thing"), After: str("")})
	if got := todoOrder(t, s, orchard); strings.Join(got, "|") != "First thing|Prune the pear|Order netting" {
		t.Fatalf("order %v", got)
	}
	// Moving b to where it already is changes nothing; moving it first does.
	if _, err := s.SaveTodoIdempotent("todo-same", TodoWrite{TodoID: b.TodoID, BaseVersion: b.VersionID, After: str(a.TodoID)}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a move to the same place: %v", err)
	}
	b2 := saveTodo(t, s, "todo-b2", TodoWrite{TodoID: b.TodoID, BaseVersion: b.VersionID, After: str("")})
	if got := todoOrder(t, s, orchard); strings.Join(got, "|") != "Order netting|First thing|Prune the pear" {
		t.Fatalf("order after moving b first %v", got)
	}
	// A replay returns the first receipt; changed input under the key is a conflict.
	again := saveTodo(t, s, "todo-b2", TodoWrite{TodoID: b.TodoID, BaseVersion: b.VersionID, After: str("")})
	if again.VersionID != b2.VersionID {
		t.Fatal("a replay wrote again")
	}
	if _, err := s.SaveTodoIdempotent("todo-b2", TodoWrite{TodoID: b.TodoID, BaseVersion: b.VersionID, After: str(a.TodoID)}); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("changed input under a key: %v", err)
	}
	// A stale base version is item.stale with the current version.
	_, err := s.SaveTodoIdempotent("todo-stale", TodoWrite{TodoID: b.TodoID, BaseVersion: b.VersionID, State: str("done")})
	var stale *StaleTodoError
	if !errors.Is(err, ErrItemStale) || !errors.As(err, &stale) || stale.Current.VersionID != b2.VersionID {
		t.Fatalf("stale: %v", err)
	}
	done := saveTodo(t, s, "todo-done", TodoWrite{TodoID: b.TodoID, BaseVersion: b2.VersionID, State: str("done"), Notes: str("")})
	if done.State != "done" || done.Notes != nil {
		t.Fatalf("done %+v", done)
	}
	if got := todoOrder(t, s, orchard); strings.Join(got, "|") != "First thing|Prune the pear" {
		t.Fatalf("open after done %v", got)
	}
	// After another to-do: between it and the next.
	open, err := s.OpenTodos(orchard)
	if err != nil {
		t.Fatal(err)
	}
	saveTodo(t, s, "todo-d", TodoWrite{Scope: &orchard, Title: str("Between"), After: &open[0].TodoID})
	if got := todoOrder(t, s, orchard); strings.Join(got, "|") != "First thing|Between|Prune the pear" {
		t.Fatalf("after the first %v", got)
	}
	view, err := s.GetTodo(b.TodoID, 0, 10)
	if err != nil || view.VersionCount != 3 || len(view.Versions) != 3 || view.Versions[0].VersionID != done.VersionID {
		t.Fatalf("history %+v %v", view, err)
	}
	if types, err := s.ItemTypes(a.TodoID); err != nil || len(types) != 1 || types[0] != "todo" {
		t.Fatalf("item types %v %v", types, err)
	}
	for _, bad := range []TodoWrite{
		{Scope: &orchard},
		{Scope: &orchard, Title: str("")},
		{Scope: &orchard, Title: str(strings.Repeat("x", MaxTodoTitleBytes+1))},
		{Scope: &orchard, Title: str("x"), Notes: str(strings.Repeat("n", MaxTodoNotesBytes+1))},
		{Scope: &orchard, Title: str("x"), State: str("maybe")},
		{Scope: &Scope{Kind: "signet", ID: s.ID()}, Title: str("x")},
		{TodoID: a.TodoID, BaseVersion: a.VersionID},
		{TodoID: a.TodoID, Title: str("no base")},
		{TodoID: a.TodoID, BaseVersion: a.VersionID, After: str(a.TodoID)},
		{TodoID: "todo-nope", BaseVersion: "tv-nope", Title: str("x")},
	} {
		if _, err := s.SaveTodoIdempotent(fmt.Sprintf("bad-%p", &bad), bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check %+v %v", check, err)
	}
}

// A to-do's search piece follows every write, the page's tick included,
// and to-dos are never queued for embedding.
func TestTodoSearchFollowsWrites(t *testing.T) {
	s := sqliteService(t).Typed()
	r := saveTodo(t, s, "todo-1", TodoWrite{Scope: &orchard, Title: str("Mend the greenhouse door")})
	find := func(states ...string) []TodoHit {
		hits, err := s.SearchTodos("greenhouse", nil, states, 10)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	if hits := find("open"); len(hits) != 1 || hits[0].TodoID != r.TodoID {
		t.Fatalf("open hits %+v", hits)
	}
	if _, err := s.TickTodo(orchard, r.TodoID, r.VersionID); err != nil {
		t.Fatal(err)
	}
	if hits := find("open"); len(hits) != 0 {
		t.Fatalf("a ticked to-do is still open in search: %+v", hits)
	}
	if hits := find("done"); len(hits) != 1 || hits[0].State != "done" {
		t.Fatalf("done hits %+v", hits)
	}
	assertNotEmbedded(t, s, searchindex.ClassTodo)
}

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

// CheckDB finds a broken chain or misattributed text, which a single save
// can't make but an import could.
func TestItemRulesFindBrokenRows(t *testing.T) {
	s := sqliteService(t).Typed()
	td := saveTodo(t, s, "todo-1", TodoWrite{Scope: &orchard, Title: str("one")})
	md := "text/markdown"
	at := saveAttachment(t, s, "att-1", AttachmentWrite{Scope: &orchard, Name: str("a.md"), MediaType: &md, Content: []byte("a")}, extracted("a"))
	other := saveAttachment(t, s, "att-2", AttachmentWrite{Scope: &orchard, Name: str("b.md"), MediaType: &md, Content: []byte("b")}, extracted("b"))
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO todo_versions (version_id, todo_id, parent_id, title, state, position, write_id) VALUES ('tv-second-root', ?, NULL, 'x', 'open', 'z', ?)`, td.TodoID, tx.WriteID); err != nil {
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
	if check.OK() || !strings.Contains(joined, td.TodoID) || !strings.Contains(joined, at.AttachmentID) {
		t.Fatalf("broken rows not found: %+v", check.Items)
	}
}

// A to-do or attachment save's cost doesn't grow with the signet:
// changing one, and creating and moving a to-do in a bounty of 50, in a
// signet of 2,000 of each costs at most 2× as much as in one of 100. Single-goroutine, so it runs on a plain build in bin/ci's
// write-scaling step.
func TestItemSaveCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{100, 2000}
	services := make([]*Service, len(sizes))
	type target struct{ todo, todoVersion, att, attVersion string }
	targets := make([]target, len(sizes))
	md := "text/markdown"
	for i, n := range sizes {
		s := scalingService(t).Typed()
		services[i] = s
		seedRecords(t, s, n/10)
		seedItems(t, s, n)
		for k := 0; k < 50; k++ {
			saveTodo(t, s, fmt.Sprintf("orchard-%03d", k), TodoWrite{Scope: &orchard, Title: str(fmt.Sprintf("Orchard %d", k))})
		}
		td := saveTodo(t, s, "target-todo", TodoWrite{Scope: &orchard, Title: str("Target")})
		at := saveAttachment(t, s, "target-att", AttachmentWrite{Scope: &orchard, Name: str("t.md"), MediaType: &md, Content: []byte("target")}, extracted("target"))
		targets[i] = target{td.TodoID, td.VersionID, at.AttachmentID, at.VersionID}
	}
	edit := func(i, round int) {
		tg := &targets[i]
		td, err := services[i].SaveTodoIdempotent(fmt.Sprintf("edit-todo-%d-%06d", i, round), TodoWrite{TodoID: tg.todo, BaseVersion: tg.todoVersion, Title: str(fmt.Sprintf("Target %d", round))})
		if err != nil {
			t.Fatal(err)
		}
		at, err := services[i].SaveAttachmentIdempotent(fmt.Sprintf("edit-att-%d-%06d", i, round), AttachmentWrite{AttachmentID: tg.att, BaseVersion: tg.attVersion, Note: str(fmt.Sprintf("note %d", round))}, Extracted{})
		if err != nil {
			t.Fatal(err)
		}
		tg.todoVersion, tg.attVersion = td.VersionID, at.VersionID
		// A create and a move read the bounty's positions.
		created, err := services[i].SaveTodoIdempotent(fmt.Sprintf("create-%d-%06d", i, round), TodoWrite{Scope: &orchard, Title: str("New"), After: str("")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := services[i].SaveTodoIdempotent(fmt.Sprintf("move-%d-%06d", i, round), TodoWrite{TodoID: created.TodoID, BaseVersion: created.VersionID, After: &tg.todo}); err != nil {
			t.Fatal(err)
		}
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
	t.Logf("a to-do and attachment save at 2,000 each costs %.2f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("a to-do and attachment save at 2,000 each costs %.1f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// A bounty takes thousands of appended to-dos, done ones included, and
// keeps their order (#330 PR 2 attacker pass: positions halved the space
// left and ran out near 400).
func TestManyTodosKeepTheirOrder(t *testing.T) {
	s := sqliteService(t).Typed()
	var last string
	for i := 0; i < 1000; i++ {
		r := saveTodo(t, s, fmt.Sprintf("many-%06d", i), TodoWrite{Scope: &orchard, Title: str(fmt.Sprintf("to-do %d", i))})
		if r.Position <= last {
			t.Fatalf("to-do %d at %q, not after %q", i, r.Position, last)
		}
		last = r.Position
		if i%3 == 0 {
			saveTodo(t, s, fmt.Sprintf("many-done-%06d", i), TodoWrite{TodoID: r.TodoID, BaseVersion: r.VersionID, State: str("done")})
		}
	}
	if len(last) > 64 {
		t.Fatalf("after 1,000 appends the position is %d characters", len(last))
	}
	first := ""
	for i := 0; i < 200; i++ {
		r := saveTodo(t, s, fmt.Sprintf("front-%06d", i), TodoWrite{Scope: &orchard, Title: str("front"), After: str("")})
		if first != "" && r.Position >= first {
			t.Fatalf("prepended %q, not before %q", r.Position, first)
		}
		first = r.Position
	}
	for _, k := range []string{"", "i", "z", "zz", "1", "0i", "1i"} {
		if a := keyAfter(k); a <= k || strings.HasSuffix(a, "0") {
			t.Errorf("keyAfter(%q) = %q", k, a)
		}
		if k != "" {
			if b := keyBefore(k); b >= k || b == "" || strings.HasSuffix(b, "0") {
				t.Errorf("keyBefore(%q) = %q", k, b)
			}
		}
	}
}

// Saving the same bytes again stores text an earlier save couldn't
// extract, under a new version; with nothing to add it changes nothing.
func TestSavingTheSameBytesAgainAddsText(t *testing.T) {
	s := sqliteService(t).Typed()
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

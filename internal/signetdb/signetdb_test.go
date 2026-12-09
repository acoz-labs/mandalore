package signetdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

var ctx = context.Background()

func newStore(t *testing.T, o Options) *Store {
	t.Helper()
	s, err := Create(ctx, filepath.Join(t.TempDir(), "signet.db"), CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func system() Provenance {
	actor := SystemActor
	return Provenance{DeviceID: "device-server", Actor: &actor, Via: ViaSystem}
}

// exec runs statements in one write and fails the test on error.
func exec(t *testing.T, s *Store, stmts ...string) string {
	t.Helper()
	id, err := s.Write(ctx, system(), func(w *Tx) error {
		for _, q := range stmts {
			if _, err := w.ExecContext(ctx, strings.ReplaceAll(q, "$W", w.WriteID)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// refused runs one statement in a write and expects SQLite to refuse it.
func refused(t *testing.T, s *Store, q, want string) {
	t.Helper()
	_, err := s.Write(ctx, system(), func(w *Tx) error {
		_, err := w.ExecContext(ctx, strings.ReplaceAll(q, "$W", w.WriteID))
		return err
	})
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: got %v, want an error containing %q", q, err, want)
	}
}

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.Reader().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateRecordsMetadataDeviceScopeAndProvenance(t *testing.T) {
	s := newStore(t, Options{})
	id, err := s.Meta(ctx, "signet_id")
	if err != nil || !regexp.MustCompile(`^signet-[0-9a-z]{26}$`).MatchString(id) {
		t.Fatalf("signet_id %q, %v", id, err)
	}
	for key, want := range map[string]string{"name": "Synthetic", "server_device_id": "device-server"} {
		if got, err := s.Meta(ctx, key); err != nil || got != want {
			t.Errorf("%s = %q, %v", key, got, err)
		}
	}
	if count(t, s, "SELECT count(*) FROM scopes s JOIN writes w ON w.write_id = s.created_write WHERE s.scope = ? AND s.kind = 'signet' AND w.via = 'system' AND w.actor = 'Mandalore' AND w.device_id = 'device-server'", "signet:"+id) != 1 {
		t.Fatal("signet scope or its creating write missing")
	}
	if _, err := Create(ctx, filepath.Join(t.TempDir(), "x.db"), CreateInput{Name: "two\nlines", DeviceID: "device-server", DeviceLabel: "Server"}, Options{}); err == nil {
		t.Fatal("multi-line name accepted")
	}
}

func TestOpenRefusesServerDatabaseAndNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := Create(ctx, path, CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Writer.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, path, Options{}); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("newer schema: %v", err)
	}
	other := sqlstore.Kind{Name: "server", ApplicationID: 0x4d535256, Steps: Kind.Steps}
	if _, err := sqlstore.Open(ctx, path, other); !errors.Is(err, sqlstore.ErrNotDatabase) {
		t.Fatalf("opened a signet as another kind: %v", err)
	}
}

func TestEveryHistoryTableHasBothTriggers(t *testing.T) {
	s := newStore(t, Options{})
	for _, table := range HistoryTables() {
		n := count(t, s, "SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ? AND (sql LIKE '%BEFORE UPDATE%' OR sql LIKE '%BEFORE DELETE%')", table)
		if n != 2 {
			t.Errorf("%s has %d update/delete triggers, want 2", table, n)
		}
	}
	// Every table the note calls history is covered.
	listed := map[string]bool{}
	for _, table := range HistoryTables() {
		listed[table] = true
	}
	for _, table := range strings.Fields(`signet_meta devices writes scopes bounty_labels bounty_label_parents records revisions
		revision_parents evidence_sources revision_sources visibility_events visibility_event_parents visibility_event_observed
		revision_visibility_refs record_moves record_move_parents record_move_observed journal_entries blobs attachments
		attachment_versions attachment_text pucks puck_versions puck_blocks block_versions puck_refs board_changes board_files
		chaincodes chaincode_text chaincode_captures chaincode_removals citations adoption_source_revisions
		adoption_source_revision_parents context_labels probe_questions import_files record_links link_events`) {
		if !listed[table] {
			t.Errorf("history table %s has no triggers", table)
		}
	}
}

func TestHistoryRowsRefuseUpdateAndDelete(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s,
		"INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT 'rec-one', 'fact', scope, '$W' FROM scopes",
		`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence,
		  effective_from, change_reason, origin_schema, write_id)
		  VALUES ('rev-one', 'rec-one', 's', 'b', 'private', 'stable', 'observation', 'high', 1, 'new', 3, '$W')`,
		"INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-one', 'note', 's', '$W')")
	for _, table := range []string{"signet_meta", "devices", "writes", "scopes", "records", "revisions", "journal_entries"} {
		refused(t, s, "UPDATE "+table+" SET rowid = rowid", table+" is append-only")
		refused(t, s, "DELETE FROM "+table, table+" is append-only")
	}
}

// Step 9's link tables (#392) are append-only, refuse a self-link, an
// unknown event action and a replaced row, and are what an archive from
// a released 3.x (schema 8) lacks.
func TestLinkTables(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s,
		"INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT 'rec-one', 'fact', scope, '$W' FROM scopes",
		"INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT 'rec-two', 'fact', scope, '$W' FROM scopes",
		"INSERT INTO record_links (link_id, from_record, to_record, type, write_id, created_at) VALUES ('lnk-one', 'rec-one', 'rec-two', 'refines', '$W', 1)",
		"INSERT INTO link_events (event_id, link_id, action, reason, write_id) VALUES ('lev-one', 'lnk-one', 'withdraw', '', '$W')")
	for _, table := range linkTables {
		refused(t, s, "UPDATE "+table+" SET rowid = rowid", table+" is append-only")
		refused(t, s, "DELETE FROM "+table, table+" is append-only")
	}
	refused(t, s, "INSERT INTO record_links (link_id, from_record, to_record, type, write_id, created_at) VALUES ('lnk-self', 'rec-one', 'rec-one', 'refines', '$W', 1)", "CHECK constraint failed")
	refused(t, s, "INSERT INTO link_events (event_id, link_id, parent_id, action, reason, write_id) VALUES ('lev-two', 'lnk-one', 'lev-one', 'erase', '', '$W')", "CHECK constraint failed")
	refused(t, s, "REPLACE INTO record_links (link_id, from_record, to_record, type, write_id, created_at) VALUES ('lnk-one', 'rec-two', 'rec-one', 'because', '$W', 1)", "record_links: a stored row is never replaced")
	refused(t, s, "INSERT OR IGNORE INTO link_events (event_id, link_id, parent_id, action, reason, write_id) VALUES ('lev-three', 'lnk-one', 'lev-one', 'restore', '', '$W'), ('lev-four', 'lnk-one', 'lev-one', 'restore', '', '$W')", "link_events: a stored row is never replaced")
	if got := TablesAddedAfter(8); !slices.Equal(got, []string{"record_links", "link_events", "chaincode_hides", "puck_ref_elements", "board_text_dirty"}) {
		t.Errorf("tables added after 8: %v", got)
	}
	if got := TablesAddedAfter(len(Kind.Steps)); len(got) != 0 {
		t.Errorf("tables added after the latest schema: %v", got)
	}
}

// Step 10's hide events (#415) are append-only, refuse an unknown action,
// a second child of one event and a replaced row, and are what an archive
// from 3.3 (schema 9) lacks.
func TestChaincodeHideTable(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s,
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, created_write) VALUES ('cc-one', 'bookmark', 'One', 'imported', '$W')",
		"INSERT INTO chaincode_hides (event_id, chaincode_id, action, reason, write_id) VALUES ('hide-one', 'cc-one', 'hide', 'r', '$W')",
		"INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES ('hide-two', 'cc-one', 'hide-one', 'unhide', 'r', '$W')")
	refused(t, s, "UPDATE chaincode_hides SET rowid = rowid", "chaincode_hides is append-only")
	refused(t, s, "DELETE FROM chaincode_hides", "chaincode_hides is append-only")
	refused(t, s, "INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES ('hide-three', 'cc-one', 'hide-two', 'purge', 'r', '$W')", "CHECK constraint failed")
	refused(t, s, "INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES ('hide-four', 'cc-one', 'hide-one', 'hide', 'r', '$W')", "chaincode_hides: a stored row is never replaced")
	refused(t, s, "REPLACE INTO chaincode_hides (event_id, chaincode_id, action, reason, write_id) VALUES ('hide-one', 'cc-one', 'unhide', 'r', '$W')", "chaincode_hides: a stored row is never replaced")
	if got := TablesAddedAfter(9); !slices.Equal(got, []string{"chaincode_hides", "puck_ref_elements", "board_text_dirty"}) {
		t.Errorf("tables added after 9: %v", got)
	}
}

// Step 12's element refs (#419) are append-only, refuse a replaced row
// and a row with no puck_refs row beside it, and are what an archive from
// 3.4 (schema 10) and 3.5's step 11 lack, with board_text_dirty.
func TestPuckRefElementTable(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s,
		"INSERT INTO scopes (scope, kind, id, created_write) VALUES ('project:garden', 'project', 'garden', '$W')",
		"INSERT INTO records (record_id, kind, saved_scope, created_write) VALUES ('rec-one', 'fact', 'project:garden', '$W')",
		`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, change_reason, origin_schema, write_id)
			VALUES ('rev-one', 'rec-one', 's', 'b', 'private', 'stable', 'observation', 'medium', 1, 'r', 2, '$W')`,
		"INSERT INTO pucks (puck_id, scope, created_write) VALUES ('puck-one', 'project:garden', '$W')",
		"INSERT INTO puck_refs (revision_id, puck_id) VALUES ('rev-one', 'puck-one')",
		"INSERT INTO puck_ref_elements (revision_id, puck_id, element_id) VALUES ('rev-one', 'puck-one', 'frame-a')")
	refused(t, s, "UPDATE puck_ref_elements SET element_id = 'x'", "puck_ref_elements is append-only")
	refused(t, s, "DELETE FROM puck_ref_elements", "puck_ref_elements is append-only")
	refused(t, s, "REPLACE INTO puck_ref_elements (revision_id, puck_id, element_id) VALUES ('rev-one', 'puck-one', 'frame-b')", "puck_ref_elements: a stored row is never replaced")
	refused(t, s, "INSERT INTO puck_ref_elements (revision_id, puck_id, element_id) VALUES ('rev-one', 'puck-two', 'frame-a')", "FOREIGN KEY")
	if got := TablesAddedAfter(11); !slices.Equal(got, []string{"puck_ref_elements", "board_text_dirty"}) {
		t.Errorf("tables added after 11: %v", got)
	}
}

func TestStrictTypesAndForeignKeys(t *testing.T) {
	s := newStore(t, Options{})
	refused(t, s, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-x', 'note', 's', 'wr-missing')", "FOREIGN KEY")
	refused(t, s, "INSERT INTO devices (device_id, label, enrolled_at) VALUES ('device-two', 'Two', 'yesterday')", "cannot store TEXT value in INTEGER column")
	refused(t, s, "INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT 'rec-x', 'rumour', scope, '$W' FROM scopes", "CHECK constraint failed")
}

func TestWriteRollsBackEverythingOnError(t *testing.T) {
	s := newStore(t, Options{})
	before := count(t, s, "SELECT count(*) FROM writes")
	_, err := s.Write(ctx, system(), func(w *Tx) error {
		if _, err := w.ExecContext(ctx, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-y', 'note', 's', ?)", w.WriteID); err != nil {
			return err
		}
		return errors.New("late failure")
	})
	if err == nil {
		t.Fatal("failing write reported success")
	}
	if count(t, s, "SELECT count(*) FROM writes") != before || count(t, s, "SELECT count(*) FROM journal_entries") != 0 {
		t.Fatal("a failed write left rows behind")
	}
}

func TestProvenanceRules(t *testing.T) {
	s := newStore(t, Options{})
	actor := "Owner"
	for name, p := range map[string]Provenance{
		"no actor":                {DeviceID: "device-server", Via: ViaMCP},
		"transport session":       {DeviceID: "device-server", Actor: &actor, Via: ViaCLI, TransportSession: &actor},
		"migration without ID":    {DeviceID: "device-server", Via: ViaMigration},
		"adoption without source": {DeviceID: "device-server", Actor: &actor, Via: ViaAdoption},
		"unknown device":          {DeviceID: "device-unknown", Actor: &actor, Via: ViaMCP},
		"unknown path":            {DeviceID: "device-server", Actor: &actor, Via: "email"},
	} {
		if _, err := s.Write(ctx, p, func(*Tx) error { return nil }); err == nil {
			t.Errorf("%s: write accepted", name)
		}
	}
	model := "m"
	id, err := s.Write(ctx, Provenance{DeviceID: "device-server", Actor: &actor, Via: ViaMCP, Harness: "claude-code", Model: &model, AgentSession: "a"}, func(*Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM writes WHERE write_id = ? AND actor = 'Owner' AND harness = 'claude-code' AND model = 'm' AND agent_session = 'a' AND transport_session IS NULL AND via = 'mcp'", id) != 1 {
		t.Fatal("writes row doesn't hold the provenance")
	}
}

func TestNewIDShape(t *testing.T) {
	pattern := regexp.MustCompile(`^[a-z][a-z0-9-]{2,127}$`)
	seen := map[string]bool{}
	for range 1000 {
		id := NewID("rev")
		if !pattern.MatchString(id) || !regexp.MustCompile(`^rev-[0-9a-hjkmnp-tv-z]{26}$`).MatchString(id) || seen[id] {
			t.Fatalf("bad or repeated ID %q", id)
		}
		seen[id] = true
	}
	// The ULID's leading digits are the time, so IDs sort by creation time.
	a := NewID("rec")
	time.Sleep(2 * time.Millisecond)
	if b := NewID("rec"); a[:14] >= b[:14] {
		t.Fatalf("time prefix doesn't increase: %s, %s", a, b)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("unknown prefix accepted")
		}
	}()
	NewID("bogus")
}

func TestProbeQuestionsRetireOnce(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s, "INSERT INTO probe_questions (probe_id, question, write_id) VALUES ('probe-one', 'q?', '$W')")
	refused(t, s, "UPDATE probe_questions SET question = 'changed'", "only retiring")
	exec(t, s, "UPDATE probe_questions SET retired_write = '$W'")
	refused(t, s, "UPDATE probe_questions SET retired_write = '$W'", "only retiring")
	refused(t, s, "DELETE FROM probe_questions", "append-only")
}

func TestRequestsArePrunedNotRewritten(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s, "INSERT INTO requests (request_key, tool, digest, result, at) VALUES ('k', 't', 'd', '{}', 1)")
	refused(t, s, "UPDATE requests SET result = '{\"forged\":true}'", "never rewritten")
	exec(t, s, "DELETE FROM requests WHERE at < 2")
}

// PruneRequests deletes only keys older than its cutoff.
func TestPruneRequestsKeepsRecentKeys(t *testing.T) {
	s := newStore(t, Options{})
	now := time.Now()
	old, recent := now.AddDate(0, 0, -RequestKeyDays-1).UnixNano(), now.AddDate(0, 0, -RequestKeyDays+1).UnixNano()
	exec(t, s, fmt.Sprintf("INSERT INTO requests (request_key, tool, digest, result, at) VALUES ('old', 't', 'd', '{}', %d), ('recent', 't', 'd', '{}', %d)", old, recent))
	n, err := s.PruneRequests(context.Background(), now.AddDate(0, 0, -RequestKeyDays))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	var keys []string
	rows, err := s.Reader().Query("SELECT request_key FROM requests")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 1 || keys[0] != "recent" {
		t.Fatalf("kept %v", keys)
	}
}

func TestReplaceCantRewriteHistory(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-one', 'note', 'original', '$W')")
	refused(t, s, "REPLACE INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-one', 'note', 'forged', '$W')", "never replaced")
	refused(t, s, "INSERT OR REPLACE INTO signet_meta (key, value) VALUES ('name', 'forged')", "never replaced")
	if count(t, s, "SELECT count(*) FROM journal_entries WHERE summary = 'original'") != 1 {
		t.Fatal("history rewritten")
	}
}

// The key guards refuse REPLACE whatever the connection's settings: here a
// plain connection with recursive triggers at their default, off.
func TestReplaceRefusedOnAPlainConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := Create(ctx, path, CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, s, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES ('entry-one', 'note', 'original', '$W')")
	s.Close()
	plain, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	var on int
	if err := plain.QueryRow("PRAGMA recursive_triggers").Scan(&on); err != nil || on != 0 {
		t.Fatalf("setup: recursive_triggers = %d, %v", on, err)
	}
	for _, q := range []string{
		"REPLACE INTO journal_entries (entry_id, kind, summary, write_id) SELECT 'entry-one', 'note', 'forged', write_id FROM writes LIMIT 1",
		"INSERT OR REPLACE INTO signet_meta (key, value) VALUES ('name', 'forged')",
		"REPLACE INTO scopes (scope, kind, id, created_write) SELECT 'project:other', kind, id, created_write FROM scopes WHERE kind = 'signet'",
		"REPLACE INTO journal_entries (rowid, entry_id, kind, summary, write_id) SELECT 1, 'entry-new', 'note', 'forged', write_id FROM writes LIMIT 1",
	} {
		if _, err := plain.Exec(q); err == nil || !strings.Contains(err.Error(), "never replaced") {
			t.Errorf("%s: %v", q, err)
		}
	}
	var summary, name string
	if err := plain.QueryRow("SELECT summary FROM journal_entries WHERE entry_id = 'entry-one'").Scan(&summary); err != nil || summary != "original" {
		t.Fatalf("history rewritten: %q, %v", summary, err)
	}
	if err := plain.QueryRow("SELECT value FROM signet_meta WHERE key = 'name'").Scan(&name); err != nil || name != "Synthetic" {
		t.Fatalf("metadata rewritten: %q, %v", name, err)
	}
}

func TestStoredReceiptCantBeReplaced(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s, `INSERT INTO requests (request_key, tool, digest, result, at) VALUES ('k', 't', 'd', '{"id":"rec-one"}', 1)`)
	refused(t, s, `INSERT OR REPLACE INTO requests (request_key, tool, digest, result, at) VALUES ('k', 't', 'd', '{"forged":true}', 2)`, "never replaced")
	refused(t, s, `REPLACE INTO requests (request_key, tool, digest, result, at) VALUES ('k', 't', 'd', '{"forged":true}', 2)`, "never replaced")
	if count(t, s, `SELECT count(*) FROM requests WHERE result = '{"id":"rec-one"}'`) != 1 {
		t.Fatal("receipt rewritten")
	}
}

// Every table with an append-only trigger, and requests, must carry a key
// guard. The list comes from the schema itself, so a history table added by
// a later schema step without AddKeyGuard fails here.
func TestEveryGuardedTableRefusesReplace(t *testing.T) {
	s := newStore(t, Options{})
	rows, err := s.Reader().Query(`SELECT DISTINCT tbl_name FROM sqlite_schema WHERE type = 'trigger'
		AND (sql LIKE '%append-only%' OR sql LIKE '%never rewritten%' OR sql LIKE '%only a %')`)
	if err != nil {
		t.Fatal(err)
	}
	var protected []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		protected = append(protected, table)
	}
	rows.Close()
	if len(protected) < len(HistoryTables()) {
		t.Fatalf("found only %d protected tables: %v", len(protected), protected)
	}
	for _, table := range protected {
		if count(t, s, "SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND name = ?", table+"_no_replace") != 1 {
			t.Errorf("%s has append-only triggers but no key guard", table)
		}
	}
}

func TestRequestKeyPartsCantCollide(t *testing.T) {
	if RequestKey("ab", "c") == RequestKey("a", "bc") || RequestKey("a\x00", "b") == RequestKey("a", "\x00b") {
		t.Fatal("different splits of the same bytes collide")
	}
	if RequestKey("client", "inst", "req") != RequestKey("client", "inst", "req") {
		t.Fatal("not deterministic")
	}
}

func TestTransactionRecordsOneProvenance(t *testing.T) {
	s := newStore(t, Options{})
	actor := "Owner"
	before := count(t, s, "SELECT count(*) FROM writes")
	if err := s.Transact(ctx, func(*Tx) error { return nil }); err != nil || count(t, s, "SELECT count(*) FROM writes") != before {
		t.Fatalf("an empty transaction recorded a write: %v", err)
	}
	p := Provenance{DeviceID: "device-server", Actor: &actor, Via: ViaMCP, Harness: "h"}
	err := s.Transact(ctx, func(w *Tx) error {
		if err := w.Record(p, 5); err != nil {
			return err
		}
		same := p
		other := "Other"
		same.Actor = &actor
		if err := w.Record(same, 5); err != nil {
			return err
		}
		if w.Record(p, 6) == nil {
			return errors.New("a second time was accepted")
		}
		p2 := p
		p2.Actor = &other
		if w.Record(p2, 5) == nil {
			return errors.New("a second actor was accepted")
		}
		return nil
	})
	if err != nil || count(t, s, "SELECT count(*) FROM writes") != before+1 {
		t.Fatalf("one transaction, one write: %v", err)
	}
}

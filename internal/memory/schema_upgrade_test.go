package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// schemaV2Indexes are the indexes signet.db's schema step 2 adds (#301).
var schemaV2Indexes = []string{"record_moves_by_record", "record_moves_by_write", "revisions_by_record", "revisions_by_write",
	"search_items_by_owner", "visibility_events_by_record", "visibility_events_by_write"}

// schemaV3Indexes are the indexes step 3 adds (#312 PR 3) that the latest
// schema keeps: none, since step 7 dropped its to-do indexes and step 13
// the rest with their tables (#441).
var schemaV3Indexes []string

// dropTodosStep is the step that drops the to-do tables and their indexes
// (#366).
const dropTodosStep = 7

// todoIndexes are the to-do indexes step 3 adds and step 7 drops.
var todoIndexes = []string{"todos_by_scope", "todo_versions_by_todo"}

// rollBack turns the latest signet at path into one at step, as that
// step's release left its schema (signettest.RollBack), and returns every
// row, as dumpTables reads them.
func rollBack(t *testing.T, path string, step int) string {
	t.Helper()
	signettest.RollBack(t, path, step)
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	return dumpTables(t, raw)
}

// originIndexStep is the step that adds originIndexes (#320). It is the one
// place to renumber if another step merges first.
const originIndexStep = 4

// originIndexes are the indexes foundling promotion's lookup reads by.
var originIndexes = []string{"evidence_sources_by_origin_content", "revision_sources_by_source"}

// stepIndexes are the indexes each schema step after the first adds.
var stepIndexes = map[int][]string{2: schemaV2Indexes, 3: schemaV3Indexes, originIndexStep: originIndexes, attachmentStep: attachmentIndexes, adoptionStep: {"adoption_runs_by_source"}, linksStep: linkIndexes, hidesStep: hideIndexes}

// attachmentStep is the step that adds attachment_text and the attachment,
// chain-code and citation indexes (#330 PR 2).
const attachmentStep = 5

var attachmentIndexes = []string{"attachments_by_scope", "attachment_versions_by_attachment", "chaincodes_by_origin_url",
	"chaincode_captures_by_chaincode", "chaincode_captures_by_url", "citations_by_chaincode", "citations_by_revision"}

// adoptionStep is the step that indexes adoption runs by source (#349 PR 1).
const adoptionStep = 6

// linksStep is the step that adds record_links and link_events (#392).
const linksStep = 9

var linkIndexes = []string{"record_links_by_from", "record_links_by_to", "record_links_by_pair", "link_events_by_link"}

// hidesStep is the step that adds chaincode_hides and the droid's write
// indexes (#415).
const hidesStep = 10

// hideIndexes are step 10's indexes.
var hideIndexes = []string{"chaincode_hides_by_chaincode", "chaincode_hides_by_write", "writes_by_job", "writes_by_droid_time", "bounty_labels_by_write", "record_links_by_write", "link_events_by_write",
	"context_labels_by_write", "probe_questions_by_write", "journal_entries_by_write"}

// indexesAfter are the indexes the steps after step add.
func indexesAfter(step int) []string {
	var out []string
	for n := step + 1; n <= latestSchema; n++ {
		out = append(out, stepIndexes[n]...)
	}
	return out
}

// latestSchema is the schema version this build writes.
var latestSchema = len(signetdb.Kind.Steps)

// dumpTables is every row of every table, in a fixed order, so two dumps
// are equal only when no data changed.
func dumpTables(t *testing.T, db *sql.DB) string {
	t.Helper()
	// board_text_dirty is a derived mark step 12 sets on every board
	// (#419), so an upgrade over a board adds its row.
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'search_fts%' AND name <> 'board_text_dirty' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	var b strings.Builder
	for _, table := range tables {
		rows, err := db.Query(fmt.Sprintf("SELECT * FROM %q ORDER BY rowid", table))
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "%s %v\n", table, values)
		}
		rows.Close()
	}
	return b.String()
}

func indexes(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type = 'index' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
}

// A schema 1 signet.db upgrades in place to the latest schema at its first
// writable open: a snapshot is written beside it first, the indexes appear,
// no row changes, and a binary that knows only schema 1 then refuses it.
func TestSchemaOneUpgradesInPlace(t *testing.T) {
	s := sqliteService(t)
	for i := 0; i < 20; i++ {
		if _, err := s.Remember(syntheticWrite(i)); err != nil {
			t.Fatal(err)
		}
	}
	path := s.Root()
	s.store.Close()
	// Schema 1 is the latest schema without the later steps' indexes.
	before := rollBack(t, path, 1)

	if _, err := OpenDB(path, DBOptions{ReadOnly: true}); err == nil {
		t.Fatal("a read-only open read schema 1 without upgrading it")
	}
	upgraded, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	snapshots, err := filepath.Glob(path + ".pre-v*")
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("no snapshot before the upgrade: %v %v", snapshots, err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestSchema {
		t.Fatalf("schema %d after the upgrade: %v", version, err)
	}
	have := indexes(t, raw)
	for _, name := range indexesAfter(1) {
		if !have[name] {
			t.Errorf("index %s missing after the upgrade", name)
		}
	}
	if after := dumpTables(t, raw); after != before {
		t.Fatal("the upgrade changed stored rows")
	}
	if check, err := CheckDB(path); err != nil || !check.OK() {
		t.Fatalf("the upgraded signet doesn't check clean: %+v %v", check, err)
	}
	// The snapshot is the schema 1 signet, for a rollback.
	snap, err := sql.Open("sqlite", "file:"+snapshots[0]+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := snap.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 || dumpTables(t, snap) != before {
		t.Fatalf("the snapshot isn't the schema 1 signet: version %d %v", version, err)
	}
	// A binary from before schema 2 knows only step 1.
	schemaOne := signetdb.Kind
	schemaOne.Steps = schemaOne.Steps[:1]
	if _, err := sqlstore.Open(context.Background(), path, schemaOne); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("a schema 1 binary opened schema 2: %v", err)
	}
}

// A new signet.db is created at the latest schema with every step's
// indexes.
func TestNewSignetHasSchemaTwoIndexes(t *testing.T) {
	s := newDB(t, "")
	raw, err := sql.Open("sqlite", "file:"+s.Root+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	have := indexes(t, raw)
	for _, name := range indexesAfter(1) {
		if !have[name] {
			t.Errorf("index %s missing", name)
		}
	}
}

// A schema 2 signet.db upgrades to schema 3: a snapshot first, the puck
// indexes appear, no row changes, and a schema 2 binary then
// refuses it, so rollback is the snapshot (the plan's Rollback).
func TestSchemaTwoUpgradesToThree(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	path := s.Root()
	s.store.Close()
	before := rollBack(t, path, 2)
	upgraded, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	// The snapshot is named for the schema the upgrade goes to.
	if snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", path, latestSchema)); len(snaps) != 1 {
		t.Fatalf("no snapshot before step 3: %v", snaps)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	have := indexes(t, raw)
	for _, name := range schemaV3Indexes {
		if !have[name] {
			t.Errorf("index %s missing after step 3", name)
		}
	}
	if dumpTables(t, raw) != before {
		t.Fatal("step 3 changed stored rows")
	}
	schemaTwo := signetdb.Kind
	schemaTwo.Steps = schemaTwo.Steps[:2]
	if _, err := sqlstore.Open(context.Background(), path, schemaTwo); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("a schema 2 binary opened schema 3: %v", err)
	}
}

// A signet.db one step before the origin indexes upgrades to them: a
// snapshot first, the indexes appear, no row changes, and a binary
// without the step then refuses it, so rollback is the snapshot or
// dropping the indexes (#320's plan).
func TestSchemaUpgradesToOriginIndexes(t *testing.T) {
	s := sqliteService(t)
	if _, err := s.Remember(syntheticWrite(1)); err != nil {
		t.Fatal(err)
	}
	path := s.Root()
	s.store.Close()
	before := rollBack(t, path, originIndexStep-1)
	upgraded, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	if snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", path, latestSchema)); len(snaps) != 1 {
		t.Fatalf("no snapshot before step %d: %v", originIndexStep, snaps)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	have := indexes(t, raw)
	for _, name := range originIndexes {
		if !have[name] {
			t.Errorf("index %s missing after step %d", name, originIndexStep)
		}
	}
	if dumpTables(t, raw) != before {
		t.Fatalf("step %d changed stored rows", originIndexStep)
	}
	older := signetdb.Kind
	older.Steps = older.Steps[:originIndexStep-1]
	if _, err := sqlstore.Open(context.Background(), path, older); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("a schema %d binary opened schema %d: %v", originIndexStep-1, originIndexStep, err)
	}
}

// A signet.db one step before attachment_text upgrades to it: a snapshot
// first, the table and indexes appear, no row changes, the new table is
// append-only and refuses a replaced row, and a binary without the step
// refuses it, so rollback is the snapshot (#330 PR 2).
func TestSchemaUpgradesToAttachmentText(t *testing.T) {
	s := sqliteService(t)
	if _, err := s.Remember(syntheticWrite(1)); err != nil {
		t.Fatal(err)
	}
	path := s.Root()
	s.store.Close()
	before := rollBack(t, path, attachmentStep-1)
	upgraded, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	if snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", path, latestSchema)); len(snaps) != 1 {
		t.Fatalf("no snapshot before step %d: %v", attachmentStep, snaps)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	have := indexes(t, raw)
	for _, name := range attachmentIndexes {
		if !have[name] {
			t.Errorf("index %s missing after step %d", name, attachmentStep)
		}
	}
	if dumpTables(t, raw) != before {
		t.Fatalf("step %d changed stored rows", attachmentStep)
	}
	var triggers int
	if err := raw.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = 'attachment_text'").Scan(&triggers); err != nil || triggers != 3 {
		t.Fatalf("attachment_text has %d triggers (want no-update, no-delete and the key guard): %v", triggers, err)
	}
	older := signetdb.Kind
	older.Steps = older.Steps[:attachmentStep-1]
	if _, err := sqlstore.Open(context.Background(), path, older); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("a schema %d binary opened schema %d: %v", attachmentStep-1, attachmentStep, err)
	}
}

// Step 9 (#392) upgrades a signet at step 8, the schema of every released
// 3.x, in place: it adds the link tables, each append-only and key-guarded,
// and their indexes, and changes no stored row. The upgrade snapshots the
// file first, and a step-8 binary refuses the result, so rollback is the
// snapshot.
func TestSchemaUpgradesToRecordLinks(t *testing.T) {
	s := sqliteService(t)
	if _, err := s.Remember(syntheticWrite(1)); err != nil {
		t.Fatal(err)
	}
	path := s.Root()
	s.store.Close()
	before := rollBack(t, path, linksStep-1)
	upgraded, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Close()
	snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", path, latestSchema))
	if len(snaps) != 1 {
		t.Fatalf("no snapshot before step %d: %v", linksStep, snaps)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	have := indexes(t, raw)
	for _, name := range linkIndexes {
		if !have[name] {
			t.Errorf("index %s missing after step %d", name, linksStep)
		}
	}
	if dumpTables(t, raw) != before {
		t.Fatalf("step %d changed stored rows", linksStep)
	}
	for _, table := range []string{"record_links", "link_events"} {
		var triggers int
		if err := raw.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ?", table).Scan(&triggers); err != nil || triggers != 3 {
			t.Fatalf("%s has %d triggers (want no-update, no-delete and the key guard): %v", table, triggers, err)
		}
	}
	older := signetdb.Kind
	older.Steps = older.Steps[:linksStep-1]
	if _, err := sqlstore.Open(context.Background(), path, older); !errors.Is(err, sqlstore.ErrNewerSchema) {
		t.Fatalf("a schema %d binary opened schema %d: %v", linksStep-1, linksStep, err)
	}
	// The snapshot is the step-8 signet, as a step-8 binary opens it.
	old, err := sqlstore.Open(context.Background(), snaps[0], older)
	if err != nil {
		t.Fatalf("a schema %d binary can't open the snapshot: %v", linksStep-1, err)
	}
	old.Close()
}

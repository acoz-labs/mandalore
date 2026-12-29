package memory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// tableDump is every row of every table (search_fts aside), by table.
func tableDump(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	out := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSuffix(dumpTables(t, raw), "\n"), "\n") {
		table, row, _ := strings.Cut(line, " ")
		out[table] = append(out[table], row)
	}
	return out
}

// countWhere counts rows of a query on the signet at path.
func countWhere(t *testing.T, path, query string, args ...any) int {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// plantPucks writes a puck with one board block in each scope, as rows
// shaped as 3.x's puck_save left them, into a signet rolled back to a step
// before 13, and returns their IDs.
func plantPucks(t *testing.T, path string, scopes ...string) []string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO writes (write_id, at, device_id, actor, harness, via) VALUES ('wr-puck-plant', 1, 'device-laptop', 'Example', 'test', 'mcp')`)
	var ids []string
	for i, scope := range scopes {
		id, block := fmt.Sprintf("puck-planted-%d", i), fmt.Sprintf("blk-planted-%d", i)
		exec(`INSERT INTO pucks (puck_id, scope, created_write) VALUES (?, ?, 'wr-puck-plant')`, id, scope)
		exec(`INSERT INTO puck_versions (version_id, puck_id, parent_id, title, archived, write_id) VALUES (?, ?, NULL, ?, 0, 'wr-puck-plant')`, "pv-"+id, id, fmt.Sprintf("Page %d", i))
		exec(`INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, 'board', 'wr-puck-plant')`, block, id)
		exec(`INSERT INTO block_versions (version_id, block_id, parent_id, position, removed, seq, write_id) VALUES (?, ?, NULL, 'a', 0, 1, 'wr-puck-plant')`, "bv-"+block, block)
		exec(`INSERT INTO puck_sequences (puck_id, seq) VALUES (?, 1)`, id)
		exec(`INSERT INTO item_ids (id, type) VALUES (?, 'puck'), (?, 'block')`, id, block)
		ids = append(ids, id)
	}
	return ids
}

// plantTodos writes, into a signet rolled back to step 6, what a build 4
// signet could hold: to-dos with several versions, their search, embedding,
// queue and item_ids rows, stored todo_save receipts, and todos blocks
// (a live block for each entry of live, so a puck named twice has two,
// and one already removed on the first). It returns the live blocks'
// current version IDs.
func plantTodos(t *testing.T, path string, live []string) []string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO writes (write_id, at, device_id, actor, harness, via) VALUES ('wr-todo-plant', 1, 'device-laptop', 'Example', 'test', 'mcp')`)
	for i := range 2 {
		id := fmt.Sprintf("todo-planted-%d", i)
		exec(`INSERT INTO todos (todo_id, scope, created_write) VALUES (?, 'project:orchard', 'wr-todo-plant')`, id)
		parent := any(nil)
		for v := range 3 {
			vid := fmt.Sprintf("tv-planted-%d-%d", i, v)
			exec(`INSERT INTO todo_versions (version_id, todo_id, parent_id, title, notes, state, position, write_id) VALUES (?, ?, ?, 'Net the cherries', 'Before they colour', ?, 'i', 'wr-todo-plant')`,
				vid, id, parent, []string{"open", "done", "open"}[v])
			parent = vid
		}
		item := id + "#0"
		exec(`INSERT INTO search_items (item_id, owner_id, class, scope, kind, chunk, summary, body, identifiers) VALUES (?, ?, 'todo', 'project:orchard', 'open', 0, 'Net the cherries', 'Before they colour', ?)`, item, id, id)
		exec(`INSERT INTO search_fts (rowid, summary, body, identifiers, label) SELECT rowid, summary, body, identifiers, label FROM search_items WHERE item_id = ?`, item)
		exec(`INSERT INTO embeddings (item_id, model_version, content_sha256, vector) VALUES (?, 'model-x', 'ff', x'00')`, item)
		exec(`INSERT INTO embed_queue (item_id, model_version, priority, enqueued_at) VALUES (?, 'model-y', 1, 1)`, item)
		exec(`INSERT INTO item_ids (id, type) VALUES (?, 'todo')`, id)
		exec(`INSERT INTO requests (request_key, tool, digest, result, at) VALUES (?, 'todo', 'dd', ?, 1)`,
			"request-todo-"+id, fmt.Sprintf(`{"todo":{"todo_id":%q,"version_id":"tv-planted-%d-2"}}`, id, i))
	}
	var versions []string
	block := func(puck, id string, removed bool) {
		var seq int
		if err := tx.QueryRow("SELECT seq FROM puck_sequences WHERE puck_id = ?", puck).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, 'todos', 'wr-todo-plant')`, id, puck)
		exec(`INSERT INTO item_ids (id, type) VALUES (?, 'block')`, id)
		exec(`INSERT INTO block_versions (version_id, block_id, parent_id, position, removed, seq, write_id) VALUES (?, ?, NULL, 'z', 0, ?, 'wr-todo-plant')`, "bv-"+id, id, seq+1)
		seq++
		if removed {
			exec(`INSERT INTO block_versions (version_id, block_id, parent_id, position, removed, seq, write_id) VALUES (?, ?, ?, 'z', 1, ?, 'wr-todo-plant')`, "bv-"+id+"-gone", id, "bv-"+id, seq+1)
			seq++
		} else {
			versions = append(versions, "bv-"+id)
		}
		exec("UPDATE puck_sequences SET seq = ? WHERE puck_id = ?", seq, puck)
	}
	for i, puck := range live {
		block(puck, fmt.Sprintf("blk-todos-%d", i), false)
	}
	if len(live) > 0 {
		block(live[0], "blk-todos-removed", true)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return versions
}

// A step 6 signet holding to-dos upgrades through step 7 (#366): the to-do
// tables, indexes and triggers go, each live todos block is retired by one
// system write as an owner's removal would be, the derived to-do rows go,
// and every other row, history included, stays as it was.
func TestStepSevenDropsTodos(t *testing.T) {
	for _, withBlocks := range []bool{true, false} {
		t.Run(fmt.Sprintf("todos blocks %v", withBlocks), func(t *testing.T) {
			signettest.PlantsWrites(t)
			s := sqliteService(t)
			nameBounty(t, s, orchard)
			typed := s.Typed()
			seedRecords(t, typed, 20)
			seedItems(t, typed, 3)
			// One canvas in each of two topics, so step 11 (one canvas per
			// topic, #419) has nothing to change and the test sees step 7
			// alone. 4.0 can't save a puck, so they are planted as rows,
			// like the todos blocks.
			shed := Scope{Kind: "project", ID: "shed"}
			nameBounty(t, s, shed)
			if _, err := typed.AppendJournal("note", "Pruned", &orchard); err != nil {
				t.Fatal(err)
			}
			path := s.Root()
			s.store.Close()
			rollBack(t, path, dropTodosStep-1)
			pucks := plantPucks(t, path, "project:orchard", "project:shed")
			var live []string
			if withBlocks {
				// Two live blocks on the first puck: still one advance
				// of its sequence.
				live = []string{pucks[0], pucks[0], pucks[1]}
			}
			retired := plantTodos(t, path, live)
			before := tableDump(t, path)
			seqBefore := countWhere(t, path, "SELECT coalesce(sum(seq), 0) FROM puck_sequences")

			// Up to the step before the canvas removal, which would convert
			// the planted pucks: its own tests are signetdb's.
			k := signetdb.Kind
			k.Steps = k.Steps[:signetdb.RemoveCanvasStep-1]
			upgraded, err := sqlstore.Open(context.Background(), path, k)
			if err != nil {
				t.Fatal(err)
			}
			upgraded.Close()
			after := tableDump(t, path)

			if n := countWhere(t, path, `SELECT count(*) FROM sqlite_schema WHERE name IN ('todos', 'todo_versions', 'todos_by_scope', 'todo_versions_by_todo')
				OR name LIKE 'todos\_%' ESCAPE '\' OR name LIKE 'todo\_%' ESCAPE '\'`); n != 0 {
				t.Fatalf("%d to-do tables, indexes or triggers remain", n)
			}
			for _, q := range []string{
				"SELECT count(*) FROM search_items WHERE class = 'todo'",
				"SELECT count(*) FROM embeddings WHERE item_id LIKE 'todo-%'",
				"SELECT count(*) FROM embed_queue WHERE item_id LIKE 'todo-%'",
				"SELECT count(*) FROM item_ids WHERE type = 'todo'",
				"SELECT count(*) FROM search_fts WHERE search_fts MATCH 'cherries'",
			} {
				if n := countWhere(t, path, q); n != 0 {
					t.Errorf("%s: %d", q, n)
				}
			}
			// Each live todos block's current version is a removal of the
			// version it had, under one system write; the removed block
			// gets nothing.
			newWrites := len(after["writes"]) - len(before["writes"])
			if withBlocks != (newWrites == 1) || newWrites > 1 {
				t.Fatalf("%d new writes (blocks %v)", newWrites, withBlocks)
			}
			if withBlocks {
				if n := countWhere(t, path, "SELECT count(*) FROM writes WHERE rowid = (SELECT max(rowid) FROM writes) AND via = 'system' AND actor = ? AND device_id = 'device-laptop' AND harness IS NULL",
					signetdb.SystemActor); n != 1 {
					t.Fatal("the retiring write isn't the signet's system write")
				}
			}
			if got := len(after["block_versions"]) - len(before["block_versions"]); got != len(retired) {
				t.Fatalf("%d new block versions, want %d", got, len(retired))
			}
			for _, v := range retired {
				if n := countWhere(t, path, `SELECT count(*) FROM block_versions c JOIN block_versions p ON p.version_id = c.parent_id
					WHERE p.version_id = ? AND c.removed = 1 AND c.position = p.position AND c.write_id = (SELECT write_id FROM writes ORDER BY rowid DESC LIMIT 1)
					AND c.seq = (SELECT s.seq FROM puck_sequences s JOIN puck_blocks b ON b.puck_id = s.puck_id WHERE b.block_id = c.block_id)`, v); n != 1 {
					t.Errorf("block version %s wasn't retired at its puck's new sequence number", v)
				}
			}
			pucksRetired := map[string]bool{}
			for _, p := range live {
				pucksRetired[p] = true
			}
			if got := countWhere(t, path, "SELECT coalesce(sum(seq), 0) FROM puck_sequences") - seqBefore; got != len(pucksRetired) {
				t.Fatalf("puck sequences advanced by %d, want one per puck with a live block (%d)", got, len(pucksRetired))
			}
			if n := countWhere(t, path, `SELECT count(*) FROM block_versions WHERE block_id = 'blk-todos-removed'`); withBlocks && n != 2 {
				t.Fatalf("the removed todos block has %d versions, want its 2", n)
			}
			// Every other row is unchanged; the changed tables lose only
			// to-do rows and gain only the retirement.
			changed := map[string]bool{"todos": true, "todo_versions": true, "search_items": true, "embeddings": true, "embed_queue": true, "item_ids": true, "requests": true}
			if withBlocks {
				changed["writes"], changed["block_versions"], changed["puck_sequences"] = true, true, true
			}
			for table, rows := range before {
				if changed[table] {
					continue
				}
				if strings.Join(after[table], "\n") != strings.Join(rows, "\n") {
					t.Errorf("table %s changed", table)
				}
			}
			for _, table := range []string{"writes", "block_versions"} {
				for i, row := range before[table] {
					if after[table][i] != row {
						t.Errorf("%s row %d changed", table, i)
					}
				}
			}
			for _, table := range []string{"search_items", "embeddings", "embed_queue", "item_ids", "requests"} {
				var kept []string
				for _, row := range before[table] {
					if !strings.Contains(row, "todo-planted-") {
						kept = append(kept, row)
					}
				}
				if strings.Join(after[table], "\n") != strings.Join(kept, "\n") {
					t.Errorf("table %s lost or changed more than its to-do rows", table)
				}
			}
			if n := countWhere(t, path, "SELECT count(*) FROM requests WHERE tool = 'todo'"); len(before["requests"]) < 3 || n != 0 {
				t.Fatalf("todo_save's receipts: %d left of the seeded ones (%d requests before)", n, len(before["requests"]))
			}
			// The rest of the upgrade converts the pucks, retired todos
			// blocks included, and the result checks clean.
			latest, err := OpenDB(path, DBOptions{})
			if err != nil {
				t.Fatal(err)
			}
			latest.Close()
			if check, err := CheckDB(path); err != nil || !check.OK() {
				t.Fatalf("the upgraded signet doesn't check clean: %+v %v", check, err)
			}
		})
	}
}

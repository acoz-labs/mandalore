package signetdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// OneCanvasStep is the schema step that runs the one-canvas migration.
const OneCanvasStep = 11

// OneCanvasMeta is the signet_meta key holding step 11's counts, written
// only when the step changed something.
const OneCanvasMeta = "one_canvas_migration"

// OneCanvasCounts are what the one-canvas migration changed.
type OneCanvasCounts struct {
	PucksArchived int `json:"pucks_archived"`
	HTMLRetired   int `json:"html_blocks_retired"`
	RecordRetired int `json:"record_blocks_retired"`
	BoardsRetired int `json:"board_blocks_retired"`
	BoardsAdded   int `json:"boards_added"`
}

// schemaOneCanvas (#419) makes a puck one canvas per topic. It adds no
// table; it is a schema step so it runs once, under the upgrade's
// snapshot, and 3.4.x can't open the signet afterwards.
func schemaOneCanvas(ctx context.Context, tx *sql.Tx) error {
	_, err := OneCanvas(ctx, tx)
	return err
}

// OneCanvas migrates every puck to the one-canvas shape, as an owner's
// writes would, under one system write, so history stays append-only:
//
//  1. In each topic, the canvas is the newest unarchived puck (by its
//     creation write's time, then ID) with a live board block; if none
//     has one, the newest unarchived puck, which gets an empty board.
//  2. Every other unarchived puck in the topic gets an archived version.
//  3. In every puck, archived or not, the first live board block by
//     position stays and every other live block (HTML, record, later
//     boards) gets a removal version, as step 7 retired to-do blocks.
//  4. Each puck it changes advances its sequence once.
//  5. The HTML search pieces go with their blocks (every puck piece is an
//     HTML block's), with their vectors and queue entries.
//
// Import runs it on an archive from before step 11 (internal/portable).
// The counts go into signet_meta under OneCanvasMeta.
func OneCanvas(ctx context.Context, tx *sql.Tx) (OneCanvasCounts, error) {
	var counts OneCanvasCounts
	type block struct{ id, typ, version, position string }
	type puck struct {
		id, scope, head, title string
		archived               bool
		at                     int64
		blocks                 []block
	}
	pucks := map[string]*puck{}
	rows, err := tx.QueryContext(ctx, `SELECT p.puck_id, p.scope, w.at, v.version_id, v.title, v.archived FROM pucks p
		JOIN writes w ON w.write_id = p.created_write
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)`)
	if err != nil {
		return counts, err
	}
	for rows.Next() {
		p := &puck{}
		if err := rows.Scan(&p.id, &p.scope, &p.at, &p.head, &p.title, &p.archived); err != nil {
			rows.Close()
			return counts, err
		}
		pucks[p.id] = p
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return counts, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT b.puck_id, b.block_id, b.type, v.version_id, v.position FROM puck_blocks b
		JOIN block_versions v ON v.block_id = b.block_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		WHERE v.removed = 0`)
	if err != nil {
		return counts, err
	}
	for rows.Next() {
		var puckID string
		var b block
		if err := rows.Scan(&puckID, &b.id, &b.typ, &b.version, &b.position); err != nil {
			rows.Close()
			return counts, err
		}
		if p := pucks[puckID]; p != nil {
			p.blocks = append(p.blocks, b)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return counts, err
	}
	ids := make([]string, 0, len(pucks))
	for id := range pucks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// The plan, before anything is written.
	archive := map[string]bool{}
	addBoard := map[string]bool{}
	retire := map[string][]block{}
	byTopic := map[string][]*puck{}
	for _, id := range ids {
		p := pucks[id]
		sort.Slice(p.blocks, func(i, j int) bool {
			if p.blocks[i].position != p.blocks[j].position {
				return p.blocks[i].position < p.blocks[j].position
			}
			return p.blocks[i].id < p.blocks[j].id
		})
		board := false
		for _, b := range p.blocks {
			if b.typ == "board" && !board {
				board = true
				continue
			}
			retire[id] = append(retire[id], b)
		}
		if !p.archived {
			byTopic[p.scope] = append(byTopic[p.scope], p)
		}
	}
	for _, topic := range byTopic {
		// Newest first: the creation write's time, then the ID.
		sort.Slice(topic, func(i, j int) bool {
			if topic[i].at != topic[j].at {
				return topic[i].at > topic[j].at
			}
			return topic[i].id > topic[j].id
		})
		canvas := topic[0]
		for _, p := range topic {
			if len(p.blocks) > len(retire[p.id]) { // it keeps a live board
				canvas = p
				break
			}
		}
		if len(canvas.blocks) == len(retire[canvas.id]) {
			addBoard[canvas.id] = true
		}
		for _, p := range topic {
			if p != canvas {
				archive[p.id] = true
			}
		}
	}
	touched := func(id string) bool { return archive[id] || addBoard[id] || len(retire[id]) > 0 }
	work := false
	for _, id := range ids {
		work = work || touched(id)
	}
	if !work {
		return counts, nil
	}
	var device string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
		return counts, fmt.Errorf("server_device_id: %w", err)
	}
	writeID := NewID("wr")
	if _, err := tx.ExecContext(ctx, "INSERT INTO writes (write_id, at, device_id, actor, via) VALUES (?, ?, ?, ?, ?)",
		writeID, time.Now().UnixNano(), device, SystemActor, string(ViaSystem)); err != nil {
		return counts, err
	}
	for _, id := range ids {
		if !touched(id) {
			continue
		}
		p := pucks[id]
		var seq int64
		if err := tx.QueryRowContext(ctx, "UPDATE puck_sequences SET seq = seq + 1 WHERE puck_id = ? RETURNING seq", id).Scan(&seq); err != nil {
			return counts, fmt.Errorf("puck %s's sequence: %w", id, err)
		}
		if archive[id] {
			if _, err := tx.ExecContext(ctx, "INSERT INTO puck_versions (version_id, puck_id, parent_id, title, archived, write_id) VALUES (?, ?, ?, ?, 1, ?)",
				NewID("pv"), id, p.head, p.title, writeID); err != nil {
				return counts, err
			}
			counts.PucksArchived++
		}
		for _, b := range retire[id] {
			if _, err := tx.ExecContext(ctx, `INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
				VALUES (?, ?, ?, ?, NULL, NULL, 1, ?, ?)`, NewID("bv"), b.id, b.version, b.position, seq, writeID); err != nil {
				return counts, err
			}
			switch b.typ {
			case "html":
				counts.HTMLRetired++
			case "record":
				counts.RecordRetired++
			case "board":
				counts.BoardsRetired++
			}
		}
		if addBoard[id] {
			blockID := NewID("blk")
			if _, err := tx.ExecContext(ctx, "INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, 'board', ?)", blockID, id, writeID); err != nil {
				return counts, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO item_ids (id, type) VALUES (?, 'block')", blockID); err != nil {
				return counts, err
			}
			// Every other live block is retired, so any position will do.
			if _, err := tx.ExecContext(ctx, `INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
				VALUES (?, ?, NULL, 'i', NULL, NULL, 0, ?, ?)`, NewID("bv"), blockID, seq, writeID); err != nil {
				return counts, err
			}
			counts.BoardsAdded++
		}
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM embeddings WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'puck');
DELETE FROM embed_queue WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'puck');
INSERT INTO search_fts (search_fts, rowid, summary, body, identifiers, label)
  SELECT 'delete', rowid, summary, body, identifiers, label FROM search_items WHERE class = 'puck';
DELETE FROM search_items WHERE class = 'puck';`); err != nil {
		return counts, err
	}
	raw, err := json.Marshal(counts)
	if err != nil {
		return counts, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO signet_meta (key, value) VALUES (?, ?)", OneCanvasMeta, string(raw))
	return counts, err
}

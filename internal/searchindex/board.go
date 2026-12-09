package searchindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Board pieces (#419): a puck's board text, searched by keyword and
// labelled by the findability job. Each frame is one piece, named by the
// frame, holding its text elements' text (labels bound to its shapes
// included); text outside every frame is one more piece. A piece longer
// than puckChunkBytes is split into chunks, numbered in order across the
// board: the frames by fractional index, then the outside text.
//
// Building pieces reads the board's elements, which costs too much to do
// on every page edit (plan step 1: 2 to 4 times the edit). A write that
// changes a board's elements marks it in board_text_dirty instead, and
// upkeep rebuilds a marked board once its mark, the first unindexed edit,
// is BoardTextSettle old (FlushBoards). A
// retitle or an archive change rebuilds at once (IndexBoard).

// BoardTextSettle is how long a board's first unindexed change waits
// before upkeep rebuilds its pieces: edits within it cost one rebuild.
const BoardTextSettle = 30 * time.Second

// boardText is the part of an element a piece reads.
type boardText struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"`
	Index        *string `json:"index"`
	FrameID      *string `json:"frameId"`
	ContainerID  *string `json:"containerId"`
	Text         string  `json:"text"`
	OriginalText *string `json:"originalText"`
	Name         *string `json:"name"`
}

func (e boardText) order() string {
	if e.Index != nil {
		return *e.Index
	}
	return ""
}

// text is a text element's own text: Excalidraw keeps the text as typed
// in originalText and the wrapped lines in text.
func (e boardText) text() string {
	if e.OriginalText != nil {
		return *e.OriginalText
	}
	return e.Text
}

// BoardPieceKey keys a board piece's context label: its block and a hash
// of its title and text, so a label describes exactly the text it was
// written for and retires on its own when that text changes.
func BoardPieceKey(blockID, summary, body string) string {
	sum := sha256.Sum256([]byte(summary + "\x00" + body))
	return blockID + "@" + hex.EncodeToString(sum[:16])
}

// boardItems are a board block's pieces while the block is live and its
// puck isn't archived, each with its current context label.
func boardItems(ctx context.Context, q Reader, blockID string) ([]item, error) {
	return boardItemsOf(ctx, q, blockID, false)
}

// boardItemsOf is boardItems, or with evenArchived an archived puck's
// pieces too: what they would be once it is unarchived.
func boardItemsOf(ctx context.Context, q Reader, blockID string, evenArchived bool) ([]item, error) {
	var puckID, typ, title string
	var scope sql.NullString
	var removed, archived bool
	err := q.QueryRowContext(ctx, `SELECT b.puck_id, b.type, p.scope, v.removed, pv.title, pv.archived
		FROM puck_blocks b JOIN pucks p ON p.puck_id = b.puck_id
		JOIN block_versions v ON v.block_id = b.block_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		JOIN puck_versions pv ON pv.puck_id = b.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = pv.version_id)
		WHERE b.block_id = ?`, blockID).Scan(&puckID, &typ, &scope, &removed, &title, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if typ != "board" || removed || archived && !evenArchived {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT element FROM board_elements WHERE block_id = ? AND is_deleted = 0 ORDER BY element_id", blockID)
	if err != nil {
		return nil, err
	}
	var els []boardText
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		var e boardText
		if json.Unmarshal([]byte(raw), &e) == nil {
			els = append(els, e)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []item
	n := 0
	for _, p := range boardPieces(els) {
		summary := title
		if p.frame != "" {
			summary += " › " + p.name
		}
		for _, chunk := range chunks(p.text, puckChunkBytes) {
			key := BoardPieceKey(blockID, summary, chunk)
			label, err := latestLabel(ctx, q, key)
			if err != nil {
				return nil, err
			}
			out = append(out, item{ItemID: fmt.Sprintf("%s#%d", blockID, n), OwnerID: blockID, Class: ClassPuck, Scope: scope, Chunk: n,
				Label: label, Summary: summary, Body: chunk, Identifiers: strings.TrimSpace(blockID + " " + puckID + " " + scopeID(scope) + " " + p.frame)})
			n++
		}
	}
	return out, nil
}

// boardPiece is one frame's text, or the text outside every frame
// (frame empty).
type boardPiece struct {
	frame, name, text string
}

// boardPieces groups a board's live text by frame. A text belongs to the
// frame its frameId names, or, bound to a container, to its container's;
// a frameId naming no live frame counts as outside. Text runs in
// fractional-index order. A frame with no text is a piece only when it
// has a name; an unnamed one is called "Frame", as Excalidraw shows it.
func boardPieces(els []boardText) []boardPiece {
	byID := map[string]boardText{}
	var frames []boardText
	for _, e := range els {
		byID[e.ID] = e
		if e.Type == "frame" {
			frames = append(frames, e)
		}
	}
	frameOf := func(e boardText) string {
		// A bound label goes with its container, whatever its own
		// frameId says, as get's frame reads it (board.FrameMembers).
		f := e.FrameID
		if e.ContainerID != nil {
			if c, ok := byID[*e.ContainerID]; ok {
				f = c.FrameID
			}
		}
		if f == nil || byID[*f].Type != "frame" {
			return ""
		}
		return *f
	}
	var texts []boardText
	for _, e := range els {
		if e.Type == "text" && strings.TrimSpace(e.text()) != "" {
			texts = append(texts, e)
		}
	}
	byOrder := func(list []boardText) {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].order() != list[j].order() {
				return list[i].order() < list[j].order()
			}
			return list[i].ID < list[j].ID
		})
	}
	byOrder(texts)
	byOrder(frames)
	held := map[string][]string{}
	for _, t := range texts {
		f := frameOf(t)
		held[f] = append(held[f], strings.TrimSpace(t.text()))
	}
	var out []boardPiece
	for _, f := range frames {
		name := ""
		if f.Name != nil {
			name = strings.TrimSpace(*f.Name)
		}
		if name == "" && len(held[f.ID]) == 0 {
			continue
		}
		if name == "" {
			name = "Frame"
		}
		out = append(out, boardPiece{frame: f.ID, name: name, text: strings.Join(held[f.ID], "\n")})
	}
	if outside := held[""]; len(outside) > 0 {
		out = append(out, boardPiece{text: strings.Join(outside, "\n")})
	}
	return out
}

// latestLabel is a key's current context label; an empty one (a
// withdrawn label) is none.
func latestLabel(ctx context.Context, q Reader, key string) (sql.NullString, error) {
	var label string
	err := q.QueryRowContext(ctx, `SELECT l.label FROM context_labels l JOIN writes w ON w.write_id = l.write_id
		WHERE l.owner_id = ? ORDER BY w.rowid DESC LIMIT 1`, key).Scan(&label)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullString{}, nil
	}
	return sql.NullString{String: label, Valid: label != ""}, err
}

// BoardPieceKeys are a board's current piece keys, from its elements as
// they stand, marked or not, its puck archived or not: what a label is
// checked against.
func BoardPieceKeys(ctx context.Context, q Reader, blockID string) (map[string]bool, error) {
	items, err := boardItemsOf(ctx, q, blockID, true)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, it := range items {
		out[BoardPieceKey(blockID, it.Summary, it.Body)] = true
	}
	return out, nil
}

// IndexBoard rebuilds a board's pieces from its elements now, and clears
// its mark.
func IndexBoard(ctx context.Context, tx Querier, blockID string) error {
	items, err := boardItems(ctx, tx, blockID)
	if err != nil {
		return err
	}
	if err := replace(ctx, tx, ClassPuck, blockID, items); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM board_text_dirty WHERE block_id = ?", blockID)
	return err
}

// MarkBoard notes, in the write that changed a board's elements, that its
// pieces need rebuilding; at is when, in Unix nanoseconds. A board
// already marked keeps its first mark, so steady edits still settle.
func MarkBoard(ctx context.Context, tx Querier, blockID string, at int64) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO board_text_dirty (block_id, since) VALUES (?, ?) ON CONFLICT (block_id) DO NOTHING", blockID, at)
	return err
}

// MarkAllBoards marks every board, as of the epoch, so the next flush
// rebuilds them all: an import whose canvases changed after the index was
// built (an archive from before the one-canvas step, #419).
func MarkAllBoards(ctx context.Context, tx Querier) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO board_text_dirty (block_id, since) SELECT block_id, 0 FROM puck_blocks WHERE type = 'board' ON CONFLICT (block_id) DO NOTHING")
	return err
}

// FlushBoards rebuilds the pieces of every board marked at or before
// before (Unix nanoseconds), and says how many.
func FlushBoards(ctx context.Context, tx Querier, before int64) (int, error) {
	ids, err := listOwners(ctx, tx, fmt.Sprintf("SELECT block_id FROM board_text_dirty WHERE since <= %d ORDER BY since, block_id", before))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := IndexBoard(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

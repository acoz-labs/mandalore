// Package searchindex keeps a signet's search index and searches it
// (docs/design/3.0/02-retrieval.md).
//
// The index is derived: search_items holds one row per searchable piece,
// and search_fts is an FTS5 table over it with external content, kept in
// step by explicit statements. Every function that changes the index runs
// inside the caller's write transaction, so the index changes in the same
// commit as the history it reflects and a filter can't lag.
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
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Reader is a transaction or connection the index reads through. Run
// Check and Keyword in one read transaction for a consistent view.
type Reader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Querier is a write transaction the index changes through.
type Querier interface {
	Reader
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Item classes.
const (
	ClassRecord     = "record"
	ClassJournal    = "journal"
	ClassPuck       = "puck"
	ClassAttachment = "attachment"
	ClassChaincode  = "chaincode"
	ClassAdopted    = "adopted"
)

// embedded are the classes the embedder reads: an allow-list, so a class
// searched by keyword only (puck and attachment text, listed apart
// from records) is never queued for embedding, before or after a restart.
var embedded = map[string]bool{ClassRecord: true, ClassJournal: true}

// Embedded says whether items of a class are embedded.
func Embedded(class string) bool { return embedded[class] }

// EmbeddedSQL is the embedded classes as an SQL list, for a query's
// "class IN (…)".
const EmbeddedSQL = "'record', 'journal'"

// item is one search_items row.
type item struct {
	ItemID, OwnerID, Class string
	Scope, Kind            sql.NullString
	Chunk                  int
	// Label is the droid's one-line context label for the piece, if it has
	// a current one (puck pieces, from the findability job).
	Label         sql.NullString
	Summary, Body string
	Identifiers   string
}

func (i item) key() string {
	return fmt.Sprintf("%s|%s|%s|%v|%v|%d|%v|%q|%q|%q", i.ItemID, i.OwnerID, i.Class, i.Scope, i.Kind, i.Chunk, i.Label, i.Summary, i.Body, i.Identifiers)
}

// scopeID is the ID part of a '<kind>:<id>' scope key.
func scopeID(scope sql.NullString) string {
	if !scope.Valid {
		return ""
	}
	_, id, _ := strings.Cut(scope.String, ":")
	return id
}

// recordItems are a record's pieces: one per current head while the record
// is visible (record_state), none while it is withheld. A record in content
// conflict has one piece per head, numbered in head-ID order. A record in
// move conflict has no current scope, so its pieces have none either.
func recordItems(ctx context.Context, q Reader, recordID string) ([]item, error) {
	var heads, visibility string
	var scope, kind sql.NullString
	err := q.QueryRowContext(ctx, `SELECT s.heads, s.visibility, s.current_scope, r.kind
		FROM record_state s JOIN records r ON r.record_id = s.record_id WHERE s.record_id = ?`, recordID).Scan(&heads, &visibility, &scope, &kind)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if visibility != "visible" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(heads), &ids); err != nil {
		return nil, fmt.Errorf("record %s: heads: %w", recordID, err)
	}
	sort.Strings(ids)
	out := make([]item, 0, len(ids))
	for n, id := range ids {
		it := item{ItemID: fmt.Sprintf("%s#%d", recordID, n), OwnerID: recordID, Class: ClassRecord, Scope: scope, Kind: kind, Chunk: n}
		if err := q.QueryRowContext(ctx, "SELECT summary, body FROM revisions WHERE revision_id = ? AND record_id = ?", id, recordID).Scan(&it.Summary, &it.Body); err != nil {
			return nil, fmt.Errorf("record %s: head %s: %w", recordID, id, err)
		}
		// 2.x's identifiers: the revision, its record and its scope's ID.
		it.Identifiers = strings.TrimSpace(id + " " + recordID + " " + scopeID(scope))
		out = append(out, it)
	}
	return out, nil
}

// KindDroidNote is the journal kind of the droid's notes (#415): upkeep
// findings, not memory, so they get no search piece.
const KindDroidNote = "droid-note"

// journalItem is a journal entry's one piece. Entries have a kind and a
// summary and are never withdrawn. A droid note has none.
func journalItem(ctx context.Context, q Reader, entryID string) ([]item, error) {
	it := item{ItemID: entryID + "#0", OwnerID: entryID, Class: ClassJournal}
	err := q.QueryRowContext(ctx, "SELECT scope, kind, summary FROM journal_entries WHERE entry_id = ?", entryID).Scan(&it.Scope, &it.Kind, &it.Summary)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if it.Kind.String == KindDroidNote {
		return nil, nil
	}
	it.Identifiers = strings.TrimSpace(entryID + " " + scopeID(it.Scope))
	return []item{it}, nil
}

// puckBlockItems are an html block's pieces: its text, split into chunks,
// under its puck's title, while the block is live and the puck isn't
// archived, each with its current context label. Other block types have
// no text of their own.
func puckBlockItems(ctx context.Context, q Reader, blockID string) ([]item, error) {
	var puckID, typ, title, versionWrite string
	var scope sql.NullString
	var html sql.NullString
	var removed, archived bool
	err := q.QueryRowContext(ctx, `SELECT b.puck_id, b.type, p.scope, v.html, v.removed, pv.title, pv.archived, v.write_id
		FROM puck_blocks b JOIN pucks p ON p.puck_id = b.puck_id
		JOIN block_versions v ON v.block_id = b.block_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		JOIN puck_versions pv ON pv.puck_id = b.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = pv.version_id)
		WHERE b.block_id = ?`, blockID).Scan(&puckID, &typ, &scope, &html, &removed, &title, &archived, &versionWrite)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if typ != "html" || removed || archived || !html.Valid {
		return nil, nil
	}
	labels, err := pieceLabels(ctx, q, blockID, versionWrite)
	if err != nil {
		return nil, err
	}
	var out []item
	for n, chunk := range chunks(HTMLText(html.String), puckChunkBytes) {
		out = append(out, item{ItemID: fmt.Sprintf("%s#%d", blockID, n), OwnerID: blockID, Class: ClassPuck, Scope: scope, Chunk: n,
			Label: labels[n], Summary: title, Body: chunk, Identifiers: strings.TrimSpace(blockID + " " + puckID + " " + scopeID(scope))})
	}
	return out, nil
}

// pieceLabels are a block's current context labels by chunk: the latest
// label of each chunk written after the block's current version, since a
// label describes the text it was written for. An empty label (a reverted
// one) is none.
func pieceLabels(ctx context.Context, q Reader, blockID, versionWrite string) (map[int]sql.NullString, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.chunk, l.label FROM context_labels l JOIN writes w ON w.write_id = l.write_id
		WHERE l.owner_id = ? AND w.rowid > (SELECT rowid FROM writes WHERE write_id = ?) ORDER BY w.rowid`, blockID, versionWrite)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]sql.NullString{}
	for rows.Next() {
		var chunk int
		var label string
		if err := rows.Scan(&chunk, &label); err != nil {
			return nil, err
		}
		out[chunk] = sql.NullString{String: label, Valid: label != ""}
	}
	return out, rows.Err()
}

// puckChunkBytes is the most text one puck piece holds: about a long
// record's body.
const puckChunkBytes = 4096

// chunks splits text into pieces of at most n bytes, at a line or space
// where there is one, never inside a character.
func chunks(text string, n int) []string {
	var out []string
	for text != "" {
		if len(text) <= n {
			out = append(out, text)
			break
		}
		cut := strings.LastIndexAny(text[:n], "\n ")
		if cut <= n/2 {
			cut = n
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		out = append(out, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	return out
}

// HTMLText is sanitized HTML's text: tags dropped, a line break between
// blocks, runs of spaces collapsed.
func HTMLText(s string) string {
	t := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	for {
		switch t.Next() {
		case html.ErrorToken:
			lines := strings.Split(b.String(), "\n")
			var kept []string
			for _, l := range lines {
				if l = strings.Join(strings.Fields(l), " "); l != "" {
					kept = append(kept, l)
				}
			}
			return strings.Join(kept, "\n")
		case html.TextToken:
			b.Write(t.Text())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := t.TagName()
			switch string(name) {
			case "p", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "blockquote", "dt", "dd",
				"table", "ul", "ol", "dl", "details", "summary", "figure", "figcaption", "hr", "caption":
				b.WriteByte('\n')
			case "td", "th":
				b.WriteByte(' ')
			}
		}
	}
}

// unindex removes an owner's pieces from search_fts and search_items.
func unindex(ctx context.Context, tx Querier, class, owner string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts (search_fts, rowid, summary, body, identifiers, label)
		SELECT 'delete', rowid, summary, body, identifiers, label FROM search_items WHERE class = ? AND owner_id = ?`, class, owner); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM search_items WHERE class = ? AND owner_id = ?", class, owner)
	return err
}

// EmbedText is the text a piece's vector is made from, and ContentSHA256
// its hash: a stored vector is reused only while the hash matches.
func EmbedText(summary, body string, label sql.NullString) string {
	text := summary
	if body != "" {
		text += "\n" + body
	}
	if label.Valid && label.String != "" {
		text = label.String + "\n" + text
	}
	// A piece's text stays within the model's per-request context (8192
	// tokens) however it tokenizes: no more bytes than that, cut at a rune
	// boundary. A record body is at most 8 KiB, so only the tail of an
	// unusually long one is left out of its vector; keyword search sees it.
	if len(text) > MaxEmbedBytes {
		cut := MaxEmbedBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	return text
}

// MaxEmbedBytes bounds the text a vector is made from.
const MaxEmbedBytes = 8000

// ContentSHA256 is the hex SHA-256 of a piece's embedding text.
func ContentSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// AnyModel is the model version a write queues an item for: the
// embedder the server runs, whichever that is, since a signet doesn't know
// its server's configuration. A re-index for a named version queues under
// that version at priority 1.
const AnyModel = ""

func insert(ctx context.Context, tx Querier, items []item) error {
	for _, it := range items {
		var rowid int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO search_items (item_id, owner_id, class, scope, kind, chunk, heading_path, label, summary, body, identifiers)
			VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?) RETURNING rowid`,
			it.ItemID, it.OwnerID, it.Class, it.Scope, it.Kind, it.Chunk, it.Label, it.Summary, it.Body, it.Identifiers).Scan(&rowid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO search_fts (rowid, summary, body, identifiers, label) VALUES (?, ?, ?, ?, ?)",
			rowid, it.Summary, it.Body, it.Identifiers, it.Label); err != nil {
			return err
		}
		// A new or changed piece is searchable by keyword at once; its
		// vector waits in the queue, first in line (priority 0). Puck text
		// isn't embedded: meaning search keeps its top hits before it
		// filters by class, so long pucks would crowd records out.
		if !embedded[it.Class] {
			continue
		}
		if err := queue(ctx, tx, it.ItemID); err != nil {
			return err
		}
	}
	return nil
}

// IndexRecord replaces a record's pieces with those of its current
// record_state row. Call it in the write transaction that changed the row,
// after the row is written.
func IndexRecord(ctx context.Context, tx Querier, recordID string) error {
	items, err := recordItems(ctx, tx, recordID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassRecord, recordID, items)
}

// replace swaps an owner's pieces for items. A piece that is gone (its
// record withdrawn, or a head fewer) loses its stored vectors in the same
// transaction, and is queued so the server drops it from its in-memory
// matrix: no withdrawn content stays searchable by meaning.
func replace(ctx context.Context, tx Querier, class, owner string, items []item) error {
	rows, err := tx.QueryContext(ctx, "SELECT item_id FROM search_items WHERE class = ? AND owner_id = ?", class, owner)
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		old = append(old, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if err := unindex(ctx, tx, class, owner); err != nil {
		return err
	}
	if err := insert(ctx, tx, items); err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, it := range items {
		kept[it.ItemID] = true
	}
	for _, id := range old {
		if kept[id] || !embedded[class] {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM embeddings WHERE item_id = ?", id); err != nil {
			return err
		}
		if err := queue(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// queue asks the embedding worker to look at an item: embed it, or, if it
// no longer exists, drop it from the matrix.
func queue(ctx context.Context, tx Querier, id string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO embed_queue (item_id, model_version, priority, enqueued_at) VALUES (?, ?, 0, ?)
		ON CONFLICT (item_id, model_version) DO UPDATE SET priority = 0, enqueued_at = excluded.enqueued_at`,
		id, AnyModel, time.Now().UnixNano())
	return err
}

// IndexJournal indexes a journal entry in the transaction that appended it.
func IndexJournal(ctx context.Context, tx Querier, entryID string) error {
	items, err := journalItem(ctx, tx, entryID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassJournal, entryID, items)
}

// IndexPuckBlock replaces an html block's pieces with its current text,
// in the transaction that changed the block or its puck.
func IndexPuckBlock(ctx context.Context, tx Querier, blockID string) error {
	items, err := puckBlockItems(ctx, tx, blockID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassPuck, blockID, items)
}

// source is one class of the index: how to list its owners and derive an
// owner's pieces.
type source struct {
	class string
	list  string
	items func(context.Context, Reader, string) ([]item, error)
}

// sources are every class, in the order a rebuild inserts them.
var sources = []source{
	{ClassPuck, "SELECT block_id FROM puck_blocks WHERE type = 'html' ORDER BY block_id", puckBlockItems},
	{ClassRecord, "SELECT record_id FROM record_state ORDER BY record_id", recordItems},
	{ClassJournal, "SELECT entry_id FROM journal_entries ORDER BY entry_id", journalItem},
	{ClassAttachment, "SELECT attachment_id FROM attachments ORDER BY attachment_id", attachmentItems},
	{ClassChaincode, "SELECT chaincode_id FROM chaincodes ORDER BY chaincode_id", chaincodeItems},
	{ClassAdopted, "SELECT item_id FROM adopted_items ORDER BY item_id", adoptedItems},
}

func listOwners(ctx context.Context, q Reader, query string) ([]string, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Rebuild replaces the whole index with one derived from history, inside
// the caller's write transaction. Import, and opening a signet whose index
// disagrees with its history, use it. It reads stored text only; nothing
// is extracted again.
func Rebuild(ctx context.Context, tx Querier) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO search_fts (search_fts) VALUES ('delete-all')"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_items"); err != nil {
		return err
	}
	for _, src := range sources {
		ids, err := listOwners(ctx, tx, src.list)
		if err != nil {
			return err
		}
		for _, id := range ids {
			items, err := src.items(ctx, tx, id)
			if err == nil {
				err = insert(ctx, tx, items)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Check compares the stored index with one derived from history. It lists
// differences by item ID; an empty list means search_items is exact.
// CheckFTS checks the other half, search_fts against search_items.
func Check(ctx context.Context, q Reader) ([]string, error) {
	want := map[string]string{}
	var classes []string
	for _, src := range sources {
		classes = append(classes, "'"+src.class+"'")
		ids, err := listOwners(ctx, q, src.list)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			items, err := src.items(ctx, q, id)
			if err != nil {
				return nil, err
			}
			for _, it := range items {
				want[it.ItemID] = it.key()
			}
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT item_id, owner_id, class, scope, kind, chunk, label, summary, body, identifiers FROM search_items
		WHERE class IN (`+strings.Join(classes, ", ")+`)`)
	if err != nil {
		return nil, err
	}
	have := map[string]string{}
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.ItemID, &it.OwnerID, &it.Class, &it.Scope, &it.Kind, &it.Chunk, &it.Label, &it.Summary, &it.Body, &it.Identifiers); err != nil {
			rows.Close()
			return nil, err
		}
		have[it.ItemID] = it.key()
	}
	// A read that fails partway is an error to report, not a difference
	// that would trigger a rebuild (#297 review).
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var diffs []string
	for id, k := range want {
		if got, ok := have[id]; !ok {
			diffs = append(diffs, "missing "+id)
		} else if got != k {
			diffs = append(diffs, "differs "+id)
		}
	}
	for id := range have {
		if _, ok := want[id]; !ok {
			diffs = append(diffs, "extra "+id)
		}
	}
	sort.Strings(diffs)
	return diffs, nil
}

// CheckFTS runs FTS5's integrity check of search_fts against its content
// table, search_items, so a row mapping broken by a rowid change shows. It
// changes nothing, but FTS5 runs it as an INSERT, so it needs a write
// transaction. A nil error means the two agree.
func CheckFTS(ctx context.Context, tx Querier) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO search_fts (search_fts, rank) VALUES ('integrity-check', 1)")
	return err
}

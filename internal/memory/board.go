package memory

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Boards (docs/design/3.0/07-pucks-and-holotable.md, "Boards"): one stored
// scene per board block, keyed by element ID, with deleted elements kept as
// tombstones (board_elements), and every applied version logged
// (board_changes). Elements arrive checked and normalized by the server
// (internal/holotable/board); this file merges them.

// Board bounds, checked after every merge.
const (
	MaxBoardElements   = 10_000  // live elements
	MaxBoardBytes      = 8 << 20 // live elements' JSON
	MaxBoardTombstones = 100_000 // deleted elements, kept small
	// maxVersion keeps versions and nonces exact in JavaScript (the
	// checker refuses larger ones from the page).
	maxVersion = 1<<31 - 1
)

// BoardElement is one element: its identity, version, tombstone state, the
// file it shows, its normalized JSON, and the puck change that set it.
type BoardElement struct {
	ID        string `json:"id"`
	Version   int64  `json:"version"`
	Nonce     int64  `json:"version_nonce"`
	IsDeleted bool   `json:"is_deleted,omitempty"`
	FileID    string `json:"-"`
	JSON      string `json:"-"`
	Seq       int64  `json:"seq"`
	// Normalized says the checker changed what was sent (a key dropped, a
	// colour or link rewritten): a page's element is then stored as a new
	// version, so the page adopts the stored form.
	Normalized bool `json:"-"`
	// FontFilled says the checker gave a live text sent without a font the
	// default one (board.DefaultFontFamily): the merge then compares a
	// stored text without a font as having it (fontAsSent).
	FontFilled bool `json:"-"`
}

// Element is the element's own JSON, as Excalidraw reads it.
func (e BoardElement) Element() json.RawMessage { return json.RawMessage(e.JSON) }

// BoardFile is an image placed on a board, by its Excalidraw fileId.
type BoardFile struct {
	FileID string
	Data   []byte
}

// BoardConflict is an element an agent changed that someone else changed
// after the agent's base_seq: the other change was kept.
type BoardConflict struct {
	ElementID string `json:"element_id"`
	Seq       int64  `json:"seq"`
}

// storedElement is a board_elements row.
type storedElement struct {
	version, nonce int64
	deleted        bool
	json           string
	seq            int64
}

func loadElements(q querier, blockID string) (map[string]storedElement, error) {
	rows, err := q.QueryContext(bg, `SELECT element_id, version, version_nonce, is_deleted, element, seq FROM board_elements WHERE block_id = ?`, blockID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]storedElement{}
	for rows.Next() {
		var id string
		var e storedElement
		if err := rows.Scan(&id, &e.version, &e.nonce, &e.deleted, &e.json, &e.seq); err != nil {
			return nil, err
		}
		out[id] = e
	}
	return out, rows.Err()
}

// nonce is a new random versionNonce, as Excalidraw makes them.
func nonce() int64 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return int64(binary.BigEndian.Uint32(b[:]) >> 1)
}

// withVersion writes an element's JSON with the version, nonce, deleted
// state and time the server set. A deleted element keeps only what
// identifies it (id, type, version, nonce, isDeleted, updated) and its
// fractional index: a tombstone carries no content, so erased strokes
// don't fill a board. The index stays because Excalidraw gives an element
// without one an index at a new version: a page that restored an indexless
// tombstone sent it back, and every open page saved forever (#419).
func withVersion(raw string, version, nonce int64, deleted bool) (string, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", err
	}
	if deleted {
		t := map[string]any{"id": m["id"], "type": m["type"]}
		if index, ok := m["index"]; ok && index != nil {
			t["index"] = index
		}
		m = t
	}
	m["version"], m["versionNonce"], m["isDeleted"], m["updated"] = version, nonce, deleted, time.Now().UnixMilli()
	out, err := json.Marshal(m)
	return string(out), err
}

// sameContent reports whether two elements' JSON differ only in the fields
// the server sets on every change.
func sameContent(a, b string) bool {
	strip := func(s string) string {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(s)))
		dec.UseNumber()
		if dec.Decode(&m) != nil {
			return s
		}
		delete(m, "version")
		delete(m, "versionNonce")
		delete(m, "updated")
		delete(m, "isDeleted") // compared on its own
		out, _ := json.Marshal(m)
		return string(out)
	}
	return strip(a) == strip(b)
}

// BoardDefaultFont is board.DefaultFontFamily; memory doesn't import the
// checker, and a test in holotable/board keeps the two equal.
const BoardDefaultFont = 5

// fontAsSent is a stored element as the merge compares it with an agent's
// element whose font the checker filled (#425): a live text stored without
// a font, as 3.5 stored agents' text, reads as having the default one. An
// element sent with an explicit font compares with the stored copy as it
// is, so sending fontFamily 5 on such a text is a change.
func fontAsSent(stored string, filled bool) string {
	if !filled || !strings.Contains(stored, `"type":"text"`) || strings.Contains(stored, `"fontFamily":`) {
		return stored
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(stored)))
	dec.UseNumber()
	if dec.Decode(&m) != nil || m["type"] != "text" || m["isDeleted"] == true {
		return stored
	}
	m["fontFamily"] = BoardDefaultFont
	out, err := json.Marshal(m)
	if err != nil {
		return stored
	}
	return string(out)
}

// sameAsSent is sameContent for an agent's element, where an index the
// agent left out, or one agentIndexes replaced (indexed), isn't a
// difference.
func sameAsSent(have, sent string, indexed bool) bool {
	if indexed {
		a, errA := withoutIndex(have)
		b, errB := withoutIndex(sent)
		if errA == nil && errB == nil {
			have, sent = a, b
		}
	}
	return sameContent(have, sent)
}

// putElement writes one element's new version: the mirror row and its
// history row, at the puck change seq, and marks the board's text for
// rebuilding.
func putElement(tx *signetdb.Tx, blockID string, seq int64, id string, version, nonce int64, deleted bool, raw string) error {
	if _, err := tx.ExecContext(bg, `INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (block_id, element_id) DO UPDATE SET version = excluded.version,
		version_nonce = excluded.version_nonce, is_deleted = excluded.is_deleted, element = excluded.element, seq = excluded.seq`,
		blockID, id, version, nonce, deleted, raw, seq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO board_changes (block_id, seq, element_id, version, element, write_id) VALUES (?, ?, ?, ?, ?, ?)`,
		blockID, seq, id, version, raw, tx.WriteID); err != nil {
		return err
	}
	// Its search pieces are rebuilt once edits settle (#419).
	return searchindex.MarkBoard(bg, tx, blockID, time.Now().UnixNano())
}

// mergeAgent merges the scene an agent wants into a board, by the note's
// rule. Each element the agent changed takes the stored version plus one
// and a new nonce, so agents never manage versions. An element the agent
// read (set at or before baseSeq) and left out becomes a tombstone. One
// someone else added or changed after baseSeq that the agent didn't
// mention is kept; one both changed keeps the other change and is listed
// as a conflict.
//
// A partial write lists only the elements to change: none left out is
// deleted, so an agent can edit a board too large to send in one call. A
// whole-scene write that would delete elements it could have read, by
// leaving them out or sending them deleted, but keeps none of them is
// refused: it most likely never read the board (#357).
func mergeAgent(tx *signetdb.Tx, blockID string, seq, baseSeq int64, want []BoardElement, partial bool) (agentMerge, error) {
	var out agentMerge
	stored, err := loadElements(tx, blockID)
	if err != nil {
		return out, err
	}
	// sent is the elements as the agent sent them; want, with indexes.
	sent := map[string]string{}
	filled := map[string]bool{}
	for _, e := range want {
		sent[e.ID] = e.JSON
		filled[e.ID] = e.FontFilled
	}
	want = slices.Clone(want)
	indexed, err := agentIndexes(stored, want)
	if err != nil {
		return out, err
	}
	out.Conflicts = []BoardConflict{}
	mentioned := map[string]bool{}
	// The write's elements, stored at the end once the pair rule has run.
	var writes []boardWrite
	put := func(id, raw string, version int64, deleted bool) error {
		if version > maxVersion {
			return limitExceeded("element %s is at its last version", id)
		}
		n := nonce()
		stored, err := withVersion(raw, version, n, deleted)
		if err != nil {
			return err
		}
		writes = append(writes, boardWrite{id: id, version: version, nonce: n, deleted: deleted, raw: stored})
		out.Applied++
		return nil
	}
	// keptRead is whether the agent keeps live any element that stood live
	// at base_seq; sentDeleted counts those, unchanged since, it sends
	// deleted.
	keptRead, sentDeleted := false, 0
	// later are elements someone else changed after base_seq that the
	// agent sent changed; since, ones it sent as they stand now. Either
	// counts as kept and read if it stood at base_seq and the agent
	// doesn't send it deleted.
	var later, since []BoardElement
	for _, e := range want {
		if mentioned[e.ID] {
			return out, invalidInput("element %s is listed twice", e.ID)
		}
		mentioned[e.ID] = true
		st, ok := stored[e.ID]
		if ok && !st.deleted && st.seq <= baseSeq {
			if e.IsDeleted {
				sentDeleted++
			} else {
				keptRead = true
			}
		}
		switch {
		case !ok && e.IsDeleted:
			continue
		case !ok:
			if err := put(e.ID, e.JSON, 1, false); err != nil {
				return out, err
			}
		case st.deleted == e.IsDeleted && sameContent(fontAsSent(st.json, e.FontFilled), e.JSON):
			if st.seq > baseSeq {
				since = append(since, e)
			}
			continue
		case st.seq > baseSeq:
			// Someone else changed it since base_seq: their change stands.
			// It's a conflict only if the agent changed it too (below).
			later = append(later, e)
		default:
			if err := put(e.ID, e.JSON, st.version+1, e.IsDeleted); err != nil {
				return out, err
			}
			if e.IsDeleted {
				out.deleted(e.ID)
			}
		}
	}
	var gone []string
	if !partial {
		for id, st := range stored {
			if !mentioned[id] && !st.deleted && st.seq <= baseSeq {
				gone = append(gone, id)
			}
		}
		sort.Strings(gone)
	}
	deletes := len(gone) + sentDeleted
	if keptRead || deletes == 0 {
		since = nil // only a save that deletes and keeps nothing yet needs them
	}
	if check := append(later[:len(later):len(later)], since...); len(check) > 0 {
		base, err := elementsAt(tx, blockID, baseSeq, check)
		if err != nil {
			return out, err
		}
		for _, e := range check {
			if b, ok := base[e.ID]; ok && !b.deleted && !e.IsDeleted && !stored[e.ID].deleted {
				// It stood at base_seq and the agent keeps it, so it kept
				// one it read, even though someone else changed it since.
				// One someone else deleted since stays deleted, so sending
				// it live keeps nothing (#357).
				keptRead = true
			}
		}
		for _, e := range later {
			if b, ok := base[e.ID]; ok && b.deleted == e.IsDeleted && sameAsSent(fontAsSent(b.json, filled[e.ID]), sent[e.ID], indexed[e.ID]) {
				continue // sent back as it was at base_seq: not the agent's change
			}
			out.Conflicts = append(out.Conflicts, BoardConflict{ElementID: e.ID, Seq: stored[e.ID].seq})
		}
	}
	if !partial {
		if deletes > 0 && !keptRead {
			return out, invalidInput("this save would delete %d elements of the board it could have read and keeps none of them: read the board with get on the block, or send partial: true", deletes)
		}
		for _, id := range gone {
			if err := put(id, stored[id].json, stored[id].version+1, true); err != nil {
				return out, err
			}
			out.deleted(id)
		}
	}
	var repaired []string
	if writes, repaired, err = boardPairs(stored, writes, false); err != nil {
		return out, err
	}
	out.RepairedCount = len(repaired)
	out.Repaired = repaired[:min(len(repaired), maxListedDeletes)]
	hints := freeTextHints(stored, writes)
	out.HintCount = len(hints)
	out.Hints = hints[:min(len(hints), maxListedDeletes)]
	return out, putWrites(tx, blockID, seq, writes)
}

// putWrites stores a write's elements.
func putWrites(tx *signetdb.Tx, blockID string, seq int64, writes []boardWrite) error {
	for _, w := range writes {
		if err := putElement(tx, blockID, seq, w.id, w.version, w.nonce, w.deleted, w.raw); err != nil {
			return err
		}
	}
	return nil
}

// boardChangeAtQuery finds an element's last change at or before a seq.
// Asked one element at a time, SQLite's min/max shortcut reads one entry
// of board_changes_by_element, whatever the element's history (#357).
const boardChangeAtQuery = `SELECT max(seq) FROM board_changes WHERE block_id = ? AND element_id = ? AND seq <= ?`

// elementsAt reads the given elements as they stood at seq, from the
// board's change log. It finds each one's last change at or before seq
// from the log's index alone (never reading the stored JSON of other
// rows), then reads just that row by primary key. Only elements someone
// else changed after base_seq come here.
func elementsAt(tx *signetdb.Tx, blockID string, seq int64, want []BoardElement) (map[string]storedElement, error) {
	out := map[string]storedElement{}
	for _, e := range want {
		var at sql.NullInt64
		if err := tx.QueryRowContext(bg, boardChangeAtQuery, blockID, e.ID, seq).Scan(&at); err != nil {
			return nil, err
		}
		if !at.Valid {
			continue // no change at or before seq: it didn't stand then
		}
		var raw string
		if err := tx.QueryRowContext(bg, `SELECT element FROM board_changes WHERE block_id = ? AND seq = ? AND element_id = ?`, blockID, at.Int64, e.ID).Scan(&raw); err != nil {
			return nil, err
		}
		var head struct {
			IsDeleted bool `json:"isDeleted"`
		}
		_ = json.Unmarshal([]byte(raw), &head)
		out[e.ID] = storedElement{json: raw, deleted: head.IsDeleted}
	}
	return out, nil
}

// agentMerge is what an agent's board write did.
type agentMerge struct {
	Applied      int
	Conflicts    []BoardConflict
	Deleted      []string // the first maxListedDeletes
	DeletedCount int
	// Repaired lists the first maxListedDeletes elements the pair rules
	// changed (boardPairs); RepairedCount counts them all.
	Repaired      []string
	RepairedCount int
	// Hints lists the first maxListedDeletes free texts the write placed
	// inside a shape (freeTextHints); HintCount counts them all.
	Hints     []BoardHint
	HintCount int
}

const maxListedDeletes = 100

func (m *agentMerge) deleted(id string) {
	m.DeletedCount++
	if len(m.Deleted) < maxListedDeletes {
		m.Deleted = append(m.Deleted, id)
	}
}

// planPage decides which of the page's elements win by Excalidraw's rule
// (a higher version wins; on a tie, the lower nonce) without writing.
func planPage(stored map[string]storedElement, in []BoardElement) (win []BoardElement, stale []string, err error) {
	seen := map[string]bool{}
	for _, e := range in {
		if seen[e.ID] {
			return nil, nil, invalidInput("element %s is listed twice", e.ID)
		}
		seen[e.ID] = true
		if e.Version < 1 {
			return nil, nil, invalidInput("element %s has no version", e.ID)
		}
		st, ok := stored[e.ID]
		if ok && !(e.Version > st.version || e.Version == st.version && e.Nonce < st.nonce) {
			stale = append(stale, e.ID)
			continue
		}
		win = append(win, e)
	}
	return win, stale, nil
}

// putPage writes the page's winning elements. One the checker normalized
// is stored a version on, with a new nonce, so the page adopts the stored
// form when it streams back; a deleted one is stored as a tombstone.
func putPage(tx *signetdb.Tx, blockID string, seq int64, stored map[string]storedElement, win []BoardElement) ([]string, error) {
	applied := []string{}
	var writes []boardWrite
	for _, e := range win {
		version, n, raw := e.Version, e.Nonce, e.JSON
		if e.Normalized || e.IsDeleted {
			if e.Normalized {
				version = max(e.Version, stored[e.ID].version) + 1
				n = nonce()
			}
			if version > maxVersion {
				return nil, limitExceeded("element %s is at its last version", e.ID)
			}
			var err error
			if raw, err = withVersion(e.JSON, version, n, e.IsDeleted); err != nil {
				return nil, err
			}
		}
		writes = append(writes, boardWrite{id: e.ID, version: version, nonce: n, deleted: e.IsDeleted, raw: raw})
		applied = append(applied, e.ID)
	}
	writes, _, err := boardPairs(stored, writes, true)
	if err != nil {
		return nil, err
	}
	return applied, putWrites(tx, blockID, seq, writes)
}

// checkBoard enforces a board's bounds after a merge: live elements and
// their JSON, and tombstones, counted apart.
func checkBoard(tx *signetdb.Tx, blockID string) error {
	var live, size, dead int64
	if err := tx.QueryRowContext(bg, `SELECT coalesce(sum(is_deleted = 0), 0), coalesce(sum(CASE WHEN is_deleted = 0 THEN length(element) END), 0),
		coalesce(sum(is_deleted), 0) FROM board_elements WHERE block_id = ?`, blockID).Scan(&live, &size, &dead); err != nil {
		return err
	}
	if live > MaxBoardElements {
		return limitExceeded("the board would hold %d elements; the limit is %d", live, MaxBoardElements)
	}
	if size > MaxBoardBytes {
		return limitExceeded("the board's elements would be %d bytes; the limit is %d", size, MaxBoardBytes)
	}
	if dead > MaxBoardTombstones {
		return limitExceeded("the board would keep %d deleted elements; the limit is %d", dead, MaxBoardTombstones)
	}
	return nil
}

// putBoardFiles stores a board's images as blobs. A file ID names one
// image for good: the same bytes again are kept once, other bytes are
// refused.
func putBoardFiles(tx *signetdb.Tx, blockID string, files []BoardFile) error {
	for _, f := range files {
		hash, err := tx.PutBlob(f.Data)
		if err != nil {
			if errors.Is(err, signetdb.ErrBlobTooLarge) {
				return limitExceeded("file %s is over the signet's blob limit", f.FileID)
			}
			return err
		}
		var have string
		err = tx.QueryRowContext(bg, "SELECT blob_sha256 FROM board_files WHERE block_id = ? AND file_id = ?", blockID, f.FileID).Scan(&have)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(bg, "INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES (?, ?, ?)", blockID, f.FileID, hash); err != nil {
				return err
			}
		case err != nil:
			return err
		case have != hash:
			return invalidInput("file %s already names another image on this board", f.FileID)
		}
	}
	return nil
}

// ErrLimitExceeded marks a write over a size or count limit
// (limit.exceeded).
var ErrLimitExceeded = errors.New("limit.exceeded")

type limitError string

func (e limitError) Error() string        { return string(e) }
func (e limitError) Is(target error) bool { return target == ErrLimitExceeded }

func limitExceeded(format string, args ...any) error {
	return limitError(fmt.Sprintf(format, args...))
}

// BoardEditReceipt is the page's board edit result.
type BoardEditReceipt struct {
	Seq     int64    `json:"seq"`
	Applied []string `json:"applied"`
	Stale   []string `json:"stale"`
	// Current holds the stored JSON of each stale element, which won: the
	// page adopts it, since nothing changed to stream it.
	Current []json.RawMessage `json:"current,omitempty"`
}

// ApplyBoardEdits merges the page's element changes and images into a
// board block of a puck, as one puck change, written as the service's
// author (the owner via the page).
func (s *Service) ApplyBoardEdits(puckID, blockID string, elements []BoardElement, files []BoardFile) (BoardEditReceipt, error) {
	var out BoardEditReceipt
	if s.store.db == nil {
		return out, errors.New("boards need a signet.db signet")
	}
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		p, _, err := loadPuck(tx, puckID)
		if err != nil {
			return err
		}
		var found bool
		for _, b := range p.Blocks {
			if b.BlockID == blockID && b.Type == "board" && !b.Removed {
				found = true
			}
		}
		if !found {
			return invalidInput("block_id isn't a board on this puck")
		}
		stored, err := loadElements(tx, blockID)
		if err != nil {
			return err
		}
		win, stale, err := planPage(stored, elements)
		if err != nil {
			return err
		}
		out.Seq, out.Applied, out.Stale = p.Seq, []string{}, stale
		for _, id := range stale {
			out.Current = append(out.Current, json.RawMessage(stored[id].json))
		}
		if out.Stale == nil {
			out.Stale = []string{}
		}
		if len(win) == 0 && len(files) == 0 {
			return nil // nothing to write: no write, no new sequence number
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		out.Seq = p.Seq + 1
		if _, err := tx.ExecContext(bg, "UPDATE puck_sequences SET seq = ? WHERE puck_id = ?", out.Seq, puckID); err != nil {
			return err
		}
		if err := putBoardFiles(tx, blockID, files); err != nil {
			return err
		}
		if out.Applied, err = putPage(tx, blockID, out.Seq, stored, win); err != nil {
			return err
		}
		return checkBoard(tx, blockID)
	})
	return out, err
}

// BoardLoser is one of the page's elements that would lose to the stored
// one, and the size of the stored JSON its edit's answer would carry.
type BoardLoser struct {
	ID    string
	Bytes int
}

// boardLoserQuery reads one stored element by the board's primary key.
const boardLoserQuery = `SELECT version, version_nonce, length(CAST(element AS BLOB)) FROM board_elements WHERE block_id = ? AND element_id = ?`

// BoardLosers reads, without writing, which of the page's elements would
// lose to the stored ones by ApplyBoardEdits' rule (planPage), in the
// order given, with each stored copy's size. It reads only the listed
// elements, so its cost doesn't grow with the board (#346).
func (s *Service) BoardLosers(blockID string, elements []BoardElement) ([]BoardLoser, error) {
	if s.store.db == nil {
		return nil, errors.New("boards need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) ([]BoardLoser, error) {
		stored := map[string]storedElement{}
		size := map[string]int{}
		for _, e := range elements {
			var st storedElement
			var n int
			switch err := q.QueryRowContext(bg, boardLoserQuery, blockID, e.ID).Scan(&st.version, &st.nonce, &n); {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return nil, err
			}
			stored[e.ID], size[e.ID] = st, n
		}
		_, stale, err := planPage(stored, elements)
		if err != nil {
			return nil, err
		}
		out := make([]BoardLoser, 0, len(stale))
		for _, id := range stale {
			out = append(out, BoardLoser{ID: id, Bytes: size[id]})
		}
		return out, nil
	})
}

// BoardElements reads a board's elements set after since (0 for all),
// tombstones included when withDeleted, in element ID order.
func (s *Service) BoardElements(blockID string, since int64, withDeleted bool) ([]BoardElement, error) {
	if s.store.db == nil {
		return nil, errors.New("boards need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) ([]BoardElement, error) { return boardElements(q, blockID, since, withDeleted) })
}

func boardElements(q querier, blockID string, since int64, withDeleted bool) ([]BoardElement, error) {
	out := []BoardElement{}
	rows, err := q.QueryContext(bg, `SELECT element_id, version, version_nonce, is_deleted, element, seq FROM board_elements
		WHERE block_id = ? AND seq > ? AND (? OR is_deleted = 0) ORDER BY element_id`, blockID, since, withDeleted)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e BoardElement
		if err := rows.Scan(&e.ID, &e.Version, &e.Nonce, &e.IsDeleted, &e.JSON, &e.Seq); err != nil {
			return out, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

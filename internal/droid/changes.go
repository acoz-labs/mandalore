package droid

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// What the droid changed (#415 decision 7): every write a droid job made
// at or after a time, oldest first, each change with what it changed,
// before and after, its reason, its evidence and the revert that undid
// it. upkeep_changes and `mandalore upkeep changes` serve it.

// ChangesPage is how many changes a page holds at least before it ends;
// a write's changes are never split across pages.
const ChangesPage = 100

// pageSize is ChangesPage; a test lowers it.
var pageSize = ChangesPage

// maxChangeText bounds a before, after or summary text.
const maxChangeText = 200

// Change is one change a droid job made.
type Change struct {
	At      string `json:"at"`
	JobID   string `json:"job_id"`
	JobType string `json:"job_type"`
	// Kind is revise, state, withdraw, move, hide, link, describe, note,
	// probe or label.
	Kind        string `json:"kind"`
	RecordID    string `json:"record_id,omitempty"`
	ChaincodeID string `json:"chaincode_id,omitempty"`
	LinkID      string `json:"link_id,omitempty"`
	Bounty      string `json:"bounty,omitempty"`
	ItemID      string `json:"item_id,omitempty"`
	// ID is the write's row: a revision, event, move, hide, link, label,
	// journal entry or probe.
	ID string `json:"id"`
	// Summary names what changed: the record's summary, the chain code's
	// title and URL.
	Summary  string   `json:"summary,omitempty"`
	Before   string   `json:"before,omitempty"`
	After    string   `json:"after,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Evidence []string `json:"evidence,omitempty"`
	// RevertedBy is the write `upkeep revert` made to undo it, if any
	// (labels and probes aren't listed with one).
	RevertedBy string `json:"reverted_by,omitempty"`
}

// ChangeList is one page of changes; Cursor, when set, reads the next:
// the last write's time and order.
type ChangeList struct {
	Changes []Change `json:"changes"`
	Cursor  string   `json:"cursor,omitempty"`
}

// The listing's queries: the droid's writes by time (the partial index
// writes_by_droid_time; the query repeats its condition), then each
// table's rows by its write index (TestChangesQueriesUseTheirIndexes).
const (
	// Ordered by time, then write order, both from the index, so a page
	// reads only its own writes; of the job's outcome, only its evidence.
	sqlDroidWrites = `SELECT w.rowid, w.write_id, w.at, w.job_id, COALESCE(j.type, ''), COALESCE(j.outcome -> '$.evidence', '{}') FROM writes w
		LEFT JOIN droid_jobs j ON j.job_id = w.job_id
		WHERE w.job_id IS NOT NULL AND w.at >= ?1 AND (w.at > ?1 OR w.rowid > ?2) ORDER BY w.at, w.rowid LIMIT ?3`
	sqlWriteRevisions = `SELECT v.revision_id, v.record_id, r.kind, v.summary, v.change_reason,
		COALESCE((SELECT p.summary FROM revision_parents rp JOIN revisions p ON p.revision_id = rp.parent_id WHERE rp.revision_id = v.revision_id LIMIT 1), ''),
		EXISTS (SELECT 1 FROM revision_parents rp WHERE rp.revision_id = v.revision_id)
		FROM revisions v JOIN records r ON r.record_id = v.record_id WHERE v.write_id = ? ORDER BY v.rowid`
	sqlWriteVisibility = `SELECT e.event_id, e.record_id, e.action, e.reason FROM visibility_events e WHERE e.write_id = ? ORDER BY e.rowid`
	sqlWriteMoves      = `SELECT mv.move_id, mv.record_id, mv.to_scope, mv.reason,
		COALESCE((SELECT p.to_scope FROM record_move_parents mp JOIN record_moves p ON p.move_id = mp.parent_id WHERE mp.move_id = mv.move_id LIMIT 1),
			(SELECT r.saved_scope FROM records r WHERE r.record_id = mv.record_id))
		FROM record_moves mv WHERE mv.write_id = ? ORDER BY mv.rowid`
	sqlWriteHides = `SELECT h.event_id, h.chaincode_id, h.reason, c.title, COALESCE(c.origin_url, '') FROM chaincode_hides h
		JOIN chaincodes c ON c.chaincode_id = h.chaincode_id WHERE h.write_id = ? AND h.action = 'hide' ORDER BY h.rowid`
	sqlWriteLinks = `SELECT l.link_id, l.from_record, l.to_record, l.type FROM record_links l WHERE l.write_id = ? ORDER BY l.rowid`
	sqlWriteNames = `SELECT l.label_id, l.scope, l.name, l.description, l.change_reason FROM bounty_labels l WHERE l.write_id = ? ORDER BY l.rowid`
	sqlWriteNotes = `SELECT j.entry_id, COALESCE(j.scope, ''), j.summary FROM journal_entries j WHERE j.write_id = ? ORDER BY j.rowid`
	// A record's probes, one change per record (no-answer probes have none).
	sqlWriteProbes = `SELECT min(p.probe_id), COALESCE(p.record_id, ''), count(*) FROM probe_questions p WHERE p.write_id = ?
		GROUP BY p.record_id ORDER BY min(p.rowid)`
	sqlWriteLabels = `SELECT l.owner_id, l.chunk, l.label FROM context_labels l WHERE l.write_id = ? ORDER BY l.rowid`

	// The reverts, by the record's (or chain code's, or link's) index. A
	// revert is `upkeep revert`'s write: the revert reason on a cli write
	// with no job ID, never the reason alone, which an agent can type too
	// (code review round 1, L2).
	sqlRevisionReverted = `SELECT c.revision_id FROM revisions c JOIN revision_parents p ON p.revision_id = c.revision_id AND p.parent_id = ?
		JOIN writes w ON w.write_id = c.write_id WHERE c.record_id = ? AND c.change_reason = ? AND ` + revertWrite + ` LIMIT 1`
	sqlNewRecordReverted = `SELECT e.event_id FROM visibility_events e JOIN writes w ON w.write_id = e.write_id
		WHERE e.record_id = ? AND e.action = 'withdraw' AND e.reason = ? AND ` + revertWrite + ` LIMIT 1`
	sqlWithdrawReverted = `SELECT e.event_id FROM visibility_events e JOIN visibility_event_parents p ON p.event_id = e.event_id AND p.parent_id = ?
		JOIN writes w ON w.write_id = e.write_id WHERE e.record_id = ? AND e.action = 'restore' AND e.reason = ? AND ` + revertWrite + ` LIMIT 1`
	sqlMoveReverted = `SELECT mv.move_id FROM record_moves mv JOIN record_move_parents p ON p.move_id = mv.move_id AND p.parent_id = ?
		JOIN writes w ON w.write_id = mv.write_id WHERE mv.record_id = ? AND mv.reason = ? AND ` + revertWrite + ` LIMIT 1`
	sqlHideReverted = `SELECT h.event_id FROM chaincode_hides h JOIN writes w ON w.write_id = h.write_id
		WHERE h.parent_id = ? AND h.action = 'unhide' AND h.reason = ? AND ` + revertWrite
	sqlLinkReverted  = `SELECT e.event_id FROM link_events e WHERE e.link_id = ? AND e.action = 'withdraw' AND e.reason = 'upkeep revert' LIMIT 1`
	sqlRecordSummary = `SELECT v.summary FROM record_state s JOIN json_each(s.heads) h JOIN revisions v ON v.revision_id = h.value
		WHERE s.record_id = ? LIMIT 1`
)

// ChangesQueries are the listing's queries, for the query-plan test.
func ChangesQueries() []string {
	return []string{sqlDroidWrites, sqlWriteRevisions, sqlWriteVisibility, sqlWriteMoves, sqlWriteHides, sqlWriteLinks, sqlWriteNames, sqlWriteNotes,
		sqlWriteProbes, sqlWriteLabels, sqlRevisionReverted, sqlNewRecordReverted, sqlWithdrawReverted, sqlMoveReverted, sqlHideReverted,
		sqlLinkReverted, sqlRecordSummary}
}

// Changes lists the droid's changes at or after since, from cursor (""
// for the first page), oldest first: at least ChangesPage changes, or
// the rest, whole writes each.
func Changes(m *memory.Service, since time.Time, cursor string) (ChangeList, error) {
	out := ChangeList{Changes: []Change{}}
	// The first page starts just before since, past any write order.
	at, after := since.UnixNano()-1, int64(math.MaxInt64)
	if cursor != "" {
		a, r, ok := strings.Cut(cursor, ".")
		var err1, err2 error
		at, err1 = strconv.ParseInt(a, 10, 64)
		after, err2 = strconv.ParseInt(r, 10, 64)
		if !ok || err1 != nil || err2 != nil || after < 0 || at < since.UnixNano()-1 {
			return out, fmt.Errorf("%w: an unknown cursor", ErrInvalid)
		}
	}
	store, err := m.Store()
	if err != nil {
		return out, err
	}
	db := store.DB().Reader()
	tx, err := db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	type write struct {
		rowid, at int64
		id, jobID string
		jobType   string
		evidence  map[string][]string
	}
	for len(out.Changes) < pageSize {
		rows, err := tx.Query(sqlDroidWrites, at, after, pageSize)
		if err != nil {
			return out, err
		}
		var writes []write
		for rows.Next() {
			var w write
			var outcome string
			if err := rows.Scan(&w.rowid, &w.id, &w.at, &w.jobID, &w.jobType, &outcome); err != nil {
				rows.Close()
				return out, err
			}
			// Only the outcome's evidence is read: a compacted link job's
			// outcome keeps its served list (code review round 1, L5).
			_ = json.Unmarshal([]byte(outcome), &w.evidence)
			writes = append(writes, w)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for _, w := range writes {
			if len(out.Changes) >= pageSize {
				out.Cursor = fmt.Sprintf("%d.%d", at, after)
				return out, nil
			}
			cs, err := writeChanges(tx, w.id, w.jobID)
			if err != nil {
				return out, err
			}
			when := time.Unix(0, w.at).UTC().Format(time.RFC3339Nano)
			for _, c := range cs {
				c.At, c.JobID, c.JobType, c.Evidence = when, w.jobID, w.jobType, w.evidence[c.ID]
				out.Changes = append(out.Changes, c)
			}
			at, after = w.at, w.rowid
		}
		if len(writes) < pageSize {
			return out, nil // no more
		}
	}
	// Full on a batch's last write: there may be more.
	out.Cursor = fmt.Sprintf("%d.%d", at, after)
	return out, nil
}

// writeChanges reads one write's changes and the reverts that undid them.
func writeChanges(tx *sql.Tx, writeID, jobID string) ([]Change, error) {
	revert := RevertReason + jobID
	var out []Change
	created := map[string]bool{} // revisions that began a record
	one := func(q string, args ...any) (string, error) {
		var s string
		err := tx.QueryRow(q, args...).Scan(&s)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return s, err
	}
	each := func(q string, scan func(*sql.Rows) (Change, error)) error {
		rows, err := tx.Query(q, writeID)
		if err != nil {
			return err
		}
		var cs []Change
		for rows.Next() {
			c, err := scan(rows)
			if err != nil {
				rows.Close()
				return err
			}
			cs = append(cs, c)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		out = append(out, cs...)
		return nil
	}
	if err := each(sqlWriteRevisions, func(r *sql.Rows) (Change, error) {
		var c Change
		var kind, before string
		var revised bool
		err := r.Scan(&c.ID, &c.RecordID, &kind, &c.After, &c.Reason, &before, &revised)
		c.Kind, c.Before, c.After = "revise", cut(before), cut(c.After)
		if kind == "project-state" {
			c.Kind = "state"
		}
		created[c.ID] = !revised
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteVisibility, func(r *sql.Rows) (Change, error) {
		var c Change
		var action string
		err := r.Scan(&c.ID, &c.RecordID, &action, &c.Reason)
		c.Kind, c.Before, c.After = "withdraw", "visible", "withdrawn"
		if action == "restore" {
			c.Kind, c.Before, c.After = "restore", "withdrawn", "visible"
		}
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteMoves, func(r *sql.Rows) (Change, error) {
		var c Change
		err := r.Scan(&c.ID, &c.RecordID, &c.After, &c.Reason, &c.Before)
		c.Kind = "move"
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteHides, func(r *sql.Rows) (Change, error) {
		var c Change
		var title, url string
		err := r.Scan(&c.ID, &c.ChaincodeID, &c.Reason, &title, &url)
		c.Kind, c.Before, c.After, c.Summary = "hide", "served", "hidden", title
		if url != "" {
			c.Summary += " (" + url + ")"
		}
		c.Summary = cut(c.Summary)
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteLinks, func(r *sql.Rows) (Change, error) {
		var c Change
		var from, to, typ string
		err := r.Scan(&c.ID, &from, &to, &typ)
		c.Kind, c.LinkID, c.RecordID = "link", c.ID, from
		if err == nil {
			fs, err1 := one(sqlRecordSummary, from)
			ts, err2 := one(sqlRecordSummary, to)
			err = errors.Join(err1, err2)
			c.After = cut(fmt.Sprintf("%s —%s→ %s (%s)", fs, typ, ts, to))
		}
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteNames, func(r *sql.Rows) (Change, error) {
		var c Change
		var name, description string
		err := r.Scan(&c.ID, &c.Bounty, &name, &description, &c.Reason)
		c.Kind, c.After = "describe", cut(name+": "+description)
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteNotes, func(r *sql.Rows) (Change, error) {
		var c Change
		err := r.Scan(&c.ID, &c.Bounty, &c.After)
		c.Kind, c.After = "note", cut(c.After)
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteProbes, func(r *sql.Rows) (Change, error) {
		var c Change
		var n int
		err := r.Scan(&c.ID, &c.RecordID, &n)
		c.Kind, c.After = "probe", fmt.Sprintf("%d questions", n)
		return c, err
	}); err != nil {
		return nil, err
	}
	if err := each(sqlWriteLabels, func(r *sql.Rows) (Change, error) {
		var c Change
		var owner string
		var chunk int
		err := r.Scan(&owner, &chunk, &c.After)
		c.Kind, c.ItemID, c.ID, c.After = "label", fmt.Sprintf("%s#%d", owner, chunk), fmt.Sprintf("%s#%d", owner, chunk), cut(c.After)
		return c, err
	}); err != nil {
		return nil, err
	}
	// Each record's summary now, and what undid each change.
	for i := range out {
		c := &out[i]
		var err error
		if c.RecordID != "" && c.Summary == "" && c.Kind != "link" {
			var s string
			s, err = one(sqlRecordSummary, c.RecordID)
			c.Summary = cut(s)
		}
		if err != nil {
			return nil, err
		}
		switch c.Kind {
		case "revise", "state":
			if created[c.ID] {
				// A new record: a revert withdraws it.
				c.RevertedBy, err = one(sqlNewRecordReverted, c.RecordID, revert)
			} else {
				c.RevertedBy, err = one(sqlRevisionReverted, c.ID, c.RecordID, revert)
			}
		case "withdraw":
			c.RevertedBy, err = one(sqlWithdrawReverted, c.ID, c.RecordID, revert)
		case "move":
			c.RevertedBy, err = one(sqlMoveReverted, c.ID, c.RecordID, revert)
		case "hide":
			c.RevertedBy, err = one(sqlHideReverted, c.ID, revert)
		case "link":
			c.RevertedBy, err = one(sqlLinkReverted, c.LinkID)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// cut keeps at most maxChangeText bytes of s, on a rune boundary.
func cut(s string) string {
	if len(s) <= maxChangeText {
		return s
	}
	n := maxChangeText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

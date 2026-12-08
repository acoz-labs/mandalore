package memory

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Chain-code hides (#415). The droid's organisation-audit hides an uncited
// chain code instead of removing it: a hide stops the chain code being
// indexed or served, and keeps its text and snapshot for good, so a
// revert unhides it exactly. Any write that makes a hidden chain code
// cited again (a citation, a restored record, an unarchived puck) or
// captures its bytes again unhides it in the same write, so a hidden
// chain code is never one a current version relies on. A chain code is
// hidden at most once: once unhidden (by a revert or by being relied on
// again) the droid can't hide it again, as the audit's scan never offers
// it.

// The queries hides run (TestItemQueriesUseTheirIndexes).
const (
	// sqlHideHead is a chain code's newest hide event, if any.
	sqlHideHead = `SELECT h.event_id, h.action FROM chaincode_hides h WHERE h.chaincode_id = ?
		AND NOT EXISTS (SELECT 1 FROM chaincode_hides c WHERE c.parent_id = h.event_id)`
	// sqlHiddenAmong lists which of a JSON array of chain codes are hidden.
	// DISTINCT: a write may name one chain code twice, and two unhides
	// on one parent would break the chain (code review round 1).
	sqlHiddenAmong = `SELECT DISTINCT h.chaincode_id, h.event_id FROM json_each(?) j JOIN chaincode_hides h ON h.chaincode_id = j.value
		WHERE h.action = 'hide' AND NOT EXISTS (SELECT 1 FROM chaincode_hides c WHERE c.parent_id = h.event_id)`
	// sqlCitedByRevisions are the chain codes a JSON array of revisions
	// cite.
	sqlCitedByRevisions = `SELECT DISTINCT c.chaincode_id FROM json_each(?) h JOIN citations c ON c.revision_id = h.value`
	// sqlCitedByPuck are the chain codes a puck's current, unremoved blocks
	// cite.
	sqlCitedByPuck = `SELECT DISTINCT c.chaincode_id FROM puck_blocks b JOIN block_versions v ON v.block_id = b.block_id AND v.removed = 0
		AND NOT EXISTS (SELECT 1 FROM block_versions n WHERE n.parent_id = v.version_id)
		JOIN citations c ON c.block_version_id = v.version_id WHERE b.puck_id = ?`
)

// UnhideReasonCited is an unhide's reason when a write cites the chain
// code, or captures its bytes, again.
const UnhideReasonCited = "cited or captured again"

// hideHead reads a chain code's newest hide event and its action ("" when
// it has none).
func hideHead(q querier, id string) (event, action string, err error) {
	err = q.QueryRowContext(bg, sqlHideHead, id).Scan(&event, &action)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return event, action, err
}

// putHideEvent appends a hide or unhide to a chain code's chain and
// reindexes it in the same write.
func putHideEvent(tx *signetdb.Tx, id, parent, action, reason string) (string, error) {
	event := signetdb.NewID("chh")
	if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES (?, ?, ?, ?, ?, ?)",
		event, id, nullText(parent), action, reason, tx.WriteID); err != nil {
		return "", err
	}
	return event, searchindex.IndexChaincode(bg, tx, id)
}

// HideChaincode hides a chain code in the batch's write, if it exists,
// isn't removed, was never hidden, and no current version cites it;
// otherwise it is ErrStaleHeads and nothing is written. It returns the
// hide event.
func (b *Batch) HideChaincode(id, reason string) (string, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return "", err
	}
	st, err := removalState(tx, id)
	if err != nil {
		return "", err
	}
	if !st.Exists || st.Removed || st.Cited || st.HideEvent != "" {
		return "", ErrStaleHeads
	}
	if _, err := b.WriteID(); err != nil {
		return "", err
	}
	return putHideEvent(tx, id, st.HideEvent, "hide", reason)
}

// UnhideChaincode unhides a chain code in the batch's write while hide is
// its newest event; otherwise it is ErrStaleHeads and nothing is written.
// It returns the unhide event.
func (b *Batch) UnhideChaincode(id, hide, reason string) (string, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return "", err
	}
	head, action, err := hideHead(tx, id)
	if err != nil {
		return "", err
	}
	if head != hide || action != "hide" {
		return "", ErrStaleHeads
	}
	if _, err := b.WriteID(); err != nil {
		return "", err
	}
	return putHideEvent(tx, id, head, "unhide", reason)
}

// unhideAmong unhides, in tx's write, every hidden chain code among ids.
func unhideAmong(tx *signetdb.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(bg, sqlHiddenAmong, string(raw))
	if err != nil {
		return err
	}
	type hidden struct{ id, event string }
	var found []hidden
	for rows.Next() {
		var h hidden
		if err := rows.Scan(&h.id, &h.event); err != nil {
			rows.Close()
			return err
		}
		found = append(found, h)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, h := range found {
		if _, err := putHideEvent(tx, h.id, h.event, "unhide", UnhideReasonCited); err != nil {
			return err
		}
	}
	return nil
}

// unhideQuery unhides every hidden chain code a query returns.
func unhideQuery(tx *signetdb.Tx, query string, args ...any) error {
	rows, err := tx.QueryContext(bg, query, args...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return unhideAmong(tx, ids)
}

// nullText is s, or NULL when it is empty.
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

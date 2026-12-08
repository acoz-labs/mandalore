package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// RestoreRevision supersedes current, a revision of recordID, with a copy
// of previous, an earlier revision of it, in the batch's write: what
// `mandalore upkeep revert` writes to undo a droid's revision (#415). The
// copy has previous's kind, summary, body, basis, confidence, volatility,
// sensitivity, extensions, puck reference, citations (as previous holds
// them, less any of a chain code removed before 3.4, which can't be cited
// again) and its source's external origin; scope is where the record is
// now, and reason the change reason. Every revision has a source of its
// own, so the copy's source is new, with previous's origin.
func (b *Batch) RestoreRevision(recordID, current, previous string, scope Scope, reason string) (Revision, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return Revision{}, err
	}
	var kind, summary, body, sensitivity, volatility, basis, confidence string
	var ext sql.NullString
	err = tx.QueryRowContext(bg, `SELECT r.kind, v.summary, v.body, v.sensitivity, v.volatility, v.basis, v.confidence, v.extensions
		FROM revisions v JOIN records r ON r.record_id = v.record_id WHERE v.revision_id = ? AND v.record_id = ?`, previous, recordID).
		Scan(&kind, &summary, &body, &sensitivity, &volatility, &basis, &confidence, &ext)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, invalidInput("revision %s isn't one of record %s", previous, recordID)
	}
	if err != nil {
		return Revision{}, err
	}
	var puck *PuckLink
	var puckID string
	var block sql.NullString
	err = tx.QueryRowContext(bg, "SELECT puck_id, block_id FROM puck_refs WHERE revision_id = ?", previous).Scan(&puckID, &block)
	switch {
	case err == nil:
		puck = &PuckLink{PuckID: puckID, BlockID: block.String}
	case !errors.Is(err, sql.ErrNoRows):
		return Revision{}, err
	}
	var origin *ExternalOrigin
	var raw sql.NullString
	err = tx.QueryRowContext(bg, `SELECT s.external_origin FROM revision_sources rs JOIN evidence_sources s ON s.source_ref = rs.source_ref
		WHERE rs.revision_id = ? AND s.external_origin IS NOT NULL LIMIT 1`, previous).Scan(&raw)
	switch {
	case err == nil && raw.Valid:
		origin = &ExternalOrigin{}
		if err := json.Unmarshal([]byte(raw.String), origin); err != nil {
			return Revision{}, err
		}
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return Revision{}, err
	}
	r, source, err := b.s.prepareRemember(Write{RecordID: recordID, Supersedes: []string{current}, Kind: kind, Scope: &scope, Summary: summary, Body: body,
		Basis: basis, Confidence: confidence, Volatility: volatility, Sensitivity: sensitivity, Reason: reason, Puck: puck})
	if err != nil {
		return Revision{}, err
	}
	if ext.Valid {
		if err := strictDecode([]byte(ext.String), &r.Extensions); err != nil {
			return Revision{}, err
		}
	}
	source.ExternalOrigin = origin
	r.cite = &citeSpec{carryFrom: []string{previous}}
	if err := b.s.store.putSourcedLocked(&r, source, nil, false); err != nil {
		return Revision{}, err
	}
	return r, nil
}

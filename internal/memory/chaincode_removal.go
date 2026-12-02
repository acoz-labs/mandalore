package memory

import (
	"database/sql"
	"errors"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Removal of uncited chain codes (12-chain-codes.md, Removal; the plan's
// deviation on "cited"). A chain code is cited while a record's current,
// unwithdrawn head cites it, or the current version of a live block in an
// unarchived puck does. One no current version cites, at least
// RemovalAge old, is a candidate: organisation-audit proposes it, and only
// an accepted proposal removes it.

// RemovalAge is how old an uncited chain code must be before it's
// proposed, so a capture isn't proposed before the save that cites it.
const RemovalAge = 7 * 24 * time.Hour

// sqlCurrentlyCited is 1 when a current version cites chain code ?1
// (TestItemQueriesUseTheirIndexes). A record in visibility conflict counts
// as citing: it isn't withdrawn.
const sqlCurrentlyCited = `SELECT EXISTS (SELECT 1 FROM citations c
		JOIN revisions r ON r.revision_id = c.revision_id
		JOIN record_state s ON s.record_id = r.record_id
		WHERE c.chaincode_id = ?1 AND s.visibility <> 'withdrawn'
		AND EXISTS (SELECT 1 FROM json_each(s.heads) h WHERE h.value = c.revision_id))
	OR EXISTS (SELECT 1 FROM citations c
		JOIN block_versions v ON v.version_id = c.block_version_id
		JOIN puck_blocks b ON b.block_id = v.block_id
		WHERE c.chaincode_id = ?1 AND v.removed = 0
		AND NOT EXISTS (SELECT 1 FROM block_versions n WHERE n.parent_id = v.version_id)
		AND EXISTS (SELECT 1 FROM puck_versions p WHERE p.puck_id = b.puck_id AND p.archived = 0
			AND NOT EXISTS (SELECT 1 FROM puck_versions q WHERE q.parent_id = p.version_id)))`

// sqlNewestCitation is a chain code's newest citation, by write order:
// a proposal's key names it, so a declined proposal returns only when the
// chain code's citations change.
const sqlNewestCitation = `SELECT c.citation_id FROM citations c JOIN writes w ON w.write_id = c.write_id
	WHERE c.chaincode_id = ? ORDER BY w.rowid DESC, c.rowid DESC LIMIT 1`

// sqlRemovalScan lists unremoved chain codes created before ?, oldest
// first, for the candidate scan.
const sqlRemovalScan = `SELECT c.chaincode_id, c.kind, c.title, c.origin_url, w.at FROM chaincodes c JOIN writes w ON w.write_id = c.created_write
	WHERE w.at <= ? AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
	ORDER BY w.rowid`

// RemovalCandidate is a chain code organisation-audit may propose to
// remove.
type RemovalCandidate struct {
	ChaincodeID string  `json:"chaincode_id"`
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	URL         *string `json:"url,omitempty"`
	CapturedAt  string  `json:"captured_at"`
	// NewestCitation is the newest citation of it, by any version, or
	// empty if nothing ever cited it.
	NewestCitation string `json:"newest_citation,omitempty"`
}

// RemovalCandidates lists up to limit chain codes no current version
// cites, captured at least RemovalAge before now, oldest first; skip
// leaves out ones the caller already knows (declined or open proposals).
func (s *Service) RemovalCandidates(now time.Time, limit int, skip func(RemovalCandidate) bool) ([]RemovalCandidate, error) {
	out := []RemovalCandidate{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]RemovalCandidate, error) {
		rows, err := q.QueryContext(bg, sqlRemovalScan, now.Add(-RemovalAge).UnixNano())
		if err != nil {
			return out, err
		}
		type row struct {
			c  RemovalCandidate
			at int64
		}
		var all []row
		for rows.Next() {
			var r row
			var u sql.NullString
			if err := rows.Scan(&r.c.ChaincodeID, &r.c.Kind, &r.c.Title, &u, &r.at); err != nil {
				rows.Close()
				return out, err
			}
			r.c.URL = ptr(u)
			all = append(all, r)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for _, r := range all {
			if len(out) >= limit {
				break
			}
			cited, err := currentlyCited(q, r.c.ChaincodeID)
			if err != nil {
				return out, err
			}
			if cited {
				continue
			}
			if r.c.NewestCitation, err = newestCitation(q, r.c.ChaincodeID); err != nil {
				return out, err
			}
			r.c.CapturedAt = time.Unix(0, r.at).UTC().Format(time.RFC3339Nano)
			if skip != nil && skip(r.c) {
				continue
			}
			out = append(out, r.c)
		}
		return out, nil
	})
}

func currentlyCited(q querier, id string) (bool, error) {
	var cited bool
	err := q.QueryRowContext(bg, sqlCurrentlyCited, id).Scan(&cited)
	return cited, err
}

func newestCitation(q querier, id string) (string, error) {
	var cit string
	err := q.QueryRowContext(bg, sqlNewestCitation, id).Scan(&cit)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return cit, err
}

// ChaincodeRemovalState is what a proposal's checks read: whether the
// chain code exists, is removed, is cited now, and its newest citation.
type ChaincodeRemovalState struct {
	Exists, Removed, Cited bool
	NewestCitation         string
	CapturedAt             time.Time
}

// RemovalState reads a chain code's removal state, for a proposal's lapse
// check and for accepting it.
func (s *Service) RemovalState(id string) (ChaincodeRemovalState, error) {
	var out ChaincodeRemovalState
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) (ChaincodeRemovalState, error) {
		return removalState(q, id)
	})
}

func removalState(q querier, id string) (ChaincodeRemovalState, error) {
	var out ChaincodeRemovalState
	var at int64
	err := q.QueryRowContext(bg, `SELECT w.at, EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
		FROM chaincodes c JOIN writes w ON w.write_id = c.created_write WHERE c.chaincode_id = ?`, id).Scan(&at, &out.Removed)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Exists, out.CapturedAt = true, time.Unix(0, at).UTC()
	if out.Cited, err = currentlyCited(q, id); err != nil {
		return out, err
	}
	out.NewestCitation, err = newestCitation(q, id)
	return out, err
}

// putChaincodeRemoval removes a chain code in the caller's write: a removal
// row naming the proposal, its text deleted and unindexed. Its metadata,
// captures and citations stay; its snapshot stops being served at once
// (/b/ refuses a blob only removed chain codes name), and the blob sweep
// deletes the bytes later.
func putChaincodeRemoval(tx *signetdb.Tx, id, reason string, proposalID *string) error {
	if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_removals (chaincode_id, reason, proposal_id, write_id) VALUES (?, ?, ?, ?)",
		id, reason, textPtr(proposalID), tx.WriteID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "DELETE FROM chaincode_text WHERE chaincode_id = ?", id); err != nil {
		return err
	}
	return searchindex.IndexChaincode(bg, tx, id)
}

// RemoveChaincode removes a chain code for an accepted proposal, in the
// batch's write, if it still exists, isn't removed and no current version
// cites it; otherwise it is ErrStaleHeads and nothing is written.
func (b *Batch) RemoveChaincode(id, reason, proposalID string) error {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return err
	}
	st, err := removalState(tx, id)
	if err != nil {
		return err
	}
	if !st.Exists || st.Removed || st.Cited {
		return ErrStaleHeads
	}
	if _, err := b.WriteID(); err != nil {
		return err
	}
	return putChaincodeRemoval(tx, id, reason, &proposalID)
}

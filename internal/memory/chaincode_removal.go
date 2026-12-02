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

// scanSlack is how many uncited chain codes past the limit a scan reads,
// for those the caller skips (open or declined proposals).
const scanSlack = 200

// RemovalAge is how old an uncited chain code must be before it's
// proposed, so a capture isn't proposed before the save that cites it.
const RemovalAge = 7 * 24 * time.Hour

// citedBy is true when a current version cites the chain code ref names
// (a parameter or a column). A record in visibility conflict counts as
// citing: it isn't withdrawn.
func citedBy(ref string) string {
	// Its own aliases (cited_*), so ref can name an outer query's column.
	return `(EXISTS (SELECT 1 FROM citations cited_c
		JOIN revisions cited_r ON cited_r.revision_id = cited_c.revision_id
		JOIN record_state cited_s ON cited_s.record_id = cited_r.record_id
		WHERE cited_c.chaincode_id = ` + ref + ` AND cited_s.visibility <> 'withdrawn'
		AND EXISTS (SELECT 1 FROM json_each(cited_s.heads) cited_h WHERE cited_h.value = cited_c.revision_id))
	OR EXISTS (SELECT 1 FROM citations cited_c
		JOIN block_versions cited_v ON cited_v.version_id = cited_c.block_version_id
		JOIN puck_blocks cited_b ON cited_b.block_id = cited_v.block_id
		WHERE cited_c.chaincode_id = ` + ref + ` AND cited_v.removed = 0
		AND NOT EXISTS (SELECT 1 FROM block_versions cited_n WHERE cited_n.parent_id = cited_v.version_id)
		AND EXISTS (SELECT 1 FROM puck_versions cited_p WHERE cited_p.puck_id = cited_b.puck_id AND cited_p.archived = 0
			AND NOT EXISTS (SELECT 1 FROM puck_versions cited_q WHERE cited_q.parent_id = cited_p.version_id))))`
}

// sqlCurrentlyCited is 1 when a current version cites chain code ?1
// (TestItemQueriesUseTheirIndexes).
var sqlCurrentlyCited = "SELECT " + citedBy("?1")

// sqlNewestCitation is a chain code's newest citation, by write order:
// a proposal's key names it, so a declined proposal returns only when the
// chain code's citations change.
const sqlNewestCitation = `SELECT c.citation_id FROM citations c JOIN writes w ON w.write_id = c.write_id
	WHERE c.chaincode_id = ? ORDER BY w.rowid DESC, c.rowid DESC LIMIT 1`

// sqlNewestCapture is a chain code's newest capture and its time: a chain
// code's age runs from it, so capturing a page again restarts the 7 days
// before it can be proposed.
const sqlNewestCapture = `SELECT x.capture_id, w.at FROM chaincode_captures x JOIN writes w ON w.write_id = x.write_id
	WHERE x.chaincode_id = ? ORDER BY w.rowid DESC LIMIT 1`

// sqlRemovalScan lists unremoved chain codes no current version cites
// whose newest capture is before ?1, oldest first, in one statement: the
// audit's scan reads every chain code once inside SQLite.
var sqlRemovalScan = `SELECT c.chaincode_id, c.kind, c.title, c.origin_url,
		(SELECT max(w.at) FROM chaincode_captures x JOIN writes w ON w.write_id = x.write_id WHERE x.chaincode_id = c.chaincode_id) AS captured
	FROM chaincodes c JOIN writes cw ON cw.write_id = c.created_write
	WHERE NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
	AND captured <= ?1 AND NOT ` + citedBy("c.chaincode_id") + `
	ORDER BY cw.rowid`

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
		// Read the uncited rows until enough are kept, then stop: the scan
		// stops as soon as the statement does.
		rows, err := q.QueryContext(bg, sqlRemovalScan, now.Add(-RemovalAge).UnixNano())
		if err != nil {
			return out, err
		}
		type row struct {
			c  RemovalCandidate
			at int64
		}
		var all []row
		for rows.Next() && len(all) < limit+scanSlack {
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
			var err error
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
	// LatestCapture and CapturedAt are its newest capture and when.
	LatestCapture string
	CapturedAt    time.Time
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
	err := q.QueryRowContext(bg, `SELECT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
		FROM chaincodes c WHERE c.chaincode_id = ?`, id).Scan(&out.Removed)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var at int64
	if err := q.QueryRowContext(bg, sqlNewestCapture, id).Scan(&out.LatestCapture, &at); err != nil {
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

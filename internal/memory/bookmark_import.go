package memory

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// BookmarkImport is one bookmark to import, already parsed and normalized
// (internal/bookmarks): it is stored as given.
type BookmarkImport struct {
	URL, Title, Text string
}

// BookmarkReceipt is an import's result.
type BookmarkReceipt struct {
	RecordID   string `json:"record_id"`
	RevisionID string `json:"revision_id"`
	Created    int    `json:"created"`
	Reused     int    `json:"reused"`
}

// sqlLiveBookmarkByURL finds an unremoved bookmark chain code captured
// from a URL (TestItemQueriesUseTheirIndexes).
const sqlLiveBookmarkByURL = `SELECT c.chaincode_id FROM chaincode_captures x JOIN chaincodes c ON c.chaincode_id = x.chaincode_id
	WHERE x.url = ? AND c.kind = 'bookmark' AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
	ORDER BY x.rowid LIMIT 1`

// ImportBookmarks writes a bookmark export in one transaction (12-chain-
// codes.md, One-time bookmark import): each bookmark becomes a bookmark
// chain code with no snapshot, or reuses an unremoved one from the same
// URL (unhiding it if it is hidden), and one record in the bounty, "Bookmarks imported from FILE on
// DATE", cites every one of them whole. Nothing is fetched.
func (s *Service) ImportBookmarks(scope Scope, file, date string, items []BookmarkImport) (BookmarkReceipt, error) {
	var out BookmarkReceipt
	if s.store.db == nil {
		return out, invalidInput("bookmark import needs a signet.db signet")
	}
	if len(items) == 0 {
		return out, invalidInput("the file has no http or https bookmarks to import")
	}
	for i, b := range items {
		if b.URL == "" || len(b.URL) > MaxChaincodeURLBytes || b.Title == "" || len(b.Title) > MaxChaincodeTitleBytes || len(b.Text) > MaxChaincodeTextBytes {
			return out, invalidInput("bookmark %d is outside the store's limits", i)
		}
	}
	w := Write{Kind: "fact", Summary: fmt.Sprintf("Bookmarks imported from %s on %s", file, date), Basis: "import", Confidence: "high",
		Body:   fmt.Sprintf("%d bookmarks from %s, imported without fetching; each is a bookmark chain code this record cites. Capture a page when an answer relies on it.", len(items), file),
		Reason: "Bookmark import", Scope: &scope}
	err := s.store.withLock(func() error {
		if err := s.store.requireBounty(scope); err != nil {
			return err
		}
		r, source, err := s.prepareRemember(w)
		if err != nil {
			return err
		}
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		// The revision's own time: one transaction is one write.
		if err := s.store.db.record(tx, s.author, r.RecordedAt); err != nil {
			return err
		}
		ids := make([]string, 0, len(items))
		var reused []string
		done := map[string]bool{}
		for _, b := range items {
			// Each URL once: the record cites each chain code once.
			if done[b.URL] {
				continue
			}
			done[b.URL] = true
			var id string
			err := tx.QueryRowContext(bg, sqlLiveBookmarkByURL, b.URL).Scan(&id)
			switch {
			case err == nil:
				out.Reused++
				reused = append(reused, id)
			case errors.Is(err, sql.ErrNoRows):
				id = signetdb.NewID("chc")
				if err := putBookmark(tx, id, b); err != nil {
					return err
				}
				out.Created++
			default:
				return err
			}
			ids = append(ids, id)
		}
		if err := s.store.putSourcedLocked(&r, source, nil, false); err != nil {
			return err
		}
		// Every bookmark, whole, beyond memory_save's 20.
		stmt, err := tx.PrepareContext(bg, "INSERT INTO citations (citation_id, chaincode_id, revision_id, locator, write_id) VALUES (?, ?, ?, '{}', ?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, id := range ids {
			if _, err := stmt.ExecContext(bg, signetdb.NewID("cit"), id, r.ID, tx.WriteID); err != nil {
				return err
			}
		}
		out.RecordID, out.RevisionID = r.RecordID, r.ID
		// The record cites them again: a hidden one reused is served
		// again (#415).
		return unhideAmong(tx, reused)
	})
	return out, err
}

// putBookmark writes a bookmark chain code: its row, its text (folder
// path, tags and note) when it has any, its claimed capture, its item ID
// and its search entry.
func putBookmark(tx *signetdb.Tx, id string, b BookmarkImport) error {
	if _, err := tx.ExecContext(bg, `INSERT INTO chaincodes (chaincode_id, kind, title, origin_url, origin, created_write) VALUES (?, 'bookmark', ?, ?, 'imported', ?)`,
		id, b.Title, b.URL, tx.WriteID); err != nil {
		return err
	}
	if b.Text != "" {
		if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_text (chaincode_id, text) VALUES (?, ?)", id, b.Text); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_captures (capture_id, chaincode_id, url, write_id) VALUES (?, ?, ?, ?)",
		signetdb.NewID("cap"), id, b.URL, tx.WriteID); err != nil {
		return err
	}
	if err := itemID(tx, id, "chaincode"); err != nil {
		return err
	}
	return searchindex.IndexChaincode(bg, tx, id)
}

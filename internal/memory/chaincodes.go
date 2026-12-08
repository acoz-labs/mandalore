package memory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Chain codes (docs/design/3.0/12-chain-codes.md): read-only snapshots of
// outside sources, deduplicated by content, cited by records and puck
// blocks (#330 PR 6).

// Chain-code limits.
const (
	MaxChaincodeTitleBytes       = 512
	MaxChaincodeDescriptionBytes = 4096
	MaxChaincodeURLBytes         = 4096
	// MaxChaincodeTextBytes is the most text a chain code keeps (note 12).
	MaxChaincodeTextBytes = 2 << 20
)

var chaincodeKinds = map[string]bool{"page": true, "file": true, "pdf": true, "image": true}

// ChaincodeWrite is one capture: the snapshot's bytes with where they came
// from. Text is the extracted text, or for an image the agent's
// description; the caller extracts it outside the write lock.
type ChaincodeWrite struct {
	// Request is the caller's input, which alone the request digest
	// covers: everything else is derived (a fetched page's bytes, the
	// title from its first heading), so a retry that finds the bytes
	// stored or the page changed is still the same request.
	Request       any     `json:"request"`
	Kind          string  `json:"-"`
	Title         string  `json:"-"`
	Origin        string  `json:"-"` // fetched or supplied
	URL           *string `json:"-"`
	FinalURL      *string `json:"-"`
	Status        *int    `json:"-"`
	MediaType     string  `json:"-"`
	Content       []byte  `json:"-"`
	ContentSHA256 string  `json:"-"`
	Text          *string `json:"-"`
}

// ChaincodeReceipt is a capture's result.
type ChaincodeReceipt struct {
	ChaincodeID string `json:"chaincode_id"`
	Title       string `json:"title"`
	Kind        string `json:"kind"`
	Origin      string `json:"origin"`
	MediaType   string `json:"media_type"`
	Size        int    `json:"size"`
	SHA256      string `json:"sha256"`
	// Deduplicated says these bytes were already a chain code: this
	// capture was added to it, and its first text kept.
	Deduplicated bool `json:"deduplicated"`
	// New says the bytes became a new chain code (and count against the
	// signet's chain-code storage).
	New       bool `json:"-"`
	TextBytes int  `json:"text_bytes"`
}

func checkChaincodeWrite(w *ChaincodeWrite) error {
	if !chaincodeKinds[w.Kind] {
		return invalidInput("a chain code is a page, file, pdf or image")
	}
	if w.Origin != "fetched" && w.Origin != "supplied" {
		return invalidInput("a chain code is fetched or supplied")
	}
	if err := checkText("title", w.Title, MaxChaincodeTitleBytes); err != nil {
		return err
	}
	if w.URL != nil && (*w.URL == "" || len(*w.URL) > MaxChaincodeURLBytes) {
		return invalidInput("url is at most %d bytes", MaxChaincodeURLBytes)
	}
	if w.Origin == "fetched" && w.URL == nil {
		return invalidInput("a fetched chain code has its URL")
	}
	if len(w.Content) > 10<<20 {
		return &LimitError{Message: "a snapshot is at most 10 MiB"}
	}
	sum := sha256.Sum256(w.Content)
	w.ContentSHA256 = hex.EncodeToString(sum[:])
	return nil
}

// sqlLiveChaincodeByContent finds the chain code with these bytes that
// has no removal (chaincodes_by_content).
const sqlLiveChaincodeByContent = `SELECT c.chaincode_id, c.title, c.kind, c.origin, c.media_type FROM chaincodes c
	WHERE c.blob_sha256 = ? AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
	ORDER BY c.rowid LIMIT 1`

// ChaincodeByContent returns the live chain code holding these bytes,
// if any, so a capture can skip extracting them.
func (s *Service) ChaincodeByContent(sha string) (string, bool, error) {
	if s.store.db == nil {
		return "", false, nil
	}
	type found struct {
		id string
		ok bool
	}
	f, err := readTx(s.store.db, func(q querier) (found, error) {
		var id, title, kind, origin string
		var mt sql.NullString
		err := q.QueryRowContext(bg, sqlLiveChaincodeByContent, sha).Scan(&id, &title, &kind, &origin, &mt)
		if errors.Is(err, sql.ErrNoRows) {
			return found{}, nil
		}
		return found{id, err == nil}, err
	})
	return f.id, f.ok, err
}

// ReplayChaincode returns the receipt a key already holds for the same
// request, before anything is fetched or extracted; a key used with other
// input is ErrRequestMismatch, and an unused one returns false.
func (s *Service) ReplayChaincode(key string, request any) (ChaincodeReceipt, bool, error) {
	var out ChaincodeReceipt
	if s.store.db == nil {
		return out, false, nil
	}
	found := false
	err := s.store.withLock(func() error {
		path, digest, err := s.intent(key, "chaincode", ChaincodeWrite{Request: request})
		if err != nil {
			return err
		}
		var intent writeIntent
		err = s.store.readIntent(path, &intent)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if intent.Digest != digest || intent.Chaincode == nil {
			return ErrRequestMismatch
		}
		out, found = *intent.Chaincode, true
		out.New = false
		return nil
	})
	return out, found, err
}

// SaveChaincodeIdempotent applies a capture once per key.
func (s *Service) SaveChaincodeIdempotent(key string, w ChaincodeWrite) (ChaincodeReceipt, error) {
	var out ChaincodeReceipt
	if s.store.db == nil {
		return out, errors.New("chain codes need a signet.db signet")
	}
	if err := checkChaincodeWrite(&w); err != nil {
		return out, err
	}
	err := s.store.withLock(func() error {
		path, digest, err := s.intent(key, "chaincode", w)
		if err != nil {
			return err
		}
		var intent writeIntent
		err = s.store.readIntent(path, &intent)
		if err == nil {
			if intent.Digest != digest || intent.Chaincode == nil {
				return ErrRequestMismatch
			}
			out = *intent.Chaincode
			out.New = false
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if out, err = s.saveChaincode(w); err != nil {
			return err
		}
		return s.store.writeIntent(path, "chaincode", writeIntent{Digest: digest, Chaincode: &out})
	})
	return out, err
}

func (s *Service) saveChaincode(w ChaincodeWrite) (ChaincodeReceipt, error) {
	b := s.store.db
	tx, err := b.writing()
	if err != nil {
		return ChaincodeReceipt{}, err
	}
	if err := b.record(tx, s.author, s.writeTime()); err != nil {
		return ChaincodeReceipt{}, err
	}
	out := ChaincodeReceipt{Kind: w.Kind, Origin: w.Origin, MediaType: w.MediaType, Size: len(w.Content), SHA256: w.ContentSHA256, Title: w.Title}
	var mt sql.NullString
	err = tx.QueryRowContext(bg, sqlLiveChaincodeByContent, w.ContentSHA256).Scan(&out.ChaincodeID, &out.Title, &out.Kind, &out.Origin, &mt)
	switch {
	case err == nil:
		out.MediaType, out.Deduplicated = mt.String, true
		// Captured again: a hidden chain code is served again (#415).
		if err := unhideAmong(tx, []string{out.ChaincodeID}); err != nil {
			return ChaincodeReceipt{}, err
		}
	case errors.Is(err, sql.ErrNoRows):
		hash, err := tx.PutBlob(w.Content)
		if errors.Is(err, signetdb.ErrBlobTooLarge) {
			return ChaincodeReceipt{}, &LimitError{Message: "the snapshot is over the signet's blob limit"}
		}
		if err != nil {
			return ChaincodeReceipt{}, err
		}
		out.ChaincodeID, out.New = signetdb.NewID("chc"), true
		if _, err := tx.ExecContext(bg, `INSERT INTO chaincodes (chaincode_id, kind, title, origin_url, origin, media_type, blob_sha256, created_write)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, out.ChaincodeID, w.Kind, w.Title, textPtr(w.URL), w.Origin, w.MediaType, hash, tx.WriteID); err != nil {
			return ChaincodeReceipt{}, err
		}
		if w.Text != nil {
			if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_text (chaincode_id, text) VALUES (?, ?)", out.ChaincodeID, *w.Text); err != nil {
				return ChaincodeReceipt{}, err
			}
		}
		if err := itemID(tx, out.ChaincodeID, "chaincode"); err != nil {
			return ChaincodeReceipt{}, err
		}
	default:
		return ChaincodeReceipt{}, err
	}
	var status any
	if w.Status != nil {
		status = *w.Status
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO chaincode_captures (capture_id, chaincode_id, url, final_url, http_status, write_id)
		VALUES (?, ?, ?, ?, ?, ?)`, signetdb.NewID("cap"), out.ChaincodeID, textPtr(w.URL), textPtr(w.FinalURL), status, tx.WriteID); err != nil {
		return ChaincodeReceipt{}, err
	}
	if err := tx.QueryRowContext(bg, "SELECT COALESCE(length(text), 0) FROM chaincode_text WHERE chaincode_id = ?", out.ChaincodeID).Scan(&out.TextBytes); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ChaincodeReceipt{}, err
	}
	if out.New {
		if err := searchindex.IndexChaincode(bg, tx, out.ChaincodeID); err != nil {
			return ChaincodeReceipt{}, err
		}
	}
	return out, nil
}

// ChaincodeStorage is the bytes of every live chain code's snapshot, each
// blob once: what the signet's chain-code storage cap counts. The server
// reads it once at start and keeps a running total.
func (s *Service) ChaincodeStorage() (int64, error) {
	if s.store.db == nil {
		return 0, nil
	}
	return readTx(s.store.db, func(q querier) (int64, error) {
		var n int64
		err := q.QueryRowContext(bg, `SELECT COALESCE(SUM(b.size), 0) FROM blobs b WHERE b.sha256 IN
			(SELECT c.blob_sha256 FROM chaincodes c WHERE c.blob_sha256 IS NOT NULL
			 AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id))`).Scan(&n)
		return n, err
	})
}

// ChaincodeCapture is one time a chain code's bytes were captured.
type ChaincodeCapture struct {
	CaptureID string  `json:"capture_id"`
	URL       *string `json:"url,omitempty"`
	FinalURL  *string `json:"final_url,omitempty"`
	Status    *int    `json:"http_status,omitempty"`
	// Claimed is a URL an agent named for a file it supplied, or a
	// bookmark's: shown as claimed, not verified by fetching.
	Claimed bool       `json:"claimed"`
	Write   Authorship `json:"authorship"`
	At      string     `json:"at"`
}

// ChaincodeView is a chain code for get.
type ChaincodeView struct {
	ChaincodeID string  `json:"chaincode_id"`
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	OriginURL   *string `json:"origin_url,omitempty"`
	Origin      string  `json:"origin"`
	MediaType   *string `json:"media_type,omitempty"`
	SHA256      *string `json:"sha256,omitempty"`
	Size        int     `json:"size"`
	Removed     bool    `json:"removed"`
	// Hidden is a chain code the droid hid (#415): its text and snapshot
	// are kept but not served until it is unhidden (a revert, or a write
	// citing or capturing it again).
	Hidden bool `json:"hidden,omitempty"`
	// HiddenBy is the droid job whose hide it is, while hidden: `mandalore
	// upkeep revert` with it unhides the chain code (#415 code review
	// round 1, L1).
	HiddenBy string `json:"hidden_by_job,omitempty"`
	// TextSource is "extracted", or "agent" for an image's description.
	TextSource   string             `json:"text_source,omitempty"`
	Text         *string            `json:"text,omitempty"`
	TextOffset   int                `json:"text_offset,omitempty"`
	TextBytes    int                `json:"text_bytes"`
	Captures     []ChaincodeCapture `json:"captures"`
	CaptureCount int                `json:"capture_count"`
	// SameURL are other chain codes captured from this one's URL, newest
	// first: the same page at other times.
	SameURL []string `json:"same_url,omitempty"`
}

// The queries get on a chain code runs (TestItemQueriesUseTheirIndexes).
const (
	sqlChaincodeCaptures = `SELECT c.capture_id, c.url, c.final_url, c.http_status, c.write_id FROM chaincode_captures c
		JOIN writes w ON w.write_id = c.write_id WHERE c.chaincode_id = ? ORDER BY w.rowid DESC LIMIT ?`
	sqlChaincodeCaptureCount = "SELECT count(*) FROM chaincode_captures WHERE chaincode_id = ?"
	sqlChaincodesByURL       = `SELECT x.chaincode_id FROM chaincode_captures x JOIN writes w ON w.write_id = x.write_id
		WHERE x.url = ? AND x.chaincode_id <> ? GROUP BY x.chaincode_id ORDER BY max(w.rowid) DESC LIMIT 20`
)

// GetChaincode reads a chain code with up to limit captures and textBytes
// of its text from textOffset.
func (s *Service) GetChaincode(id string, limit, textOffset, textBytes int) (ChaincodeView, error) {
	if s.store.db == nil {
		return ChaincodeView{}, errors.New("chain codes need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (ChaincodeView, error) {
		out := ChaincodeView{ChaincodeID: id, Captures: []ChaincodeCapture{}}
		var url, mt, blob sql.NullString
		err := q.QueryRowContext(bg, `SELECT kind, title, origin_url, origin, media_type, blob_sha256,
			EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) FROM chaincodes c WHERE chaincode_id = ?`, id).
			Scan(&out.Kind, &out.Title, &url, &out.Origin, &mt, &blob, &out.Removed)
		if errors.Is(err, sql.ErrNoRows) {
			return out, invalidInput("no chain code has the ID %q", id)
		}
		if err != nil {
			return out, err
		}
		event, action, err := hideHead(q, id)
		if err != nil {
			return out, err
		}
		if out.Hidden = action == "hide"; out.Hidden {
			var job sql.NullString
			if err := q.QueryRowContext(bg, "SELECT w.job_id FROM chaincode_hides h JOIN writes w ON w.write_id = h.write_id WHERE h.event_id = ?", event).Scan(&job); err != nil {
				return out, err
			}
			out.HiddenBy = job.String
		}
		out.OriginURL, out.MediaType, out.SHA256 = ptr(url), ptr(mt), ptr(blob)
		if blob.Valid {
			if err := q.QueryRowContext(bg, "SELECT size FROM blobs WHERE sha256 = ?", blob.String).Scan(&out.Size); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, err
			}
		}
		var text string
		err = q.QueryRowContext(bg, "SELECT text FROM chaincode_text WHERE chaincode_id = ?", id).Scan(&text)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		if err == nil && !out.Hidden {
			out.TextSource = "extracted"
			if out.Kind == "image" {
				out.TextSource = "agent"
			}
			out.TextBytes = len(text)
			p := textPage(text, textOffset, textBytes)
			out.Text, out.TextOffset = &p.text, p.offset
		}
		if err := q.QueryRowContext(bg, sqlChaincodeCaptureCount, id).Scan(&out.CaptureCount); err != nil {
			return out, err
		}
		rows, err := q.QueryContext(bg, sqlChaincodeCaptures, id, limit)
		if err != nil {
			return out, err
		}
		var writeIDs []string
		for rows.Next() {
			var c ChaincodeCapture
			var u, fu sql.NullString
			var st sql.NullInt64
			var wid string
			if err := rows.Scan(&c.CaptureID, &u, &fu, &st, &wid); err != nil {
				rows.Close()
				return out, err
			}
			c.URL, c.FinalURL = ptr(u), ptr(fu)
			if st.Valid {
				n := int(st.Int64)
				c.Status = &n
			}
			c.Claimed = !fu.Valid && !st.Valid
			out.Captures = append(out.Captures, c)
			writeIDs = append(writeIDs, wid)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for i, wid := range writeIDs {
			w, err := loadWritesWhere(q, "write_id = ?", wid)
			if err != nil {
				return out, err
			}
			out.Captures[i].Write, out.Captures[i].At = w[wid].authorship(), formatNanos(w[wid].at)
		}
		if url.Valid {
			rows, err := q.QueryContext(bg, sqlChaincodesByURL, url.String, id)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var other string
				if err := rows.Scan(&other); err != nil {
					rows.Close()
					return out, err
				}
				out.SameURL = append(out.SameURL, other)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return out, err
			}
		}
		return out, nil
	})
}

// ChaincodeHit is a piece of chain-code text search found.
type ChaincodeHit struct {
	ChaincodeID string `json:"chaincode_id"`
	Where       string `json:"where"` // the chain code's title and the piece's heading path
	Text        string `json:"text"`
}

// SearchChaincodes finds pieces of chain-code text by keyword, signet-wide
// (chain codes have no bounty), at most one hit per chain code.
func (s *Service) SearchChaincodes(query string, limit int) ([]ChaincodeHit, error) {
	out := []ChaincodeHit{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]ChaincodeHit, error) {
		f := searchindex.Filter{Classes: []string{searchindex.ClassChaincode}, AllScopes: true, Limit: limit * 4}
		hits, err := searchindex.Keyword(bg, q, query, f)
		if err != nil {
			return out, err
		}
		seen := map[string]bool{}
		for _, h := range hits {
			if seen[h.OwnerID] || len(out) == limit {
				continue
			}
			seen[h.OwnerID] = true
			var hit ChaincodeHit
			if err := q.QueryRowContext(bg, "SELECT summary, body FROM search_items WHERE item_id = ?", h.ItemID).Scan(&hit.Where, &hit.Text); err != nil {
				return out, err
			}
			hit.ChaincodeID, hit.Text = h.OwnerID, clip(hit.Text)
			out = append(out, hit)
		}
		return out, nil
	})
}

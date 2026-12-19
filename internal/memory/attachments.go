package memory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"mime"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Attachment limits. A file is at most 8 MiB as the tool carries it (note
// 12's supplied-file limit; a blob may be larger), its name a relative
// path of at most 256 bytes, its note at most 4096 bytes.
const (
	MaxAttachmentBytes     = 8 << 20
	MaxAttachmentNameBytes = 256
	MaxAttachmentNoteBytes = 4096
)

// AttachmentWrite creates an attachment (Scope, Name, MediaType and
// Content, no AttachmentID) or changes one (AttachmentID and the
// BaseVersion read from get). Nil fields keep their value; Content replaces
// the file; Archived true archives it (the version names no file), and
// new Content restores it; Note set to "" clears the note.
type AttachmentWrite struct {
	AttachmentID string  `json:"attachment_id,omitempty"`
	Scope        *Scope  `json:"scope,omitempty"`
	BaseVersion  string  `json:"base_version,omitempty"`
	Name         *string `json:"name,omitempty"`
	MediaType    *string `json:"media_type,omitempty"`
	// Content is digested by its SHA-256 (ContentSHA256, set by the
	// save), not re-encoded: an 8 MiB file would otherwise cost the request
	// digest tens of MiB. An empty file and no content digest apart.
	Content       []byte  `json:"-"`
	ContentSHA256 *string `json:"content_sha256"`
	Note          *string `json:"note,omitempty"`
	Archived      *bool   `json:"archived,omitempty"`
}

// Extracted is the text the caller extracted from a write's Content, out
// of the write lock, or why there is none. It isn't part of the request's
// digest: a retry returns the first receipt whatever it extracted.
type Extracted struct {
	Text   *string
	Reason string // why there is no text: "unsupported", or the failure
}

// AttachmentReceipt is an attachment save's result.
type AttachmentReceipt struct {
	AttachmentID string  `json:"attachment_id"`
	VersionID    string  `json:"version_id"`
	Scope        Scope   `json:"scope"`
	Name         string  `json:"name"`
	MediaType    string  `json:"media_type"`
	Size         int     `json:"size"`
	SHA256       *string `json:"sha256,omitempty"`
	Archived     bool    `json:"archived"`
	// Text says what search has of the file: "extracted" (new text
	// stored), "kept" (the text these bytes already had), "none" (no text
	// for this type, or the file is archived) or "failed" (extraction
	// failed; saving the same bytes again tries again).
	Text       string `json:"text"`
	TextReason string `json:"text_reason,omitempty"`
}

// checkAttachmentName accepts a relative name: no empty, "." or ".."
// segment, no leading "/", no backslash and no control characters.
func checkAttachmentName(name string) error {
	if name == "" || len(name) > MaxAttachmentNameBytes || !utf8.ValidString(name) {
		return invalidInput("name is a relative path of 1–%d UTF-8 bytes", MaxAttachmentNameBytes)
	}
	if strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\") {
		return invalidInput("name is a relative path with '/' between parts, like notes/plan.md")
	}
	for _, r := range name {
		// Controls, format characters (bidi overrides, zero-width marks)
		// and line or paragraph separators would let a name spoof another.
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return invalidInput("name has a control, format or separator character")
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return invalidInput("name has an empty, '.' or '..' part")
		}
	}
	return nil
}

// checkMediaType accepts a media type that parses, and returns it with
// its type lowercased.
func checkMediaType(mt string) (string, error) {
	t, params, err := mime.ParseMediaType(mt)
	if err != nil || !strings.Contains(t, "/") {
		return "", invalidInput("media_type is a media type like text/markdown")
	}
	out := mime.FormatMediaType(strings.ToLower(t), params)
	if out == "" || len(out) > 256 {
		return "", invalidInput("media_type is a media type like text/markdown, at most 256 bytes")
	}
	return out, nil
}

// CheckAttachmentWrite checks a write's own fields, as a save will, so a
// caller can refuse it before extracting anything.
func CheckAttachmentWrite(in AttachmentWrite) error { return checkAttachmentWrite(&in) }

func checkAttachmentWrite(in *AttachmentWrite) error {
	in.ContentSHA256 = nil
	if in.Content != nil {
		sum := sha256.Sum256(in.Content)
		h := hex.EncodeToString(sum[:])
		in.ContentSHA256 = &h
	}
	if in.AttachmentID == "" {
		if in.Scope == nil || in.Name == nil || in.MediaType == nil || in.Content == nil {
			return invalidInput("a new attachment needs scope (its bounty), name, media_type and content")
		}
		if in.BaseVersion != "" || in.Archived != nil && *in.Archived {
			return invalidInput("a new attachment has no base_version and isn't archived")
		}
	} else {
		if in.Scope != nil {
			return invalidInput("an attachment keeps its bounty; omit scope when changing one")
		}
		if in.BaseVersion == "" {
			return invalidInput("changing an attachment needs its base_version from get")
		}
		if in.Name == nil && in.MediaType == nil && in.Content == nil && in.Note == nil && in.Archived == nil {
			return invalidInput("the save changes nothing: give a name, media_type, content, note or archived")
		}
		if in.Archived != nil && *in.Archived && in.Content != nil {
			return invalidInput("archive an attachment or give it new content, not both")
		}
	}
	if in.Name != nil {
		if err := checkAttachmentName(*in.Name); err != nil {
			return err
		}
	}
	if in.MediaType != nil {
		mt, err := checkMediaType(*in.MediaType)
		if err != nil {
			return err
		}
		in.MediaType = &mt
	}
	if len(in.Content) > MaxAttachmentBytes {
		return &LimitError{Message: "content is over the 8 MiB limit"}
	}
	if in.Note != nil && *in.Note != "" {
		if err := checkText("note", *in.Note, MaxAttachmentNoteBytes); err != nil {
			return err
		}
	}
	return nil
}

// The queries an attachment save and read run. Each reads by an index
// (TestItemQueriesUseTheirIndexes checks the plans, and that each check
// fails without its index).
const (
	// sqlCurrentAttachment reads an attachment's current version
	// (attachment_versions_by_attachment).
	sqlCurrentAttachment = `SELECT a.scope, v.version_id, v.name, v.media_type, v.blob_sha256, v.note FROM attachments a
		JOIN attachment_versions v ON v.attachment_id = a.attachment_id AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id)
		WHERE a.attachment_id = ?`
	// sqlAttachmentVersionCount counts an attachment's versions
	// (attachment_versions_by_attachment).
	sqlAttachmentVersionCount = "SELECT count(*) FROM attachment_versions WHERE attachment_id = ?"
	// sqlBountyAttachments lists a bounty's unarchived attachments
	// (attachments_by_scope, attachment_versions_by_attachment).
	sqlBountyAttachments = `SELECT a.attachment_id, v.version_id, v.name, v.media_type, v.blob_sha256, COALESCE(b.size, 0) FROM attachments a
			JOIN attachment_versions v ON v.attachment_id = a.attachment_id AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id)
			JOIN writes w ON w.write_id = v.write_id
			LEFT JOIN blobs b ON b.sha256 = v.blob_sha256
			WHERE a.scope = ? AND v.blob_sha256 IS NOT NULL ORDER BY w.rowid DESC LIMIT ?`
)

// ErrLimitExceeded marks a write over a size or count limit
// (limit.exceeded).
var ErrLimitExceeded = errors.New("limit.exceeded")

// ErrItemStale marks a write named against a version that is no longer
// current (item.stale).
var ErrItemStale = errors.New("item.stale")

// LimitError is input over a size limit (limit.exceeded).
type LimitError struct{ Message string }

func (e *LimitError) Error() string        { return e.Message }
func (e *LimitError) Is(target error) bool { return target == ErrLimitExceeded }

// attachmentVersion is an attachment's version as stored.
type attachmentVersion struct {
	VersionID string
	Name      string
	MediaType string
	Blob      sql.NullString
	Note      sql.NullString
}

// currentAttachment reads an attachment's bounty and current version.
func currentAttachment(q querier, id string) (Scope, attachmentVersion, error) {
	var v attachmentVersion
	var key string
	err := q.QueryRowContext(bg, sqlCurrentAttachment, id).Scan(&key, &v.VersionID, &v.Name, &v.MediaType, &v.Blob, &v.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return Scope{}, v, invalidInput("no attachment has the ID %q", id)
	}
	if err != nil {
		return Scope{}, v, err
	}
	scope, err := parseScope(key)
	return scope, v, err
}

// AttachmentNeedsText says whether new content for an attachment would
// need extraction: true for a new attachment, or for bytes this attachment
// has no text for yet. The caller extracts outside the write lock.
func (s *Service) AttachmentNeedsText(attachmentID, sha256 string) (bool, error) {
	if s.store.db == nil || attachmentID == "" {
		return true, nil
	}
	return readTx(s.store.db, func(q querier) (bool, error) {
		var n int
		err := q.QueryRowContext(bg, "SELECT count(*) FROM attachment_text WHERE attachment_id = ? AND blob_sha256 = ?", attachmentID, sha256).Scan(&n)
		return n == 0, err
	})
}

// SaveAttachmentIdempotent applies an attachment write once per key: a
// retry with the same input returns the first receipt, different input is
// ErrRequestMismatch.
func (s *Service) SaveAttachmentIdempotent(key string, in AttachmentWrite, text Extracted) (AttachmentReceipt, error) {
	var out AttachmentReceipt
	if s.store.db == nil {
		return out, errors.New("attachments need a signet.db signet")
	}
	if err := checkAttachmentWrite(&in); err != nil {
		return out, err
	}
	err := s.store.withLock(func() error {
		path, digest, err := s.intent(key, "attachment", in)
		if err != nil {
			return err
		}
		var intent writeIntent
		err = s.store.readIntent(path, &intent)
		if err == nil {
			if intent.Digest != digest || intent.Attachment == nil {
				return ErrRequestMismatch
			}
			out = *intent.Attachment
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if in.AttachmentID == "" && in.Scope != nil {
			if err := s.store.requireBounty(*in.Scope); err != nil {
				return err
			}
		}
		if out, err = s.saveAttachment(in, text); err != nil {
			return err
		}
		return s.store.writeIntent(path, "attachment", writeIntent{Digest: digest, Attachment: &out})
	})
	return out, err
}

func (s *Service) saveAttachment(in AttachmentWrite, text Extracted) (AttachmentReceipt, error) {
	b := s.store.db
	tx, err := b.writing()
	if err != nil {
		return AttachmentReceipt{}, err
	}
	var scope Scope
	var cur attachmentVersion
	id := in.AttachmentID
	if id == "" {
		scope = *in.Scope
		if scope.Kind != "project" && scope.Kind != "account" && scope.Kind != "task" {
			return AttachmentReceipt{}, invalidInput("an attachment belongs to a bounty: scope kind is project, account or task")
		}
		if err := s.validateScope(scope); err != nil {
			return AttachmentReceipt{}, inputError(err.Error())
		}
		id = signetdb.NewID("att")
	} else {
		if scope, cur, err = currentAttachment(tx, id); err != nil {
			return AttachmentReceipt{}, err
		}
		if cur.VersionID != in.BaseVersion {
			return AttachmentReceipt{}, &StaleAttachmentError{Current: cur.VersionID}
		}
	}
	next := cur
	if in.Name != nil {
		next.Name = *in.Name
	}
	if in.MediaType != nil {
		next.MediaType = *in.MediaType
	}
	if in.Note != nil {
		next.Note = sql.NullString{String: *in.Note, Valid: *in.Note != ""}
	}
	if in.Archived != nil && *in.Archived {
		next.Blob = sql.NullString{}
	}
	if in.Archived != nil && !*in.Archived && in.Content == nil && !cur.Blob.Valid {
		return AttachmentReceipt{}, invalidInput("restoring an archived attachment needs its content")
	}
	if err := b.record(tx, s.author, s.writeTime()); err != nil {
		return AttachmentReceipt{}, err
	}
	size := 0
	if in.Content != nil {
		hash, err := tx.PutBlob(in.Content)
		if errors.Is(err, signetdb.ErrBlobTooLarge) {
			return AttachmentReceipt{}, &LimitError{Message: "content is over the signet's blob limit"}
		}
		if err != nil {
			return AttachmentReceipt{}, err
		}
		next.Blob = sql.NullString{String: hash, Valid: true}
		size = len(in.Content)
	} else if next.Blob.Valid {
		if err := tx.QueryRowContext(bg, "SELECT size FROM blobs WHERE sha256 = ?", next.Blob.String).Scan(&size); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return AttachmentReceipt{}, err
		}
	}
	// Text the current bytes don't have yet is a change: saving the same
	// content again, or changing the media type to an extractable one,
	// stores it under a new version.
	addsText := false
	if next.Blob.Valid && text.Text != nil {
		var have int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM attachment_text WHERE attachment_id = ? AND blob_sha256 = ?", id, next.Blob.String).Scan(&have); err != nil {
			return AttachmentReceipt{}, err
		}
		addsText = have == 0
	}
	if in.AttachmentID != "" && next == cur && !addsText {
		return AttachmentReceipt{}, invalidInput("the save changes nothing")
	}
	if in.AttachmentID == "" {
		if err := ensureScope(tx, scope); err != nil {
			return AttachmentReceipt{}, err
		}
		if _, err := tx.ExecContext(bg, "INSERT INTO attachments (attachment_id, scope, created_write) VALUES (?, ?, ?)", id, scopeKey(scope), tx.WriteID); err != nil {
			return AttachmentReceipt{}, err
		}
		if err := itemID(tx, id, "attachment"); err != nil {
			return AttachmentReceipt{}, err
		}
	}
	var parent any
	if cur.VersionID != "" {
		parent = cur.VersionID
	}
	next.VersionID = signetdb.NewID("av")
	var blob any
	if next.Blob.Valid {
		blob = next.Blob.String
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO attachment_versions (version_id, attachment_id, parent_id, name, media_type, blob_sha256, note, write_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, next.VersionID, id, parent, next.Name, next.MediaType, blob, textPtr(ptr(next.Note)), tx.WriteID); err != nil {
		return AttachmentReceipt{}, err
	}
	out := AttachmentReceipt{AttachmentID: id, VersionID: next.VersionID, Scope: scope, Name: next.Name, MediaType: next.MediaType,
		Size: size, Archived: !next.Blob.Valid, Text: "none"}
	if next.Blob.Valid {
		h := next.Blob.String
		out.SHA256 = &h
		var have int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM attachment_text WHERE attachment_id = ? AND blob_sha256 = ?", id, h).Scan(&have); err != nil {
			return AttachmentReceipt{}, err
		}
		switch {
		case have > 0:
			out.Text = "kept"
		case text.Text != nil:
			if _, err := tx.ExecContext(bg, "INSERT INTO attachment_text (attachment_id, blob_sha256, version_id, text) VALUES (?, ?, ?, ?)",
				id, h, next.VersionID, *text.Text); err != nil {
				return AttachmentReceipt{}, err
			}
			out.Text = "extracted"
		case text.Reason != "" && text.Reason != "unsupported":
			out.Text, out.TextReason = "failed", text.Reason
		}
	}
	if err := searchindex.IndexAttachment(bg, tx, id); err != nil {
		return AttachmentReceipt{}, err
	}
	return out, nil
}

// StaleAttachmentError is a change named against a version that is no
// longer current (item.stale).
type StaleAttachmentError struct{ Current string }

func (e *StaleAttachmentError) Error() string {
	return "the attachment changed since it was read; read it again with get (current version " + e.Current + ")"
}

func (e *StaleAttachmentError) Is(target error) bool { return target == ErrItemStale }

// AttachmentVersion is one version of an attachment, with its provenance.
type AttachmentVersion struct {
	VersionID string     `json:"version_id"`
	ParentID  *string    `json:"parent_id,omitempty"`
	Name      string     `json:"name"`
	MediaType string     `json:"media_type"`
	SHA256    *string    `json:"sha256,omitempty"`
	Note      *string    `json:"note,omitempty"`
	Write     Authorship `json:"authorship"`
	At        string     `json:"at"`
}

// AttachmentView is an attachment for get: its bounty, current version,
// a page of its text and a page of its history, newest first.
type AttachmentView struct {
	AttachmentID string              `json:"attachment_id"`
	Scope        Scope               `json:"scope"`
	Current      AttachmentVersion   `json:"current"`
	Size         int                 `json:"size"`
	Archived     bool                `json:"archived"`
	Text         *string             `json:"text,omitempty"`
	TextOffset   int                 `json:"text_offset,omitempty"`
	TextBytes    int                 `json:"text_bytes"`
	Versions     []AttachmentVersion `json:"versions"`
	VersionCount int                 `json:"version_count"`
}

// GetAttachment reads an attachment: textBytes of its current text from
// textOffset (a byte offset, moved back to a rune boundary), and up to
// limit versions from offset.
func (s *Service) GetAttachment(id string, offset, limit, textOffset, textBytes int) (AttachmentView, error) {
	if s.store.db == nil {
		return AttachmentView{}, errors.New("attachments need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (AttachmentView, error) {
		scope, cur, err := currentAttachment(q, id)
		if err != nil {
			return AttachmentView{}, err
		}
		out := AttachmentView{AttachmentID: id, Scope: scope, Archived: !cur.Blob.Valid, Versions: []AttachmentVersion{}}
		if cur.Blob.Valid {
			if err := q.QueryRowContext(bg, "SELECT size FROM blobs WHERE sha256 = ?", cur.Blob.String).Scan(&out.Size); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, err
			}
			var text string
			err := q.QueryRowContext(bg, "SELECT text FROM attachment_text WHERE attachment_id = ? AND blob_sha256 = ?", id, cur.Blob.String).Scan(&text)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, err
			}
			if err == nil {
				out.TextBytes = len(text)
				page := textPage(text, textOffset, textBytes)
				out.Text, out.TextOffset = &page.text, page.offset
			}
		}
		if err := q.QueryRowContext(bg, sqlAttachmentVersionCount, id).Scan(&out.VersionCount); err != nil {
			return out, err
		}
		rows, err := q.QueryContext(bg, `SELECT v.version_id, v.parent_id, v.name, v.media_type, v.blob_sha256, v.note, v.write_id
			FROM attachment_versions v JOIN writes w ON w.write_id = v.write_id WHERE v.attachment_id = ? ORDER BY w.rowid DESC LIMIT ? OFFSET ?`, id, limit, offset)
		if err != nil {
			return out, err
		}
		var writeIDs []string
		for rows.Next() {
			var v AttachmentVersion
			var parent, blob, note sql.NullString
			var writeID string
			if err := rows.Scan(&v.VersionID, &parent, &v.Name, &v.MediaType, &blob, &note, &writeID); err != nil {
				rows.Close()
				return out, err
			}
			v.ParentID, v.SHA256, v.Note = ptr(parent), ptr(blob), ptr(note)
			out.Versions = append(out.Versions, v)
			writeIDs = append(writeIDs, writeID)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for i, wid := range writeIDs {
			w, err := loadWritesWhere(q, "write_id = ?", wid)
			if err != nil {
				return out, err
			}
			out.Versions[i].Write, out.Versions[i].At = w[wid].authorship(), formatNanos(w[wid].at)
		}
		out.Current = AttachmentVersion{VersionID: cur.VersionID, Name: cur.Name, MediaType: cur.MediaType, SHA256: ptr(cur.Blob), Note: ptr(cur.Note)}
		for _, v := range out.Versions {
			if v.VersionID == cur.VersionID {
				out.Current = v
			}
		}
		return out, nil
	})
}

type textSlice struct {
	text   string
	offset int
}

// textPage is up to n bytes of text from offset, both moved back to rune
// boundaries.
func textPage(text string, offset, n int) textSlice {
	if offset < 0 || offset > len(text) {
		offset = len(text)
	}
	for offset > 0 && offset < len(text) && !utf8.RuneStart(text[offset]) {
		offset--
	}
	end := min(len(text), offset+max(n, 0))
	for end > offset && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return textSlice{text: text[offset:end], offset: offset}
}

// BountyAttachments lists a bounty's unarchived attachments, newest
// change first, at most limit.
func (s *Service) BountyAttachments(scope Scope, limit int) ([]AttachmentReceipt, error) {
	out := []AttachmentReceipt{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]AttachmentReceipt, error) {
		rows, err := q.QueryContext(bg, sqlBountyAttachments, scopeKey(scope), limit)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var r AttachmentReceipt
			var blob sql.NullString
			if err := rows.Scan(&r.AttachmentID, &r.VersionID, &r.Name, &r.MediaType, &blob, &r.Size); err != nil {
				return out, err
			}
			r.Scope, r.SHA256 = scope, ptr(blob)
			out = append(out, r)
		}
		return out, rows.Err()
	})
}

// Blob reads a stored file by its hash to serve it; a swept or unknown one
// is an error, and one only removed chain codes name is
// signetdb.ErrSnapshotRemoved.
func (s *Service) Blob(hash string) ([]byte, error) {
	if s.store.db == nil {
		return nil, errors.New("blobs need a signet.db signet")
	}
	return s.store.db.db.ServedBlob(bg, hash)
}

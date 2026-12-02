package searchindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// The queries the index runs in a to-do or attachment save, exported for
// the memory package's query-plan test (todo_versions_by_todo,
// attachment_versions_by_attachment).
const (
	SQLTodoItem = `SELECT t.scope, v.title, v.notes, v.state FROM todos t
		JOIN todo_versions v ON v.todo_id = t.todo_id AND NOT EXISTS (SELECT 1 FROM todo_versions c WHERE c.parent_id = v.version_id)
		WHERE t.todo_id = ?`
	SQLAttachmentItem = `SELECT a.scope, v.version_id, v.name, v.blob_sha256 FROM attachments a
		JOIN attachment_versions v ON v.attachment_id = a.attachment_id AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id)
		WHERE a.attachment_id = ?`
)

// todoItems is a to-do's one piece: its current version's title and notes,
// in any state; the state is the piece's kind, so search can filter by it.
func todoItems(ctx context.Context, q Reader, todoID string) ([]item, error) {
	var scope sql.NullString
	var title, state string
	var notes sql.NullString
	err := q.QueryRowContext(ctx, SQLTodoItem, todoID).Scan(&scope, &title, &notes, &state)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []item{{ItemID: todoID + "#0", OwnerID: todoID, Class: ClassTodo, Scope: scope, Kind: sql.NullString{String: state, Valid: true},
		Summary: title, Body: notes.String, Identifiers: strings.TrimSpace(todoID + " " + scopeID(scope))}}, nil
}

// attachmentItems are an attachment's pieces: its current, unarchived
// version's stored text, split into sections at headings and page breaks
// and each section into chunks, under the attachment's name and the
// section's heading path. Labels are the version's own, so a new version
// starts unlabelled.
func attachmentItems(ctx context.Context, q Reader, attachmentID string) ([]item, error) {
	var scope sql.NullString
	var versionID, name string
	var blob sql.NullString
	err := q.QueryRowContext(ctx, SQLAttachmentItem, attachmentID).Scan(&scope, &versionID, &name, &blob)
	if err == sql.ErrNoRows || err == nil && !blob.Valid {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var text string
	err = q.QueryRowContext(ctx, "SELECT text FROM attachment_text WHERE attachment_id = ? AND blob_sha256 = ?", attachmentID, blob.String).Scan(&text)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	labels, err := versionLabels(ctx, q, versionID)
	if err != nil {
		return nil, err
	}
	var out []item
	n := 0
	for _, sec := range Sections(text) {
		summary := name
		if sec.Path != "" {
			summary += " › " + sec.Path
		}
		for _, chunk := range chunks(sec.Text, puckChunkBytes) {
			out = append(out, item{ItemID: fmt.Sprintf("%s#%d", attachmentID, n), OwnerID: attachmentID, Class: ClassAttachment, Scope: scope,
				Chunk: n, Label: labels[n], Summary: summary, Body: chunk, Identifiers: strings.TrimSpace(attachmentID + " " + versionID + " " + scopeID(scope))})
			n++
		}
	}
	return out, nil
}

// versionLabels are the current context labels of a version's pieces: the
// latest per chunk; an empty label (a reverted one) is none.
func versionLabels(ctx context.Context, q Reader, versionID string) (map[int]sql.NullString, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.chunk, l.label FROM context_labels l JOIN writes w ON w.write_id = l.write_id
		WHERE l.owner_id = ? ORDER BY w.rowid`, versionID)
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

// Section is a run of extracted text under one heading path.
type Section struct {
	Path string // "Heading › Subheading", or "" before the first heading
	Page int    // 1-based page for paged text, else 0
	Text string
}

// Sections splits text in the extractor's format (internal/extract): a
// new section starts at each heading line and each page break.
func Sections(text string) []Section {
	var out []Section
	var path []string
	page := 0
	if strings.Contains(text, "\f") {
		page = 1
	}
	var cur strings.Builder
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, Section{Path: strings.Join(path, " › "), Page: page, Text: t})
		}
		cur.Reset()
	}
	for pi, pageText := range strings.Split(text, "\f") {
		if pi > 0 {
			flush()
			page++
		}
		for _, line := range strings.Split(pageText, "\n") {
			level := 0
			for level < len(line) && level < 7 && line[level] == '#' {
				level++
			}
			if level >= 1 && level <= 6 && level < len(line) && line[level] == ' ' {
				flush()
				title := line[level+1:]
				if level <= len(path) {
					path = path[:level-1]
				}
				for len(path) < level-1 {
					path = append(path, "")
				}
				path = append(path, title)
				cur.WriteString(title)
				cur.WriteByte('\n')
				continue
			}
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
	}
	flush()
	for i := range out {
		out[i].Path = strings.Trim(strings.ReplaceAll(out[i].Path, " ›  › ", " › "), " ›")
	}
	return out
}

// IndexTodo replaces a to-do's piece, in the write's transaction.
func IndexTodo(ctx context.Context, tx Querier, todoID string) error {
	items, err := todoItems(ctx, tx, todoID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassTodo, todoID, items)
}

// IndexAttachment replaces an attachment's pieces, in the write's
// transaction.
func IndexAttachment(ctx context.Context, tx Querier, attachmentID string) error {
	items, err := attachmentItems(ctx, tx, attachmentID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassAttachment, attachmentID, items)
}

// chaincodeItems are a chain code's pieces: its text, while it has no
// removal, split into sections and chunks as an attachment's is, under its
// title. Chain codes have no bounty, so their pieces have no scope. Labels
// are the chain code's own (its text never changes).
func chaincodeItems(ctx context.Context, q Reader, chaincodeID string) ([]item, error) {
	var title, text string
	err := q.QueryRowContext(ctx, `SELECT c.title, t.text FROM chaincodes c JOIN chaincode_text t ON t.chaincode_id = c.chaincode_id
		WHERE c.chaincode_id = ? AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)`, chaincodeID).Scan(&title, &text)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	labels, err := versionLabels(ctx, q, chaincodeID)
	if err != nil {
		return nil, err
	}
	var out []item
	n := 0
	for _, sec := range Sections(text) {
		summary := title
		if sec.Path != "" {
			summary += " › " + sec.Path
		}
		for _, chunk := range chunks(sec.Text, puckChunkBytes) {
			out = append(out, item{ItemID: fmt.Sprintf("%s#%d", chaincodeID, n), OwnerID: chaincodeID, Class: ClassChaincode,
				Chunk: n, Label: labels[n], Summary: summary, Body: chunk, Identifiers: chaincodeID})
			n++
		}
	}
	return out, nil
}

// IndexChaincode replaces a chain code's pieces, in the write's
// transaction.
func IndexChaincode(ctx context.Context, tx Querier, chaincodeID string) error {
	items, err := chaincodeItems(ctx, tx, chaincodeID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassChaincode, chaincodeID, items)
}

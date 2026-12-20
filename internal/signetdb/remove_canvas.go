package signetdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// RemoveCanvasStep is the schema step that removes the canvas.
const RemoveCanvasStep = 13

// RemoveCanvasMeta is the signet_meta key holding step 13's counts,
// written only when the signet had pucks.
const RemoveCanvasMeta = "canvas_removal"

// RemoveCanvasCounts are what the canvas removal made and ended.
type RemoveCanvasCounts struct {
	Pucks       int `json:"pucks"`
	Attachments int `json:"attachments"`
	Images      int `json:"images_split"`
	Sources     int `json:"sources_copied"`
	JobsEnded   int `json:"droid_jobs_ended"`
}

// Limits the step keeps (#441 plan, Decisions). A schema step can't see a
// store's configured blob limit, so a migration-made file is held to the
// default one.
const (
	canvasFileBytes    = DefaultMaxBlobBytes
	canvasNameBytes    = 256  // the attachment name limit
	canvasSummaryBytes = 4096 // the journal summary limit
	canvasTitleBytes   = 200  // a title quoted in a journal entry
)

// RemovedIn4Reason is the outcome of the droid jobs step 13 ends, and why a
// 4.0 server refuses to label or revert a 3.x board piece. Health leaves
// jobs failed with it out of its count of failures.
const RemovedIn4Reason = "the canvas was removed in 4.0"

// stepID is a stored ID as a schema step's error shows it. Every ID a
// release wrote has this shape; anything else, which only a hand-edited
// signet holds, could be any text, a path among them, and a server shows
// a step's error where it hides other open errors.
func stepID(id string) string {
	if stepIDPattern.MatchString(id) {
		return id
	}
	return "(an ID of an unexpected shape)"
}

var stepIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// RemovedTools are the tools 4.0 removed with the canvas. A server's
// observations kept from 3.x (14 days of calls) can still name them; 4.0
// records no call to a tool it doesn't serve.
var RemovedTools = []string{"puck_save", "puck_render"}

// Is3xDroidHealth reports whether a droid health message is 3.x's, which
// counts the removed piece class: the server drops that row at start so
// the droid rewrites it. Only that clause matches, not owner-chosen text
// such as a backup destination's name in another task's row.
func Is3xDroidHealth(message string) bool {
	return strings.Contains(message, " puck pieces unlabelled")
}

// RemovedPieceClass is the search class of a board's text pieces, which a
// findability job's inputs from before 4.0 can still name.
const RemovedPieceClass = "puck"

// canvasPuck is a puck as the step reads it.
type canvasPuck struct {
	id, scope, title string
	archived         bool
	blocks           []canvasBlock
	stem             string   // its file names' stem
	hidden           []string // chain codes only it cites that 3.x's audit hid
}

// canvasBlock is one block of a puck's latest version: its type, its
// position, whether it is retired, and the version converted (its current
// version when live, its last live version when retired).
type canvasBlock struct {
	id, typ, position string
	retired           bool
	version           sql.NullString
	html, recordID    sql.NullString
}

// canvasFile is an attachment the step makes.
type canvasFile struct {
	id, name, media string
	from            string // what the file holds, as a refused name's error says it
	data            []byte
	text            *string
	hash            string // a blob already stored, used instead of data
}

// canvasSource is a chain code a converted block cites.
type canvasSource struct {
	id, title, kind string
	url, media      sql.NullString
	blob, text      sql.NullString
	hidden          bool // hidden by 3.x's organisation-audit
}

// schemaRemoveCanvas (#441, step 13) removes the canvas: every puck
// becomes attachments on its bounty, with one journal entry each, and
// then the canvas tables and the rows that depend on them go.
func schemaRemoveCanvas(ctx context.Context, tx *sql.Tx) error {
	_, err := RemoveCanvas(ctx, tx)
	return err
}

// RemoveCanvas converts every puck, archived or not, then drops the
// canvas, all in the caller's transaction and through it alone, so a
// failure leaves everything as it was:
//
//  1. Each puck gets a Markdown file (every block in position order, retired
//     ones marked, their citations and board text, and a list of every
//     attachment made), an .excalidraw file per board, image attachments
//     for a board too large to embed its images, and a copy of each chain
//     code only its blocks cite.
//  2. One journal entry per puck, in its scope, reaches every attachment.
//  3. Findability jobs not finished that offer canvas pieces fail.
//  4. The derived rows (search pieces, vectors, queue entries, item IDs,
//     puck_save receipts, board labels) go, citations is rebuilt without
//     block citations, board images nothing else names are marked
//     unreferenced, the blob triggers stop naming the board tables, and
//     the canvas tables are dropped.
//
// Import runs it on an archive from before step 13 (internal/portable).
func RemoveCanvas(ctx context.Context, tx *sql.Tx) (RemoveCanvasCounts, error) {
	var counts RemoveCanvasCounts
	pucks, err := canvasPucks(ctx, tx)
	if err != nil {
		return counts, err
	}
	if len(pucks) > 0 {
		// Create runs this step on a new signet, which has no pucks and no
		// server device yet: only a signet with pucks needs one.
		var device string
		if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
			return counts, fmt.Errorf("server_device_id: %w", err)
		}
		at := time.Now().UnixNano()
		writeID := NewID("wr")
		if _, err := tx.ExecContext(ctx, "INSERT INTO writes (write_id, at, device_id, actor, harness, via) VALUES (?, ?, ?, ?, ?, ?)",
			writeID, at, device, SystemActor, SystemHarness, string(ViaSystem)); err != nil {
			return counts, err
		}
		canvasStems(pucks)
		for _, p := range pucks {
			files, images, sources, err := convertPuck(ctx, tx, p)
			if err != nil {
				return counts, fmt.Errorf("puck %s: %w", stepID(p.id), err)
			}
			for _, f := range files {
				if err := checkCanvasName(f.name); err != nil {
					// The name itself stays out: it may be the path it was refused as.
					return counts, fmt.Errorf("puck %s: the name for its %s: %w", stepID(p.id), f.from, err)
				}
				if err := insertCanvasFile(ctx, tx, p.scope, writeID, at, f); err != nil {
					return counts, fmt.Errorf("puck %s: %w", stepID(p.id), err)
				}
			}
			entry := journalID()
			if _, err := tx.ExecContext(ctx, "INSERT INTO journal_entries (entry_id, scope, kind, summary, write_id) VALUES (?, ?, ?, ?, ?)",
				entry, p.scope, "canvas_removed", canvasSummary(p, files), writeID); err != nil {
				return counts, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO item_ids (id, type) VALUES (?, 'journal')", entry); err != nil {
				return counts, err
			}
			counts.Pucks++
			counts.Attachments += len(files)
			counts.Images += images
			counts.Sources += sources
		}
	}
	n, err := dropCanvas(ctx, tx)
	if err != nil {
		return counts, err
	}
	counts.JobsEnded = n
	if counts.Pucks > 0 {
		raw, err := json.Marshal(counts)
		if err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO signet_meta (key, value) VALUES (?, ?)", RemoveCanvasMeta, string(raw)); err != nil {
			return counts, err
		}
	}
	return counts, nil
}

// canvasPucks reads every puck's latest version and its blocks, in a
// fixed order: by bounty, then creation time, then ID.
func canvasPucks(ctx context.Context, tx *sql.Tx) ([]*canvasPuck, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.puck_id, p.scope, v.title, v.archived FROM pucks p
		JOIN writes w ON w.write_id = p.created_write
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
		ORDER BY p.scope, w.at, p.puck_id`)
	if err != nil {
		return nil, err
	}
	var out []*canvasPuck
	byID := map[string]*canvasPuck{}
	for rows.Next() {
		p := &canvasPuck{}
		if err := rows.Scan(&p.id, &p.scope, &p.title, &p.archived); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
		byID[p.id] = p
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	// The converted version is the current one when it is live, else the
	// last live one (by sequence), whose content a retirement left behind.
	rows, err = tx.QueryContext(ctx, `SELECT b.puck_id, b.block_id, b.type, v.position, v.removed,
		CASE WHEN v.removed = 0 THEN v.version_id ELSE (SELECT l.version_id FROM block_versions l WHERE l.block_id = b.block_id AND l.removed = 0 ORDER BY l.seq DESC, l.version_id DESC LIMIT 1) END
		FROM puck_blocks b JOIN block_versions v ON v.block_id = b.block_id
		  AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		ORDER BY b.puck_id, v.position, b.block_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var puckID string
		var b canvasBlock
		if err := rows.Scan(&puckID, &b.id, &b.typ, &b.position, &b.retired, &b.version); err != nil {
			rows.Close()
			return nil, err
		}
		if p := byID[puckID]; p != nil {
			p.blocks = append(p.blocks, b)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, p := range out {
		for i := range p.blocks {
			b := &p.blocks[i]
			if !b.version.Valid {
				continue
			}
			if err := tx.QueryRowContext(ctx, "SELECT html, record_id FROM block_versions WHERE version_id = ?", b.version.String).Scan(&b.html, &b.recordID); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// canvasSuffixes are the longest suffixes a puck's files add to its stem.
func canvasSuffix(p *canvasPuck, longestFileID int) int {
	longest := len(".md")
	for _, b := range p.blocks {
		if b.typ == "board" {
			longest = max(longest, len(" (board "+b.id+", retired).excalidraw"))
		}
	}
	if longestFileID > 0 {
		longest = max(longest, len(" image ")+longestFileID+len(".webp"))
	}
	// A source copy: " source " and a chain code ID (chc- and a ULID) and
	// the longest extension in canvasExtensions.
	longest = max(longest, len(" source chc-01234567890123456789012345")+len(".html"))
	return longest
}

// canvasStems gives each puck its file names' stem (#441 plan, File
// names): the title made safe and cut so the longest name the puck needs
// stays within 256 bytes, the puck ID when nothing is left, and the puck
// ID appended when another puck in the bounty has the same stem.
func canvasStems(pucks []*canvasPuck) {
	stems := map[string]int{}
	for _, p := range pucks {
		dedup := len(" (" + p.id + ")")
		budget := canvasNameBytes - canvasSuffix(p, canvasMaxFileID) - dedup
		p.stem = cutUTF8(safeTitle(p.title), budget)
		if p.stem == "" {
			p.stem = p.id
		}
		stems[p.scope+"\x00"+strings.ToLower(p.stem)]++
	}
	for _, p := range pucks {
		if stems[p.scope+"\x00"+strings.ToLower(p.stem)] > 1 && p.stem != p.id {
			p.stem += " (" + p.id + ")"
		}
	}
}

// canvasMaxFileID is the longest fileId 3.x accepted, which the name
// budget allows for whatever a puck's boards hold.
const canvasMaxFileID = 128

// safeTitle drops what an attachment name refuses and what a file name
// can't hold.
func safeTitle(title string) string {
	var b strings.Builder
	for _, r := range title {
		switch {
		case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp):
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Trim(strings.Join(strings.Fields(b.String()), " "), ". ")
}

// cutUTF8 cuts s to at most n bytes on a rune boundary, then trims what a
// name may not end in.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimRight(s[:n], ". ")
}

// checkCanvasName applies the attachment name rules (internal/memory's
// checkAttachmentName), so the step never writes a name the API refuses.
func checkCanvasName(name string) error {
	if name == "" || len(name) > canvasNameBytes || !utf8.ValidString(name) {
		return fmt.Errorf("not 1–%d UTF-8 bytes", canvasNameBytes)
	}
	if strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\") {
		return errors.New("not a relative path")
	}
	for _, r := range name {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("has a control, format or separator character")
		}
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("has an empty, '.' or '..' part")
		}
	}
	return nil
}

// convertPuck builds a puck's files: the Markdown file first, then each
// board's .excalidraw file, its split images and its source copies.
func convertPuck(ctx context.Context, tx *sql.Tx, p *canvasPuck) (files []canvasFile, images, sources int, err error) {
	var md strings.Builder
	fmt.Fprintf(&md, "# %s\n\nConverted from puck %s when Mandalore 4.0 removed the canvas.", mdLine(p.title), p.id)
	if p.archived {
		md.WriteString(" The puck was archived.")
	}
	md.WriteString("\n")
	mdFile := canvasFile{id: NewID("att"), from: "Markdown file", name: p.stem + ".md", media: "text/markdown; charset=utf-8"}
	split := map[string]*canvasFile{} // image attachments by fileId, shared by the puck's boards
	var boards []canvasFile
	cited := map[string]bool{}
	var citedOrder []string
	liveBoards := 0
	for _, b := range p.blocks {
		retired := ""
		if b.retired {
			retired = " (retired in an earlier version)"
		}
		switch b.typ {
		case "board":
			name := p.stem + ".excalidraw"
			if b.retired {
				name = p.stem + " (board " + b.id + ", retired).excalidraw"
			} else if liveBoards > 0 {
				name = p.stem + " (board " + b.id + ").excalidraw"
			}
			if !b.retired {
				liveBoards++
			}
			board, err := convertBoard(ctx, tx, b.id, p.stem, split)
			if err != nil {
				return nil, 0, 0, err
			}
			board.file.id, board.file.name, board.file.media = NewID("att"), name, "application/vnd.excalidraw+json"
			board.file.from = "board " + stepID(b.id)
			boards = append(boards, board.file)
			fmt.Fprintf(&md, "\n## Board %s%s\n\nSaved as %s.\n", b.id, retired, name)
			if len(board.text) > 0 {
				md.WriteString("\nIts text:\n\n")
				for _, t := range board.text {
					fmt.Fprintf(&md, "- %s\n", mdLine(t))
				}
			}
			if len(board.split) > 0 {
				md.WriteString("\nIts images were too large to keep inside the file, so each is an attachment of its own:\n\n| fileId | Attachment |\n|---|---|\n")
				for _, id := range board.split {
					fmt.Fprintf(&md, "| %s | %s (%s) |\n", id, split[id].id, split[id].name)
				}
				md.WriteString("\nTo put them back, open the .excalidraw file in Excalidraw and drop each image onto its placeholder, or add each image to the file's `files` map under its fileId as a data URL. Each image element names its attachment in `customData.mandalore_attachment`.\n")
			}
		case "html":
			fence := mdFence(b.html.String)
			fmt.Fprintf(&md, "\n## HTML block %s%s\n\n%shtml\n%s\n%s\n", b.id, retired, fence, b.html.String, fence)
		case "record":
			// Only a visible record's text is quoted: the Markdown file is
			// searchable attachment text, and search withholds a record
			// that is withdrawn or in a visibility conflict.
			var visibility sql.NullString
			if err := tx.QueryRowContext(ctx, "SELECT visibility FROM record_state WHERE record_id = ?", b.recordID.String).Scan(&visibility); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, 0, 0, err
			}
			if visibility.String != "visible" {
				state := "not visible"
				switch visibility.String {
				case "withdrawn":
					state = "withdrawn"
				case "conflict":
					state = "in a visibility conflict"
				}
				fmt.Fprintf(&md, "\n## Record block %s%s\n\nRecord %s (%s)\n", b.id, retired, b.recordID.String, state)
				break
			}
			summary := ""
			if err := tx.QueryRowContext(ctx, `SELECT r.summary FROM revisions r JOIN writes w ON w.write_id = r.write_id
				WHERE r.record_id = ? ORDER BY w.at DESC, r.revision_id DESC LIMIT 1`, b.recordID.String).Scan(&summary); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, 0, 0, err
			}
			fmt.Fprintf(&md, "\n## Record block %s%s\n\nRecord %s: %s\n", b.id, retired, b.recordID.String, mdLine(summary))
		case "todos":
			fmt.Fprintf(&md, "\n## To-do list block %s%s\n\nIts to-dos were removed in 3.0.\n", b.id, retired)
		default:
			fmt.Fprintf(&md, "\n## %s block %s%s\n", b.typ, b.id, retired)
		}
		if b.version.Valid {
			cites, err := blockCitations(ctx, tx, b.version.String)
			if err != nil {
				return nil, 0, 0, err
			}
			if len(cites) > 0 {
				md.WriteString("\nCites:\n\n")
				for _, c := range cites {
					fmt.Fprintf(&md, "- %s (%s) at %s", c.chaincode, mdLine(c.title), c.locator)
					if c.quote.Valid {
						fmt.Fprintf(&md, ": “%s”", mdLine(c.quote.String))
					}
					md.WriteString("\n")
					if !cited[c.chaincode] {
						cited[c.chaincode] = true
						citedOrder = append(citedOrder, c.chaincode)
					}
				}
			}
		}
	}
	// Sources only these blocks cite.
	var copies []canvasFile
	var unattached []canvasSource
	for _, id := range citedOrder {
		src, only, err := canvasSourceOf(ctx, tx, id)
		if err != nil {
			return nil, 0, 0, err
		}
		if !only {
			continue
		}
		// Ruling 5: a chain code 3.x's audit hid isn't copied. 4.0 can't
		// delete its content (no 4.0 code writes chaincode_removals, and a
		// hide keeps text and snapshot), so naming it loses nothing, and a
		// copy would undo the hide by making it searchable and served.
		if src.hidden {
			p.hidden = append(p.hidden, src.id)
			continue
		}
		base := p.stem + " source " + src.id
		switch {
		case src.blob.Valid:
			f := canvasFile{id: NewID("att"), from: "copy of chain code " + stepID(src.id), name: base + canvasExtension(src.media.String), media: src.media.String, hash: src.blob.String}
			if f.media == "" {
				f.media = "application/octet-stream"
			}
			if src.text.Valid {
				f.text = &src.text.String
			}
			copies = append(copies, f)
		case src.text.Valid:
			t := src.text.String
			copies = append(copies, canvasFile{id: NewID("att"), from: "copy of chain code " + stepID(src.id), name: base + ".txt", media: "text/plain; charset=utf-8", data: []byte(t), text: &t})
		default:
			unattached = append(unattached, src)
		}
	}
	var imageFiles []canvasFile
	for _, id := range sortedKeys(split) {
		imageFiles = append(imageFiles, *split[id])
	}
	files = append(append(append([]canvasFile{mdFile}, boards...), imageFiles...), copies...)
	if len(copies) > 0 || len(unattached) > 0 || len(p.hidden) > 0 {
		md.WriteString("\n## Sources\n\nChain codes only this puck cited, copied here so their content stays with the bounty, unless 3.x hid them:\n\n")
		for _, f := range copies {
			fmt.Fprintf(&md, "- %s (%s)\n", f.id, f.name)
		}
		for _, s := range unattached {
			fmt.Fprintf(&md, "- %s (%s), with no captured content: %s\n", s.id, mdLine(s.title), s.url.String)
		}
		for _, id := range p.hidden {
			fmt.Fprintf(&md, "- %s, hidden in 3.x: not copied; the chain code keeps its content, and `upkeep revert` on the job that hid it unhides it\n", id)
		}
	}
	md.WriteString("\n## Attachments\n\nEvery attachment made from this puck:\n\n")
	for _, f := range files {
		fmt.Fprintf(&md, "- %s: %s\n", f.id, f.name)
	}
	text := md.String()
	if len(text) > canvasFileBytes {
		// Held to the bound every migration-made file has; nothing is cut.
		return nil, 0, 0, fmt.Errorf("its Markdown file is %d bytes, over the %d-byte limit", len(text), canvasFileBytes)
	}
	files[0].data, files[0].text = []byte(text), &text
	return files, len(imageFiles), len(copies), nil
}

// boardConversion is a board's .excalidraw file, its text for the
// Markdown file, and the fileIds of the images it split out.
type boardConversion struct {
	file  canvasFile
	text  []string
	split []string
}

// convertBoard writes a board's live elements, in index order, as an
// .excalidraw file with its images embedded, unless that file would pass
// the bound: then each image it uses is an attachment of its own (shared
// with the puck's other boards by fileId) that its elements name.
func convertBoard(ctx context.Context, tx *sql.Tx, blockID, stem string, split map[string]*canvasFile) (boardConversion, error) {
	var out boardConversion
	rows, err := tx.QueryContext(ctx, "SELECT element_id, element FROM board_elements WHERE block_id = ? AND is_deleted = 0", blockID)
	if err != nil {
		return out, err
	}
	type element struct {
		id, index string
		raw       map[string]json.RawMessage
	}
	var els []element
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return out, err
		}
		e := element{id: id}
		if err := json.Unmarshal([]byte(raw), &e.raw); err != nil {
			rows.Close()
			return out, fmt.Errorf("board %s element %s: %w", stepID(blockID), stepID(id), err)
		}
		_ = json.Unmarshal(e.raw["index"], &e.index)
		els = append(els, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	sort.Slice(els, func(i, j int) bool {
		if els[i].index != els[j].index {
			return els[i].index < els[j].index
		}
		return els[i].id < els[j].id
	})
	used := map[string]bool{}
	for _, e := range els {
		var typ, text, name, link, fileID string
		_ = json.Unmarshal(e.raw["type"], &typ)
		_ = json.Unmarshal(e.raw["text"], &text)
		_ = json.Unmarshal(e.raw["name"], &name)
		_ = json.Unmarshal(e.raw["link"], &link)
		_ = json.Unmarshal(e.raw["fileId"], &fileID)
		var shown []string
		switch typ {
		case "text":
			shown = append(shown, text)
		case "frame":
			shown = append(shown, name)
		}
		for _, t := range append(shown, link) {
			if strings.TrimSpace(t) != "" {
				out.text = append(out.text, t)
			}
		}
		if fileID != "" {
			used[fileID] = true
		}
	}
	type file struct {
		ID       string `json:"id"`
		MimeType string `json:"mimeType"`
		DataURL  string `json:"dataURL"`
		Created  int64  `json:"created"`
	}
	type image struct {
		id, media, hash string
		data            []byte
	}
	var imgs []image
	frows, err := tx.QueryContext(ctx, `SELECT f.file_id, f.blob_sha256, b.data FROM board_files f JOIN blobs b ON b.sha256 = f.blob_sha256
		WHERE f.block_id = ? ORDER BY f.file_id`, blockID)
	if err != nil {
		return out, err
	}
	for frows.Next() {
		var im image
		if err := frows.Scan(&im.id, &im.hash, &im.data); err != nil {
			frows.Close()
			return out, err
		}
		if !used[im.id] {
			continue
		}
		im.media = ImageType(im.data)
		if im.media == "" {
			im.media = "application/octet-stream"
		}
		imgs = append(imgs, im)
	}
	if err := errors.Join(frows.Err(), frows.Close()); err != nil {
		return out, err
	}
	scene := func(elements []map[string]json.RawMessage, files map[string]file) ([]byte, error) {
		return json.MarshalIndent(map[string]any{"type": "excalidraw", "version": 2, "source": "mandalore",
			"elements": elements, "appState": map[string]any{}, "files": files}, "", " ")
	}
	elements := make([]map[string]json.RawMessage, len(els))
	for i, e := range els {
		elements[i] = e.raw
	}
	embedded := map[string]file{}
	for _, im := range imgs {
		embedded[im.id] = file{ID: im.id, MimeType: im.media, DataURL: "data:" + im.media + ";base64," + base64.StdEncoding.EncodeToString(im.data)}
	}
	data, err := scene(elements, embedded)
	if err != nil {
		return out, err
	}
	if len(data) <= canvasFileBytes {
		out.file.data = data
		return out, nil
	}
	// Split: each image an attachment of the puck, named from the image
	// elements that use it.
	for _, im := range imgs {
		if split[im.id] == nil {
			split[im.id] = &canvasFile{id: NewID("att"), from: "image " + stepID(im.id), name: stem + " image " + im.id + imageExtension(im.media), media: im.media, hash: im.hash}
		}
		out.split = append(out.split, im.id)
	}
	for i, e := range els {
		var fileID string
		_ = json.Unmarshal(e.raw["fileId"], &fileID)
		f := split[fileID]
		if fileID == "" || f == nil {
			continue
		}
		custom := map[string]json.RawMessage{}
		if raw, ok := e.raw["customData"]; ok {
			_ = json.Unmarshal(raw, &custom)
		}
		ref, _ := json.Marshal(map[string]string{"id": f.id, "name": f.name})
		custom["mandalore_attachment"] = ref
		c, _ := json.Marshal(custom)
		el := map[string]json.RawMessage{}
		for k, v := range e.raw {
			el[k] = v
		}
		el["customData"] = c
		elements[i] = el
	}
	data, err = scene(elements, map[string]file{})
	if err != nil {
		return out, err
	}
	if len(data) > canvasFileBytes {
		return out, fmt.Errorf("board %s is %d bytes without its images, over the %d-byte limit", stepID(blockID), len(data), canvasFileBytes)
	}
	out.file.data = data
	return out, nil
}

// blockCitation is one citation of a converted block version.
type blockCitation struct {
	chaincode, title, locator string
	quote                     sql.NullString
}

func blockCitations(ctx context.Context, tx *sql.Tx, version string) ([]blockCitation, error) {
	// Ordered by what is cited, not by citation ID: step 11 copied a
	// block's citations with IDs made in one millisecond, which sort at
	// random, so two conversions of one signet would list them apart.
	rows, err := tx.QueryContext(ctx, `SELECT x.chaincode_id, c.title, x.locator, x.quote FROM citations x
		JOIN chaincodes c ON c.chaincode_id = x.chaincode_id WHERE x.block_version_id = ?
		ORDER BY x.chaincode_id, x.locator, coalesce(x.quote, ''), x.citation_id`, version)
	if err != nil {
		return nil, err
	}
	var out []blockCitation
	for rows.Next() {
		var c blockCitation
		if err := rows.Scan(&c.chaincode, &c.title, &c.locator, &c.quote); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// canvasSourceOf reads a chain code, and whether only blocks cite it: it
// has no removal and no current revision of a record that isn't withdrawn
// cites it (the record half of citedBy). A hidden one counts too, and says
// so: ruling 5 names it rather than copy it.
func canvasSourceOf(ctx context.Context, tx *sql.Tx, id string) (canvasSource, bool, error) {
	var s canvasSource
	var only bool
	err := tx.QueryRowContext(ctx, `SELECT c.chaincode_id, c.title, c.kind, c.origin_url, c.media_type, c.blob_sha256,
		(SELECT t.text FROM chaincode_text t WHERE t.chaincode_id = c.chaincode_id),
		NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)
		AND NOT EXISTS (SELECT 1 FROM citations x JOIN revisions v ON v.revision_id = x.revision_id
			JOIN record_state s ON s.record_id = v.record_id
			WHERE x.chaincode_id = c.chaincode_id AND s.visibility <> 'withdrawn'
			AND EXISTS (SELECT 1 FROM json_each(s.heads) h WHERE h.value = x.revision_id)),
		`+searchindex.HiddenChaincode("c.chaincode_id")+`
		FROM chaincodes c WHERE c.chaincode_id = ?`, id).Scan(&s.id, &s.title, &s.kind, &s.url, &s.media, &s.blob, &s.text, &only, &s.hidden)
	if err == nil && s.blob.Valid {
		// A swept blob leaves its name behind: only text, if any, is copied.
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM blobs WHERE sha256 = ?", s.blob.String).Scan(&n); err != nil {
			return s, false, err
		}
		if n == 0 {
			s.blob = sql.NullString{}
		}
	}
	return s, only, err
}

// canvasExtensions are the extensions of the media types a capture can
// have; any other is .bin.
var canvasExtensions = map[string]string{
	"text/html": ".html", "text/plain": ".txt", "text/markdown": ".md", "application/pdf": ".pdf",
	"application/json": ".json", "image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp",
}

func canvasExtension(media string) string {
	t, _, err := mime.ParseMediaType(media)
	if ext, ok := canvasExtensions[strings.ToLower(t)]; err == nil && ok {
		return ext
	}
	return ".bin"
}

func imageExtension(media string) string {
	if ext, ok := canvasExtensions[media]; ok && strings.HasPrefix(media, "image/") {
		return ext
	}
	return ".bin"
}

// ImageType is a raster image's type from its magic bytes, or "": the four
// types the owner pages show inline.
func ImageType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// mdFence is a code fence longer than any run of backticks in s.
func mdFence(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

// mdLine keeps a value on one Markdown line.
func mdLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// canvasSummary is a puck's journal entry, in the first form that fits the
// summary limit (#441 rulings 3 and 4): every attachment by ID; else the
// Markdown file, the boards and the sources by ID with the number of
// images; else the Markdown file's ID with the number of each kind. Each
// form reaches every attachment, through the Markdown file's list.
func canvasSummary(p *canvasPuck, files []canvasFile) string {
	head := fmt.Sprintf("Canvas removed in 4.0: puck %s %q", p.id, cutUTF8(mdLine(p.title), canvasTitleBytes))
	if p.archived {
		head += " (archived)"
	}
	md := files[0]
	var boards, images, sources []string
	for _, f := range files[1:] {
		switch {
		case strings.HasSuffix(f.name, ".excalidraw"):
			boards = append(boards, f.id)
		case f.hash != "" && strings.Contains(f.name[len(p.stem):], " image "):
			images = append(images, f.id)
		default:
			sources = append(sources, f.id)
		}
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.id
	}
	// Chain codes hidden in 3.x are named, not copied (ruling 5): by ID
	// while the entry has room, otherwise by count, each named in the
	// Markdown file.
	hiddenIDs, hiddenCount := "", ""
	if len(p.hidden) > 0 {
		hiddenIDs = fmt.Sprintf(" Hidden in 3.x, not copied: %s.", strings.Join(p.hidden, ", "))
		hiddenCount = fmt.Sprintf(" %d chain codes hidden in 3.x weren't copied; each is named in %s.", len(p.hidden), md.id)
	}
	full := fmt.Sprintf("%s became %d attachments: %s (Markdown, listing each by name).", head, len(files), strings.Join(ids, ", "))
	if len(full+hiddenIDs) <= canvasSummaryBytes {
		return full + hiddenIDs
	}
	listed := append(append([]string{md.id}, boards...), sources...)
	short := fmt.Sprintf("%s became %d attachments: %s (Markdown first), and %d images, each listed by ID and name in %s.",
		head, len(files), strings.Join(listed, ", "), len(images), md.id)
	if len(short+hiddenIDs) <= canvasSummaryBytes {
		return short + hiddenIDs
	}
	return fmt.Sprintf("%s became %d attachments: %d boards, %d images and %d source copies, each listed by ID and name in its Markdown file %s.",
		head, len(files), len(boards), len(images), len(sources), md.id) + hiddenCount
}

// insertCanvasFile stores one attachment under the step's write.
func insertCanvasFile(ctx context.Context, tx *sql.Tx, scope, writeID string, at int64, f canvasFile) error {
	hash := f.hash
	if hash == "" {
		sum := sha256.Sum256(f.data)
		hash = hex.EncodeToString(sum[:])
		if _, err := tx.ExecContext(ctx, "INSERT INTO blobs (sha256, size, data, created_at) SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM blobs WHERE sha256 = ?1)",
			hash, len(f.data), f.data, at); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO attachments (attachment_id, scope, created_write) VALUES (?, ?, ?)", f.id, scope, writeID); err != nil {
		return err
	}
	version := NewID("av")
	if _, err := tx.ExecContext(ctx, `INSERT INTO attachment_versions (version_id, attachment_id, parent_id, name, media_type, blob_sha256, note, write_id)
		VALUES (?, ?, NULL, ?, ?, ?, NULL, ?)`, version, f.id, f.name, f.media, hash, writeID); err != nil {
		return err
	}
	if f.text != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO attachment_text (attachment_id, blob_sha256, version_id, text) VALUES (?, ?, ?, ?)", f.id, hash, version, *f.text); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO item_ids (id, type) VALUES (?, 'attachment')", f.id)
	return err
}

// journalID is a journal entry ID as internal/memory makes one.
func journalID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "event-" + hex.EncodeToString(b[:])
}

// canvasDropHook, set only by tests, runs after each table is dropped, so a
// test can fail the step partway.
var canvasDropHook func(table string) error

// canvasTables are the tables step 13 drops, children first.
// DerivedBefore13 are the derived tables of schemas 12 and earlier that
// step 13 drops. An export never carried them, so an import at such a
// schema leaves them out as it leaves out the current derived tables.
var DerivedBefore13 = []string{"board_text_dirty"}

var canvasTables = []string{"board_text_dirty", "puck_ref_elements", "puck_refs", "board_files", "board_changes", "board_elements",
	"puck_sequences", "block_versions", "puck_blocks", "puck_versions", "pucks"}

// dropCanvas ends the canvas's jobs and drops its rows and tables, and
// returns how many jobs it ended.
func dropCanvas(ctx context.Context, tx *sql.Tx) (int, error) {
	// Findability jobs not finished that offer a puck piece, or a
	// class-less one (an html piece queued before 3.5), fail as a third
	// lapsed lease would, with the reason: a droid that holds one has its
	// report refused as not leased.
	res, err := tx.ExecContext(ctx, `UPDATE droid_jobs SET state = 'failed', finished_at = ?, outcome = json_object('failed', ?),
		leased_by = NULL, lease_until = NULL
		WHERE type = 'findability' AND state IN ('queued', 'leased')
		AND EXISTS (SELECT 1 FROM json_each(inputs, '$.items') i
		  WHERE json_extract(i.value, '$.class') IS NULL OR json_extract(i.value, '$.class') = 'puck')`,
		time.Now().UnixNano(), RemovedIn4Reason)
	if err != nil {
		return 0, fmt.Errorf("droid jobs: %w", err)
	}
	jobs, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO search_fts (search_fts, rowid, summary, body, identifiers, label)
  SELECT 'delete', rowid, summary, body, identifiers, label FROM search_items WHERE class = 'puck';
DELETE FROM embeddings WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'puck');
DELETE FROM embed_queue WHERE item_id IN (SELECT item_id FROM search_items WHERE class = 'puck');
DELETE FROM search_items WHERE class = 'puck';
DELETE FROM item_ids WHERE type IN ('puck', 'block');
DELETE FROM requests WHERE tool = 'puck';
`); err != nil {
		return 0, fmt.Errorf("derived rows: %w", err)
	}
	// Piece labels: a board's (keyed "<block>@<hash>", from 3.5), a block
	// version's, and the bare block ID that 3.3's and 3.4's writeLabel
	// keyed an html piece's label by. context_labels is history:
	// its delete trigger is lifted for this delete alone and put back as
	// step 1 made it.
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER context_labels_no_delete;
DELETE FROM context_labels WHERE (instr(owner_id, '@') > 1 AND substr(owner_id, 1, instr(owner_id, '@') - 1) IN (SELECT block_id FROM puck_blocks))
  OR owner_id IN (SELECT version_id FROM block_versions)
  OR owner_id IN (SELECT block_id FROM puck_blocks);
`+appendOnlyTrigger("context_labels", "delete")); err != nil {
		return 0, fmt.Errorf("labels: %w", err)
	}
	// citations without block citations or their column.
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER citations_no_update;
DROP TRIGGER citations_no_delete;
DROP TRIGGER citations_no_replace;
CREATE TABLE citations_v13 (
  citation_id  TEXT PRIMARY KEY,
  chaincode_id TEXT NOT NULL REFERENCES chaincodes,
  revision_id  TEXT NOT NULL REFERENCES revisions,
  locator      TEXT NOT NULL,
  quote        TEXT,
  write_id     TEXT NOT NULL REFERENCES writes
) STRICT;
INSERT INTO citations_v13 (citation_id, chaincode_id, revision_id, locator, quote, write_id)
  SELECT citation_id, chaincode_id, revision_id, locator, quote, write_id FROM citations WHERE revision_id IS NOT NULL;
DROP TABLE citations;
ALTER TABLE citations_v13 RENAME TO citations;
CREATE INDEX citations_by_chaincode ON citations(chaincode_id);
CREATE INDEX citations_by_revision ON citations(revision_id);
`+appendOnlyTrigger("citations", "update")+appendOnlyTrigger("citations", "delete")); err != nil {
		return 0, fmt.Errorf("citations: %w", err)
	}
	if err := AddKeyGuard(ctx, tx, "citations"); err != nil {
		return 0, err
	}
	// Board images nothing else names start the sweep's 30 days now.
	if _, err := tx.ExecContext(ctx, `INSERT INTO blob_unreferenced (sha256, since)
		SELECT DISTINCT f.blob_sha256, `+nowNanos+` FROM board_files f
		WHERE NOT `+liveBlob("f.blob_sha256")+`
		AND NOT EXISTS (SELECT 1 FROM blob_unreferenced u WHERE u.sha256 = f.blob_sha256)`); err != nil {
		return 0, fmt.Errorf("blob marks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TRIGGER blobs_sweep_only;
DROP TRIGGER board_files_clear_mark;
DROP TRIGGER board_elements_clear_mark_insert;
DROP TRIGGER board_elements_clear_mark_update;
%s`, blobsSweepOnly(liveBlob("OLD.sha256")))); err != nil {
		return 0, fmt.Errorf("blob triggers: %w", err)
	}
	for _, t := range canvasTables {
		var triggers []string
		rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ? ORDER BY name", t)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return 0, err
			}
			triggers = append(triggers, n)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, err
		}
		for _, n := range triggers {
			if _, err := tx.ExecContext(ctx, "DROP TRIGGER "+n); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, "DROP TABLE "+t); err != nil {
			return 0, fmt.Errorf("drop %s: %w", t, err)
		}
		if canvasDropHook != nil {
			if err := canvasDropHook(t); err != nil {
				return 0, err
			}
		}
	}
	return int(jobs), nil
}

// liveBlob is true while anything that can name a blob does: an attachment
// version or a chain code without a removal. It is the single definition
// the sweep, ServedBlob and step 13's delete trigger share.
func liveBlob(hash string) string {
	return fmt.Sprintf(`(EXISTS (SELECT 1 FROM attachment_versions a WHERE a.blob_sha256 = %[1]s)
 OR EXISTS (SELECT 1 FROM chaincodes c WHERE c.blob_sha256 = %[1]s
   AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)))`, hash)
}

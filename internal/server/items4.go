package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/extract"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// To-dos and attachments (#330 PR 2; docs/design/3.0/05-mcp-surface.md).

const (
	todoSaveDescription       = "Keep a bounty's to-dos: create one (todo.scope and todo.title), or change its title, notes, state (open, done or dropped) or place with its base_version from get. after places it after another to-do of the bounty (\"\" for first); a new one goes last. A stale base_version is item.stale. Use one new request_id per save; retry an ambiguous response with identical input and the same request_id."
	attachmentSaveDescription = "Keep a bounty's working file: create one (attachment.scope, name, media_type and content as base64), or change its name, note or content, or archive it, with its base_version from get. Text is extracted from HTML, PDF, Markdown, plain text, JSON and XML for search; the receipt says whether it was. A stale base_version is item.stale. Use one new request_id per save; retry an ambiguous response with identical input and the same request_id."
)

// TodoSaveInput is todo_save's input.
type TodoSaveInput struct {
	RequestID string           `json:"request_id"`
	Todo      memory.TodoWrite `json:"todo"`
}

// AttachmentInput is attachment_save's attachment: memory.AttachmentWrite
// with the content as standard, padded base64.
type AttachmentInput struct {
	AttachmentID string        `json:"attachment_id,omitempty"`
	Scope        *memory.Scope `json:"scope,omitempty"`
	BaseVersion  string        `json:"base_version,omitempty"`
	Name         *string       `json:"name,omitempty" jsonschema:"A relative path, like notes/plan.md."`
	MediaType    *string       `json:"media_type,omitempty" jsonschema:"The file's media type, like text/markdown or application/pdf."`
	Content      *string       `json:"content,omitempty" jsonschema:"The file as standard, padded base64 with no line breaks."`
	Note         *string       `json:"note,omitempty"`
	Archived     *bool         `json:"archived,omitempty"`
}

// AttachmentSaveInput is attachment_save's input.
type AttachmentSaveInput struct {
	RequestID  string          `json:"request_id"`
	Attachment AttachmentInput `json:"attachment"`
}

// TodoSaveReceipt and AttachmentSaveReceipt are the tools' receipts.
type TodoSaveReceipt struct {
	SignetID string `json:"signet_id"`
	memory.TodoReceipt
	Durable bool `json:"durable"`
	Backup  any  `json:"backup"`
}

type AttachmentSaveReceipt struct {
	SignetID string `json:"signet_id"`
	memory.AttachmentReceipt
	Link    *string `json:"link,omitempty"`
	Durable bool    `json:"durable"`
	Backup  any     `json:"backup"`
}

// blobLink is the owner's download link for a stored file.
func (s *signet) blobLink(sha *string) *string {
	if sha == nil {
		return nil
	}
	l := s.origin + "/b/" + *sha
	return &l
}

func itemFailure(err error) api.Envelope {
	if errors.Is(err, memory.ErrItemStale) {
		return api.Failure("item.stale", err.Error()+"; nothing was saved.", false)
	}
	return saveFailure(err)
}

func (s *signet) todoSave(c Client, m *memory.Service, raw []byte) api.Envelope {
	var in TodoSaveInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid todo_save input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	r, err := m.SaveTodoIdempotent(key, in.Todo)
	if err != nil {
		return itemFailure(err)
	}
	return api.Success(TodoSaveReceipt{SignetID: m.ID(), TodoReceipt: r, Durable: true, Backup: s.wrote()})
}

// attachmentSave runs outside the signet lock while it extracts text (up
// to extract.Timeout), then saves under the lock as the other writes do.
func (s *signet) attachmentSave(ctx context.Context, c Client, raw []byte) api.Envelope {
	if !c.CanWrite() {
		return api.Failure("access.denied", "This client is read-only.", false)
	}
	if refusedToDroid(c, "attachment_save") {
		return api.Failure("access.denied", "A droid installation writes only through droid_report.", false)
	}
	in, content, err := decodeAttachmentSave(raw)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	a := in.Attachment
	w := memory.AttachmentWrite{AttachmentID: a.AttachmentID, Scope: a.Scope, BaseVersion: a.BaseVersion, Name: a.Name, MediaType: a.MediaType, Note: a.Note, Archived: a.Archived}
	if content != nil {
		if len(content) > base64.StdEncoding.EncodedLen(memory.MaxAttachmentBytes) {
			return api.Failure("limit.exceeded", "content is over the 8 MiB limit; nothing was saved.", false)
		}
		data := make([]byte, base64.StdEncoding.DecodedLen(len(content)))
		n, err := base64.StdEncoding.Strict().Decode(data, content)
		if err != nil || bytes.ContainsAny(content, "\r\n") {
			return api.Failure("input.invalid", "content is standard, padded base64 with no line breaks; nothing was saved.", false)
		}
		w.Content = data[:n]
	}
	// Everything a save would refuse is refused before the extractor's one
	// slot is used: the write's own fields, then a stale base version.
	if err := memory.CheckAttachmentWrite(w); err != nil {
		return itemFailure(err)
	}
	text, failure := s.attachmentText(ctx, w)
	if failure != nil {
		return *failure
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return api.Failure("operation.cancelled", "Cancelled before execution.", false)
	}
	author, err := s.author(c, nil)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	m, err := s.memory.As(author)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	r, err := m.Typed().SaveAttachmentIdempotent(key, w, text)
	if err != nil {
		return itemFailure(err)
	}
	return api.Success(AttachmentSaveReceipt{SignetID: m.ID(), AttachmentReceipt: r, Link: s.blobLink(r.SHA256), Durable: true, Backup: s.wrote()})
}

// rawString keeps a JSON string value's bytes as the decoder hands them
// over, quotes included, without copying them.
type rawString struct{ data []byte }

func (r *rawString) UnmarshalJSON(b []byte) error { r.data = b; return nil }

// contentInPlace finds a decoded content value's bytes in raw, where the
// decoder left them (the value aliases raw), and returns the base64
// between its quotes with a copy of raw that has the value blanked, for
// the strict decoder. A missing or null content returns nil and raw.
func contentInPlace(raw []byte, c *rawString) ([]byte, []byte, error) {
	if c == nil || c.data == nil || string(c.data) == "null" {
		return nil, raw, nil
	}
	v := c.data
	start := cap(raw) - cap(v)
	if len(v) < 2 || start < 0 || start+len(v) > len(raw) || &raw[start] != &v[0] || v[0] != '"' || v[len(v)-1] != '"' {
		return nil, nil, errors.New("content must be a JSON string")
	}
	content := v[1 : len(v)-1]
	if bytes.IndexByte(content, '\\') >= 0 {
		return nil, nil, errors.New("content is standard, padded base64 with no escapes or line breaks; nothing was saved")
	}
	skeleton := make([]byte, 0, len(raw)-len(content))
	skeleton = append(append(append(skeleton, raw[:start]...), `""`...), raw[start+len(v):]...)
	return content, skeleton, nil
}

// decodeAttachmentSave decodes attachment_save's input without copying
// its content (up to 10.67 MiB of base64) the several times the strict
// decoder would: the content's bytes are found in place, and the strict
// decoder checks everything else (unknown fields, duplicate keys, types)
// on a copy of the input with the content blanked. It returns the
// content's base64, or nil when there is none.
func decodeAttachmentSave(raw []byte) (AttachmentSaveInput, []byte, error) {
	var in AttachmentSaveInput
	invalid := errors.New("Invalid attachment_save input.")
	if len(raw) > maxLargeBody || !utf8.Valid(raw) {
		return in, nil, invalid
	}
	var lean struct {
		Attachment struct {
			Content *rawString `json:"content"`
		} `json:"attachment"`
	}
	if err := json.Unmarshal(raw, &lean); err != nil {
		return in, nil, invalid
	}
	content, skeleton, err := contentInPlace(raw, lean.Attachment.Content)
	if err != nil {
		return in, nil, err
	}
	if strictjson.Decode(skeleton, &in, api.MaxInputBytes) != nil {
		return in, nil, invalid
	}
	return in, content, nil
}

// attachmentText extracts the text a save would store: for new content,
// or for the current bytes when only the media type changes, and only
// when the attachment has no text for those bytes yet. A stale base
// version is refused here, before extracting.
func (s *signet) attachmentText(ctx context.Context, w memory.AttachmentWrite) (memory.Extracted, *api.Envelope) {
	var text memory.Extracted
	mediaType := ""
	if w.MediaType != nil {
		mediaType = *w.MediaType
	}
	data := w.Content
	if w.AttachmentID != "" {
		cur, err := s.memory.GetAttachment(w.AttachmentID, 0, 1, 0, 0)
		if err != nil {
			out := itemFailure(err)
			return text, &out
		}
		if cur.Current.VersionID != w.BaseVersion {
			out := itemFailure(&memory.StaleAttachmentError{Current: cur.Current.VersionID})
			return text, &out
		}
		if mediaType == "" {
			mediaType = cur.Current.MediaType
		}
		if data == nil && w.MediaType != nil && cur.Current.SHA256 != nil && (w.Archived == nil || !*w.Archived) {
			if data, err = s.memory.Blob(*cur.Current.SHA256); err != nil {
				data = nil
			}
		}
	}
	if data == nil {
		return text, nil
	}
	sum := sha256.Sum256(data)
	needs, err := s.memory.AttachmentNeedsText(w.AttachmentID, hex.EncodeToString(sum[:]))
	switch {
	case err != nil:
		out := saveFailure(err)
		return text, &out
	case !needs:
	case !extract.Supported(mediaType):
		text.Reason = "unsupported"
	case s.server.extractor == nil:
		text.Reason = "extraction is off on this server"
	default:
		got, err := s.server.extractor.Extract(ctx, mediaType, data)
		var e *extract.Error
		switch {
		case err == nil:
			text.Text = &got.Text
		case errors.As(err, &e) && e.Kind == "unsupported":
			text.Reason = "unsupported"
		case errors.As(err, &e):
			// Only the kind and bound reach the client: the child's own
			// messages can name local paths.
			text.Reason = "extract: " + e.Kind
			if e.Bound != "" {
				text.Reason += " (" + e.Bound + ")"
			}
		default:
			text.Reason = "extract: failed"
		}
	}
	return text, nil
}

// AttachmentView is get's attachment: the stored view, its download link,
// and the file itself as base64 when it fits a page.
type AttachmentView struct {
	memory.AttachmentView
	Link    *string `json:"link,omitempty"`
	Content *string `json:"content,omitempty"`
	// NextTextOffset is where the next page of text starts, if any.
	NextTextOffset *int `json:"next_text_offset,omitempty"`
}

// maxInlineContent is the largest file get returns as base64: what fits a
// page beside its metadata.
const maxInlineContent = 16 << 10

func (s *signet) getTodo(id string, offset, limit int) api.Envelope {
	for n := limit; n >= 1; n-- {
		v, err := s.memory.GetTodo(id, offset, n)
		if err != nil {
			return api.Failure("input.invalid", err.Error(), false)
		}
		out := GetResult{Type: "todo", Todo: &v}
		if fitsJSON(api.Success(out), getPageBytes) {
			return api.Success(out)
		}
	}
	return api.Failure("output.invalid", "One version of this to-do is too large for a page.", false)
}

func (s *signet) getAttachment(id string, offset, limit, textOffset int) api.Envelope {
	for budget := getPageBytes / 2; budget >= 1024; budget /= 2 {
		v, err := s.memory.GetAttachment(id, offset, limit, textOffset, budget)
		if err != nil {
			return api.Failure("input.invalid", err.Error(), false)
		}
		out := AttachmentView{AttachmentView: v, Link: s.blobLink(v.Current.SHA256)}
		if v.Text != nil && v.TextOffset+len(*v.Text) < v.TextBytes {
			next := v.TextOffset + len(*v.Text)
			out.NextTextOffset = &next
		}
		if v.Current.SHA256 != nil && v.Size <= maxInlineContent {
			if data, err := s.memory.Blob(*v.Current.SHA256); err == nil {
				enc := base64.StdEncoding.EncodeToString(data)
				out.Content = &enc
			}
		}
		res := GetResult{Type: "attachment", Attachment: &out}
		if fitsJSON(api.Success(res), getPageBytes) {
			return api.Success(res)
		}
		if out.Content != nil {
			out.Content = nil
			if fitsJSON(api.Success(res), getPageBytes) {
				return api.Success(res)
			}
		}
		limit = max(1, limit/2)
	}
	return api.Failure("output.invalid", "This attachment's page is too large; read it with a smaller limit.", false)
}

// uploadTool serves attachment_save and chaincode_capture, which dispatch
// runs before taking the signet lock: they fetch and extract outside it.
func (s *signet) uploadTool(ctx context.Context, c Client, name string, raw []byte) (*sdk.CallToolResult, bool) {
	switch name {
	case "attachment_save":
		return result(s.attachmentSave(ctx, c, raw)), true
	case "chaincode_capture":
		return result(s.chaincodeCapture(ctx, c, raw)), true
	}
	return nil, false
}

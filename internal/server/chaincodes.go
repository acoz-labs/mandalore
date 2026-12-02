package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/extract"
	"github.com/acoz-labs/mandalore/internal/fetch"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// chaincode_capture (docs/design/3.0/12-chain-codes.md, Capture; #330 PR 5).

const chaincodeCaptureDescription = "Keep a snapshot of an outside source an answer relies on, as a chain code to cite: url fetches a public web page, PDF, text or image (no script runs; private and local addresses are refused), or content (base64), media_type and optionally url store a file you captured yourself, such as a page that needs a login or script, with url shown as claimed. For an image, description is its text, written by you. The same bytes captured again return the existing chain code. Returns its ID, title, size and headings to cite a section by. 30 captures an hour. Use one new request_id per capture; retry an ambiguous response with identical input and the same request_id."

// Capture limits (note 12).
const (
	capturesPerHour     = 30
	maxReceiptHeadings  = 50
	receiptHeadingBytes = 8 << 10
)

// ChaincodeCaptureInput is chaincode_capture's input.
type ChaincodeCaptureInput struct {
	RequestID   string  `json:"request_id"`
	URL         *string `json:"url,omitempty" jsonschema:"An http or https URL to fetch, or with content the URL the file came from (shown as claimed)."`
	Content     *string `json:"content,omitempty" jsonschema:"A file you captured, as standard padded base64 with no line breaks, at most 8 MiB."`
	MediaType   *string `json:"media_type,omitempty" jsonschema:"content's media type: HTML, plain text, Markdown, JSON, XML, PDF, PNG, JPEG, WebP or GIF."`
	Filename    *string `json:"filename,omitempty"`
	Title       *string `json:"title,omitempty" jsonschema:"At most 512 bytes; defaults to the first heading, the file name or the URL."`
	Description *string `json:"description,omitempty" jsonschema:"An image's text, written by you, at most 4096 bytes; indexed as the image's text and marked as yours."`
}

// ChaincodeCaptureReceipt is chaincode_capture's receipt.
type ChaincodeCaptureReceipt struct {
	SignetID string `json:"signet_id"`
	memory.ChaincodeReceipt
	Headings  []extract.Heading `json:"headings,omitempty"`
	Truncated bool              `json:"truncated,omitempty"`
	Pages     int               `json:"pages,omitempty"`
	Link      string            `json:"link"`
	Durable   bool              `json:"durable"`
	Backup    any               `json:"backup"`
}

// captureLimiter counts captures per installation and signet over the
// last hour, in server memory (a restart resets it): every call that
// reaches the fetcher or the store counts, refused ones included.
type captureLimiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
	now  func() time.Time
}

func newCaptureLimiter() *captureLimiter {
	return &captureLimiter{seen: map[string][]time.Time{}, now: time.Now}
}

func (l *captureLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	kept := l.seen[key][:0]
	for _, t := range l.seen[key] {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	if len(kept) >= capturesPerHour {
		l.seen[key] = kept
		return false
	}
	l.seen[key] = append(kept, now)
	return true
}

func captureFailed(message string) api.Envelope {
	out := api.Failure("capture.failed", message+"; nothing was saved.", true)
	out.Error.Retryable = true
	return out
}

// decodeChaincodeCapture decodes the input as decodeAttachmentSave does:
// content found in place, everything else strict-decoded with it blanked.
func decodeChaincodeCapture(raw []byte) (ChaincodeCaptureInput, []byte, error) {
	var in ChaincodeCaptureInput
	invalid := errors.New("Invalid chaincode_capture input.")
	if len(raw) > maxLargeBody || !utf8.Valid(raw) {
		return in, nil, invalid
	}
	var lean struct {
		Content *rawString `json:"content"`
	}
	if err := json.Unmarshal(raw, &lean); err != nil {
		return in, nil, invalid
	}
	content, skeleton, err := contentInPlace(raw, lean.Content)
	if err != nil {
		return in, nil, err
	}
	if strictjson.Decode(skeleton, &in, api.MaxInputBytes) != nil {
		return in, nil, invalid
	}
	return in, content, nil
}

// chaincodeKind names a chain code's kind from its media type and origin.
func chaincodeKind(mediaType string, fromURL bool) string {
	t, _, _ := mime.ParseMediaType(mediaType)
	switch {
	case t == "application/pdf":
		return "pdf"
	case strings.HasPrefix(t, "image/"):
		return "image"
	case fromURL:
		return "page"
	}
	return "file"
}

// chaincodeStorage returns the signet's running chain-code total, read
// from the signet once.
func (s *signet) chaincodeStorage() (int64, error) {
	s.storageOnce.Do(func() {
		n, err := s.memory.ChaincodeStorage()
		s.storageErr = err
		s.storageBytes.Store(n)
	})
	return s.storageBytes.Load(), s.storageErr
}

// chaincodeCapture runs outside the signet lock while it fetches and
// extracts, then saves under the lock.
func (s *signet) chaincodeCapture(ctx context.Context, c Client, raw []byte) api.Envelope {
	if !c.CanWrite() {
		return api.Failure("access.denied", "This client is read-only.", false)
	}
	if refusedToDroid(c, "chaincode_capture") {
		return api.Failure("access.denied", "A droid installation writes only through droid_report.", false)
	}
	in, content, err := decodeChaincodeCapture(raw)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	switch {
	case in.URL == nil && content == nil:
		return api.Failure("input.invalid", "Give url to fetch, or content (with media_type) for a file you captured; nothing was saved.", false)
	case content != nil && in.MediaType == nil:
		return api.Failure("input.invalid", "content needs its media_type; nothing was saved.", false)
	case in.Title != nil && (len(*in.Title) > memory.MaxChaincodeTitleBytes || strings.TrimSpace(*in.Title) == ""):
		return api.Failure("input.invalid", "title is 1–512 bytes; nothing was saved.", false)
	case in.Description != nil && len(*in.Description) > memory.MaxChaincodeDescriptionBytes:
		return api.Failure("input.invalid", "description is at most 4096 bytes; nothing was saved.", false)
	}
	if !s.server.captures.allow(c.device() + "\x00" + s.config.Slug) {
		return api.Failure("limit.exceeded", "This installation has made 30 captures in the last hour; nothing was saved.", false)
	}
	w := memory.ChaincodeWrite{Origin: "supplied", URL: in.URL}
	if content != nil {
		if len(content) > base64.StdEncoding.EncodedLen(memory.MaxAttachmentBytes) {
			return api.Failure("limit.exceeded", "content is over the 8 MiB limit; nothing was saved.", false)
		}
		data := make([]byte, base64.StdEncoding.DecodedLen(len(content)))
		n, err := base64.StdEncoding.Strict().Decode(data, content)
		// Strict decoding still skips CR and LF; they're refused here.
		if err != nil || containsCRLF(content) {
			return api.Failure("input.invalid", "content is standard, padded base64 with no line breaks; nothing was saved.", false)
		}
		w.Content = data[:n]
		if w.MediaType, err = fetch.AllowedType(*in.MediaType, w.Content); err != nil {
			return api.Failure("input.invalid", err.Error()+"; nothing was saved.", false)
		}
		if in.URL != nil {
			if err := fetch.CheckClaimedURL(*in.URL); err != nil {
				return api.Failure("input.invalid", err.Error()+"; nothing was saved.", false)
			}
		}
	} else {
		resp, err := s.server.fetcher.Fetch(ctx, *in.URL)
		var fe *fetch.Error
		switch {
		case errors.As(err, &fe) && fe.Limit:
			return api.Failure("limit.exceeded", fe.Error()+"; nothing was saved.", false)
		case errors.As(err, &fe) && fe.Refused:
			return api.Failure("input.invalid", fe.Error()+"; nothing was saved.", false)
		case err != nil:
			return captureFailed(err.Error())
		}
		w.Origin, w.Content, w.MediaType = "fetched", resp.Body, resp.MediaType
		w.FinalURL, w.Status = &resp.URL, &resp.Status
	}
	w.Kind = chaincodeKind(w.MediaType, in.URL != nil)
	if in.Description != nil && w.Kind != "image" {
		return api.Failure("input.invalid", "description is for images; other kinds have their text extracted; nothing was saved.", false)
	}
	sum := sha256.Sum256(w.Content)
	_, exists, err := s.memory.ChaincodeByContent(hex.EncodeToString(sum[:]))
	if err != nil {
		return saveFailure(err)
	}
	var text extract.Text
	if !exists {
		total, err := s.chaincodeStorage()
		if err != nil {
			return saveFailure(err)
		}
		if limit := s.server.config.ChainCodes.maxStorage(); total+int64(len(w.Content)) > limit {
			return api.Failure("limit.exceeded", "This signet's chain codes would pass their storage limit; nothing was saved.", false)
		}
		switch {
		case w.Kind == "image":
			if in.Description != nil {
				d := strings.TrimSpace(*in.Description)
				w.Text = &d
			}
		case s.server.extractor == nil:
			return captureFailed("text extraction is off on this server")
		default:
			// A capture keeps no partial text: an extraction that fails
			// or hits a bound fails the capture (the requester's condition
			// on PDFium).
			got, err := s.server.extractor.Extract(ctx, w.MediaType, w.Content)
			var ee *extract.Error
			switch {
			case errors.As(err, &ee) && ee.Kind == "limit" && ee.Bound == "size":
				return api.Failure("limit.exceeded", "the PDF is over 5,000 pages or 2 MiB of text; nothing was saved.", false)
			case errors.As(err, &ee):
				reason := "extract: " + ee.Kind
				if ee.Bound != "" {
					reason += " (" + ee.Bound + ")"
				}
				return captureFailed(reason)
			case err != nil:
				return captureFailed("extract: failed")
			}
			text = got
			w.Text = &got.Text
		}
	}
	w.Title = captureTitle(in, w, text)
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
	r, err := m.Typed().SaveChaincodeIdempotent(key, w)
	if err != nil {
		return saveFailure(err)
	}
	if r.New {
		s.storageBytes.Add(int64(r.Size))
	}
	out := ChaincodeCaptureReceipt{SignetID: m.ID(), ChaincodeReceipt: r, Truncated: text.Truncated, Pages: text.Pages,
		Link: s.origin + "/b/" + r.SHA256, Durable: true, Backup: s.wrote()}
	size := 0
	for _, h := range extract.Headings(text.Text) {
		if len(out.Headings) == maxReceiptHeadings || size+len(h.Title) > receiptHeadingBytes {
			break
		}
		size += len(h.Title)
		out.Headings = append(out.Headings, h)
	}
	return api.Success(out)
}

func containsCRLF(b []byte) bool {
	for _, c := range b {
		if c == '\r' || c == '\n' {
			return true
		}
	}
	return false
}

// captureTitle is the given title, else the text's first heading, else
// the file name, else the URL's host and path.
func captureTitle(in ChaincodeCaptureInput, w memory.ChaincodeWrite, text extract.Text) string {
	clip := func(s string) string {
		s = strings.Join(strings.Fields(s), " ")
		for len(s) > memory.MaxChaincodeTitleBytes {
			_, size := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		}
		return s
	}
	if in.Title != nil {
		return clip(*in.Title)
	}
	if hs := extract.Headings(text.Text); len(hs) > 0 && strings.TrimSpace(hs[0].Title) != "" {
		return clip(hs[0].Title)
	}
	if in.Filename != nil && strings.TrimSpace(path.Base(*in.Filename)) != "" {
		return clip(path.Base(*in.Filename))
	}
	if in.URL != nil {
		if u, err := url.Parse(*in.URL); err == nil && u.Host != "" {
			return clip(u.Host + u.Path)
		}
		return clip(*in.URL)
	}
	return "Untitled " + w.Kind
}

// ChaincodeView is get's chain code: the stored view with its download
// link (none once removed) and where its next page of text starts.
type ChaincodeView struct {
	memory.ChaincodeView
	Link           *string `json:"link,omitempty"`
	NextTextOffset *int    `json:"next_text_offset,omitempty"`
}

func (s *signet) getChaincode(id string, limit, textOffset int) api.Envelope {
	for budget := getPageBytes / 2; budget >= 1024; budget /= 2 {
		v, err := s.memory.GetChaincode(id, limit, textOffset, budget)
		if err != nil {
			return api.Failure("input.invalid", err.Error(), false)
		}
		out := ChaincodeView{ChaincodeView: v}
		if v.SHA256 != nil && !v.Removed {
			l := s.origin + "/b/" + *v.SHA256
			out.Link = &l
		}
		if v.Text != nil && v.TextOffset+len(*v.Text) < v.TextBytes {
			next := v.TextOffset + len(*v.Text)
			out.NextTextOffset = &next
		}
		res := GetResult{Type: "chaincode", Chaincode: &out}
		if fitsJSON(api.Success(res), getPageBytes) {
			return api.Success(res)
		}
		limit = max(1, limit/2)
	}
	return api.Failure("output.invalid", "This chain code's page is too large; read it with a smaller limit.", false)
}

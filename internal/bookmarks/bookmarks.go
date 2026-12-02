// Package bookmarks reads a bookmark manager's export in the Netscape
// bookmark HTML format (docs/design/3.0/12-chain-codes.md, One-time
// bookmark import): one pass of the HTML tokenizer, no tree, no network.
// It parses URLs; it never resolves or fetches them.
package bookmarks

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The parser's bounds.
const (
	MaxFileBytes   = 64 << 20
	MaxDepth       = 64
	MaxBookmarks   = 20000
	MaxTitleBytes  = 512
	MaxURLBytes    = 4096
	MaxNoteBytes   = 4096
	maxFolderBytes = 512
	maxTagsBytes   = 1024
)

// ErrTooLarge is a file over MaxFileBytes, folders deeper than MaxDepth
// or more than MaxBookmarks bookmarks: the import is refused whole.
var ErrTooLarge = errors.New("bookmark file over its limits")

// Bookmark is one imported bookmark.
type Bookmark struct {
	URL    string   // normalized: see Normalize
	Title  string   // cut to MaxTitleBytes; the URL when the export has none
	Folder []string // outermost first
	Tags   []string
	Note   string // cut to MaxNoteBytes
}

// Text is what a bookmark's chain code holds as text: its folder path,
// tags and note, so search finds them; empty when it has none.
func (b Bookmark) Text() string {
	var lines []string
	if len(b.Folder) > 0 {
		lines = append(lines, "Folder: "+strings.Join(b.Folder, " › "))
	}
	if len(b.Tags) > 0 {
		lines = append(lines, "Tags: "+strings.Join(b.Tags, ", "))
	}
	if b.Note != "" {
		lines = append(lines, b.Note)
	}
	return strings.Join(lines, "\n")
}

// Result is a parsed export.
type Result struct {
	Bookmarks []Bookmark
	// Skipped counts bookmarks left out, by reason: "scheme" (not http or
	// https), "user info" (a user name or password in the URL), "invalid"
	// (an unparsable or over-long URL).
	Skipped map[string]int
	// Duplicates counts bookmarks whose normalized URL came earlier in the
	// file; the first is kept.
	Duplicates int
}

// Parse reads an export. It refuses the whole file (ErrTooLarge) past its
// bounds, and reads at most MaxFileBytes+1 bytes to find out.
func Parse(r io.Reader) (Result, error) {
	out := Result{Skipped: map[string]int{}}
	limited := &io.LimitedReader{R: r, N: MaxFileBytes + 1}
	z := html.NewTokenizer(limited)
	z.SetMaxBuf(1 << 20)
	var folders []string // the open <DL>s' folder names
	pending := ""        // the last <H3>'s name, for the next <DL>
	seen := map[string]bool{}
	var cur *Bookmark // the last bookmark, which a <DD> annotates
	var text strings.Builder
	capture := atom.Atom(0) // H3, A or DD while its text is read
	finish := func() {
		t := clip(clean(html.UnescapeString(text.String())), 1<<20)
		text.Reset()
		switch capture {
		case atom.H3:
			pending = clip(t, maxFolderBytes)
		case atom.A:
			if cur != nil && t != "" {
				cur.Title = clip(t, MaxTitleBytes)
			}
		case atom.Dd:
			if cur != nil && t != "" {
				cur.Note = clip(t, MaxNoteBytes)
			}
		}
		capture = 0
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if limited.N <= 0 {
				return Result{}, fmt.Errorf("%w: the file is over %d bytes", ErrTooLarge, MaxFileBytes)
			}
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				if errors.Is(err, html.ErrBufferExceeded) {
					return Result{}, fmt.Errorf("%w: a single token is over 1 MiB", ErrTooLarge)
				}
				return Result{}, err
			}
			if capture != 0 {
				finish()
			}
			break
		}
		switch tt {
		case html.TextToken:
			if capture != 0 && text.Len() < 1<<20 {
				text.Write(z.Text())
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			a := atom.Lookup(name)
			// A DD's note runs to the next tag that starts an entry.
			if capture == atom.Dd && tt == html.StartTagToken && (a == atom.Dt || a == atom.Dl || a == atom.H3 || a == atom.A || a == atom.Dd) {
				finish()
			}
			if tt == html.EndTagToken {
				switch {
				case a == capture && (a == atom.H3 || a == atom.A):
					finish()
				case a == atom.Dl:
					if capture == atom.Dd {
						finish()
					}
					if len(folders) > 0 {
						folders = folders[:len(folders)-1]
					}
				}
				continue
			}
			switch a {
			case atom.Dl:
				if len(folders) >= MaxDepth {
					return Result{}, fmt.Errorf("%w: folders nest deeper than %d", ErrTooLarge, MaxDepth)
				}
				folders = append(folders, pending)
				pending = ""
			case atom.H3:
				capture = atom.H3
			case atom.Dd:
				capture = atom.Dd
			case atom.A:
				cur = nil
				var href, tags string
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = z.TagAttr()
					switch strings.ToLower(string(k)) {
					case "href":
						href = string(v)
					case "tags":
						tags = string(v)
					}
				}
				u, reason := Normalize(href)
				if reason != "" {
					out.Skipped[reason]++
					continue
				}
				if seen[u] {
					out.Duplicates++
					continue
				}
				if len(out.Bookmarks) >= MaxBookmarks {
					return Result{}, fmt.Errorf("%w: more than %d bookmarks", ErrTooLarge, MaxBookmarks)
				}
				seen[u] = true
				b := Bookmark{URL: u, Title: clip(u, MaxTitleBytes), Tags: splitTags(tags)}
				for _, f := range folders {
					if f != "" {
						b.Folder = append(b.Folder, f)
					}
				}
				out.Bookmarks = append(out.Bookmarks, b)
				cur = &out.Bookmarks[len(out.Bookmarks)-1]
				capture = atom.A
			}
		}
	}
	return out, nil
}

// Normalize returns rawURL in the form imports compare: scheme and host
// lowercased, a default port dropped, a trailing slash dropped (the root
// path included); the path's case is kept. reason is non-empty for a URL
// that isn't imported: "scheme", "user info" or "invalid".
func Normalize(rawURL string) (string, string) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || len(rawURL) > MaxURLBytes || !utf8.ValidString(rawURL) {
		return "", "invalid"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "invalid"
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "scheme"
	}
	if u.User != nil {
		return "", "user info"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "invalid"
	}
	port := u.Port()
	if port == "80" && u.Scheme == "http" || port == "443" && u.Scheme == "https" {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawPath = strings.TrimSuffix(u.RawPath, "/")
	out := u.String()
	if len(out) > MaxURLBytes {
		return "", "invalid"
	}
	return out, ""
}

func splitTags(s string) []string {
	var out []string
	n := 0
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" && n+len(t) <= maxTagsBytes {
			out = append(out, t)
			n += len(t)
		}
	}
	return out
}

// clip cuts s to at most n bytes at a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clean is text as one line: invalid UTF-8 and control and format
// characters dropped, white space runs as one space.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return strings.Join(strings.Fields(s), " ")
}

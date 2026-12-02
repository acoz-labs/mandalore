// Package extract turns a captured page or file into searchable, citable
// text (docs/design/3.0/12-chain-codes.md). Every type comes out in one
// format, so a citation's page and heading path are read from the text
// itself:
//
//   - UTF-8 lines;
//   - a heading is a line of 1–6 '#', a space and its title;
//   - PDF pages are separated by a form feed (U+000C);
//   - a content line that starts with '#' or '\' gets a leading '\', and a
//     form feed in content becomes a space, so content can't forge a
//     heading or a page.
//
// Parsing hostile bytes happens in a child process (Runner), never in the
// server.
package extract

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxText is the most text one extraction keeps (note 12's limit). Text
// past it is cut at a line boundary, which is also a search-piece boundary,
// and Text.Truncated says so.
const MaxText = 2 << 20

// Text is an extraction's result.
type Text struct {
	Text      string `json:"-"`
	Pages     int    `json:"pages"` // 0 for a type without pages
	Truncated bool   `json:"truncated"`
}

// builder writes the format, and stops at MaxText.
type builder struct {
	b     strings.Builder
	full  bool
	pages int
	paged bool
}

// line adds a content line. Runs of white space become one space; a blank
// line adds nothing.
func (w *builder) line(s string) {
	s = clean(s)
	if s == "" {
		return
	}
	if s[0] == '#' || s[0] == '\\' {
		s = `\` + s
	}
	w.add(s, false)
}

// heading adds a heading of level 1–6; an empty title adds nothing.
func (w *builder) heading(level int, title string) {
	title = clean(title)
	if title == "" {
		return
	}
	w.add(strings.Repeat("#", min(max(level, 1), 6))+" "+title, true)
}

// page starts a new PDF page. The first call starts page 1.
func (w *builder) page() {
	if w.full {
		return
	}
	if w.paged {
		if w.b.Len()+1 > MaxText {
			w.full = true
			return
		}
		w.b.WriteByte('\f')
	}
	w.paged = true
	w.pages++
}

// add writes a line. A line too long for the rest of MaxText is cut at a
// rune boundary, so one huge paragraph isn't lost whole; a heading is
// never cut (it would become an empty or partial heading) and an escaped
// line keeps its escape and at least one rune.
func (w *builder) add(s string, heading bool) {
	if w.full {
		return
	}
	n := len(s)
	if w.b.Len() > 0 && !w.atPageStart() {
		n++
	}
	if w.b.Len()+n > MaxText {
		w.full = true
		if heading {
			return
		}
		room := MaxText - w.b.Len() - (n - len(s))
		for room > 0 && room < len(s) && !utf8.RuneStart(s[room]) {
			room--
		}
		if room <= 0 || s[0] == '\\' && room < 2 {
			return
		}
		s = s[:room]
	}
	if w.b.Len() > 0 && !w.atPageStart() {
		w.b.WriteByte('\n')
	}
	w.b.WriteString(s)
}

func (w *builder) atPageStart() bool {
	s := w.b.String()
	return len(s) > 0 && s[len(s)-1] == '\f'
}

func (w *builder) result() Text {
	return Text{Text: w.b.String(), Pages: w.pages, Truncated: w.full}
}

// clean makes s one line of valid UTF-8: invalid bytes become U+FFFD,
// control characters (form feeds included) and runs of white space become
// one space, and the ends are trimmed.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ' ' || r == ' ' {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// Heading is a heading found in extracted text.
type Heading struct {
	Level int    `json:"level"`
	Title string `json:"title"`
	// Offset is where the heading's line starts, in Unicode code points
	// from the start of the text; Page is its page (1-based), or 0 for
	// text without pages.
	Offset int `json:"offset"`
	Page   int `json:"page,omitempty"`
}

// Headings reads the headings of text in the format above.
func Headings(text string) []Heading {
	var out []Heading
	offset, page := 0, 0
	if strings.Contains(text, "\f") {
		page = 1
	}
	start := 0
	for i := 0; i <= len(text); i++ {
		if i < len(text) && text[i] != '\n' && text[i] != '\f' {
			continue
		}
		line := text[start:i]
		if level, title, ok := headingLine(line); ok {
			out = append(out, Heading{Level: level, Title: title, Offset: offset, Page: page})
		}
		offset += utf8.RuneCountInString(line) + 1
		if i < len(text) && text[i] == '\f' {
			page++
		}
		start = i + 1
	}
	return out
}

func headingLine(line string) (int, string, bool) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	return level, line[level+1:], true
}

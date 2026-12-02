// Package textformat reads the extracted-text format internal/extract
// writes (headings as Markdown heading lines, PDF pages separated by a form
// feed), with no process or network code, so storage can resolve citations
// against it.
package textformat

import (
	"strings"
	"unicode/utf8"
)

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

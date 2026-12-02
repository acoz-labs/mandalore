package extract

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"regexp"
	"strings"

	"golang.org/x/net/html/charset"
)

// ErrUnsupported is a media type the extractor has no text for (images,
// and anything off the allow-list).
var ErrUnsupported = errors.New("extract: no text extraction for this media type")

// kind names the extractor a media type uses, or "" for none.
func kind(mediaType string) (string, map[string]string) {
	t, params, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return "", nil
	}
	switch t {
	case "text/html", "application/xhtml+xml":
		return "html", params
	case "application/pdf":
		return "pdf", params
	case "text/markdown", "text/x-markdown":
		return "markdown", params
	case "text/plain", "application/json", "text/json", "application/xml", "text/xml":
		return "plain", params
	}
	return "", nil
}

// Supported says whether a media type has text extraction.
func Supported(mediaType string) bool {
	k, _ := kind(mediaType)
	return k != ""
}

// decodeText decodes text bytes to UTF-8: a byte-order mark wins, then a
// charset parameter, then UTF-8 (invalid bytes are replaced later).
func decodeText(data []byte, params map[string]string) string {
	switch {
	case bytes.HasPrefix(data, []byte("\xef\xbb\xbf")):
		return string(data[3:])
	case bytes.HasPrefix(data, []byte("\xfe\xff")), bytes.HasPrefix(data, []byte("\xff\xfe")):
		if enc, _ := charset.Lookup("utf-16"); enc != nil {
			if out, err := io.ReadAll(enc.NewDecoder().Reader(bytes.NewReader(data))); err == nil {
				return string(out)
			}
		}
	}
	if label := params["charset"]; label != "" {
		if enc, name := charset.Lookup(label); enc != nil && name != "utf-8" {
			if out, err := io.ReadAll(enc.NewDecoder().Reader(bytes.NewReader(data))); err == nil {
				return string(out)
			}
		}
	}
	return string(data)
}

// atxHeading is a Markdown ATX heading: up to three spaces, 1–6 '#', and
// white space before the title; closing '#'s are dropped.
var atxHeading = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)

// fence opens or closes a Markdown code block.
var fence = regexp.MustCompile("^ {0,3}(```|~~~)")

func plainText(data []byte, params map[string]string, markdown bool) Text {
	var w builder
	inFence := ""
	for _, line := range strings.Split(decodeText(data, params), "\n") {
		if markdown {
			if m := fence.FindStringSubmatch(line); m != nil {
				switch inFence {
				case "":
					inFence = m[1]
				case m[1]:
					inFence = ""
				}
			} else if inFence == "" {
				if m := atxHeading.FindStringSubmatch(line); m != nil {
					w.heading(len(m[1]), m[2])
					continue
				}
			}
		}
		w.line(line)
		if w.full {
			break
		}
	}
	return w.result()
}

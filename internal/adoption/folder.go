package adoption

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/foundlings"
)

// Folder is the folder adapter (08-adopting-foundlings.md, First
// adapters): a directory on the server, read with 2.x's folder reader and
// rules, unchanged, so a 2.x pin verifies. Markdown and plain text files
// become documents; JSON files count in the digest but aren't adopted.
// Avoid names the directories a root may not overlap: every signet's
// folder (which holds its local directory) and the state directory,
// compared as they resolve when the folder is read.
type Folder struct {
	Avoid []string
}

// folderBatch is how many items the adapter stages at a time.
const folderBatch = 500

// Read reads the configured root.
func (f Folder) Read(ctx context.Context, p Pull, emit func([]Item, int) error) (Pin, error) {
	if p.Local.Root == "" {
		return Pin{}, fmt.Errorf("%w: no root configured", ErrUnavailable)
	}
	snap, err := foundlings.ReadFolder(ctx, p.Local.Root, f.Avoid)
	if errors.Is(err, foundlings.ErrUnavailable) {
		if _, serr := os.Lstat(p.Local.Root); serr == nil {
			// The root is there, so something in it went or was swapped
			// mid-walk.
			err = fmt.Errorf("%w: %v", foundlings.ErrChanged, err)
		}
	}
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return Pin{}, ctx.Err()
	case errors.Is(err, foundlings.ErrBounds):
		return Pin{}, &LimitError{"folder bounds (2.x's: 30,000 entries, depth 64, 4 MiB a file, 10,000 files, 64 MiB)"}
	case errors.Is(err, foundlings.ErrChanged), errors.Is(err, foundlings.ErrRefused):
		return Pin{}, fmt.Errorf("%w: %v", ErrChanged, err)
	default:
		return Pin{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	names := make([]string, 0, len(snap.Documents))
	for name := range snap.Documents {
		names = append(names, name)
	}
	sort.Strings(names)
	var batch []Item
	skipped := snap.Excluded
	for _, name := range names {
		switch strings.ToLower(path.Ext(name)) {
		case ".md", ".markdown", ".txt":
		default: // JSON: in the digest, not adopted
			skipped++
			continue
		}
		if checkExternalID(name) != nil {
			skipped++ // a name 2.x read but 3.0 can't carry as an ID
			continue
		}
		text := string(snap.Documents[name])
		delete(snap.Documents, name) // one copy of each document at a time
		batch = append(batch, Item{ExternalID: name, Kind: "document", Title: documentTitle(name, text), Text: text, Locator: name})
		if len(batch) == folderBatch {
			if err := emit(batch, skipped); err != nil {
				return Pin{}, err
			}
			batch, skipped = nil, 0
		}
	}
	if len(batch) > 0 || skipped > 0 {
		if err := emit(batch, skipped); err != nil {
			return Pin{}, err
		}
	}
	return Pin{Algorithm: "sha256", Value: snap.Digest}, nil
}

// documentTitle is a document's first Markdown heading, else its file
// name, made fit for a one-line title.
func documentTitle(name, text string) string {
	if strings.HasSuffix(strings.ToLower(name), ".md") || strings.HasSuffix(strings.ToLower(name), ".markdown") {
		for _, l := range strings.SplitN(text, "\n", 200) {
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "#") {
				if t := strings.TrimSpace(strings.TrimLeft(l, "#")); t != "" {
					if t = oneLineTitle(t); t != "" {
						return t
					}
				}
			}
		}
	}
	if t := oneLineTitle(path.Base(name)); t != "" {
		return t
	}
	return "Untitled document"
}

// oneLineTitle drops characters a title refuses and cuts it to MaxTitle
// bytes on a character boundary.
func oneLineTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if unprintable(r) {
			return -1
		}
		return r
	}, s)
	for len(s) > MaxTitle {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return strings.TrimSpace(s)
}

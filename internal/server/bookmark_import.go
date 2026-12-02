package server

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/bookmarks"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// BookmarkImportResult is `mandalore chaincode import-bookmarks`' receipt.
type BookmarkImportResult struct {
	memory.BookmarkReceipt
	Skipped    map[string]int `json:"skipped"`
	Duplicates int            `json:"duplicates"`
}

// ImportBookmarks imports a bookmark export into one signet's bounty, as
// the owner on the signet's server device, through the admin CLI (12-
// chain-codes.md, One-time bookmark import). It parses the file and
// writes; it never resolves or fetches a URL. The record names the file's
// base name, never its path.
func ImportBookmarks(c Config, slug, bounty, path string, file io.Reader, now time.Time) (BookmarkImportResult, error) {
	var out BookmarkImportResult
	if err := c.Validate(); err != nil {
		return out, err
	}
	kind, id, ok := strings.Cut(bounty, ":")
	if !ok || id == "" || (kind != "project" && kind != "account" && kind != "task") {
		return out, fmt.Errorf("--bounty is KIND:ID, with KIND project, account or task")
	}
	var sc *SignetConfig
	for i := range c.Signets {
		if c.Signets[i].Slug == slug || slug == "" && len(c.Signets) == 1 {
			sc = &c.Signets[i]
		}
	}
	if sc == nil {
		return out, fmt.Errorf("name the signet with --signet: one of the configuration's slugs")
	}
	parsed, err := bookmarks.Parse(file)
	if err != nil {
		return out, err
	}
	items := make([]memory.BookmarkImport, len(parsed.Bookmarks))
	for i, b := range parsed.Bookmarks {
		items[i] = memory.BookmarkImport{URL: b.URL, Title: b.Title, Text: b.Text()}
	}
	store, err := memory.OpenDB(sc.Database, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		return out, err
	}
	device, err := store.DB().Meta(bg, "server_device_id")
	store.Close()
	if err != nil {
		return out, err
	}
	m, err := memory.OpenServiceDB(sc.Database, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: "mandalore chaincode import-bookmarks"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		return out, err
	}
	defer m.Close()
	// The base name only, cut to fit the record's summary.
	name := bookmarks.Clean(filepath.Base(path))
	if name == "" {
		name = "a bookmark file"
	}
	for len(name) > 128 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	r, err := m.Typed().ImportBookmarks(memory.Scope{Kind: kind, ID: id}, name, now.UTC().Format("2006-01-02"), items)
	if err != nil {
		return out, err
	}
	return BookmarkImportResult{BookmarkReceipt: r, Skipped: parsed.Skipped, Duplicates: parsed.Duplicates}, nil
}

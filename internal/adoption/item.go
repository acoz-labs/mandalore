// Package adoption is the sync contract of docs/design/3.0/08-adopting-
// foundlings.md: items delivered by a source, pushed or pulled, are
// validated here, staged outside signet.db, and applied to the signet's
// adopted_items mirror by upsert, delete, or full replace by generation.
package adoption

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Item is one item as a source delivers it.
type Item struct {
	ExternalID string `json:"external_id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Text       string `json:"text"`
	Topic      string `json:"topic,omitempty"`
	Author     string `json:"author,omitempty"`
	// At is the item's original time, RFC 3339, when the source knows it.
	At      string `json:"at,omitempty"`
	Locator string `json:"locator,omitempty"`
}

// Kinds an item may have: a record kind, or a document.
var Kinds = map[string]bool{"fact": true, "preference": true, "decision": true, "procedure": true, "project-state": true,
	"entity": true, "commitment": true, "research-claim": true, "document": true}

// Field bounds, in bytes.
const (
	MaxExternalID = 1024
	MaxTitle      = 256
	MaxTopic      = 256
	MaxAuthor     = 256
	MaxLocator    = 2048
)

// InvalidError is an item the contract refuses: a malformed field. The
// whole request or run that carried it is refused, naming the field.
type InvalidError struct{ Field, Reason string }

func (e *InvalidError) Error() string { return e.Field + ": " + e.Reason }

// ErrTooLarge is an item whose text is over the per-item limit: refused
// and counted, never clipped, while the rest of the run goes on.
var ErrTooLarge = errors.New("item text is over the per-item limit")

// unprintable are the characters a one-line field refuses: controls,
// line and paragraph separators, and format characters (bidirectional
// overrides, soft hyphens, zero-width joiners), which can hide or reorder
// what a reader sees.
func unprintable(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}

// line checks a one-line field: valid UTF-8, nothing unprintable, at most
// max bytes, and not empty when required.
func line(field, v string, max int, required bool) error {
	switch {
	case required && strings.TrimSpace(v) == "":
		return &InvalidError{field, "required"}
	case len(v) > max:
		return &InvalidError{field, fmt.Sprintf("over %d bytes", max)}
	case !utf8.ValidString(v):
		return &InvalidError{field, "not valid UTF-8"}
	case strings.IndexFunc(v, unprintable) >= 0:
		return &InvalidError{field, "has control, separator or format characters"}
	}
	return nil
}

// checkExternalID checks an external ID: a one-line field that, read as a
// path, stays relative and inside the source (no leading slash or
// backslash, no "." or ".." segment, no empty segment).
func checkExternalID(id string) error {
	if err := line("external_id", id, MaxExternalID, true); err != nil {
		return err
	}
	if strings.HasPrefix(id, "/") || strings.Contains(id, "\\") {
		return &InvalidError{"external_id", "must be relative, with forward slashes"}
	}
	for _, seg := range strings.Split(id, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return &InvalidError{"external_id", "has an empty, . or .. segment"}
		}
	}
	return nil
}

// Times an item may carry: the range Unix nanoseconds hold.
var (
	minAt = time.Unix(0, math.MinInt64)
	maxAt = time.Unix(0, math.MaxInt64)
)

// Validate checks an item against the contract and the per-item text
// limit, and returns it ready to store, with its ID and content hash.
func Validate(sourceID string, it Item, maxText int) (memory.AdoptedItem, error) {
	var out memory.AdoptedItem
	if err := checkExternalID(it.ExternalID); err != nil {
		return out, err
	}
	for _, f := range []struct {
		name, v  string
		max      int
		required bool
	}{
		{"title", it.Title, MaxTitle, true},
		{"topic", it.Topic, MaxTopic, false},
		{"author", it.Author, MaxAuthor, false},
		{"locator", it.Locator, MaxLocator, false},
	} {
		if err := line(f.name, f.v, f.max, f.required); err != nil {
			return out, err
		}
	}
	if !Kinds[it.Kind] {
		return out, &InvalidError{"kind", "must be a record kind or document"}
	}
	if !utf8.ValidString(it.Text) || strings.IndexByte(it.Text, 0) >= 0 {
		return out, &InvalidError{"text", "must be UTF-8 without NUL bytes"}
	}
	if len(it.Text) > maxText {
		return out, ErrTooLarge
	}
	var at *int64
	if it.At != "" {
		t, err := time.Parse(time.RFC3339Nano, it.At)
		if err != nil || t.Before(minAt) || t.After(maxAt) {
			return out, &InvalidError{"at", "must be an RFC 3339 time"}
		}
		ns := t.UnixNano()
		at = &ns
	}
	out = memory.AdoptedItem{ItemID: ItemID(sourceID, it.ExternalID), ExternalID: it.ExternalID, Kind: it.Kind, Title: it.Title,
		Body: it.Text, Topic: it.Topic, Author: it.Author, Locator: it.Locator, At: at}
	out.SHA256 = ContentSHA256(out)
	return out, nil
}

// framed hashes fields with their lengths, so no two field lists hash
// alike by moving bytes across a boundary.
func framed(fields ...string) [32]byte {
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:%s:", len(f), f)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ItemID is an adopted item's ID: stable per source and external ID, so
// every sync of an item keeps it, and a record derived from it keeps
// naming it.
func ItemID(sourceID, externalID string) string {
	sum := framed(sourceID, externalID)
	return "adp-" + hex.EncodeToString(sum[:])[:26]
}

// ContentSHA256 is the server's hash of an item's content: every field a
// reader sees, computed here, never taken from the source.
func ContentSHA256(it memory.AdoptedItem) string {
	at := ""
	if it.At != nil {
		at = fmt.Sprint(*it.At)
	}
	sum := framed(it.Kind, it.Title, it.Body, it.Topic, it.Author, at, it.Locator)
	return hex.EncodeToString(sum[:])
}

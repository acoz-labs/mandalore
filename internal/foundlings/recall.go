package foundlings

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// RecallDeadline bounds one recall's foundling work. Past it, the work is
// cancelled and the references not yet read are skipped.
const RecallDeadline = 500 * time.Millisecond

// maxCachedCanonBytes caps the verified canon snapshots a Recaller keeps
// open, counted as the snapshots' file bytes. Tests lower it.
var maxCachedCanonBytes = 256 << 20

// CanonSource is a canon reference's verified snapshot, opened for recall.
type CanonSource struct {
	Receipt CanonReceipt
	Service *memory.Service
}

// LegacyQuery is one query's legacy guard: a document qualifies when it
// holds every term and every name, case-insensitively.
type LegacyQuery struct {
	Terms, Names []string
}

// LegacyMatch is a legacy document that passed the guard, with an excerpt
// around its first match.
type LegacyMatch struct {
	FoundlingID    string           `json:"foundling_id"`
	Name           string           `json:"name"`
	RegistrationID string           `json:"registration_revision_id"`
	Pin            memory.SourcePin `json:"pin"`
	Locator        string           `json:"relative_locator"`
	Offset         int              `json:"offset"`
	ContentSHA256  string           `json:"content_sha256"`
	Text           string           `json:"text"`
	Unreviewed     bool             `json:"unreviewed"`
	Notice         string           `json:"notice"`
}

// Skip is a reference recall left out, and why: unavailable (no verified
// snapshot or no readable root), changed (its registration or content no
// longer matches), timed out or unreadable.
type Skip struct {
	FoundlingID, Name, Reason string
}

// Prepared is what one recall reads from the auto references: canon
// snapshots to rank with the primary signet, legacy matches and skips.
type Prepared struct {
	Canon   []CanonSource
	Legacy  []LegacyMatch
	Skipped []Skip
}

// Empty reports whether no auto reference was read or skipped.
func (p Prepared) Empty() bool {
	return len(p.Canon) == 0 && len(p.Legacy) == 0 && len(p.Skipped) == 0
}

// Recaller reads a signet's auto references for recall. It reads only
// published canon receipts and snapshots and the configured legacy roots:
// never a fetch, never a write. It serializes its own work, not the signet's.
type Recaller struct {
	// turn serializes Prepare calls; a caller waits for it within its own
	// deadline.
	turn     chan struct{}
	manager  *Manager
	canon    []string
	legacy   []string
	deadline time.Duration
	cache    map[string]*cachedCanon
	cached   int
	tick     uint64
	// registrations caches the signet's registration summaries while the
	// registration directories are unchanged (stamp).
	registrations map[string]memory.FoundlingSummary
	stamp         string
}

type cachedCanon struct {
	key   string
	svc   *memory.Service
	bytes int
	used  uint64
}

// NewRecaller serves the auto references among c's, reading the signet
// through view, a read-only service no other goroutine uses. auto reports a
// reference's setting.
func NewRecaller(view *memory.Service, c Config, auto func(id string) bool) *Recaller {
	r := &Recaller{turn: make(chan struct{}, 1), manager: NewConfigured(view, c), deadline: RecallDeadline, cache: map[string]*cachedCanon{}}
	for _, id := range c.Canon {
		if auto(id) {
			r.canon = append(r.canon, id)
		}
	}
	for id := range c.Legacy {
		if auto(id) {
			r.legacy = append(r.legacy, id)
		}
	}
	sort.Strings(r.legacy)
	return r
}

// Serves reports whether any reference is auto.
func (r *Recaller) Serves() bool { return r != nil && len(r.canon)+len(r.legacy) > 0 }

// Prepare opens each auto canon reference's snapshot and runs the legacy
// queries over each auto legacy reference, within RecallDeadline of ctx,
// which includes any wait for another call's turn. A call that doesn't get
// its turn in time skips every reference as timed out.
func (r *Recaller) Prepare(ctx context.Context, queries []LegacyQuery) Prepared {
	var out Prepared
	if !r.Serves() {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, r.deadline)
	defer cancel()
	select {
	case r.turn <- struct{}{}:
		defer func() { <-r.turn }()
	case <-ctx.Done():
		for _, id := range slices.Concat(r.canon, r.legacy) {
			out.Skipped = append(out.Skipped, Skip{FoundlingID: id, Name: id, Reason: "timed out"})
		}
		return out
	}
	ctx = withWalkHook(ctx, r.manager.walkHook)
	r.refreshRegistrations()
	for _, id := range r.canon {
		source, err := r.openCanon(ctx, id)
		if err != nil {
			out.Skipped = append(out.Skipped, r.skip(ctx, id, err))
			continue
		}
		out.Canon = append(out.Canon, source)
	}
	for _, id := range r.legacy {
		matches, err := r.matchLegacy(ctx, id, queries)
		if err != nil {
			out.Skipped = append(out.Skipped, r.skip(ctx, id, err))
			continue
		}
		out.Legacy = append(out.Legacy, matches...)
	}
	return out
}

// refreshRegistrations rereads the registration summaries when the
// registration files changed. Registrations are append-only files named by
// ID, one directory per foundling, so a new one adds a file name there. A
// failed read leaves lookups to the signet.
func (r *Recaller) refreshRegistrations() {
	dir := filepath.Join(r.manager.memory.Root(), "foundlings", "registrations")
	var stamp strings.Builder
	entries, err := os.ReadDir(dir)
	if err == nil {
		// Each foundling's registration files are named by their IDs, so
		// listing them sees a new one whatever the clock's resolution.
		for _, d := range append([]string{"."}, entryNames(entries)...) {
			info, e := os.Stat(filepath.Join(dir, d))
			if e != nil {
				err = e
				break
			}
			fmt.Fprintf(&stamp, "%s\x00%d\x00%d\x00", d, info.ModTime().UnixNano(), info.Size())
			if d != "." && info.IsDir() {
				files, e := os.ReadDir(filepath.Join(dir, d))
				if e != nil {
					err = e
					break
				}
				fmt.Fprintf(&stamp, "%q\x00", entryNames(files))
			}
		}
	}
	if err != nil {
		r.registrations, r.stamp, r.manager.lookup = nil, "", nil
		return
	}
	if stamp.String() == r.stamp && r.registrations != nil {
		return
	}
	summaries, err := r.manager.memory.FoundlingSummaries()
	if err != nil {
		r.registrations, r.stamp, r.manager.lookup = nil, "", nil
		return
	}
	r.registrations, r.stamp = map[string]memory.FoundlingSummary{}, stamp.String()
	for _, s := range summaries {
		r.registrations[s.FoundlingID] = s
	}
	r.manager.lookup = func(id string) (memory.FoundlingSummary, error) {
		s, ok := r.registrations[id]
		if !ok {
			return memory.FoundlingSummary{}, errors.New("foundling not registered in selected signet")
		}
		return s, nil
	}
}

func entryNames(entries []os.DirEntry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func (r *Recaller) skip(ctx context.Context, id string, err error) Skip {
	s := Skip{FoundlingID: id, Name: id, Reason: "unreadable"}
	if reg, e := r.manager.foundling(id); e == nil && reg.Name != "" {
		s.Name = reg.Name
	}
	switch {
	case ctx.Err() != nil:
		s.Reason = "timed out"
	case errors.Is(err, ErrUnavailable), errors.Is(err, os.ErrNotExist):
		s.Reason = "unavailable"
	case errors.Is(err, ErrChanged):
		s.Reason = "changed"
	}
	return s
}

// openCanon returns the reference's verified snapshot, from the cache while
// the published receipt is the one it was verified under.
func (r *Recaller) openCanon(ctx context.Context, id string) (CanonSource, error) {
	m := r.manager
	if err := ctx.Err(); err != nil {
		return CanonSource{}, err
	}
	reg, err := m.foundling(id)
	if err != nil {
		return CanonSource{}, err
	}
	if reg.Mode != "canon" || reg.State != "active" || len(reg.HeadIDs) != 1 {
		return CanonSource{}, ErrChanged
	}
	root, err := m.canonRoot(false)
	if os.IsNotExist(err) {
		return CanonSource{}, ErrUnavailable
	}
	if err != nil {
		return CanonSource{}, err
	}
	var receipt CanonReceipt
	if err = canonRead(root, referenceFile(id), &receipt); err != nil {
		return CanonSource{}, ErrUnavailable
	}
	receipt = m.aged(receipt)
	if receipt.State != "available" && receipt.State != "stale" {
		// A refresh that never verified a snapshot publishes its failure.
		return CanonSource{}, ErrUnavailable
	}
	if receipt.SourceIdentity == nil || reg.Source == nil || *receipt.SourceIdentity != *reg.Source || receipt.FoundlingID != reg.FoundlingID || receipt.RegistrationID != reg.HeadIDs[0] || receipt.SourceSignetID != reg.SourceSignetID {
		return CanonSource{}, ErrChanged
	}
	if receipt.Name == "" {
		receipt.Name = reg.Name
	}
	key := strings.Join([]string{receipt.RegistrationID, receipt.Pin.Algorithm, receipt.Pin.Value, receipt.Digest, receipt.ObservedAt, receipt.SourceSignetID}, "\x00")
	r.tick++
	if c := r.cache[id]; c != nil && c.key == key {
		c.used = r.tick
		return CanonSource{Receipt: receipt, Service: c.svc}, nil
	}
	r.drop(id)
	svc, size, err := m.openCanonSized(ctx, root, receipt)
	if err != nil {
		return CanonSource{}, err
	}
	// The snapshot is immutable and nothing writes through this service.
	svc.CacheReads()
	r.cache[id] = &cachedCanon{key: key, svc: svc, bytes: size, used: r.tick}
	r.cached += size
	r.evict(id)
	return CanonSource{Receipt: receipt, Service: svc}, nil
}

// evict drops the least recently used snapshots, never keep, until the
// cache is within maxCachedCanonBytes.
func (r *Recaller) evict(keep string) {
	for r.cached > maxCachedCanonBytes && len(r.cache) > 1 {
		oldest := ""
		for other, c := range r.cache {
			if other != keep && (oldest == "" || c.used < r.cache[oldest].used) {
				oldest = other
			}
		}
		r.drop(oldest)
	}
}

func (r *Recaller) drop(id string) {
	if c := r.cache[id]; c != nil {
		r.cached -= c.bytes
		delete(r.cache, id)
	}
}

// matchLegacy verifies the reference's root once and runs every query's
// guard over it. Documents match in locator order; each appears once.
func (r *Recaller) matchLegacy(ctx context.Context, id string, queries []LegacyQuery) ([]LegacyMatch, error) {
	s, c, err := r.manager.verified(ctx, id, "")
	if err != nil {
		return nil, err
	}
	name := id
	if reg, err := r.manager.foundling(id); err == nil && reg.Name != "" {
		name = reg.Name
	}
	var guards [][]string
	for _, q := range queries {
		if len(q.Terms) >= 2 {
			guards = append(guards, slices.Concat(q.Terms, q.Names))
		}
	}
	if len(guards) == 0 {
		return nil, nil
	}
	locators := make([]string, 0, len(s.Documents))
	for locator := range s.Documents {
		locators = append(locators, locator)
	}
	sort.Strings(locators)
	var out []LegacyMatch
	for _, locator := range locators {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data := s.Documents[locator]
		words := memory.Terms(string(data))
		for _, guard := range guards {
			first, ok := legacyGuard(words, guard)
			if !ok {
				continue
			}
			at := 0
			if where := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(first) + `\b`).FindIndex(data); where != nil {
				at = where[0]
			}
			start := max(0, at-128)
			for start > 0 && !utf8.RuneStart(data[start]) {
				start--
			}
			e, err := excerpt(s, c, locator, start, DefaultSearchExcerptBytes)
			if err != nil {
				return nil, err
			}
			out = append(out, LegacyMatch{FoundlingID: id, Name: name, RegistrationID: c.RegistrationID, Pin: c.Pin, Locator: locator, Offset: e.Offset, ContentSHA256: e.Origin.ContentSHA256, Text: MaskRecordIDs(e.Text), Unreviewed: true, Notice: referenceNotice})
			break
		}
	}
	return out, nil
}

// legacyGuard reports whether a document's words hold every one of a
// query's terms (at least two) and names, each as a whole word, its plural
// or its tense, as recall matches terms; never inside a longer word
// ("art" in "restart"). It returns the document's word for the first term.
func legacyGuard(words, guard []string) (string, bool) {
	first := ""
	for i, term := range guard {
		at := slices.IndexFunc(words, func(w string) bool { return memory.SameTerm(term, w) })
		if at < 0 {
			return "", false
		}
		if i == 0 {
			first = words[at]
		}
	}
	return first, true
}

var recordIDs = regexp.MustCompile(`record-[0-9a-f]{32}`)

// MaskRecordIDs hides record IDs in legacy text, so that no reader takes one
// for the ID of a record recall returned.
func MaskRecordIDs(text string) string { return recordIDs.ReplaceAllString(text, "record-…") }

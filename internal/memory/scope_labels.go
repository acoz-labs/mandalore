package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// ScopeLabel names a project, account or task scope: the topic a user calls a
// bounty. Labels are append-only evidence. Every unsuperseded label is a
// current head, so two clones that name the same scope before syncing, or
// rename it concurrently, leave several heads visible until a revision
// supersedes them all.
type ScopeLabel struct {
	Version      int        `json:"schema_version"`
	ID           string     `json:"id"`
	Scope        Scope      `json:"scope"`
	Name         string     `json:"name"`
	Description  string     `json:"description"`
	RecordedAt   string     `json:"recorded_at"`
	Authorship   Authorship `json:"authorship"`
	Supersedes   []string   `json:"supersedes"`
	ChangeReason string     `json:"change_reason"`
}

// LabelHead is a scope's current name and description.
type LabelHead struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

const (
	MaxScopeNameBytes        = 256
	MaxScopeDescriptionBytes = 1024
	maxLabelSupersedes       = 32
)

// ErrStaleLabels means a revision's supersedes no longer matches the scope's
// current label heads (format 2), checked before any write.
var ErrStaleLabels = fmt.Errorf("scope label heads changed; reread the scope's current labels before retrying: %w", ErrStaleHeads)

// scopesDir holds the files added in 2.2.0: labels and scoped journal entries.
// Readers before 2.2.0 never open it.
const scopesDir = "memory/scopes"

func topicScope(scope Scope) bool {
	switch scope.Kind {
	case "project", "account", "task":
		return identifier.MatchString(scope.ID)
	}
	return false
}

func scopePath(scope Scope) string {
	return filepath.Join(scopesDir, scope.Kind, scope.ID)
}

func labelPath(l ScopeLabel) string {
	return filepath.Join(scopePath(l.Scope), "labels", l.ID+".json")
}

// journalPath is an entry's canonical path: unscoped entries stay under
// memory/events, scoped ones live under their scope.
func journalPath(e JournalEntry) (string, error) {
	at, err := time.Parse(time.RFC3339Nano, e.RecordedAt)
	if err != nil {
		return "", err
	}
	month := at.UTC().Format("2006/01")
	if e.Scope == nil {
		return filepath.Join("memory/events", month, e.ID+".json"), nil
	}
	return filepath.Join(scopePath(*e.Scope), "events", month, e.ID+".json"), nil
}

// oneLine refuses control characters and the Unicode line and paragraph
// separators, which clients may render as line breaks.
func oneLine(value string) bool {
	return !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' })
}

func validateLabelGraph(items []ScopeLabel, device func(string) error) error {
	byID := map[string]ScopeLabel{}
	for _, l := range items {
		if l.Version != 1 || !identifier.MatchString(l.ID) || !topicScope(l.Scope) || !textWithin(l.Name, MaxScopeNameBytes) || !oneLine(l.Name) || !textWithin(l.Description, MaxScopeDescriptionBytes) || !textWithin(l.ChangeReason, MaxReasonBytes) || l.Supersedes == nil || len(l.Supersedes) > maxLabelSupersedes {
			return errors.New("invalid scope label")
		}
		if _, err := time.Parse(time.RFC3339Nano, l.RecordedAt); err != nil {
			return errors.New("invalid scope label time")
		}
		if err := validateAuthorship(l.Authorship, device); err != nil {
			return err
		}
		if _, exists := byID[l.ID]; exists {
			return errors.New("duplicate scope label")
		}
		byID[l.ID] = l
	}
	for _, l := range items {
		seen := map[string]bool{}
		for _, id := range l.Supersedes {
			parent, exists := byID[id]
			if !exists || seen[id] || parent.Scope != l.Scope {
				return errors.New("invalid scope label predecessor")
			}
			seen[id] = true
		}
	}
	visiting, visited := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(id string) error {
		if visiting[id] {
			return errors.New("scope label supersession cycle")
		}
		if visited[id] {
			return nil
		}
		visiting[id] = true
		for _, parent := range byID[id].Supersedes {
			if err := visit(parent); err != nil {
				return err
			}
		}
		visiting[id], visited[id] = false, true
		return nil
	}
	for id := range byID {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

// newestFirst orders by recorded time, newest first, then by ID.
func newestFirst(atI, atJ, idI, idJ string) bool {
	a, _ := time.Parse(time.RFC3339Nano, atI)
	b, _ := time.Parse(time.RFC3339Nano, atJ)
	if a.Equal(b) {
		return idI < idJ
	}
	return a.After(b)
}

// labelHeads returns each named scope's unsuperseded labels, newest first.
func labelHeads(items []ScopeLabel) map[Scope][]ScopeLabel {
	superseded := map[string]bool{}
	for _, l := range items {
		for _, id := range l.Supersedes {
			superseded[id] = true
		}
	}
	heads := map[Scope][]ScopeLabel{}
	for _, l := range items {
		if !superseded[l.ID] {
			heads[l.Scope] = append(heads[l.Scope], l)
		}
	}
	for _, h := range heads {
		sort.Slice(h, func(i, j int) bool { return newestFirst(h[i].RecordedAt, h[j].RecordedAt, h[i].ID, h[j].ID) })
	}
	return heads
}

func headsOf(labels []ScopeLabel) []LabelHead {
	out := []LabelHead{}
	for _, l := range labels {
		out = append(out, LabelHead{ID: l.ID, Name: l.Name, Description: l.Description})
	}
	return out
}

// scopeTree is everything under memory/scopes, strictly read.
type scopeTree struct {
	labels  []ScopeLabel
	journal []JournalEntry
}

// readScopeTree reads memory/scopes. Every file must be a label or a scoped
// journal entry at its canonical path; anything else refuses.
func (s *Store) readScopeTree() (scopeTree, error) {
	tree := scopeTree{labels: []ScopeLabel{}, journal: []JournalEntry{}}
	if s.db != nil {
		labels, err := s.db.labels()
		if err != nil {
			return tree, err
		}
		entries, err := s.db.journal()
		if err != nil {
			return tree, err
		}
		tree.labels = labels
		for _, e := range entries {
			if e.Scope != nil {
				tree.journal = append(tree.journal, e)
			}
		}
		return tree, nil
	}
	root := filepath.Join(s.Root, scopesDir)
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return tree, nil
	}
	if err != nil {
		return tree, err
	}
	if !info.IsDir() {
		return tree, errors.New("invalid scopes directory")
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("symlink in scope evidence")
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("nonregular scope evidence")
		}
		rel, err := filepath.Rel(s.Root, path)
		if err != nil {
			return err
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		switch {
		case len(parts) == 6 && parts[4] == "labels":
			var l ScopeLabel
			if err := readJSON(path, &l); err != nil {
				return err
			}
			if !topicScope(l.Scope) || !identifier.MatchString(l.ID) || rel != labelPath(l) {
				return errors.New("scope label ID/path mismatch")
			}
			tree.labels = append(tree.labels, l)
		case len(parts) == 8 && parts[4] == "events":
			var e JournalEntry
			if err := readJSON(path, &e); err != nil {
				return err
			}
			if e.Scope == nil || !topicScope(*e.Scope) || !identifier.MatchString(e.ID) {
				return errors.New("scoped journal ID/path mismatch")
			}
			if want, err := journalPath(e); err != nil || rel != want {
				return errors.New("scoped journal ID/path mismatch")
			}
			tree.journal = append(tree.journal, e)
		default:
			return errors.New("unexpected file under memory/scopes")
		}
		return nil
	})
	return tree, err
}

// ScopeLabels returns every validated label revision, sorted by ID.
func (s *Store) ScopeLabels() ([]ScopeLabel, error) {
	tree, err := s.topicTree()
	return tree.labels, err
}

// topicTree reads memory/scopes and validates its labels and scoped journal
// entries, without walking the unscoped journal.
func (s *Store) topicTree() (scopeTree, error) {
	if err := s.checkDirectories(); err != nil {
		return scopeTree{}, err
	}
	tree, err := s.readScopeTree()
	if err != nil {
		return scopeTree{}, err
	}
	if err := validateLabelGraph(tree.labels, s.deviceExists); err != nil {
		return scopeTree{}, err
	}
	for _, e := range tree.journal {
		if err := validateJournalEntry(e, s.deviceExists); err != nil {
			return scopeTree{}, err
		}
	}
	sort.Slice(tree.labels, func(i, j int) bool { return tree.labels[i].ID < tree.labels[j].ID })
	return tree, nil
}

// ScopeLabelWrite names a scope or revises its name and description.
type ScopeLabelWrite struct {
	Scope       Scope    `json:"scope" jsonschema:"The project, account or task scope to name. Signet-wide scope can't be named."`
	Name        string   `json:"name" jsonschema:"The topic's display name, one line."`
	Description string   `json:"description" jsonschema:"What the topic is about and what belongs in it."`
	Reason      string   `json:"reason" jsonschema:"Why it is named or renamed."`
	Supersedes  []string `json:"supersedes,omitempty" jsonschema:"To revise a name, the scope's current label IDs (label-...) from the list of scopes (bounty_list over MCP); omit only for a scope that has no name yet."`
}

// prepareLabel checks caller input against the scope's labels and builds the
// new revision. The caller holds the writer lock.
func (s *Service) prepareLabel(in ScopeLabelWrite, existing []ScopeLabel) (ScopeLabel, error) {
	var l ScopeLabel
	if !topicScope(in.Scope) {
		return l, invalidInput("scope must be a project, account or task scope with an ID matching ^[a-z][a-z0-9-]{2,127}$")
	}
	if err := checkText("name", in.Name, MaxScopeNameBytes); err != nil {
		return l, err
	}
	if !oneLine(in.Name) {
		return l, invalidInput("name must be one line, without control characters")
	}
	if err := checkText("description", in.Description, MaxScopeDescriptionBytes); err != nil {
		return l, err
	}
	if err := checkText("reason", in.Reason, MaxReasonBytes); err != nil {
		return l, err
	}
	if len(in.Supersedes) > maxLabelSupersedes {
		return l, invalidInput("supersedes has %d IDs; the limit is %d", len(in.Supersedes), maxLabelSupersedes)
	}
	all := map[string]bool{}
	for _, e := range existing {
		if e.Scope == in.Scope {
			all[e.ID] = true
		}
	}
	if len(in.Supersedes) == 0 {
		if len(all) > 0 {
			return l, invalidInput("this scope already has a name; to revise it, set supersedes to its current label IDs from the list of scopes")
		}
	} else if s.store.Signet.Version == 2 {
		heads := []string{}
		for _, h := range labelHeads(existing)[in.Scope] {
			heads = append(heads, h.ID)
		}
		given := slices.Clone(in.Supersedes)
		slices.Sort(given)
		slices.Sort(heads)
		if !slices.Equal(given, heads) {
			return l, ErrStaleLabels
		}
	} else {
		seen := map[string]bool{}
		for _, id := range in.Supersedes {
			if !all[id] || seen[id] {
				return l, invalidInput("supersedes must name distinct label IDs of this scope; read them from the list of scopes")
			}
			seen[id] = true
		}
	}
	supersedes := in.Supersedes
	if supersedes == nil {
		supersedes = []string{}
	}
	l = ScopeLabel{Version: 1, ID: NewID("label"), Scope: in.Scope, Name: in.Name, Description: in.Description, RecordedAt: s.writeTime(), Authorship: s.author, Supersedes: supersedes, ChangeReason: in.Reason}
	if err := validateLabelGraph(append(slices.Clone(existing), l), s.store.deviceExists); err != nil {
		return l, err
	}
	return l, nil
}

// publishLabel writes a prepared label. The caller holds the writer lock.
func (s *Store) publishLabel(l ScopeLabel) error {
	if s.db != nil {
		return s.db.putLabel(l)
	}
	path := filepath.Join(s.Root, labelPath(l))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return writeNewJSON(path, l)
}

// NameScope names a scope or revises its name, without idempotency.
func (s *Service) NameScope(in ScopeLabelWrite) (ScopeLabel, error) {
	var l ScopeLabel
	err := s.store.withLock(func() error {
		existing, err := s.store.ScopeLabels()
		if err != nil {
			return err
		}
		if l, err = s.prepareLabel(in, existing); err != nil {
			return err
		}
		return s.store.publishLabel(l)
	})
	return l, err
}

// CanonicalLabelPath is a label's slash-separated path in a signet.
func CanonicalLabelPath(l ScopeLabel) string { return filepath.ToSlash(labelPath(l)) }

// maxNearBounties is how many near bounties a refusal lists.
const maxNearBounties = 3

// RequireBounty refuses a project, account or task scope that no bounty
// label names (#389): a new scope starts with bounty_save. Signet-wide
// scope and scopes outside the topic pattern pass, for the write's own
// checks to settle.
func (s *Service) RequireBounty(scope Scope) error {
	return s.store.withLock(func() error { return s.store.requireBounty(scope) })
}

// RequireBounty is Service.RequireBounty inside a batch: a describe that
// named the scope earlier in the batch counts.
func (b *Batch) RequireBounty(scope Scope) error { return b.s.store.requireBounty(scope) }

// requireBounty is RequireBounty under the writer lock. Labels are never
// deleted, so a scope that passes stays named until the write commits.
func (s *Store) requireBounty(scope Scope) error {
	if !topicScope(scope) {
		return nil
	}
	if ok, err := s.hasLabel(scope); ok || err != nil {
		return err
	}
	named, err := s.named()
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("scope %s/%s has no bounty name; name it with bounty_save first, or write into an existing bounty", scope.Kind, scope.ID)
	if near := nearBounties(scope, named); len(near) > 0 {
		msg += "; nearest bounties: " + strings.Join(near, ", ")
	} else {
		msg += "; no bounty is close (bounty_list lists them)"
	}
	return inputError(msg)
}

// hasLabel reports whether any label names a scope, in the writer's
// transaction so a batch sees its own labels. bounty_labels has no index
// on scope; it grows with bounties named, not with records (#389 plan).
func (s *Store) hasLabel(scope Scope) (bool, error) {
	if s.db == nil {
		labels, err := s.ScopeLabels()
		return slices.ContainsFunc(labels, func(l ScopeLabel) bool { return l.Scope == scope }), err
	}
	tx, err := s.db.writing()
	if err != nil {
		return false, err
	}
	var ok bool
	err = tx.QueryRowContext(bg, "SELECT EXISTS (SELECT 1 FROM bounty_labels WHERE scope = ?)", scopeKey(scope)).Scan(&ok)
	return ok, err
}

// named maps each named scope to its label names, for a refusal's near
// matches.
func (s *Store) named() (map[Scope][]string, error) {
	out := map[Scope][]string{}
	if s.db == nil {
		labels, err := s.ScopeLabels()
		for _, l := range labels {
			out[l.Scope] = append(out[l.Scope], l.Name)
		}
		return out, err
	}
	tx, err := s.db.writing()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(bg, "SELECT scope, name FROM bounty_labels")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, name string
		if err := rows.Scan(&key, &name); err != nil {
			return nil, err
		}
		scope, err := parseScope(key)
		if err != nil {
			return nil, err
		}
		out[scope] = append(out[scope], name)
	}
	return out, rows.Err()
}

// nearBounties lists up to three named scopes like the refused one, by
// scope ID and label name, as kind/id: one that contains the other first,
// then by edit distance, the same kind first, then by ID. Unnamed scopes
// aren't offered: a write into one would be refused too.
func nearBounties(scope Scope, named map[Scope][]string) []string {
	type match struct {
		scope    Scope
		contains bool
		distance int
	}
	var found []match
	for candidate, names := range named {
		best := match{scope: candidate, distance: -1}
		for _, text := range append([]string{candidate.ID}, names...) {
			text = slug(text)
			if text == "" {
				continue
			}
			// Containment counts from three characters, a scope ID's least.
			contains := len(text) >= 3 && strings.Contains(scope.ID, text) || strings.Contains(text, scope.ID)
			d := editDistance(text, scope.ID)
			if !contains && d > max(2, max(len(text), len(scope.ID))/3) {
				continue
			}
			if best.distance < 0 || contains && !best.contains || contains == best.contains && d < best.distance {
				best.contains, best.distance = contains, d
			}
		}
		if best.distance >= 0 {
			found = append(found, best)
		}
	}
	slices.SortFunc(found, func(a, b match) int {
		switch {
		case a.contains != b.contains:
			if a.contains {
				return -1
			}
			return 1
		case a.distance != b.distance:
			return a.distance - b.distance
		case (a.scope.Kind == scope.Kind) != (b.scope.Kind == scope.Kind):
			if a.scope.Kind == scope.Kind {
				return -1
			}
			return 1
		}
		return strings.Compare(a.scope.Kind+"/"+a.scope.ID, b.scope.Kind+"/"+b.scope.ID)
	})
	out := []string{}
	for _, m := range found[:min(len(found), maxNearBounties)] {
		out = append(out, m.scope.Kind+"/"+m.scope.ID)
	}
	return out
}

// slug lowercases a name and turns each run of other characters into one
// hyphen, so "Atlas Launch" compares with atlas-launch.
func slug(name string) string {
	var b strings.Builder
	hyphen := false
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			hyphen = false
		} else if !hyphen && b.Len() > 0 {
			b.WriteByte('-')
			hyphen = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// editDistance is the Levenshtein distance between two strings, by bytes.
func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		prev := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cur := row[j]
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			row[j] = min(row[j]+1, row[j-1]+1, prev+cost)
			prev = cur
		}
	}
	return row[len(b)]
}

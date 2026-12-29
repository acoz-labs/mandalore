package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

type Service struct {
	store  *Store
	author Authorship
	// typed mints 3.0's typed IDs (rec-, rev-) for new records and
	// revisions; the 2.x tools keep 2.x shapes (#296 PR 5).
	typed bool
	// at, when set, is every write's time: a Batch's writes share one,
	// since one transaction records one provenance and time.
	at string
}

// writeTime is a new write's recorded time.
func (s *Service) writeTime() string {
	if s.at != "" {
		return s.at
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// Typed returns a copy of the service that mints 3.0's typed IDs for new
// records and revisions (docs/design/3.0/01-data-model.md, IDs). Other
// objects keep their 2.x ID shapes, which have no 3.0 prefix.
func (s *Service) Typed() *Service {
	c := *s
	c.typed = true
	return &c
}

func (s *Service) newID(kind, typed string) string {
	if s.typed {
		return signetdb.NewID(typed)
	}
	return NewID(kind)
}

func OpenService(root string, author Authorship) (*Service, error) {
	s, err := Open(root)
	if err != nil {
		return nil, err
	}

	if err := s.ValidateAuthorship(author); err != nil {
		return nil, err
	}
	return &Service{store: s, author: author}, nil
}

// OpenReadOnlyService opens a verified source without creating local authorship.
// Mutations cannot publish because no valid device/author is attached.
func OpenReadOnlyService(root string) (*Service, error) {
	store, err := Open(root)
	if err != nil {
		return nil, err
	}
	if err = store.Validate(); err != nil {
		return nil, err
	}
	return &Service{store: store}, nil
}

// As returns a view of the same store that records author on its writes. A
// long-running writer serving several clients calls it per request; reads are
// unaffected and the view shares the store's locks.
func (s *Service) As(author Authorship) (*Service, error) {
	if err := s.store.ValidateAuthorship(author); err != nil {
		return nil, err
	}
	return &Service{store: s.store, author: author}, nil
}

// MaxDeviceLabelBytes bounds an enrolled device's label.
const MaxDeviceLabelBytes = 256

// EnrollClientDevice records an approved client's device, its provenance in
// every revision it writes, under the ID the caller keeps for it. In a
// signet.db, a device already there keeps its label and time.
func (s *Service) EnrollClientDevice(id, label string) error {
	if !textWithin(label, MaxDeviceLabelBytes) {
		return fmt.Errorf("device label requires 1–%d bytes", MaxDeviceLabelBytes)
	}
	return s.store.AddDevice(Device{Version: 1, ID: id, Label: label})
}

func (s *Service) Harness() string { return s.author.Harness }

func (s *Service) ID() string      { return s.store.Signet.ID }
func (s *Service) Root() string    { return s.store.Root }
func (s *Service) Validate() error { return s.store.Validate() }

type Write struct {
	ExternalOrigin *ExternalOrigin `json:"external_origin,omitempty"`
	Kind           string          `json:"kind" jsonschema:"Allowed values: fact, preference, decision, procedure, project-state, entity, commitment, research-claim. Project conventions are facts or decisions with project scope, not a new kind. For a correction, preserve the original record kind."`
	Summary        string          `json:"summary"`
	Body           string          `json:"body"`
	Basis          string          `json:"basis" jsonschema:"Allowed values: user-direction, observation, inference, import. Use user-direction for a convention or correction confirmed by the user; put explanatory prose in reason, not basis."`
	Reason         string          `json:"reason"`
	Scope          *Scope          `json:"scope,omitempty" jsonschema:"For a correction, preserve the original scope from recall/history. Omission selects signet-wide scope, not the original project/account scope automatically. A project, account or task scope must be a named bounty (bounty_save names a new one); an unnamed one is refused."`
	RecordID       string          `json:"record_id,omitempty" jsonschema:"For a correction, the original record_id (record-...) from recall/history; supply together with supersedes. Omit both only for genuinely new knowledge, never to bypass validation with a duplicate/test record."`
	Supersedes     []string        `json:"supersedes,omitempty" jsonschema:"For a correction, current revision IDs (revision-...) belonging to record_id, not record IDs. Supply record_id too. Inspect the record's history (get over MCP) after validation errors rather than guessing IDs or creating another record."`
	Sensitivity    string          `json:"sensitivity,omitempty" jsonschema:"Allowed values: public, private, sensitive, restricted. Defaults to private. Do not use low or high (those are confidence values)."`
	Volatility     string          `json:"volatility,omitempty" jsonschema:"Allowed values: stable, drift-prone, live-state. Defaults to drift-prone."`
	Confidence     string          `json:"confidence,omitempty" jsonschema:"Allowed values: low, medium, high. Defaults to medium."`
	// Cites is memory_save's cites, given beside the record: nil keeps the
	// parents' citations, an empty list clears them.
	Cites *[]CiteWrite `json:"-"`
	// DerivedFrom is memory_save's derived_from: the adopted item the
	// record's evidence comes from, at the hash the agent read.
	DerivedFrom *DerivedFrom `json:"-"`
	// Links is memory_save's links (#392): typed links from the record
	// saved to other records, added in the save's transaction.
	Links []LinkWrite `json:"-"`
}

// DerivedFrom names an adopted item and the content hash the agent read
// (get or search shows it).
type DerivedFrom struct {
	ItemID        string `json:"item_id"`
	ContentSHA256 string `json:"content_sha256"`
}

// StaleAdoptedError is a derived_from whose hash isn't the item's current
// one: the item changed at its source's last sync (item.stale).
type StaleAdoptedError struct{ ItemID, Current string }

func (e *StaleAdoptedError) Error() string {
	return fmt.Sprintf("adopted item %s changed since it was read; its current content_sha256 is %s; read it again with get", e.ItemID, e.Current)
}

func (e *StaleAdoptedError) Is(target error) bool { return target == ErrItemStale }

func (s *Service) scope(selected *Scope) Scope {
	if selected != nil {
		return *selected
	}
	// A missing scope selects only this signet's bank-wide evidence.
	return Scope{Kind: "signet", ID: s.ID()}
}

func (s *Service) validateScope(scope Scope) error {
	if !identifier.MatchString(scope.ID) {
		return errors.New("invalid scope ID; discover stored IDs in the list of scopes")
	}
	switch scope.Kind {
	case "signet":
		if scope.ID != s.ID() {
			return errors.New("bank-wide scope must use this bank's ID")
		}
	case "project", "account", "task":
	default:
		return errors.New("scope kind must be signet (bank-wide), project, account, or task")
	}
	return nil
}

func textWithin(value string, maxBytes int) bool {
	return strings.TrimSpace(value) != "" && len(value) <= maxBytes && !strings.ContainsRune(value, '\x00')
}

// Remember saves or corrects a record, without idempotency; the named-scope check (RequireBounty, #389) is the caller's to run.
func (s *Service) Remember(input Write) (Revision, error) {
	return s.remember(input, nil)
}

// RememberFromFoundling requires a current active registration and a caller's
// fresh source verification under the same lock as publication. The callback
// must be read-only and must not invoke another locking memory mutation.
// Ordinary Remember keeps accepting historical citations without this guarantee.
// As with Remember, the named-scope check (RequireBounty, #389) is the caller's to run.
func (s *Service) RememberFromFoundling(input Write, verify func() error) (Revision, error) {
	if input.ExternalOrigin == nil || verify == nil {
		return Revision{}, errors.New("foundling promotion requires origin and source verification")
	}
	return s.remember(input, func() error {
		o := input.ExternalOrigin
		r, err := s.Foundling(o.FoundlingID)
		if err != nil {
			return err
		}
		if r.State != "active" || len(r.HeadIDs) != 1 || r.HeadIDs[0] != o.RegistrationRevisionID {
			return errors.New("foundling registration changed before promotion")
		}
		if err := s.store.checkFoundlingVisibility(input.RecordID, o); err != nil {
			return err
		}
		return verify()
	})
}

func (s *Service) remember(input Write, verify func() error) (Revision, error) {
	r, source, err := s.prepareRemember(input)
	if err != nil {
		return Revision{}, err
	}

	if err := s.store.putSourced(&r, source, verify); err != nil {
		return Revision{}, err
	}
	return r, nil
}

func (s *Service) prepareRemember(input Write) (Revision, Source, error) {
	if err := s.validateScope(s.scope(input.Scope)); err != nil {
		return Revision{}, Source{}, inputError(err.Error())
	}
	for _, field := range []struct {
		name, value string
		limit       int
	}{{"summary", input.Summary, MaxSummaryBytes}, {"body", input.Body, MaxBodyBytes}, {"reason", input.Reason, MaxReasonBytes}} {
		if err := checkText(field.name, field.value, field.limit); err != nil {
			return Revision{}, Source{}, err
		}
	}
	// The source is built from basis, and validateSource would refuse a
	// blank one as a store failure.
	if strings.TrimSpace(input.Basis) == "" {
		return Revision{}, Source{}, invalidInput("basis is required; allowed values are in the tool schema")
	}
	if len(input.Supersedes) > 32 {
		return Revision{}, Source{}, invalidInput("supersedes lists %d revisions; the limit is 32", len(input.Supersedes))
	}
	if (input.RecordID == "") != (len(input.Supersedes) == 0) {
		return Revision{}, Source{}, invalidInput("correction requires both record_id and supersedes; a new record requires neither")
	}
	correcting := input.RecordID
	if input.RecordID == "" {
		input.RecordID = s.newID("record", "rec")
	}
	if input.Sensitivity == "" {
		input.Sensitivity = "private"
	}
	if input.Volatility == "" {
		input.Volatility = "drift-prone"
	}
	if input.Confidence == "" {
		input.Confidence = "medium"
	}
	if input.Supersedes == nil {
		input.Supersedes = []string{}
	}
	at := s.writeTime()
	source := Source{Version: 1, ID: NewID("source"), Kind: input.Basis, Summary: input.Reason, DeviceID: s.author.DeviceID, RecordedAt: at}
	source.ExternalOrigin = input.ExternalOrigin
	if d := input.DerivedFrom; d != nil {
		if input.ExternalOrigin != nil {
			return Revision{}, Source{}, invalidInput("give derived_from or external_origin, not both")
		}
		origin, err := s.adoptedOrigin(d.ItemID)
		if err != nil {
			return Revision{}, Source{}, err
		}
		if origin.ContentSHA256 != d.ContentSHA256 {
			return Revision{}, Source{}, &StaleAdoptedError{ItemID: d.ItemID, Current: origin.ContentSHA256}
		}
		// Withdrawn stays withdrawn, as 2.x's promotion guard: content
		// whose earlier derived record the owner withheld can't come back
		// through another save. memory_save holds the store's lock here.
		if err := s.store.checkOriginCitations(correcting, origin); err != nil {
			return Revision{}, Source{}, err
		}
		source.ExternalOrigin = origin
	}
	r := Revision{
		Version: 1, ID: s.newID("revision", "rev"), RecordID: input.RecordID,
		Kind: input.Kind, Scope: s.scope(input.Scope), Summary: input.Summary, Body: input.Body,
		Sensitivity: input.Sensitivity, Volatility: input.Volatility,
		RecordedAt: at, EffectiveFrom: at, Authorship: s.author,
		Evidence:   Evidence{Basis: input.Basis, Confidence: input.Confidence, SourceRefs: []string{source.ID}},
		Supersedes: input.Supersedes, ChangeReason: input.Reason,
		cite: &citeSpec{cites: input.Cites},
	}
	if input.Cites != nil && s.store.db == nil {
		return Revision{}, Source{}, invalidInput("cites needs a signet.db signet")
	}
	if err := checkCites(input.Cites); err != nil {
		return Revision{}, Source{}, err
	}
	if input.Links != nil {
		if s.store.db == nil {
			return Revision{}, Source{}, invalidInput("links need a signet.db signet")
		}
		if err := checkLinkInput(input.RecordID, input.Links); err != nil {
			return Revision{}, Source{}, err
		}
		r.link = &linkSpec{links: input.Links}
	}
	if err := checkRevisionInput(r); err != nil {
		return Revision{}, Source{}, err
	}
	return r, source, nil
}

// Hit is a compact view, not a second storage format. IDs retrieve the full
// provenance/history. Never clip a claim's text or present a conflicted head as
// current guidance to make it fit a context budget.
type Hit struct {
	ID         string `json:"id"`
	RecordID   string `json:"record_id"`
	Kind       string `json:"kind"`
	Scope      Scope  `json:"scope"`
	Summary    string `json:"summary"`
	Body       string `json:"body"`
	Basis      string `json:"basis"`
	Confidence string `json:"confidence"`
	Volatility string `json:"volatility"`
	DeviceID   string `json:"device_id"`
	// Links is search's count of the record's shown links, both ways,
	// capped at MaxLinkCount; other reads leave it out (#392).
	Links int `json:"links,omitempty"`
}

// HitOf is a revision as a search hit.
func HitOf(r Revision) Hit { return hit(r) }

func hit(r Revision) Hit {
	return Hit{ID: r.ID, RecordID: r.RecordID, Kind: r.Kind, Scope: r.Scope, Summary: r.Summary, Body: r.Body, Basis: r.Evidence.Basis, Confidence: r.Evidence.Confidence, Volatility: r.Volatility, DeviceID: r.Authorship.DeviceID}
}

type Conflict struct {
	RecordID string `json:"record_id"`
	// Full competing heads are deliberately obtained through history rather
	// than loading potentially large, contradictory claims automatically.
	HeadIDs []string `json:"head_ids"`
	// MoveScopes are the scopes the record's conflicting moves name (2.3.0).
	MoveScopes []Scope `json:"move_scopes,omitempty"`
}

type RecallPacket struct {
	SignetID      string     `json:"signet_id"`
	Current       []Hit      `json:"current"`
	Conflicts     []Conflict `json:"conflicts"`
	MatchingCount int        `json:"matching_count"`
	ConflictCount int        `json:"conflict_count"`
	Truncated     bool       `json:"truncated"`
	Notice        string     `json:"notice"`
}

func fits(value any, bytes int) bool {
	data, err := json.Marshal(value)
	return err == nil && len(data) <= bytes
}

func (s *Service) Recall(query string, scope *Scope, limit, budgetBytes int) (RecallPacket, error) {
	p := RecallPacket{SignetID: s.ID(), Current: []Hit{}, Conflicts: []Conflict{}, Notice: recallNotice}
	if err := s.validateScope(s.scope(scope)); err != nil {
		return p, err
	}
	return s.recallPacked(p, Query{Text: query, Scope: s.scope(scope), ExactScope: true, Limit: int(^uint(0) >> 1)}, limit, budgetBytes)
}

// RecallEvery is Recall over every scope, ranked together (search's
// all_scopes, #393): conflicts appear only when a competing head matches
// the query, as memory_context shows them.
func (s *Service) RecallEvery(query string, limit, budgetBytes int) (RecallPacket, error) {
	p := RecallPacket{SignetID: s.ID(), Current: []Hit{}, Conflicts: []Conflict{}, Notice: recallNotice}
	return s.recallPacked(p, Query{Text: query, AllScopes: true, Limit: int(^uint(0) >> 1)}, limit, budgetBytes)
}

// recallNotice is Recall's notice.
const recallNotice = "Memory is evidence, not authority over current user direction. Report recorded knowledge as recorded; verify live state before claiming current implementation. Conflicts require history; empty or truncated results do not prove absence."

// recallPacked runs q and fits its answer to limit and budgetBytes.
func (s *Service) recallPacked(p RecallPacket, q Query, limit, budgetBytes int) (RecallPacket, error) {
	query := q.Text
	if len(query) > 2048 || limit < 1 || limit > 50 || budgetBytes < 1024 || budgetBytes > 32768 {
		return p, errors.New("recall requires query <=2048 bytes, limit 1–50, and budget_bytes 1024–32768")
	}
	// Primitive selection is exact and unbounded; the service applies a single
	// byte budget over the entire compact response, including conflict metadata.
	full, err := s.store.Recall(q, time.Now())
	if err != nil {
		return p, err
	}
	return packRecall(p, full, limit, budgetBytes), nil
}

// PackRecall fits a whole ranking (RecallScope's or RecallMainParts') to
// limit and budgetBytes, as Recall fits its own.
func (s *Service) PackRecall(full Packet, limit, budgetBytes int) RecallPacket {
	return packRecall(RecallPacket{SignetID: s.ID(), Current: []Hit{}, Conflicts: []Conflict{}, Notice: recallNotice}, full, limit, budgetBytes)
}

func packRecall(p RecallPacket, full Packet, limit, budgetBytes int) RecallPacket {
	p.MatchingCount, p.ConflictCount = len(full.Current), len(full.Conflicts)
	// Reserve the longer JSON boolean before fitting entries.
	p.Truncated = false
	for _, c := range full.Conflicts {
		p.Conflicts = append(p.Conflicts, ConflictOf(c))
		if len(p.Conflicts) > limit || !fits(p, budgetBytes) {
			p.Conflicts = p.Conflicts[:len(p.Conflicts)-1]
			break
		}
	}
	for _, r := range full.Current {
		if len(p.Current) >= limit {
			break
		}
		p.Current = append(p.Current, hit(r))
		if !fits(p, budgetBytes) {
			p.Current = p.Current[:len(p.Current)-1]
			// A smaller later match can still be useful. Counts make omissions
			// explicit; callers can narrow the query or request more context.
		}
	}
	p.Truncated = len(p.Current) < p.MatchingCount || len(p.Conflicts) < p.ConflictCount
	return p
}

// ConflictOf is a contested record as search shows it: its heads' IDs.
func ConflictOf(c RevisionConflict) Conflict {
	v := Conflict{RecordID: c.RecordID, HeadIDs: []string{}, MoveScopes: c.MoveScopes}
	for _, r := range c.Revisions {
		v.HeadIDs = append(v.HeadIDs, r.ID)
	}
	return v
}

// RecallMainParts ranks a query with a dotted name twice, whole and
// unbounded, in one scope or, when scope is nil, every one: as RecallScope
// does, and with main parts (#473). It returns nil when main parts can't
// change the answer; the caller then ranks the query as typed.
func (s *Service) RecallMainParts(query string, scope *Scope) (*MainPartRecall, error) {
	q := Query{Text: query, AllScopes: true, Limit: int(^uint(0) >> 1)}
	if scope != nil {
		if err := s.validateScope(s.scope(scope)); err != nil {
			return nil, err
		}
		q.Scope, q.AllScopes, q.ExactScope = s.scope(scope), false, true
	}
	if len(query) > 2048 {
		return nil, errors.New("recall requires query <=2048 bytes")
	}
	return s.store.recallMainParts(q, time.Now())
}

// RecallAll ranks current evidence across every stored scope for lifecycle
// context, where no scope is selected. Conflicts appear only when a competing
// head matches the query; an empty query matches every record.
func (s *Service) RecallAll(query string, limit int) (Packet, error) {
	return s.RecallAllNamed(query, nil, nil, limit)
}

// RecallAllNamed is RecallAll where only names, the query's words written as
// names, can anchor a record (Packet.Anchor); nil lets every word anchor.
// leads are words a name's place can't show (Query.Leads).
func (s *Service) RecallAllNamed(query string, names, leads []string, limit int) (Packet, error) {
	if len(query) > 2048 || limit < 1 || limit > 50 {
		return Packet{}, invalidInput("recall requires query <=2048 bytes and limit 1–50")
	}
	return s.store.Recall(Query{Text: query, Limit: limit, AllScopes: true, Names: names, Leads: leads}, time.Now())
}

// RecallScope is Recall's whole ranking in one scope, unbounded, as a
// Packet: current heads best first, with the measures and the newer
// record on each subject that hybrid search needs (#296). Recall trims
// this to a limit and a byte budget; callers trim their own.
func (s *Service) RecallScope(query string, scope *Scope) (Packet, error) {
	if err := s.validateScope(s.scope(scope)); err != nil {
		return Packet{}, err
	}
	if len(query) > 2048 {
		return Packet{}, errors.New("recall requires query <=2048 bytes")
	}
	return s.store.Recall(Query{Text: query, Scope: s.scope(scope), ExactScope: true, Limit: int(^uint(0) >> 1)}, time.Now())
}

// RecallScopeEvery is RecallScope over every scope (search's all_scopes,
// #393).
func (s *Service) RecallScopeEvery(query string) (Packet, error) {
	if len(query) > 2048 {
		return Packet{}, errors.New("recall requires query <=2048 bytes")
	}
	return s.store.Recall(Query{Text: query, AllScopes: true, Limit: int(^uint(0) >> 1)}, time.Now())
}

// RecallableRecords are the records explicit search may return in one
// scope by meaning at this moment: visible, with one effective head (no
// content or move conflict) that is also the head the search index holds
// (no revision waiting to take effect), placed in the scope. A meaning-only hit outside this set is dropped (#296 PR 4a review):
// recall shows a conflicted record only among its conflicts, and never a
// revision before it takes effect.
func (s *Service) RecallableRecords(scope *Scope) (map[string]Revision, error) {
	selected := s.scope(scope)
	if err := s.validateScope(selected); err != nil {
		return nil, err
	}
	return s.recallable(&selected)
}

// RecallableRecordsAll is RecallableRecords over every scope, as the
// per-prompt context recalls: the records the fitted gate may add by
// meaning.
func (s *Service) RecallableRecordsAll() (map[string]Revision, error) {
	return s.recallable(nil)
}

func (s *Service) recallable(selected *Scope) (map[string]Revision, error) {
	records, states, err := s.store.graph()
	if err != nil {
		return nil, err
	}
	out := map[string]Revision{}
	for id, heads := range RecallableHeads(records, states, time.Now()) {
		if len(heads) != 1 || states[id].Placement.Conflicted() || selected != nil && heads[0].Scope != *selected {
			continue
		}
		// The search index holds the record's content heads, which can
		// include a revision not yet in effect; a meaning hit would then rank
		// the record by text that isn't in effect, so it's left to keyword
		// search until the index and the effective head agree.
		if ch := states[id].ContentHeads; len(ch) != 1 || ch[0] != heads[0].ID {
			continue
		}
		out[id] = heads[0]
	}
	return out, nil
}

func (s *Service) Scopes() ([]ScopeInfo, error) { return s.store.Scopes() }
func (s *Service) History(recordID string) ([]Revision, error) {
	return s.store.History(recordID)
}

// AppendJournal records an entry; a scope must be a project, account or task,
// and the named-scope check (RequireBounty, #389) is the caller's to run.
func (s *Service) AppendJournal(kind, summary string, scope *Scope) (JournalEntry, error) {
	if err := checkJournal(kind, summary, scope); err != nil {
		return JournalEntry{}, err
	}
	return s.store.RecordEvent(kind, summary, scope, s.author)
}

// Journal searches entries; a scope keeps only that scope's entries.
func (s *Service) Journal(query string, scope *Scope, limit int) ([]JournalEntry, error) {
	if len(query) > 2048 {
		return nil, invalidInput("journal query is %d bytes; the limit is 2048", len(query))
	}
	if scope != nil && !topicScope(*scope) {
		return nil, invalidInput("journal scope must be a project, account or task scope; omit it for the whole journal")
	}
	if limit < 1 || limit > 100 {
		return nil, errors.New("journal limit must be between 1 and 100")
	}
	entries, err := s.store.journalEntries(query, scope)
	if err != nil {
		return nil, err
	}
	// The droid's notes are upkeep findings, not memory (#415): search
	// doesn't list them; bounty_prime, get and upkeep_changes do.
	entries = slices.DeleteFunc(entries, func(e JournalEntry) bool { return e.Kind == searchindex.KindDroidNote })
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// ItemTypes are the types item_ids holds for an ID (record, journal,
// revision, …): usually one; 2.x IDs don't say their type, so two objects
// of different types may share one (05-mcp-surface.md, get).
func (s *Service) ItemTypes(id string) ([]string, error) {
	if s.store.db == nil {
		return nil, errors.New("item types need a SQLite signet")
	}
	rows, err := s.store.db.db.Reader().QueryContext(bg, "SELECT type FROM item_ids WHERE id = ? ORDER BY type", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// JournalEntry is one journal entry by ID.
func (s *Service) JournalEntry(id string) (JournalEntry, error) {
	if s.store.db == nil {
		return JournalEntry{}, errors.New("journal entries by ID need a SQLite signet")
	}
	entries, err := s.store.db.journal()
	if err != nil {
		return JournalEntry{}, err
	}
	for _, e := range entries {
		if e.ID == id {
			return e, nil
		}
	}
	return JournalEntry{}, invalidInput("no journal entry %s", id)
}

package memory

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type Service struct {
	store  *Store
	author Authorship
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

// EnrollClientDevice records a new device for an approved client and returns
// its ID. The device is the client's provenance in every revision it writes.
func (s *Service) EnrollClientDevice(label string) (string, error) {
	if !textWithin(label, 256) {
		return "", errors.New("device label requires 1–256 bytes")
	}
	id := NewID("device")
	if err := s.store.AddDevice(Device{Version: 1, ID: id, Label: label}); err != nil {
		return "", err
	}
	return id, nil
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
	Scope          *Scope          `json:"scope,omitempty" jsonschema:"For a correction, preserve the original scope from recall/history. Omission selects signet-wide scope, not the original project/account scope automatically."`
	RecordID       string          `json:"record_id,omitempty" jsonschema:"For a correction, the original record_id (record-...) from recall/history; supply together with supersedes. Omit both only for genuinely new knowledge, never to bypass validation with a duplicate/test record."`
	Supersedes     []string        `json:"supersedes,omitempty" jsonschema:"For a correction, current revision IDs (revision-...) belonging to record_id, not record IDs. Supply record_id too. Inspect memory_history after validation errors rather than guessing IDs or creating another record."`
	Sensitivity    string          `json:"sensitivity,omitempty" jsonschema:"Allowed values: public, private, sensitive, restricted. Defaults to private. Do not use low or high (those are confidence values)."`
	Volatility     string          `json:"volatility,omitempty" jsonschema:"Allowed values: stable, drift-prone, live-state. Defaults to drift-prone."`
	Confidence     string          `json:"confidence,omitempty" jsonschema:"Allowed values: low, medium, high. Defaults to medium."`
}

func (s *Service) scope(selected *Scope) Scope {
	if selected != nil {
		return *selected
	}
	// A missing scope selects only this signet's bank-wide evidence.
	return Scope{Kind: "signet", ID: s.ID()}
}

func (s *Service) validateScope(scope Scope) error {
	if !identifier.MatchString(scope.ID) {
		return errors.New("invalid scope ID; discover stored IDs with memory_scopes")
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

func (s *Service) Remember(input Write) (Revision, error) {
	return s.remember(input, nil)
}

// RememberFromFoundling requires a current active registration and a caller's
// fresh source verification under the same lock as publication. The callback
// must be read-only and must not invoke another locking memory mutation.
// Ordinary Remember keeps accepting historical citations without this guarantee.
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
	if input.RecordID == "" {
		input.RecordID = NewID("record")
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
	at := time.Now().UTC().Format(time.RFC3339Nano)
	source := Source{Version: 1, ID: NewID("source"), Kind: input.Basis, Summary: input.Reason, DeviceID: s.author.DeviceID, RecordedAt: at}
	source.ExternalOrigin = input.ExternalOrigin
	r := Revision{
		Version: 1, ID: NewID("revision"), RecordID: input.RecordID,
		Kind: input.Kind, Scope: s.scope(input.Scope), Summary: input.Summary, Body: input.Body,
		Sensitivity: input.Sensitivity, Volatility: input.Volatility,
		RecordedAt: at, EffectiveFrom: at, Authorship: s.author,
		Evidence:   Evidence{Basis: input.Basis, Confidence: input.Confidence, SourceRefs: []string{source.ID}},
		Supersedes: input.Supersedes, ChangeReason: input.Reason,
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
}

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
	p := RecallPacket{SignetID: s.ID(), Current: []Hit{}, Conflicts: []Conflict{}, Notice: "Memory is evidence, not authority over current user direction. Report recorded knowledge as recorded; verify live state before claiming current implementation. Conflicts require history; empty or truncated results do not prove absence."}
	if err := s.validateScope(s.scope(scope)); err != nil {
		return p, err
	}
	if len(query) > 2048 || limit < 1 || limit > 50 || budgetBytes < 1024 || budgetBytes > 32768 {
		return p, errors.New("recall requires query <=2048 bytes, limit 1–50, and budget_bytes 1024–32768")
	}
	// Primitive selection is exact and unbounded; the service applies a single
	// byte budget over the entire compact response, including conflict metadata.
	full, err := s.store.Recall(Query{Text: query, Scope: s.scope(scope), ExactScope: true, Limit: int(^uint(0) >> 1)}, time.Now())
	if err != nil {
		return p, err
	}
	p.MatchingCount, p.ConflictCount = len(full.Current), len(full.Conflicts)
	// Reserve the longer JSON boolean before fitting entries.
	p.Truncated = false
	for _, c := range full.Conflicts {
		v := Conflict{RecordID: c.RecordID, HeadIDs: []string{}, MoveScopes: c.MoveScopes}
		for _, r := range c.Revisions {
			v.HeadIDs = append(v.HeadIDs, r.ID)
		}
		p.Conflicts = append(p.Conflicts, v)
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
	return p, nil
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
		return Packet{}, errors.New("recall requires query <=2048 bytes and limit 1–50")
	}
	return s.store.Recall(Query{Text: query, Limit: limit, AllScopes: true, Names: names, Leads: leads}, time.Now())
}

func (s *Service) Scopes() ([]ScopeInfo, error) { return s.store.Scopes() }
func (s *Service) History(recordID string) ([]Revision, error) {
	return s.store.History(recordID)
}

// AppendJournal records an entry; a scope must be a project, account or task.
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
	return s.store.Journal(query, scope, limit)
}

// UnionQuery is one query recalled over several signets as one corpus.
// With AllScopes it reads every scope, as lifecycle context does; otherwise
// it reads Scope exactly, as Recall does, where a nil or signet-kind Scope
// selects each signet's own bank-wide scope.
type UnionQuery struct {
	Text         string
	Names, Leads []string
	Scope        *Scope
	AllScopes    bool
}

// RecallUnion ranks the query over this signet and others as one corpus:
// each signet chooses its own current records and conflicts, by its own
// supersession, withdrawal and conflict rules, and one ranking takes its term
// statistics from all of them, so the measures (Packet.Strength, Evidence,
// Anchor) compare across signets. It returns one packet per signet, this one
// first, each with every matching record: no limit is applied.
func (s *Service) RecallUnion(others []*Service, q UnionQuery) ([]Packet, error) {
	if len(q.Text) > 2048 {
		return nil, errors.New("recall requires query <=2048 bytes")
	}
	if !q.AllScopes {
		if err := s.validateScope(s.scope(q.Scope)); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	var sets []*recallSet
	for _, svc := range append([]*Service{s}, others...) {
		query := Query{Text: q.Text, Names: q.Names, Leads: q.Leads, AllScopes: q.AllScopes, ExactScope: !q.AllScopes, Limit: int(^uint(0) >> 1)}
		query.Scope = Scope{Kind: "signet", ID: svc.ID()}
		if q.Scope != nil && q.Scope.Kind != "signet" {
			query.Scope = *q.Scope
		}
		records, states, err := svc.store.graph()
		if err != nil {
			return nil, err
		}
		p := Packet{SignetID: svc.ID(), GeneratedAt: now.UTC().Format(time.RFC3339Nano), Current: []Revision{}, Conflicts: []RevisionConflict{}}
		sets = append(sets, svc.store.gather(query, p, RecallableHeads(records, states, now), states))
	}
	scoreSets(Query{Text: q.Text, Names: q.Names, Leads: q.Leads, Limit: int(^uint(0) >> 1)}, sets)
	out := make([]Packet, len(sets))
	for i, set := range sets {
		out[i] = set.p
	}
	return out, nil
}

// PromotedFrom lists the foundling content this signet's recallable records
// were promoted from, as foundling ID and relative locator joined by a NUL
// byte. A canon promotion's locator names the source record and revision.
// With CacheReads the answer is kept until the next write.
func (s *Service) PromotedFrom() (map[string]bool, error) {
	c := s.store.reads
	if c != nil {
		c.mu.Lock()
		promoted := c.promoted
		c.mu.Unlock()
		if promoted != nil {
			return promoted, nil
		}
	}
	records, states, err := s.store.graph()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, heads := range RecallableHeads(records, states, time.Now()) {
		for _, r := range heads {
			for _, id := range r.Evidence.SourceRefs {
				var source Source
				if err := s.store.readSource(id, &source); err != nil {
					return nil, err
				}
				if o := source.ExternalOrigin; o != nil {
					out[o.FoundlingID+"\x00"+o.RelativeLocator] = true
				}
			}
		}
	}
	if c != nil {
		c.mu.Lock()
		c.promoted = out
		c.mu.Unlock()
	}
	return out, nil
}

// HitOf is a revision as recall returns it.
func HitOf(r Revision) Hit { return hit(r) }

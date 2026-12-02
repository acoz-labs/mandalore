// Package droid is the upkeep job contract (docs/design/3.0/11-droid.md):
// jobs queued in signet.db for an agent the owner marks as the droid, the
// checks its reports pass before anything is applied, and the proposals
// that wait for the user. No model runs here; the droid is any harness.
package droid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Job types. Build 2 has tidy; bounty-upkeep, organisation-audit and
// probe-questions follow (#296 PR 8), findability with builds 3 and 4.
const TypeTidy = "tidy"

// Lease is how long a claimed job is the droid's; MaxLeases is how many
// leases a job gets without a report before it fails.
const (
	Lease     = 20 * time.Minute
	MaxLeases = 3
)

// Action kinds a report may hold.
const (
	KindRevise   = "revise"
	KindWithdraw = "withdraw"
	KindPropose  = "propose"
)

// allowed lists, per job type, the action kinds a report may hold. A
// withdrawal is allowed only as a proposal: it is converted, never
// applied.
var allowed = map[string][]string{
	TypeTidy: {KindRevise, KindWithdraw, KindPropose},
}

// Types are the job types this build runs.
func Types() []string { return []string{TypeTidy} }

// Allowed is the action kinds a job type's report may hold.
func Allowed(jobType string) []string { return append([]string{}, allowed[jobType]...) }

// Limits bound what one job, one bounty in a day and one signet may hold
// (11-droid.md, limits). The operator sets them within Max.
type Limits struct {
	Revisions     int `json:"revisions"`
	Proposals     int `json:"proposals"`
	BountyDaily   int `json:"bounty_daily"`
	OpenProposals int `json:"open_proposals"`
}

var (
	// DefaultLimits are the design's.
	DefaultLimits = Limits{Revisions: 10, Proposals: 10, BountyDaily: 20, OpenProposals: 50}
	// MaxLimits are the hard maximums the configuration may not exceed.
	MaxLimits = Limits{Revisions: 50, Proposals: 50, BountyDaily: 100, OpenProposals: 200}
)

// Validate checks limits are each within 1 and the maximum.
func (l Limits) Validate() error {
	for _, c := range []struct {
		name     string
		got, max int
	}{{"revisions", l.Revisions, MaxLimits.Revisions}, {"proposals", l.Proposals, MaxLimits.Proposals},
		{"bounty_daily", l.BountyDaily, MaxLimits.BountyDaily}, {"open_proposals", l.OpenProposals, MaxLimits.OpenProposals}} {
		if c.got < 1 || c.got > c.max {
			return fmt.Errorf("droid limit %s must be 1–%d", c.name, c.max)
		}
	}
	return nil
}

// Job is one queued unit of upkeep.
type Job struct {
	ID         string          `json:"job_id"`
	Type       string          `json:"type"`
	Scope      string          `json:"scope"`
	Inputs     json.RawMessage `json:"inputs"`
	State      string          `json:"-"`
	LeaseUntil time.Time       `json:"lease_until"`
	Allowed    []string        `json:"allowed"`
	Limits     struct {
		Revisions int `json:"revisions"`
		Proposals int `json:"proposals"`
	} `json:"limits"`
}

// Action is one action of a report, or the exact action a proposal holds.
type Action struct {
	Kind     string `json:"kind"`
	RecordID string `json:"record_id,omitempty"`
	// ContentHeads are the record's current revision IDs the action was
	// decided on; VisibilityHeads, for a withdrawal, its visibility heads.
	ContentHeads    []string `json:"expected_content_heads,omitempty"`
	VisibilityHeads []string `json:"expected_visibility_heads,omitempty"`
	// MoveHeads are the record's move IDs; a proposal stores them, and its
	// visibility heads, whatever its kind, so it lapses when the user
	// withdraws or moves the record.
	MoveHeads []string `json:"expected_move_heads,omitempty"`
	// Summary and Body are a revision's new text.
	Summary string `json:"summary,omitempty"`
	Body    string `json:"body,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Proposal and Rationale make a propose action: the action proposed
	// (revise or withdraw) and why.
	Proposal  *Proposed `json:"proposal,omitempty"`
	Rationale string    `json:"rationale,omitempty"`
}

// Proposed is the action a propose action proposes: an Action without a
// proposal of its own.
type Proposed struct {
	Kind            string   `json:"kind"`
	RecordID        string   `json:"record_id"`
	ContentHeads    []string `json:"expected_content_heads"`
	VisibilityHeads []string `json:"expected_visibility_heads,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	Body            string   `json:"body,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}

func (p Proposed) action() Action {
	return Action{Kind: p.Kind, RecordID: p.RecordID, ContentHeads: p.ContentHeads, VisibilityHeads: p.VisibilityHeads, Summary: p.Summary, Body: p.Body, Reason: p.Reason}
}

// Errors a claim, report or decision can return.
var (
	ErrNotLeased  = errors.New("the job isn't leased to this droid, or its lease ended")
	ErrNotAllowed = errors.New("an action kind isn't allowed for this job type")
	ErrOverLimit  = errors.New("the report is over a limit")
	ErrInvalid    = errors.New("the report is invalid")
	ErrNoProposal = errors.New("no such proposal")
	ErrDecided    = errors.New("the proposal was already decided the other way")
	ErrNoJob      = errors.New("no such job")
)

func nanos(t time.Time) int64 { return t.UnixNano() }

// Enqueue queues a job unless one of the same type and scope is queued or
// leased. It reports whether it queued one.
func Enqueue(m *memory.Service, jobType, scope string, inputs any, now time.Time) (bool, error) {
	raw, err := json.Marshal(inputs)
	if err != nil {
		return false, err
	}
	queued := false
	err = m.Batch(func(b *memory.Batch) error {
		var n int
		if err := b.QueryRow("SELECT count(*) FROM droid_jobs WHERE type = ? AND scope IS ? AND state IN ('queued','leased')", jobType, nullable(scope)).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		_, err := b.Exec("INSERT INTO droid_jobs (job_id, type, scope, inputs, state, lease_count, created_at) VALUES (?, ?, ?, ?, 'queued', 0, ?)",
			memory.NewID("job"), jobType, nullable(scope), string(raw), nanos(now))
		queued = err == nil
		return err
	})
	return queued, err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// expire returns each lapsed lease's job to the queue, or fails it after
// its third lease. The caller holds the batch.
func expire(b *memory.Batch, now time.Time) error {
	_, err := b.Exec(`UPDATE droid_jobs SET state = CASE WHEN lease_count >= ? THEN 'failed' ELSE 'queued' END,
		finished_at = CASE WHEN lease_count >= ? THEN ? ELSE NULL END, outcome = CASE WHEN lease_count >= ? THEN '{"failed":"not reported in three leases"}' ELSE outcome END,
		leased_by = NULL, lease_until = NULL WHERE state = 'leased' AND lease_until <= ?`, MaxLeases, MaxLeases, nanos(now), MaxLeases, nanos(now))
	return err
}

// Expire runs expire on its own, for upkeep: only when a lease has lapsed,
// so an idle queue takes no write lock.
func Expire(m *memory.Service, now time.Time) error {
	store, err := m.Store()
	if err != nil {
		return err
	}
	var lapsed int
	if err := store.DB().Reader().QueryRow("SELECT count(*) FROM droid_jobs WHERE state = 'leased' AND lease_until <= ?", nanos(now)).Scan(&lapsed); err != nil || lapsed == 0 {
		return err
	}
	return m.Batch(func(b *memory.Batch) error { return expire(b, now) })
}

// Claim leases the oldest queued job of the given types to droid (its
// installation key) for Lease. A droid that already holds a job gets that
// job back with its lease unchanged; with nothing queued it gets nil.
func Claim(m *memory.Service, droid string, types []string, limits Limits, now time.Time) (*Job, error) {
	var job *Job
	err := m.Batch(func(b *memory.Batch) error {
		if err := expire(b, now); err != nil {
			return err
		}
		held, err := load(b, "leased_by = ? AND state = 'leased'", droid)
		if err != nil || held != nil {
			job = held
			return err
		}
		for _, t := range types {
			if _, ok := allowed[t]; !ok {
				return fmt.Errorf("%w: unknown job type %q", ErrInvalid, t)
			}
		}
		raw, _ := json.Marshal(types)
		next, err := load(b, "state = 'queued' AND type IN (SELECT value FROM json_each(?)) ORDER BY created_at, job_id", string(raw))
		if err != nil || next == nil {
			return err
		}
		until := now.Add(Lease)
		if _, err := b.Exec("UPDATE droid_jobs SET state = 'leased', leased_by = ?, lease_count = lease_count + 1, lease_until = ? WHERE job_id = ?", droid, nanos(until), next.ID); err != nil {
			return err
		}
		next.State, next.LeaseUntil = "leased", until
		job = next
		return nil
	})
	if job != nil {
		job.Allowed = Allowed(job.Type)
		job.Limits.Revisions, job.Limits.Proposals = limits.Revisions, limits.Proposals
	}
	return job, err
}

// load reads the first job matching where, or nil.
func load(b *memory.Batch, where string, args ...any) (*Job, error) {
	var j Job
	var scope sql.NullString
	var inputs string
	var until sql.NullInt64
	err := b.QueryRow("SELECT job_id, type, scope, inputs, state, lease_until FROM droid_jobs WHERE "+where+" LIMIT 1", args...).
		Scan(&j.ID, &j.Type, &scope, &inputs, &j.State, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.Scope, j.Inputs = scope.String, json.RawMessage(inputs)
	if until.Valid {
		j.LeaseUntil = time.Unix(0, until.Int64)
	}
	return &j, nil
}

// Outcome is what a report did.
type Outcome struct {
	JobID     string   `json:"job_id"`
	Applied   []string `json:"applied"`
	Proposals []string `json:"proposals"`
	// Converted counts actions only a proposal may make, made proposals.
	Converted int `json:"converted"`
	// Stale counts actions whose heads changed, or whose record isn't one
	// of the job's bounty's current records; dropped.
	Stale int `json:"stale"`
	// Repeated counts proposals the user already declined on the same
	// heads; dropped.
	Repeated int `json:"repeated"`
	// OverOpen counts proposals over the signet's open-proposal limit;
	// dropped.
	OverOpen int `json:"over_open_limit"`
}

// target is a record's current state, as the checks need it.
type target struct {
	head              memory.Revision
	visibility, moves []string
}

// targets reads the current single head of each record the actions name,
// among the job's bounty's records recall could show: anything else is
// stale for this job.
func targets(m *memory.Service, scope string, actions []Action) (map[string]target, error) {
	kind, id, ok := strings.Cut(scope, ":")
	if !ok {
		return nil, fmt.Errorf("%w: a job without a bounty", ErrInvalid)
	}
	all, err := m.RecallableRecords(&memory.Scope{Kind: kind, ID: id})
	if err != nil {
		return nil, err
	}
	out := map[string]target{}
	for _, a := range actions {
		id := a.RecordID
		if a.Proposal != nil {
			id = a.Proposal.RecordID
		}
		r, ok := all[id]
		if !ok || memory.ScopeKey(r.Scope) != scope {
			continue
		}
		h, err := m.VisibilityHistory(id, 0, 1)
		if err != nil {
			return nil, err
		}
		page, err := m.HistoryPage(id, 0, 1)
		if err != nil {
			return nil, err
		}
		out[id] = target{head: r, visibility: h.State.VisibilityHeads, moves: page.MoveHeads}
	}
	return out, nil
}

// fixable lists, per job type, the record kinds its revisions may be
// applied to: tidy revises an older fact or project-state record to say
// which newer record replaces it (11-droid.md, first jobs).
var fixable = map[string][]string{
	TypeTidy: {"fact", "project-state"},
}

// protected reports whether a change to r may only be proposed: the user's
// own decisions, preferences and directions (11-droid.md).
func protected(r memory.Revision) bool {
	return r.Kind == "decision" || r.Kind == "preference" || r.Evidence.Basis == "user-direction"
}

// current reports whether the action's heads are the target's.
func current(a Action, t target) bool {
	if !slices.Equal(sorted(a.ContentHeads), []string{t.head.ID}) {
		return false
	}
	return a.Kind != KindWithdraw || slices.Equal(sorted(a.VisibilityHeads), sorted(t.visibility))
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	slices.Sort(out)
	return out
}

// Report checks a droid's report against the job's contract as a whole and
// applies it in one transaction. m writes as the droid, with the job's ID
// in its authorship. Nothing is applied when the report is refused:
// another droid's or a lapsed job, a kind the job type doesn't allow, an
// action naming a record twice, or more revisions or proposals than the
// job's limits, or more fixes than the bounty's day allows.
func Report(m *memory.Service, droid, jobID string, actions []Action, limits Limits, now time.Time) (Outcome, error) {
	out := Outcome{JobID: jobID, Applied: []string{}, Proposals: []string{}}
	var job *Job
	err := m.Batch(func(b *memory.Batch) error {
		var err error
		job, err = load(b, "job_id = ?", jobID)
		if err != nil {
			return err
		}
		if job == nil {
			return ErrNoJob
		}
		var leasedBy sql.NullString
		if err := b.QueryRow("SELECT leased_by FROM droid_jobs WHERE job_id = ?", jobID).Scan(&leasedBy); err != nil {
			return err
		}
		if job.State != "leased" || leasedBy.String != droid || !now.Before(job.LeaseUntil) {
			return ErrNotLeased
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, a := range actions {
		if !slices.Contains(allowed[job.Type], a.Kind) {
			return out, fmt.Errorf("%w: %q in a %s job", ErrNotAllowed, a.Kind, job.Type)
		}
		inner := a
		if a.Kind == KindPropose {
			if a.Proposal == nil || (a.Proposal.Kind != KindRevise && a.Proposal.Kind != KindWithdraw) || strings.TrimSpace(a.Rationale) == "" {
				return out, fmt.Errorf("%w: a proposal needs a revise or withdraw action and a rationale", ErrInvalid)
			}
			inner = a.Proposal.action()
		}
		if inner.RecordID == "" || len(inner.ContentHeads) == 0 || strings.TrimSpace(inner.Reason) == "" && strings.TrimSpace(a.Rationale) == "" {
			return out, fmt.Errorf("%w: every action names a record, its current heads and a reason", ErrInvalid)
		}
		if seen[inner.RecordID] {
			return out, fmt.Errorf("%w: record %s is named twice", ErrInvalid, inner.RecordID)
		}
		seen[inner.RecordID] = true
		if err := checkText(inner, a.Rationale); err != nil {
			return out, err
		}
	}
	now0 := now.UTC()
	dayStart := time.Date(now0.Year(), now0.Month(), now0.Day(), 0, 0, 0, 0, time.UTC)
	err = m.Batch(func(b *memory.Batch) error {
		ts, err := targets(m, job.Scope, actions)
		if err != nil {
			return err
		}
		// Sort the actions into fixes and proposals, dropping stale ones.
		type proposal struct {
			action    Action
			rationale string
		}
		var fixes []Action
		var proposals []proposal
		for _, a := range actions {
			inner, rationale := a, a.Reason
			if a.Kind == KindPropose {
				inner, rationale = a.Proposal.action(), a.Rationale
			}
			t, ok := ts[inner.RecordID]
			if !ok || !current(inner, t) {
				out.Stale++
				continue
			}
			// A proposal holds every head of its record as it stands, so a
			// later withdrawal, restore or move by the user lapses it.
			inner.VisibilityHeads, inner.MoveHeads = t.visibility, t.moves
			switch {
			case a.Kind == KindRevise && !protected(t.head) && slices.Contains(fixable[job.Type], t.head.Kind):
				fixes = append(fixes, a)
			case a.Kind == KindPropose:
				proposals = append(proposals, proposal{inner, rationale})
			default:
				// A withdrawal, or a change to the user's own: proposed.
				out.Converted++
				proposals = append(proposals, proposal{inner, rationale})
			}
		}
		if len(fixes) > limits.Revisions || len(proposals) > limits.Proposals {
			return fmt.Errorf("%w: %d revisions and %d proposals, the job allows %d and %d", ErrOverLimit, len(fixes), len(proposals), limits.Revisions, limits.Proposals)
		}
		// Counted from the jobs' own outcomes: droid_jobs is small, and has
		// what each job applied.
		var today int
		if err := b.QueryRow(`SELECT COALESCE(sum(json_array_length(outcome, '$.applied')), 0) FROM droid_jobs
			WHERE scope IS ? AND state = 'done' AND finished_at >= ?`, nullable(job.Scope), nanos(dayStart)).Scan(&today); err != nil {
			return err
		}
		if today+len(fixes) > limits.BountyDaily {
			return fmt.Errorf("%w: the bounty has %d fixes today and the limit is %d", ErrOverLimit, today, limits.BountyDaily)
		}
		for _, f := range fixes {
			t := ts[f.RecordID]
			scope := t.head.Scope
			r, err := b.Remember(memory.Write{RecordID: f.RecordID, Supersedes: []string{t.head.ID}, Kind: t.head.Kind, Scope: &scope,
				Summary: f.Summary, Body: f.Body, Basis: "inference", Confidence: t.head.Evidence.Confidence, Volatility: t.head.Volatility,
				Sensitivity: t.head.Sensitivity, Reason: "upkeep: " + job.Type + ": " + f.Reason})
			if errors.Is(err, memory.ErrInvalidInput) {
				return fmt.Errorf("%w: revising %s: %v", ErrInvalid, f.RecordID, err)
			}
			if err != nil {
				return err
			}
			out.Applied = append(out.Applied, r.ID)
		}
		var open int
		if err := b.QueryRow("SELECT count(*) FROM proposals WHERE state = 'open'").Scan(&open); err != nil {
			return err
		}
		// An action already open, or declined, on the same heads isn't
		// proposed again, however the droid words it.
		known := map[string]bool{}
		for _, p := range proposals {
			known[key(p.action)] = false
		}
		for k := range known {
			var a Action
			_ = json.Unmarshal([]byte(k), &a)
			rows, err := b.Query("SELECT action FROM proposals WHERE state IN ('open','declined') AND json_extract(action, '$.record_id') = ?", a.RecordID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var stored string
				if rows.Scan(&stored) == nil {
					var sa Action
					if json.Unmarshal([]byte(stored), &sa) == nil && key(sa) == k {
						known[k] = true
					}
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
		}
		for _, p := range proposals {
			action, err := json.Marshal(normalized(p.action))
			if err != nil {
				return err
			}
			if known[key(p.action)] {
				out.Repeated++
				continue
			}
			known[key(p.action)] = true
			if open >= limits.OpenProposals {
				out.OverOpen++
				continue
			}
			write, err := b.WriteID()
			if err != nil {
				return err
			}
			id := memory.NewID("proposal")
			if _, err := b.Exec("INSERT INTO proposals (proposal_id, job_id, scope, action, rationale, state, created_write) VALUES (?, ?, ?, ?, ?, 'open', ?)",
				id, jobID, nullable(job.Scope), string(action), p.rationale, write); err != nil {
				return err
			}
			open++
			out.Proposals = append(out.Proposals, id)
		}
		outcome, _ := json.Marshal(out)
		// Still this droid's lease, checked in the transaction that applies
		// the report: a lease lost meanwhile rolls everything back.
		res, err := b.Exec("UPDATE droid_jobs SET state = 'done', finished_at = ?, outcome = ?, leased_by = NULL, lease_until = NULL WHERE job_id = ? AND state = 'leased' AND leased_by = ?",
			nanos(now), string(outcome), jobID, droid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotLeased
		}
		return nil
	})
	if err != nil {
		return Outcome{JobID: jobID, Applied: []string{}, Proposals: []string{}}, err
	}
	return out, nil
}

// normalized is the exact action a proposal stores: the inner action, its
// heads sorted, so the same action on the same heads compares equal.
func normalized(a Action) Action {
	a.ContentHeads, a.VisibilityHeads, a.MoveHeads = sorted(a.ContentHeads), sorted(a.VisibilityHeads), sorted(a.MoveHeads)
	a.Proposal, a.Rationale = nil, ""
	return a
}

// key identifies a proposed action for repeats: its kind, record and
// heads, and for a revision its new text (a reworded revision is a new
// proposal, as the note designs it); never the droid's wording of why, and
// never text a withdrawal doesn't use.
func key(a Action) string {
	n := normalized(a)
	k := Action{Kind: n.Kind, RecordID: n.RecordID, ContentHeads: n.ContentHeads, VisibilityHeads: n.VisibilityHeads, MoveHeads: n.MoveHeads}
	if n.Kind == KindRevise {
		k.Summary, k.Body = n.Summary, n.Body
	}
	raw, _ := json.Marshal(k)
	return string(raw)
}

// checkText refuses an action whose text a write would refuse later: so a
// proposal the user accepts can always be applied.
func checkText(a Action, rationale string) error {
	within := func(name, v string, n int, required bool) error {
		switch {
		case !utf8.ValidString(v) || len(v) > n:
			return fmt.Errorf("%w: %s must be valid UTF-8 of at most %d bytes", ErrInvalid, name, n)
		case required && strings.TrimSpace(v) == "":
			return fmt.Errorf("%w: %s is required", ErrInvalid, name)
		}
		return nil
	}
	// The change reason gains "upkeep: <type>: " or "proposal <id>: ".
	if err := within("reason", a.Reason, memory.MaxReasonBytes-80, false); err != nil {
		return err
	}
	if err := within("rationale", rationale, memory.MaxReasonBytes, false); err != nil {
		return err
	}
	if a.Kind == KindRevise {
		if err := within("summary", a.Summary, memory.MaxSummaryBytes, true); err != nil {
			return err
		}
		if err := within("body", a.Body, memory.MaxBodyBytes, true); err != nil {
			return err
		}
	}
	return nil
}

// Proposal is one stored proposal.
type Proposal struct {
	ID        string `json:"proposal_id"`
	JobID     string `json:"job_id,omitempty"`
	Scope     string `json:"scope,omitempty"`
	Action    Action `json:"action"`
	Rationale string `json:"rationale"`
	State     string `json:"state"`
}

// Open lists the open proposals whose targets haven't changed, for one
// scope ("" lists the signet-wide ones; all lists every scope's).
func Open(m *memory.Service, scope string, all bool) ([]Proposal, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	q := "SELECT proposal_id, COALESCE(job_id, ''), COALESCE(scope, ''), action, rationale, state FROM proposals WHERE state = 'open'"
	var args []any
	if !all {
		q += " AND scope IS ?"
		args = append(args, nullable(scope))
	}
	rows, err := store.DB().Reader().Query(q+" ORDER BY proposal_id", args...)
	if err != nil {
		return nil, err
	}
	var out []Proposal
	for rows.Next() {
		var p Proposal
		var action string
		if err := rows.Scan(&p.ID, &p.JobID, &p.Scope, &action, &p.Rationale, &p.State); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal([]byte(action), &p.Action); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	live := out[:0]
	for _, p := range out {
		ok, err := unchanged(m, p)
		if err != nil || ok {
			// One that can't be read now stays listed.
			live = append(live, p)
		}
	}
	return live, nil
}

// unchanged reports whether a proposal's target still has the heads it was
// made on.
func unchanged(m *memory.Service, p Proposal) (bool, error) {
	// A record is never deleted, so a failed read is a failure, not a
	// change: the caller keeps the proposal as it is.
	h, err := m.VisibilityHistory(p.Action.RecordID, 0, 1)
	if err != nil {
		return false, err
	}
	page, err := m.HistoryPage(p.Action.RecordID, 0, 1)
	if err != nil {
		return false, err
	}
	// Every head, whatever the proposal's kind: a user's correction,
	// withdrawal, restore or move since lapses it.
	return slices.Equal(sorted(h.State.ContentHeads), sorted(p.Action.ContentHeads)) &&
		slices.Equal(sorted(h.State.VisibilityHeads), sorted(p.Action.VisibilityHeads)) &&
		slices.Equal(sorted(page.MoveHeads), sorted(p.Action.MoveHeads)), nil
}

// Decision is a proposal's outcome.
type Decision struct {
	ProposalID string `json:"proposal_id"`
	State      string `json:"state"`
	// ID is the applied write's: the revision or visibility event.
	ID string `json:"id,omitempty"`
}

// Decide records the user's answer to a proposal, as m's author (the
// agent that asked). Accepting applies the exact action, with the proposal
// ID in the change reason; declining closes it, and the same action on the
// same heads is never proposed again. A proposal whose target changed
// lapses instead. Deciding again the same way returns the decision; the
// other way is ErrDecided.
func Decide(ctx context.Context, m *memory.Service, proposalID string, accept bool, now time.Time) (Decision, error) {
	out := Decision{ProposalID: proposalID}
	want := "declined"
	if accept {
		want = "accepted"
	}
	err := m.Batch(func(b *memory.Batch) error {
		var p Proposal
		var action string
		err := b.QueryRow("SELECT proposal_id, action, rationale, state FROM proposals WHERE proposal_id = ?", proposalID).Scan(&p.ID, &action, &p.Rationale, &p.State)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoProposal
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(action), &p.Action); err != nil {
			return err
		}
		if p.State != "open" {
			out.State = p.State
			if p.State == want || p.State == "lapsed" {
				return nil
			}
			return ErrDecided
		}
		ok, err := unchanged(m, p)
		if err != nil {
			return err
		}
		state := want
		if !ok {
			state = "lapsed"
		}
		if ok && accept {
			reason := "proposal " + p.ID + ": " + p.Action.Reason
			switch p.Action.Kind {
			case KindRevise:
				hist, err := m.History(p.Action.RecordID)
				if err != nil {
					return err
				}
				var head memory.Revision
				for _, r := range hist {
					if r.ID == p.Action.ContentHeads[0] {
						head = r
					}
				}
				scope := head.Scope
				r, err := b.Remember(memory.Write{RecordID: p.Action.RecordID, Supersedes: p.Action.ContentHeads, Kind: head.Kind, Scope: &scope,
					Summary: p.Action.Summary, Body: p.Action.Body, Basis: "user-direction", Confidence: head.Evidence.Confidence,
					Volatility: head.Volatility, Sensitivity: head.Sensitivity, Reason: reason})
				if err != nil {
					return err
				}
				out.ID = r.ID
			case KindWithdraw:
				// An empty list doesn't survive JSON's omitempty; the decision
				// needs it explicit.
				r, err := b.Visibility(ctx, "withdraw", memory.VisibilityWrite{RecordID: p.Action.RecordID, ContentHeads: p.Action.ContentHeads,
					VisibilityHeads: append([]string{}, p.Action.VisibilityHeads...), Reason: reason})
				if err != nil {
					return err
				}
				out.ID = r.EventID
			default:
				return fmt.Errorf("%w: a proposal of kind %q", ErrInvalid, p.Action.Kind)
			}
		}
		var decided any
		if state != "lapsed" {
			write, err := b.WriteID()
			if err != nil {
				return err
			}
			decided = write
		}
		out.State = state
		_, err = b.Exec("UPDATE proposals SET state = ?, decided_write = ? WHERE proposal_id = ?", state, decided, proposalID)
		return err
	})
	return out, err
}

// LapseStale lapses every open proposal whose target changed, for upkeep.
func LapseStale(m *memory.Service) (int, error) {
	all, err := openAll(m)
	if err != nil {
		return 0, err
	}
	var stale []string
	for _, p := range all {
		if ok, err := unchanged(m, p); err == nil && !ok {
			stale = append(stale, p.ID)
		}
	}
	if len(stale) == 0 {
		// Nothing to lapse: no write lock.
		return 0, nil
	}
	n := 0
	err = m.Batch(func(b *memory.Batch) error {
		for _, id := range stale {
			res, err := b.Exec("UPDATE proposals SET state = 'lapsed' WHERE proposal_id = ? AND state = 'open'", id)
			if err != nil {
				return err
			}
			if k, _ := res.RowsAffected(); k == 1 {
				n++
			}
		}
		return nil
	})
	return n, err
}

// openAll lists every open proposal, changed targets included.
func openAll(m *memory.Service) ([]Proposal, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	rows, err := store.DB().Reader().Query("SELECT proposal_id, action FROM proposals WHERE state = 'open'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Proposal
	for rows.Next() {
		var p Proposal
		var action string
		if err := rows.Scan(&p.ID, &action); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(action), &p.Action) == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// Reverted is what Revert did for one revision of a job.
type Reverted struct {
	RecordID string `json:"record_id"`
	// Revision is the job's revision; By is the correction that undid it,
	// empty when the record changed since and was left as is.
	Revision string `json:"revision_id"`
	By       string `json:"reverted_by,omitempty"`
	// Already marks a revision an earlier revert undid.
	Already bool `json:"already_reverted,omitempty"`
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// Revert undoes every revision a job applied (`mandalore upkeep revert`):
// each one that is still its record's only current head is superseded by
// a correction with the content it replaced. A record changed since is
// left as is and listed.
func Revert(m *memory.Service, jobID string) ([]Reverted, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	var outcome sql.NullString
	err = store.DB().Reader().QueryRow("SELECT outcome FROM droid_jobs WHERE job_id = ?", jobID).Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoJob
	}
	if err != nil {
		return nil, err
	}
	// What the job applied, from its outcome (droid_jobs is small).
	rows, err := store.DB().Reader().Query(`SELECT r.revision_id, r.record_id FROM json_each(?, '$.applied') a JOIN revisions r ON r.revision_id = a.value
		ORDER BY r.revision_id`, cmpOr(outcome.String, "{}"))
	if err != nil {
		return nil, err
	}
	type pair struct{ revision, record string }
	var fixes []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.revision, &p.record); err != nil {
			rows.Close()
			return nil, err
		}
		fixes = append(fixes, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	out := []Reverted{}
	for _, f := range fixes {
		r := Reverted{RecordID: f.record, Revision: f.revision}
		// One record at a time, under the writer lock and in one
		// transaction: a write or another revert can't come between the
		// check and the correction.
		err := m.Batch(func(b *memory.Batch) error {
			hist, err := m.History(f.record)
			if err != nil {
				return err
			}
			v, err := m.VisibilityHistory(f.record, 0, 1)
			if err != nil {
				return err
			}
			page, err := m.HistoryPage(f.record, 0, 1)
			if err != nil {
				return err
			}
			var fix, previous memory.Revision
			for _, h := range hist {
				if h.ID == f.revision {
					fix = h
				}
			}
			for _, h := range hist {
				if len(fix.Supersedes) == 1 && h.ID == fix.Supersedes[0] {
					previous = h
				}
			}
			if !slices.Equal(v.State.ContentHeads, []string{f.revision}) || previous.ID == "" {
				// Reverted already, by an earlier run, or changed since.
				for _, h := range hist {
					if len(v.State.ContentHeads) == 1 && h.ID == v.State.ContentHeads[0] && h.ChangeReason == "revert upkeep job "+jobID {
						r.By, r.Already = h.ID, true
					}
				}
				return nil
			}
			// A correction names where the record is now.
			scope := fix.Scope
			if page.Scope != nil {
				scope = *page.Scope
			}
			undo, err := b.Remember(memory.Write{RecordID: f.record, Supersedes: []string{f.revision}, Kind: previous.Kind, Scope: &scope,
				Summary: previous.Summary, Body: previous.Body, Basis: previous.Evidence.Basis, Confidence: previous.Evidence.Confidence,
				Volatility: previous.Volatility, Sensitivity: previous.Sensitivity, Reason: "revert upkeep job " + jobID})
			if err != nil {
				return err
			}
			r.By = undo.ID
			return nil
		})
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// TidyEvery is how often one bounty may be tidied.
const TidyEvery = 24 * time.Hour

// Tidier finds the bounties tidy is due for (11-droid.md, first jobs: a
// bounty with new records since its last tidy, at most daily). It reads
// only the revisions added since its last scan, by rowid, and remembers
// the bounties whose tidy isn't due yet, so each scan costs the new
// writes, not the signet. A restart scans everything once.
type Tidier struct {
	rowid int64
	// pending holds each bounty's latest new write (Unix nanoseconds).
	pending map[string]int64
}

// Scan reads the revisions written since the last scan, except a droid
// job's own, and notes their bounties. It only reads, so it runs outside
// the signet's lock.
func (t *Tidier) Scan(m *memory.Service) error {
	store, err := m.Store()
	if err != nil {
		return err
	}
	rows, err := store.DB().Reader().Query(`SELECT r.rowid, rec.saved_scope, w.at, w.job_id IS NULL FROM revisions r
		JOIN writes w ON w.write_id = r.write_id JOIN records rec ON rec.record_id = r.record_id
		WHERE r.rowid > ? ORDER BY r.rowid`, t.rowid)
	if err != nil {
		return err
	}
	defer rows.Close()
	if t.pending == nil {
		t.pending = map[string]int64{}
	}
	for rows.Next() {
		var rowid, at int64
		var scope string
		var ours bool
		if err := rows.Scan(&rowid, &scope, &at, &ours); err != nil {
			return err
		}
		t.rowid = rowid
		if ours && !strings.HasPrefix(scope, "signet:") {
			t.pending[scope] = max(t.pending[scope], at)
		}
	}
	return rows.Err()
}

// Queue queues tidy for each noted bounty whose new records are newer than
// its last tidy job and whose last tidy is at least TidyEvery old, unless
// the signet's open proposals are at the limit: a tidy job may propose,
// and none is queued until some are decided (11-droid.md, limits). It
// returns how many it queued.
func (t *Tidier) Queue(m *memory.Service, limits Limits, now time.Time) (int, error) {
	store, err := m.Store()
	if err != nil {
		return 0, err
	}
	db := store.DB().Reader()
	var open int
	if err := db.QueryRow("SELECT count(*) FROM proposals WHERE state = 'open'").Scan(&open); err != nil {
		return 0, err
	}
	if open >= limits.OpenProposals {
		return 0, nil
	}
	n := 0
	for scope, latest := range t.pending {
		var last sql.NullInt64
		if err := db.QueryRow("SELECT max(created_at) FROM droid_jobs WHERE type = ? AND scope = ?", TypeTidy, scope).Scan(&last); err != nil {
			return n, err
		}
		switch {
		case last.Valid && latest <= last.Int64:
			delete(t.pending, scope) // tidied since
		case last.Valid && last.Int64 > nanos(now.Add(-TidyEvery)):
			// Not due yet; kept for a later scan.
		default:
			queued, err := Enqueue(m, TypeTidy, scope, map[string]any{}, now)
			if err != nil {
				return n, err
			}
			if queued {
				n++
			}
			delete(t.pending, scope)
		}
	}
	return n, nil
}

// Backlog is the queue's state for health and signet_status.
type Backlog struct {
	Queued int `json:"queued"`
	Leased int `json:"leased"`
	// Failed counts jobs failed in the last week (not reported in three
	// leases).
	Failed int `json:"failed_last_week"`
	Open   int `json:"open_proposals"`
}

// Queue reports the backlog.
func Queue(m *memory.Service, now time.Time) (Backlog, error) {
	var b Backlog
	store, err := m.Store()
	if err != nil {
		return b, err
	}
	err = store.DB().Reader().QueryRow(`SELECT
		(SELECT count(*) FROM droid_jobs WHERE state = 'queued'),
		(SELECT count(*) FROM droid_jobs WHERE state = 'leased'),
		(SELECT count(*) FROM droid_jobs WHERE state = 'failed' AND finished_at >= ?),
		(SELECT count(*) FROM proposals WHERE state = 'open')`, nanos(now.Add(-7*24*time.Hour))).Scan(&b.Queued, &b.Leased, &b.Failed, &b.Open)
	return b, err
}

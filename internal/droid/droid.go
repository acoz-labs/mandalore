// Package droid is the upkeep job contract (docs/design/3.0/11-droid.md):
// jobs queued in signet.db for an agent the owner marks as the droid, the
// checks its reports pass before anything is applied, and the proposals
// that wait for the user. No model runs here; the droid is any harness.
package droid

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// Job types (11-droid.md, first jobs). findability labels puck pieces
// (build 3); build 4 adds attachment pieces.
const (
	TypeTidy              = "tidy"
	TypeBountyUpkeep      = "bounty-upkeep"
	TypeOrganisationAudit = "organisation-audit"
	TypeProbeQuestions    = "probe-questions"
	TypeFindability       = "findability"
)

// Lease is how long a claimed job is the droid's; MaxLeases is how many
// leases a job gets without a report, each lapsed or released, before it
// fails.
const (
	Lease     = 20 * time.Minute
	MaxLeases = 3
)

// Action kinds a report may hold.
const (
	KindRevise   = "revise"
	KindWithdraw = "withdraw"
	KindPropose  = "propose"
	// KindState writes or corrects the bounty's project-state record.
	KindState = "state"
	// KindFile moves a record with no bounty into the job's bounty.
	KindFile = "file"
	// KindDescribe names a bounty that has no name yet.
	KindDescribe = "describe"
	// KindProbe writes questions a record answers, or no-answer probes.
	KindProbe = "probe"
	// KindNote is a finding with no action to apply, proposals only: the
	// audit's catch-all bounties, near-duplicate names and the like.
	KindNote = "note"
	// KindRemoveChaincode, only proposed and only for one of the audit's
	// removal candidates, removes an uncited chain code's text and
	// snapshot (12-chain-codes.md, Removal).
	KindRemoveChaincode = "remove_chaincode"
	// KindLabel writes a one-line context label for a puck piece.
	KindLabel = "label"
)

// allowed lists, per job type, the action kinds a report may hold. A
// withdrawal is allowed only as a proposal: it is converted, never
// applied.
var allowed = map[string][]string{
	TypeTidy:              {KindRevise, KindWithdraw, KindPropose},
	TypeBountyUpkeep:      {KindState, KindFile, KindDescribe, KindPropose},
	TypeOrganisationAudit: {KindPropose},
	TypeProbeQuestions:    {KindProbe},
	TypeFindability:       {KindLabel},
	TypeLink:              {KindLink},
}

// Types are the job types this build runs.
func Types() []string {
	return []string{TypeTidy, TypeBountyUpkeep, TypeOrganisationAudit, TypeProbeQuestions, TypeFindability, TypeLink}
}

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
	// MoveHeads are the record's move IDs ([] for one never moved): a
	// file action names them, and a proposal stores them and its
	// visibility heads whatever its kind, so it lapses when the user
	// withdraws or moves the record. Scope, for a proposed file, is the
	// bounty it would go to.
	MoveHeads []string      `json:"expected_move_heads,omitempty"`
	Scope     *memory.Scope `json:"scope,omitempty"`
	// Summary and Body are a revision's new text.
	Summary string `json:"summary,omitempty"`
	Body    string `json:"body,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Name and Description describe a bounty (describe).
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	// Questions are a probe's questions.
	Questions []string `json:"questions,omitempty"`
	// ItemID and Label make a label action: the piece (one of the job's
	// inputs) and its one-line label.
	ItemID string `json:"item_id,omitempty"`
	Label  string `json:"label,omitempty"`
	// ChaincodeID names a remove_chaincode proposal's chain code;
	// NewestCitation, set by the server, is its newest citation when
	// proposed, so a declined proposal returns only when its citations
	// change.
	ChaincodeID    string `json:"chaincode_id,omitempty"`
	NewestCitation string `json:"newest_citation,omitempty"`
	// LatestCapture, set by the server, is the chain code's newest capture
	// when proposed: a capture since lapses the proposal.
	LatestCapture string `json:"latest_capture,omitempty"`
	// Proposal and Rationale make a propose action: the action proposed
	// (revise or withdraw) and why.
	Proposal  *Proposed `json:"proposal,omitempty"`
	Rationale string    `json:"rationale,omitempty"`
	// From, To, Type and Note make a link action (#407): a link from one
	// of the job's records to one of its candidates.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	Type string `json:"type,omitempty"`
	Note string `json:"note,omitempty"`
}

// Proposed is the action a propose action proposes: an Action without a
// proposal of its own.
type Proposed struct {
	Kind            string        `json:"kind"`
	RecordID        string        `json:"record_id,omitempty"`
	ContentHeads    []string      `json:"expected_content_heads,omitempty"`
	VisibilityHeads []string      `json:"expected_visibility_heads,omitempty"`
	MoveHeads       []string      `json:"expected_move_heads,omitempty"`
	Scope           *memory.Scope `json:"scope,omitempty"`
	Summary         string        `json:"summary,omitempty"`
	Body            string        `json:"body,omitempty"`
	Reason          string        `json:"reason,omitempty"`
	ChaincodeID     string        `json:"chaincode_id,omitempty"`
}

func (p Proposed) action() Action {
	return Action{Kind: p.Kind, RecordID: p.RecordID, ContentHeads: p.ContentHeads, VisibilityHeads: p.VisibilityHeads, MoveHeads: p.MoveHeads,
		Scope: p.Scope, Summary: p.Summary, Body: p.Body, Reason: p.Reason, ChaincodeID: p.ChaincodeID}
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

// Why a job failed, in its outcome's failed field.
const (
	failedLapsed   = "not reported in three leases"
	failedReleased = "released on its third lease"
)

// endLease is the SET clause that ends a lease, lapsed or released: the
// job goes back to the queue, or fails once it has had MaxLeases leases.
// A failed link job is compacted in the same statement as a reported one
// (#407 code review M1), so its served records count toward the
// hold-back and a requeue frees them, whatever ended it (#413).
func endLease(failed string, now time.Time) (string, []any) {
	return `state = CASE WHEN lease_count >= ? THEN 'failed' ELSE 'queued' END,
		finished_at = CASE WHEN lease_count >= ? THEN ? ELSE NULL END,
		outcome = CASE WHEN lease_count < ? THEN outcome
		  WHEN type = ? THEN json_set(json_object('failed', ?), '$.served', ` + servedRecords + `)
		  ELSE json_object('failed', ?) END,
		inputs = CASE WHEN lease_count >= ? AND type = ? THEN '{}' ELSE inputs END,
		leased_by = NULL, lease_until = NULL`,
		[]any{MaxLeases, MaxLeases, nanos(now), MaxLeases, TypeLink, failed, failed, MaxLeases, TypeLink}
}

// expire returns each lapsed lease's job to the queue, or fails it after
// its third lease. The caller holds the batch.
func expire(b *memory.Batch, now time.Time) error {
	set, args := endLease(failedLapsed, now)
	_, err := b.Exec(`UPDATE droid_jobs SET `+set+` WHERE state = 'leased' AND lease_until <= ?`, append(args, nanos(now))...)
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

// Claim leases the oldest queued job of the given types (every type when
// none is given) to droid, its installation key, for Lease. A droid that
// already holds a job of one of those types gets it back with its lease
// unchanged, the one whose lease ends first if it holds several. A lease
// on another type is left alone and doesn't stop the claim (#413), so a
// droid holds at most one lease per type. With nothing queued it gets
// nil.
func Claim(m *memory.Service, droid string, types []string, limits Limits, now time.Time) (*Job, error) {
	if len(types) == 0 {
		types = Types()
	}
	for _, t := range types {
		if _, ok := allowed[t]; !ok {
			return nil, fmt.Errorf("%w: unknown job type %q", ErrInvalid, t)
		}
	}
	raw, _ := json.Marshal(types)
	var job *Job
	err := m.Batch(func(b *memory.Batch) error {
		if err := expire(b, now); err != nil {
			return err
		}
		held, err := load(b, "leased_by = ? AND state = 'leased' AND type IN (SELECT value FROM json_each(?)) ORDER BY lease_until, job_id", droid, string(raw))
		if err != nil || held != nil {
			job = held
			return servedInputs(b, job, err)
		}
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
		return servedInputs(b, job, nil)
	})
	if err != nil {
		return nil, err
	}
	if job != nil {
		job.Allowed = Allowed(job.Type)
		job.Limits.Revisions, job.Limits.Proposals = limits.Revisions, limits.Proposals
	}
	return job, err
}

// Released is what giving a job back did: the job is queued again, or
// failed when that was its third lease.
type Released struct {
	JobID    string `json:"job_id"`
	Released bool   `json:"released"`
	State    string `json:"state"`
}

// Release gives back a job leased to droid, unfinished (#413): its lease
// ends at once and the job returns to the queue, where any droid may
// claim it at once, or fails if that was its third lease, as a third
// lapse fails it. Nothing is applied. A job not leased to droid now
// (another droid's, lapsed, queued, finished or unknown) is
// ErrNotLeased, with nothing changed.
func Release(m *memory.Service, droid, jobID string, now time.Time) (Released, error) {
	out := Released{JobID: jobID}
	err := m.Batch(func(b *memory.Batch) error {
		if err := expire(b, now); err != nil {
			return err
		}
		set, args := endLease(failedReleased, now)
		res, err := b.Exec(`UPDATE droid_jobs SET `+set+` WHERE job_id = ? AND state = 'leased' AND leased_by = ? AND lease_until > ?`,
			append(args, jobID, droid, nanos(now))...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return cmp.Or(err, ErrNotLeased)
		}
		return b.QueryRow("SELECT state FROM droid_jobs WHERE job_id = ?", jobID).Scan(&out.State)
	})
	if err != nil {
		return Released{}, err
	}
	out.Released = true
	return out, nil
}

// servedInputs is what a claim returns of a job's inputs: a link job's
// without the records withdrawn since it was built (#407). What it serves
// is stored back as the job's input, so the report checks, and a failure
// counts, only records the droid was shown (code review L1).
func servedInputs(b *memory.Batch, job *Job, err error) error {
	if err != nil || job == nil || job.Type != TypeLink {
		return err
	}
	served, err := visibleOnly(b, job.Inputs)
	if err != nil || string(served) == string(job.Inputs) {
		return err
	}
	if _, err := b.Exec("UPDATE droid_jobs SET inputs = ? WHERE job_id = ?", string(served), job.ID); err != nil {
		return err
	}
	job.Inputs = served
	return nil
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
	// Probes are the probe questions written.
	Probes []string `json:"probes"`
	// Labels are the puck pieces labelled.
	Labels []string `json:"labels"`
	// A link job's report (#407): the links applied, the actions rejected
	// with their reasons, and the records it named in no action.
	Links    []string   `json:"links,omitempty"`
	Rejected []Rejected `json:"rejected,omitempty"`
	Checked  []Checked  `json:"checked,omitempty"`
}

// target is a record's current state, as the checks need it.
type target struct {
	head              memory.Revision
	visibility, moves []string
}

// targets reads the current single head of each record the actions name,
// among the records recall could show; anything else is stale.
func targets(m *memory.Service, actions []Action) (map[string]target, error) {
	all, err := m.RecallableRecordsAll()
	if err != nil {
		return nil, err
	}
	out := map[string]target{}
	for _, a := range actions {
		id := inner(a).RecordID
		r, ok := all[id]
		if id == "" || !ok {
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

// inner is the action itself, or the action a propose action proposes.
func inner(a Action) Action {
	if a.Kind == KindPropose && a.Proposal != nil {
		return a.Proposal.action()
	}
	return a
}

// placed reports whether a record is where an action of this kind in this
// job may touch it: in the job's bounty, or for file signet-wide, or for a
// signet-wide job (probes, the audit's notes) anywhere.
func placed(job *Job, kind string, r memory.Revision, signetID string) bool {
	where := memory.ScopeKey(r.Scope)
	switch {
	case kind == KindFile:
		return where == "signet:"+signetID
	case job.Scope == "":
		return true
	}
	return where == job.Scope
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

// bountyOf parses a job's scope key into a scope.
func bountyOf(key string) (memory.Scope, bool) {
	kind, id, ok := strings.Cut(key, ":")
	return memory.Scope{Kind: kind, ID: id}, ok && kind != "signet"
}

// MaxProbeActions bounds one report's probe actions, and MaxProbeQuestions
// one action's questions (probe-questions' inputs are at most
// ProbeBatch records).
const (
	// MaxNoAnswerProbes is how many no-answer probes stay active; older
	// ones retire as new ones arrive.
	MaxNoAnswerProbes = 100
	MaxProbeActions   = 50
	MaxProbeQuestions = 5
	maxQuestionBytes  = 512
)

// Findability's batch: at most FindabilityBatch pieces per job, and as
// many as FindabilityBytes of input (so a claim fits a tool result), at
// most every FindabilityEvery (and one at a time: Enqueue). Pieces go
// oldest first; a piece offered in the last FindabilityRest and left
// unlabelled waits that long, so pieces the droid declines don't hold
// back the rest.
const (
	FindabilityBatch = 20
	FindabilityBytes = 40 << 10
	FindabilityEvery = time.Hour
	FindabilityRest  = 24 * time.Hour
)

// pieces are a findability job's inputs.
func pieces(job *Job) map[string]memory.Piece {
	var in struct {
		Items []memory.Piece `json:"items"`
	}
	_ = json.Unmarshal(job.Inputs, &in)
	out := map[string]memory.Piece{}
	for _, p := range in.Items {
		out[p.ItemID] = p
	}
	return out
}

// validate checks one action's shape, before any state is read.
func validate(job *Job, a Action) error {
	if !slices.Contains(allowed[job.Type], a.Kind) {
		return fmt.Errorf("%w: %q in a %s job", ErrNotAllowed, a.Kind, job.Type)
	}
	in := inner(a)
	if a.Kind == KindPropose {
		if a.Proposal == nil || !slices.Contains([]string{KindRevise, KindWithdraw, KindFile, KindNote, KindRemoveChaincode}, a.Proposal.Kind) || strings.TrimSpace(a.Rationale) == "" {
			return fmt.Errorf("%w: a proposal needs a revise, withdraw, file, note or remove_chaincode action and a rationale", ErrInvalid)
		}
		p := a.Proposal
		if p.Kind == KindRemoveChaincode {
			// The chain code alone: nothing else would change its key.
			if !removalCandidates(job)[p.ChaincodeID] || p.RecordID != "" || p.ContentHeads != nil || p.VisibilityHeads != nil || p.MoveHeads != nil ||
				p.Scope != nil || p.Summary != "" || p.Body != "" || p.Reason != "" {
				return fmt.Errorf("%w: remove_chaincode names only one of the job's removal candidates", ErrInvalid)
			}
		} else if p.ChaincodeID != "" {
			return fmt.Errorf("%w: only remove_chaincode names a chain code", ErrInvalid)
		}
	}
	if a.NewestCitation != "" || a.LatestCapture != "" || (a.Kind != KindPropose && a.ChaincodeID != "") {
		return fmt.Errorf("%w: only a proposal names a chain code", ErrInvalid)
	}
	needsRecord := in.Kind == KindRevise || in.Kind == KindWithdraw || in.Kind == KindFile
	switch {
	case needsRecord && (in.RecordID == "" || len(in.ContentHeads) == 0):
		return fmt.Errorf("%w: a %s action names a record and its current revision IDs", ErrInvalid, in.Kind)
	case in.Kind == KindState && in.RecordID != "" && len(in.ContentHeads) == 0:
		return fmt.Errorf("%w: a state action correcting a record names its current revision IDs", ErrInvalid)
	case in.Kind == KindFile && in.MoveHeads == nil:
		return fmt.Errorf("%w: a file action names the record's move heads ([] for one never moved)", ErrInvalid)
	case in.Kind == KindFile && a.Kind == KindPropose && in.Scope == nil:
		return fmt.Errorf("%w: a proposed file names the bounty it would go to", ErrInvalid)
	case in.Kind == KindNote && strings.TrimSpace(in.Reason) == "":
		// The note's text is the finding: without it every note would be
		// the same proposal, and one declined would block every later one.
		return fmt.Errorf("%w: a note states its finding in reason", ErrInvalid)
	case in.Kind == KindFile && a.Kind == KindPropose && in.Scope != nil && !bountyScope(*in.Scope):
		return fmt.Errorf("%w: a proposed file names a project, account or task bounty", ErrInvalid)
	case in.Kind == KindNote && in.RecordID != "" && len(in.ContentHeads) == 0:
		return fmt.Errorf("%w: a note naming a record names its current revision IDs", ErrInvalid)
	case in.Kind == KindProbe && in.RecordID != "" && !slices.Contains(inputItems(job), in.RecordID):
		return fmt.Errorf("%w: a probe's record must be one of the job's inputs", ErrInvalid)
	case in.Kind == KindDescribe && (strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Description) == ""):
		return fmt.Errorf("%w: a describe action names the bounty and describes it", ErrInvalid)
	case in.Kind == KindProbe && (len(in.Questions) == 0 || len(in.Questions) > MaxProbeQuestions):
		return fmt.Errorf("%w: a probe action has 1–%d questions", ErrInvalid, MaxProbeQuestions)
	case in.Kind == KindLabel && pieces(job)[in.ItemID].ItemID == "":
		return fmt.Errorf("%w: a label's item_id must be one of the job's inputs", ErrInvalid)
	case in.Kind == KindLabel && memory.CheckLabel(in.Label) != nil:
		return fmt.Errorf("%w: %v", ErrInvalid, memory.CheckLabel(in.Label))
	case a.From != "" || a.To != "" || a.Type != "" || a.Note != "":
		return fmt.Errorf("%w: from, to, type and note belong to a link action", ErrInvalid)
	case in.Kind != KindLabel && (in.ItemID != "" || in.Label != ""):
		return fmt.Errorf("%w: item_id and label belong to a label action", ErrInvalid)
	case strings.TrimSpace(in.Reason) == "" && strings.TrimSpace(a.Rationale) == "" && in.Kind != KindProbe && in.Kind != KindLabel:
		return fmt.Errorf("%w: every action gives a reason", ErrInvalid)
	}
	for _, q := range in.Questions {
		if !utf8.ValidString(q) || strings.TrimSpace(q) == "" || len(q) > maxQuestionBytes {
			return fmt.Errorf("%w: a probe question is 1–%d bytes of UTF-8", ErrInvalid, maxQuestionBytes)
		}
	}
	return checkText(in, a.Rationale)
}

// Report checks a droid's report against the job's contract as a whole and
// applies it in one transaction. m writes as the droid, with the job's ID
// in its authorship. Nothing is applied when the report is refused:
// another droid's or a lapsed job, a kind the job type doesn't allow, an
// action naming a record twice, or more fixes or proposals than the job's
// limits, or more fixes than the bounty's day allows.
func Report(m *memory.Service, droid, jobID string, actions []Action, limits Limits, now time.Time) (Outcome, error) {
	out := Outcome{JobID: jobID, Applied: []string{}, Proposals: []string{}, Probes: []string{}, Labels: []string{}}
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
	if job.Type == TypeLink {
		return reportLinks(m, droid, job, actions, now)
	}
	seen := map[string]bool{}
	probes, labels := 0, 0
	for _, a := range actions {
		if err := validate(job, a); err != nil {
			return out, err
		}
		in := inner(a)
		name := in.RecordID
		switch {
		case in.Kind == KindDescribe:
			name = "describe"
		case in.Kind == KindState && in.RecordID == "":
			name = "a new state record"
		case in.Kind == KindLabel:
			name = in.ItemID
		case in.Kind == KindRemoveChaincode:
			name = in.ChaincodeID
		}
		if name != "" {
			if seen[name] {
				return out, fmt.Errorf("%w: record %s is named twice", ErrInvalid, name)
			}
			seen[name] = true
		}
		if a.Kind == KindProbe {
			probes++
		}
		if a.Kind == KindLabel {
			labels++
		}
	}
	if probes > MaxProbeActions {
		return out, fmt.Errorf("%w: %d probe actions, at most %d", ErrOverLimit, probes, MaxProbeActions)
	}
	if labels > FindabilityBatch {
		return out, fmt.Errorf("%w: %d label actions, at most %d", ErrOverLimit, labels, FindabilityBatch)
	}
	bounty, hasBounty := bountyOf(job.Scope)
	now0 := now.UTC()
	dayStart := time.Date(now0.Year(), now0.Month(), now0.Day(), 0, 0, 0, 0, time.UTC)
	err = m.Batch(func(b *memory.Batch) error {
		ts, err := targets(m, actions)
		if err != nil {
			return err
		}
		var labelled, stated bool
		if hasBounty {
			if labelled, err = hasLabel(m, bounty); err != nil {
				return err
			}
			if stated, err = hasState(m, bounty); err != nil {
				return err
			}
		}
		type proposal struct {
			action    Action
			rationale string
		}
		var fixes []Action
		var proposals []proposal
		propose := func(a Action, rationale string, converted bool) {
			if converted {
				out.Converted++
			}
			proposals = append(proposals, proposal{a, rationale})
		}
		for _, a := range actions {
			in, rationale := inner(a), a.Reason
			if a.Kind == KindPropose {
				rationale = a.Rationale
			}
			if in.Kind == KindRemoveChaincode {
				// Still uncited, unremoved and old enough now; the key names
				// its newest citation as the server reads it.
				st, err := m.RemovalState(in.ChaincodeID)
				if err != nil {
					return err
				}
				if !st.Exists || st.Removed || st.Cited || now.Sub(st.CapturedAt) < memory.RemovalAge {
					out.Stale++
					continue
				}
				in.NewestCitation, in.LatestCapture = st.NewestCitation, st.LatestCapture
				propose(in, rationale, false)
				continue
			}
			t, known := ts[in.RecordID]
			if in.RecordID != "" && (!known || !placed(job, in.Kind, t.head, m.ID()) || (len(in.ContentHeads) > 0 && !current(in, t))) {
				out.Stale++
				continue
			}
			// A proposal holds every head of its record as it stands, so a
			// later withdrawal, restore or move by the user lapses it.
			if known {
				in.VisibilityHeads, in.MoveHeads = t.visibility, t.moves
			}
			switch {
			case a.Kind == KindPropose:
				propose(in, rationale, false)
			case a.Kind == KindRevise && !protected(t.head) && slices.Contains(fixable[job.Type], t.head.Kind):
				fixes = append(fixes, a)
			case a.Kind == KindState && in.RecordID == "" && !hasBounty:
				return fmt.Errorf("%w: a state action needs a bounty job", ErrInvalid)
			case a.Kind == KindState && in.RecordID == "" && stated:
				out.Stale++ // it has a state record: correct that one
			case a.Kind == KindState && in.RecordID == "":
				fixes = append(fixes, a)
			case a.Kind == KindState && t.head.Kind == "project-state" && !protected(t.head):
				fixes = append(fixes, a)
			case a.Kind == KindState && t.head.Kind != "project-state":
				out.Stale++
			case a.Kind == KindDescribe && labelled:
				out.Stale++ // it has a name already
			case a.Kind == KindFile && protected(t.head):
				// Moving the user's own is a change to it: proposed.
				in.Scope = &bounty
				propose(in, rationale, true)
			case a.Kind == KindDescribe, a.Kind == KindFile, a.Kind == KindProbe, a.Kind == KindLabel:
				fixes = append(fixes, a)
			default:
				// A withdrawal, or a change to the user's own: proposed.
				if a.Kind == KindState {
					in.Kind = KindRevise
				}
				propose(in, rationale, true)
			}
		}
		// Probes and labels add to what a record or piece has; they change
		// nothing of it, so the revision limits don't count them.
		applied := 0
		for _, f := range fixes {
			if f.Kind != KindProbe && f.Kind != KindLabel {
				applied++
			}
		}
		if applied > limits.Revisions || len(proposals) > limits.Proposals {
			return fmt.Errorf("%w: %d fixes and %d proposals, the job allows %d and %d", ErrOverLimit, applied, len(proposals), limits.Revisions, limits.Proposals)
		}
		// Counted from the jobs' own outcomes: droid_jobs is small, and has
		// what each job applied.
		if hasBounty {
			var today int
			if err := b.QueryRow(`SELECT COALESCE(sum(json_array_length(outcome, '$.applied')), 0) FROM droid_jobs
				WHERE scope IS ? AND state = 'done' AND finished_at >= ?`, job.Scope, nanos(dayStart)).Scan(&today); err != nil {
				return err
			}
			if today+applied > limits.BountyDaily {
				return fmt.Errorf("%w: the bounty has %d fixes today and the limit is %d", ErrOverLimit, today, limits.BountyDaily)
			}
		}
		reason := func(r string) string { return "upkeep: " + job.Type + ": " + r }
		inputError := func(what string, err error) error {
			if errors.Is(err, memory.ErrInvalidInput) {
				return fmt.Errorf("%w: %s: %v", ErrInvalid, what, err)
			}
			return err
		}
		// A describe names the bounty before the fixes that need a name
		// (#389), wherever the report lists it.
		rank := func(a Action) int {
			if a.Kind == KindDescribe {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(fixes, func(a, b Action) int { return cmp.Compare(rank(a), rank(b)) })
		for _, f := range fixes {
			t := ts[f.RecordID]
			switch {
			case f.Kind == KindRevise || f.Kind == KindState && f.RecordID != "":
				scope := t.head.Scope
				r, err := b.Remember(memory.Write{RecordID: f.RecordID, Supersedes: []string{t.head.ID}, Kind: t.head.Kind, Scope: &scope,
					Summary: f.Summary, Body: f.Body, Basis: "inference", Confidence: t.head.Evidence.Confidence, Volatility: t.head.Volatility,
					Sensitivity: t.head.Sensitivity, Reason: reason(f.Reason)})
				if err != nil {
					return inputError("revising "+f.RecordID, err)
				}
				out.Applied = append(out.Applied, r.ID)
			case f.Kind == KindState:
				scope := bounty
				if err := b.RequireBounty(scope); err != nil {
					return inputError("writing the state record", err)
				}
				r, err := b.Remember(memory.Write{Kind: "project-state", Scope: &scope, Summary: f.Summary, Body: f.Body, Basis: "inference", Reason: reason(f.Reason)})
				if err != nil {
					return inputError("writing the state record", err)
				}
				out.Applied = append(out.Applied, r.ID)
			case f.Kind == KindFile:
				if err := b.RequireBounty(bounty); err != nil {
					return inputError("filing "+f.RecordID, err)
				}
				mv, err := b.Move(memory.MoveWrite{RecordID: f.RecordID, Scope: bounty, ContentHeads: f.ContentHeads, MoveHeads: f.MoveHeads, Reason: reason(f.Reason)})
				if errors.Is(err, memory.ErrStaleHeads) {
					out.Stale++ // its moves changed
					continue
				}
				if err != nil {
					return inputError("filing "+f.RecordID, err)
				}
				out.Applied = append(out.Applied, mv.ID)
			case f.Kind == KindDescribe:
				l, err := b.NameScope(memory.ScopeLabelWrite{Scope: bounty, Name: f.Name, Description: f.Description, Reason: reason(f.Reason)})
				if err != nil {
					return inputError("describing the bounty", err)
				}
				out.Applied = append(out.Applied, l.ID)
			case f.Kind == KindProbe:
				ids, err := writeProbes(b, f)
				if err != nil {
					return err
				}
				out.Probes = append(out.Probes, ids...)
			case f.Kind == KindLabel:
				p := pieces(job)[f.ItemID]
				err := b.LabelPiece(p, f.Label)
				if errors.Is(err, memory.ErrStaleHeads) {
					out.Stale++ // its text changed since the job was queued
					continue
				}
				if err != nil {
					return inputError("labelling "+f.ItemID, err)
				}
				out.Labels = append(out.Labels, f.ItemID)
			}
		}
		var open int
		if err := b.QueryRow("SELECT count(*) FROM proposals WHERE state = 'open'").Scan(&open); err != nil {
			return err
		}
		// An action already open, or declined, isn't proposed again,
		// however the droid words it.
		var records []string
		for _, p := range proposals {
			records = append(records, p.action.RecordID)
		}
		known, err := knownProposals(b, records)
		if err != nil {
			return err
		}
		for _, p := range proposals {
			action, err := json.Marshal(normalized(p.action))
			if err != nil {
				return err
			}
			k := key(p.action)
			if known[k] {
				out.Repeated++
				continue
			}
			known[k] = true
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
		return Outcome{JobID: jobID, Applied: []string{}, Proposals: []string{}, Probes: []string{}, Labels: []string{}}, err
	}
	return out, nil
}

// hasLabel reports whether a bounty has a current name.
// hasState reports whether a bounty has a project-state record that isn't
// withdrawn: one in conflict counts, so the droid doesn't add a competing
// one beside it.
func hasState(m *memory.Service, bounty memory.Scope) (bool, error) {
	store, err := m.Store()
	if err != nil {
		return false, err
	}
	var exists int
	err = store.DB().Reader().QueryRow(`SELECT EXISTS (SELECT 1 FROM record_state s JOIN records r ON r.record_id = s.record_id
		WHERE r.kind = 'project-state' AND s.current_scope = ? AND s.visibility <> 'withdrawn')`, memory.ScopeKey(bounty)).Scan(&exists)
	return exists == 1, err
}

// bountyID is a bounty's ID, as the memory layer accepts it.
var bountyID = regexp.MustCompile(`^[a-z][a-z0-9-]{2,127}$`)

// bountyScope reports whether s is a project, account or task scope the
// memory layer would accept: not signet-wide, where a filing is a no-op.
func bountyScope(s memory.Scope) bool {
	return (s.Kind == "project" || s.Kind == "account" || s.Kind == "task") && bountyID.MatchString(s.ID)
}

// inputItems are the records a job's inputs list.
func inputItems(job *Job) []string {
	var in struct {
		Items []string `json:"items"`
	}
	_ = json.Unmarshal(job.Inputs, &in)
	return in.Items
}

// A label is never removed, only superseded, so any label means a name.
func hasLabel(m *memory.Service, bounty memory.Scope) (bool, error) {
	store, err := m.Store()
	if err != nil {
		return false, err
	}
	labels, err := store.ScopeLabels()
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		if l.Scope == bounty {
			return true, nil
		}
	}
	return false, nil
}

// knownProposals are the keys of the open or declined proposals on the
// given records.
func knownProposals(b *memory.Batch, records []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(records) == 0 {
		return out, nil
	}
	ids, _ := json.Marshal(records)
	// Only the proposals on this report's records ("" for notes on none).
	rows, err := b.Query(`SELECT action FROM proposals WHERE state IN ('open','declined')
		AND COALESCE(json_extract(action, '$.record_id'), '') IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return nil, err
		}
		var a Action
		if json.Unmarshal([]byte(stored), &a) == nil {
			out[key(a)] = true
		}
	}
	return out, rows.Err()
}

// writeProbes retires a record's current probes and writes the action's
// questions in their place (a no-answer probe has no record).
func writeProbes(b *memory.Batch, f Action) ([]string, error) {
	write, err := b.WriteID()
	if err != nil {
		return nil, err
	}
	if f.RecordID != "" {
		if _, err := b.Exec("UPDATE probe_questions SET retired_write = ? WHERE record_id = ? AND retired_write IS NULL", write, f.RecordID); err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, q := range f.Questions {
		id := memory.NewID("probe")
		if _, err := b.Exec("INSERT INTO probe_questions (probe_id, record_id, question, write_id) VALUES (?, ?, ?, ?)", id, nullable(f.RecordID), q, write); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if f.RecordID == "" {
		// No-answer probes have no record to retire them with: the oldest
		// beyond the cap retire, so they can't pile up.
		if _, err := b.Exec(`UPDATE probe_questions SET retired_write = ? WHERE record_id IS NULL AND retired_write IS NULL AND probe_id NOT IN
			(SELECT probe_id FROM probe_questions WHERE record_id IS NULL AND retired_write IS NULL ORDER BY rowid DESC LIMIT ?)`, write, MaxNoAnswerProbes); err != nil {
			return nil, err
		}
	}
	return ids, nil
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
	if n.Kind == KindRemoveChaincode {
		// A removal is its chain code and that chain code's newest
		// citation when proposed: a declined one returns only when its
		// citations change.
		raw, _ := json.Marshal(Action{Kind: n.Kind, ChaincodeID: n.ChaincodeID, NewestCitation: n.NewestCitation})
		return string(raw)
	}
	k := Action{Kind: n.Kind, RecordID: n.RecordID, ContentHeads: n.ContentHeads, VisibilityHeads: n.VisibilityHeads, MoveHeads: n.MoveHeads, Scope: n.Scope}
	switch n.Kind {
	case KindRevise:
		k.Summary, k.Body = n.Summary, n.Body
	case KindNote:
		k.Reason = n.Reason // a note is its text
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
	if a.Kind == KindRevise || a.Kind == KindState {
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

// NewestFirst orders proposal IDs by the write that created each, newest
// first (proposal IDs are random, so their own order says nothing of age):
// bounty_prime keeps the newest open proposals when its budget cuts some
// (#393 review).
func NewestFirst(m *memory.Service, ids []string) ([]string, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	rank := map[string]int64{}
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		q := "SELECT p.proposal_id, w.rowid FROM proposals p JOIN writes w ON w.write_id = p.created_write WHERE p.proposal_id IN (?" + strings.Repeat(", ?", len(chunk)-1) + ")"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := store.DB().Reader().Query(q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var at int64
			if err := rows.Scan(&id, &at); err != nil {
				rows.Close()
				return nil, err
			}
			rank[id] = at
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	out := slices.Clone(ids)
	slices.SortStableFunc(out, func(a, b string) int {
		if c := cmp.Compare(rank[b], rank[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return out, nil
}

// unchanged reports whether a proposal's target still has the heads it was
// made on.
func unchanged(m *memory.Service, p Proposal) (bool, error) {
	if p.Action.Kind == KindRemoveChaincode {
		// Lapsed once cited, removed, cited differently or captured again
		// since.
		st, err := m.RemovalState(p.Action.ChaincodeID)
		if err != nil {
			return false, err
		}
		return st.Exists && !st.Removed && !st.Cited && st.NewestCitation == p.Action.NewestCitation && st.LatestCapture == p.Action.LatestCapture, nil
	}
	if p.Action.RecordID == "" {
		return true, nil // a note on no record
	}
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
			case KindFile:
				if err := b.RequireBounty(*p.Action.Scope); err != nil {
					return err
				}
				mv, err := b.Move(memory.MoveWrite{RecordID: p.Action.RecordID, Scope: *p.Action.Scope, ContentHeads: p.Action.ContentHeads,
					MoveHeads: append([]string{}, p.Action.MoveHeads...), Reason: reason})
				if errors.Is(err, memory.ErrStaleHeads) {
					// Its moves changed since: the proposal lapses.
					state, out.ID = "lapsed", ""
					break
				}
				if err != nil {
					return err
				}
				out.ID = mv.ID
			case KindNote:
				// A finding with no action: the decision is the record.
			case KindRemoveChaincode:
				// A hide since 3.4 (#415): text and snapshot are kept.
				event, err := b.HideChaincode(p.Action.ChaincodeID, reason)
				if errors.Is(err, memory.ErrStaleHeads) {
					// Cited, removed or hidden since: the proposal lapses.
					state = "lapsed"
					break
				}
				if err != nil {
					return err
				}
				out.ID = event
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

// revertMoves moves each record a job filed back where it was, when the
// job's move is still its only move head.
func revertMoves(m *memory.Service, store *memory.Store, jobID, outcome string) ([]Reverted, error) {
	rows, err := store.DB().Reader().Query(`SELECT mv.move_id, mv.record_id FROM json_each(?, '$.applied') a JOIN record_moves mv ON mv.move_id = a.value ORDER BY mv.move_id`, outcome)
	if err != nil {
		return nil, err
	}
	type pair struct{ move, record string }
	var moves []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.move, &p.record); err != nil {
			rows.Close()
			return nil, err
		}
		moves = append(moves, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []Reverted
	for _, mv := range moves {
		r := Reverted{RecordID: mv.record, Kind: "move", Move: mv.move}
		err := m.Batch(func(b *memory.Batch) error {
			page, err := m.HistoryPage(mv.record, 0, 1)
			if err != nil {
				return err
			}
			v, err := m.VisibilityHistory(mv.record, 0, 1)
			if err != nil {
				return err
			}
			var from []memory.Scope
			var observed []string
			for _, e := range page.Moves {
				if e.ID == mv.move {
					from, observed = e.From, e.Observed
				}
				if len(page.MoveHeads) == 1 && e.ID == page.MoveHeads[0] && e.Reason == "revert upkeep job "+jobID {
					r.By, r.Already = e.ID, true
				}
			}
			if r.Already {
				return nil
			}
			if !slices.Equal(page.MoveHeads, []string{mv.move}) || len(from) != 1 {
				r.Note = "moved again since: left as it is"
				return nil
			}
			// As for a revision: corrected since, or now the user's own, it
			// stays where it is.
			if !slices.Equal(sorted(v.State.ContentHeads), sorted(observed)) {
				r.Note = "changed since: left as it is"
				return nil
			}
			hist, err := m.History(mv.record)
			if err != nil {
				return err
			}
			for _, h := range hist {
				if len(v.State.ContentHeads) == 1 && h.ID == v.State.ContentHeads[0] && protected(h) {
					r.Note = "the user's own record now: left as it is"
					return nil
				}
			}
			back, err := b.Move(memory.MoveWrite{RecordID: mv.record, Scope: from[0], ContentHeads: v.State.ContentHeads, MoveHeads: []string{mv.move}, Reason: "revert upkeep job " + jobID})
			if err != nil {
				return err
			}
			r.By = back.ID
			return nil
		})
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Reverted is what Revert did for one fix of a job.
type Reverted struct {
	RecordID string `json:"record_id"`
	// Revision is the job's revision; By is the correction that undid it,
	// empty when the record changed since and was left as is.
	// Kind is what the job applied: a revision, a move or a label.
	Kind     string `json:"kind"`
	Revision string `json:"revision_id,omitempty"`
	Move     string `json:"move_id,omitempty"`
	Label    string `json:"label_id,omitempty"`
	// Item is a puck piece whose context label the job wrote.
	Item string `json:"item_id,omitempty"`
	// Link is a link a link job applied (#407).
	Link string `json:"link_id,omitempty"`
	By   string `json:"reverted_by,omitempty"`
	// Already marks one an earlier revert undid.
	Already bool `json:"already_reverted,omitempty"`
	// Note says why one was left as it is.
	Note string `json:"note,omitempty"`
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// Revert undoes what a job applied (`mandalore upkeep revert`): each
// revision that is still its record's only current head is superseded by a
// correction with the content it replaced, and each record it filed is
// moved back while that move is its only move head. A record changed
// since, a new record (withdraw it to undo) and a bounty's name are left
// as they are and listed with a note. A link job's links are withdrawn
// as memory_link's withdraw_job withdraws them.
func Revert(m *memory.Service, jobID string) ([]Reverted, error) {
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	var outcome sql.NullString
	var jobType string
	err = store.DB().Reader().QueryRow("SELECT type, outcome FROM droid_jobs WHERE job_id = ?", jobID).Scan(&jobType, &outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoJob
	}
	if err != nil {
		return nil, err
	}
	if jobType == TypeLink {
		// A link job applied links only: withdraw_job's rules (#407).
		return revertLinks(m, jobID, false)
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
		r := Reverted{RecordID: f.record, Kind: "revision", Revision: f.revision}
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
			if previous.ID == "" && len(fix.Supersedes) == 0 {
				r.Note = "a new record: withdraw it to undo it"
				return nil
			}
			if !slices.Equal(v.State.ContentHeads, []string{f.revision}) || previous.ID == "" {
				r.Note = "changed since: left as it is"
				// Reverted already, by an earlier run, or changed since.
				for _, h := range hist {
					if len(v.State.ContentHeads) == 1 && h.ID == v.State.ContentHeads[0] && h.ChangeReason == "revert upkeep job "+jobID {
						r.By, r.Already, r.Note = h.ID, true, ""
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
	moves, err := revertMoves(m, store, jobID, cmpOr(outcome.String, "{}"))
	if err != nil {
		return out, err
	}
	out = append(out, moves...)
	// A bounty's name has no earlier one to go back to.
	labels, err := store.DB().Reader().Query(`SELECT l.label_id FROM json_each(?, '$.applied') a JOIN bounty_labels l ON l.label_id = a.value ORDER BY l.label_id`,
		cmpOr(outcome.String, "{}"))
	if err != nil {
		return out, err
	}
	defer labels.Close()
	for labels.Next() {
		var id string
		if err := labels.Scan(&id); err != nil {
			return out, err
		}
		out = append(out, Reverted{Kind: "label", Label: id, Note: "a bounty's name stays: rename it with bounty_save"})
	}
	if err := labels.Err(); err != nil {
		return out, err
	}
	pieceLabels, err := revertPieceLabels(m, jobID, cmpOr(outcome.String, "{}"))
	return append(out, pieceLabels...), err
}

// revertPieceLabels withdraws each context label a findability job wrote
// (an empty label, so the piece waits for a new one), while it is still
// its piece's latest; a piece labelled again since, or whose block
// changed, is left as it is.
func revertPieceLabels(m *memory.Service, jobID, outcome string) ([]Reverted, error) {
	var o struct {
		Labels []string `json:"labels"`
	}
	_ = json.Unmarshal([]byte(outcome), &o)
	out := []Reverted{}
	if len(o.Labels) == 0 {
		return out, nil
	}
	// The pieces the job was offered: their class and the version labelled.
	store, err := m.Store()
	if err != nil {
		return nil, err
	}
	var inputs string
	if err := store.DB().Reader().QueryRow("SELECT inputs FROM droid_jobs WHERE job_id = ?", jobID).Scan(&inputs); err != nil {
		return nil, err
	}
	offered := pieces(&Job{Inputs: json.RawMessage(inputs)})
	for _, item := range o.Labels {
		owner, n, _ := strings.Cut(item, "#")
		chunk, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		p, ok := offered[item]
		if !ok {
			p = memory.Piece{ItemID: item, BlockID: owner, Chunk: chunk}
		}
		// The label's key: a puck piece's block, an attachment piece's
		// version, a chain-code piece's chain code.
		key := p.BlockID
		switch p.Class {
		case searchindex.ClassAttachment:
			key = p.VersionID
		case searchindex.ClassChaincode:
			key = p.OwnerID
		}
		r := Reverted{Kind: "context-label", Item: item}
		err = m.Batch(func(b *memory.Batch) error {
			type row struct {
				label string
				job   sql.NullString
				order int64
			}
			rows, err := b.Query(`SELECT l.label, w.job_id, w.rowid FROM context_labels l JOIN writes w ON w.write_id = l.write_id
				WHERE l.owner_id = ? AND l.chunk = ? ORDER BY w.rowid DESC LIMIT 2`, key, chunk)
			if err != nil {
				return err
			}
			var latest []row
			for rows.Next() {
				var x row
				if err := rows.Scan(&x.label, &x.job, &x.order); err != nil {
					rows.Close()
					return err
				}
				latest = append(latest, x)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			switch {
			case len(latest) == 0:
				return nil
			case latest[0].label == "" && len(latest) == 2 && latest[1].job.String == jobID:
				r.Already = true // this job's label, withdrawn
				return nil
			case latest[0].job.String != jobID:
				r.Note = "labelled again since: left as it is"
				return nil
			}
			switch p.Class {
			case searchindex.ClassAttachment:
				var current string
				if err := b.QueryRow(`SELECT v.version_id FROM attachment_versions v WHERE v.attachment_id = ?
					AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id)`, p.OwnerID).Scan(&current); err != nil {
					return err
				}
				if current != p.VersionID {
					r.Note = "the attachment changed since: its label no longer counts"
					return nil
				}
			case searchindex.ClassChaincode:
				var removed bool
				if err := b.QueryRow("SELECT EXISTS (SELECT 1 FROM chaincode_removals WHERE chaincode_id = ?)", p.OwnerID).Scan(&removed); err != nil {
					return err
				}
				if removed {
					r.Note = "the chain code was removed: its label no longer counts"
					return nil
				}
				if st, err := m.RemovalState(p.OwnerID); err != nil {
					return err
				} else if st.Hidden {
					r.Note = "the chain code is hidden: its label stays for when it is unhidden"
					return nil
				}
			default:
				var versionOrder int64
				if err := b.QueryRow(`SELECT v.version_id, w.rowid FROM block_versions v JOIN writes w ON w.write_id = v.write_id WHERE v.block_id = ?
					AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)`, p.BlockID).Scan(&p.VersionID, &versionOrder); err != nil {
					return err
				}
				if latest[0].order < versionOrder {
					r.Note = "the block changed since: its label no longer counts"
					return nil
				}
			}
			if err := b.ClearPieceLabel(p); err != nil {
				return err
			}
			r.By = "withdrawn"
			return nil
		})
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Trigger cadences and sizes (11-droid.md, first jobs).
const (
	// TidyEvery and UpkeepEvery are how often one bounty may be tidied or
	// have its state rewritten; ProbesEvery how often a probe-questions job
	// is queued; AuditEvery the audit's week.
	TidyEvery   = 24 * time.Hour
	UpkeepEvery = 24 * time.Hour
	ProbesEvery = 24 * time.Hour
	AuditEvery  = 7 * 24 * time.Hour
	// UpkeepEntries is how many journal entries since a bounty's state
	// record last changed queue bounty-upkeep.
	UpkeepEntries = 5
	// ProbeBatch is how many records one probe-questions job covers.
	ProbeBatch = 20
)

// Triggers decide when each job is due. Scan reads only the revisions and
// journal entries added since the last scan, by rowid, and keeps what each
// trigger needs, so a scan costs the new writes, not the signet. A restart
// scans everything once.
type Triggers struct {
	revisions, journal int64
	// tidy: each bounty's latest record written by anyone but a droid job.
	tidy map[string]int64
	// state: each bounty's latest project-state revision; entries: its
	// journal entries' times since then.
	state   map[string]int64
	entries map[string][]int64
	// probes: records new or revised by anyone but a droid job, waiting
	// for probe questions: the latest such revision's rowid and time.
	probes map[string]probeWait
}

type probeWait struct{ rowid, at int64 }

// Scan reads the writes added since the last scan. It only reads, so it
// runs outside the signet's lock.
func (t *Triggers) Scan(m *memory.Service) error {
	if t.tidy == nil {
		t.tidy, t.state, t.entries, t.probes = map[string]int64{}, map[string]int64{}, map[string][]int64{}, map[string]probeWait{}
	}
	store, err := m.Store()
	if err != nil {
		return err
	}
	db := store.DB().Reader()
	rows, err := db.Query(`SELECT r.rowid, r.record_id, rec.kind, rec.saved_scope, w.at, w.job_id IS NULL FROM revisions r
		JOIN writes w ON w.write_id = r.write_id JOIN records rec ON rec.record_id = r.record_id
		WHERE r.rowid > ? ORDER BY r.rowid`, t.revisions)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rowid, at int64
		var record, kind, scope string
		var ours bool
		if err := rows.Scan(&rowid, &record, &kind, &scope, &at, &ours); err != nil {
			rows.Close()
			return err
		}
		t.revisions = rowid
		bounty := !strings.HasPrefix(scope, "signet:")
		if ours && bounty {
			t.tidy[scope] = max(t.tidy[scope], at)
		}
		if kind == "project-state" && bounty {
			t.state[scope] = max(t.state[scope], at)
		}
		if ours {
			t.probes[record] = probeWait{rowid, at}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	rows, err = db.Query(`SELECT j.rowid, j.scope, w.at FROM journal_entries j JOIN writes w ON w.write_id = j.write_id
		WHERE j.rowid > ? AND j.scope IS NOT NULL ORDER BY j.rowid`, t.journal)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rowid, at int64
		var scope string
		if err := rows.Scan(&rowid, &scope, &at); err != nil {
			return err
		}
		t.journal = rowid
		t.entries[scope] = append(t.entries[scope], at)
	}
	return rows.Err()
}

// Queued counts the jobs Queue queued, by type.
type Queued map[string]int

// Queue queues each job that is due. The jobs that may propose (tidy,
// bounty-upkeep, organisation-audit) wait while the signet's open
// proposals are at the limit (11-droid.md, limits); probe-questions
// doesn't propose.
func (t *Triggers) Queue(m *memory.Service, limits Limits, now time.Time) (Queued, error) {
	out := Queued{}
	store, err := m.Store()
	if err != nil {
		return out, err
	}
	db := store.DB().Reader()
	last := func(jobType, scope string) (int64, bool, error) {
		var at sql.NullInt64
		err := db.QueryRow("SELECT max(created_at) FROM droid_jobs WHERE type = ? AND scope IS ?", jobType, nullable(scope)).Scan(&at)
		return at.Int64, at.Valid, err
	}
	enqueue := func(jobType, scope string, inputs any) error {
		queued, err := Enqueue(m, jobType, scope, inputs, now)
		if queued {
			out[jobType]++
		}
		return err
	}
	var open int
	if err := db.QueryRow("SELECT count(*) FROM proposals WHERE state = 'open'").Scan(&open); err != nil {
		return out, err
	}
	proposing := open < limits.OpenProposals
	// A bounty's trigger is spent only by a job that finishes done; a
	// failed job's part of it (the writes before the job was created)
	// comes back RetryAfter after the failure (#413).
	var hist map[[2]string]jobHistory
	if len(t.tidy)+len(t.entries) > 0 {
		if hist, err = bountyJobs(db); err != nil {
			return out, err
		}
	}
	retry := nanos(now.Add(-RetryAfter))
	for scope, latest := range t.tidy {
		h := hist[[2]string{TypeTidy, scope}]
		switch {
		case latest <= h.done:
			delete(t.tidy, scope) // tidied since
		case !proposing || h.newest > nanos(now.Add(-TidyEvery)) || h.waiting(latest, retry):
			// Not due yet.
		default:
			if err := enqueue(TypeTidy, scope, map[string]any{}); err != nil {
				return out, err
			}
		}
	}
	for scope, times := range t.entries {
		h := hist[[2]string{TypeBountyUpkeep, scope}]
		since := slices.DeleteFunc(times, func(at int64) bool { return at <= t.state[scope] || at <= h.done })
		t.entries[scope] = since
		due := slices.DeleteFunc(slices.Clone(since), func(at int64) bool { return h.waiting(at, retry) })
		if len(due) < UpkeepEntries || !proposing || h.newest > nanos(now.Add(-UpkeepEvery)) {
			continue
		}
		if err := enqueue(TypeBountyUpkeep, scope, map[string]any{"journal_entries": len(since)}); err != nil {
			return out, err
		}
	}
	if proposing {
		at, ok, err := last(TypeOrganisationAudit, "")
		if err != nil {
			return out, err
		}
		if !ok || at <= nanos(now.Add(-AuditEvery)) {
			// Only when due: is there anything to audit?
			var records int
			if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM records)").Scan(&records); err != nil {
				return out, err
			}
			candidates, err := auditCandidates(m, db, now)
			if err != nil {
				return out, err
			}
			if records == 1 || len(candidates) > 0 {
				inputs := map[string]any{}
				if len(candidates) > 0 {
					inputs["removal_candidates"] = candidates
				}
				if err := enqueue(TypeOrganisationAudit, "", inputs); err != nil {
					return out, err
				}
			}
		}
	}
	// Findability: the oldest pieces with no label not offered lately,
	// puck pieces first, then attachment and chain-code pieces, when due.
	if at, ok, err := last(TypeFindability, ""); err != nil {
		return out, err
	} else if !ok || at <= nanos(now.Add(-FindabilityEvery)) {
		offered := map[string]bool{}
		rows, err := db.Query(`SELECT (i.value ->> '$.item_id') || '@' || (i.value ->> '$.version_id') FROM droid_jobs j, json_each(j.inputs, '$.items') i
			WHERE j.type = ? AND j.created_at > ?`, TypeFindability, nanos(now.Add(-FindabilityRest)))
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var id sql.NullString
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return out, err
			}
			offered[id.String] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		items, err := m.UnlabelledPieces(FindabilityBatch, FindabilityBytes, offered)
		if err != nil {
			return out, err
		}
		if len(items) > 0 {
			if err := enqueue(TypeFindability, "", map[string]any{"items": items}); err != nil {
				return out, err
			}
		}
	}
	if len(t.probes) > 0 {
		at, ok, err := last(TypeProbeQuestions, "")
		if err != nil {
			return out, err
		}
		if !ok || at <= nanos(now.Add(-ProbesEvery)) {
			// A record whose current probes are newer than its last change
			// has them (a restart's rescan marks every record again).
			probed := map[string]int64{}
			rows, err := db.Query(`SELECT p.record_id, max(w.at) FROM probe_questions p JOIN writes w ON w.write_id = p.write_id
				WHERE p.retired_write IS NULL AND p.record_id IS NOT NULL GROUP BY p.record_id`)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var id string
				var at int64
				if err := rows.Scan(&id, &at); err != nil {
					rows.Close()
					return out, err
				}
				probed[id] = at
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return out, err
			}
			// A record is spent only by a probe job that finishes done; a
			// failed job's records come back RetryAfter after the failure
			// (#413).
			oldest := int64(math.MaxInt64)
			for _, w := range t.probes {
				oldest = min(oldest, w.at)
			}
			jobs, err := probeJobs(db, oldest)
			if err != nil {
				return out, err
			}
			retry := nanos(now.Add(-RetryAfter))
			var items []string
			for id, w := range t.probes {
				h := jobs[id]
				if at, ok := probed[id]; ok && at >= w.at || w.at <= h.done {
					delete(t.probes, id)
					continue
				}
				if !h.waiting(w.at, retry) {
					items = append(items, id)
				}
			}
			// Newest first, so a new record never waits behind a backlog.
			slices.SortFunc(items, func(a, b string) int { return cmp.Compare(t.probes[b].rowid, t.probes[a].rowid) })
			items = items[:min(len(items), ProbeBatch)]
			if len(items) == 0 {
				return out, nil
			}
			if err := enqueue(TypeProbeQuestions, "", map[string]any{"items": items}); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// RetryAfter is how long a failed tidy, bounty-upkeep or probe-questions
// job's part of its trigger waits before it is due again (#413): a job
// that always fails is tried at most once a day, not at every pass.
const RetryAfter = 24 * time.Hour

// jobHistory is what a trigger reads of earlier jobs: when the newest
// was created, the newest done one, and the newest failed one's creation
// and failure (0 for none).
type jobHistory struct{ newest, done, failedCreated, failed int64 }

// waiting reports whether a write at this time is part of a job that
// failed less than RetryAfter ago (retry is now less RetryAfter): written
// before that job was created, and in no later done job.
func (h jobHistory) waiting(at, retry int64) bool {
	return at <= h.failedCreated && h.failed > retry
}

// bountyJobs reads every tidy and bounty-upkeep job's history, by type
// and bounty, in one grouped query per upkeep pass that has a trigger.
const bountyJobsQuery = `SELECT type, scope, max(created_at),
		coalesce(max(CASE WHEN state = 'done' THEN created_at END), 0),
		coalesce(max(CASE WHEN state = 'failed' THEN created_at END), 0),
		coalesce(max(CASE WHEN state = 'failed' THEN finished_at END), 0)
		FROM droid_jobs WHERE type IN (?, ?) GROUP BY type, scope`

// BountyJobsQuery is bountyJobs' query and arguments, for timing.
func BountyJobsQuery() (string, []any) { return bountyJobsQuery, []any{TypeTidy, TypeBountyUpkeep} }

func bountyJobs(db *sql.DB) (map[[2]string]jobHistory, error) {
	rows, err := db.Query(bountyJobsQuery, TypeTidy, TypeBountyUpkeep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]jobHistory{}
	for rows.Next() {
		var jobType string
		var scope sql.NullString
		var h jobHistory
		if err := rows.Scan(&jobType, &scope, &h.newest, &h.done, &h.failedCreated, &h.failed); err != nil {
			return nil, err
		}
		out[[2]string{jobType, scope.String}] = h
	}
	return out, rows.Err()
}

// probeJobs reads, for each record in a probe-questions job created at or
// after since, that record's job history.
func probeJobs(db *sql.DB, since int64) (map[string]jobHistory, error) {
	rows, err := db.Query(`SELECT i.value, max(j.created_at),
		coalesce(max(CASE WHEN j.state = 'done' THEN j.created_at END), 0),
		coalesce(max(CASE WHEN j.state = 'failed' THEN j.created_at END), 0),
		coalesce(max(CASE WHEN j.state = 'failed' THEN j.finished_at END), 0)
		FROM droid_jobs j, json_each(j.inputs, '$.items') i WHERE j.type = ? AND j.created_at >= ? GROUP BY i.value`, TypeProbeQuestions, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]jobHistory{}
	for rows.Next() {
		var id string
		var h jobHistory
		if err := rows.Scan(&id, &h.newest, &h.done, &h.failedCreated, &h.failed); err != nil {
			return nil, err
		}
		out[id] = h
	}
	return out, rows.Err()
}

// UnclaimedFor is how long a queued job may wait before health warns that
// no droid is claiming.
const UnclaimedFor = 3 * 24 * time.Hour

// Backlog is the queue's state for health and signet_status.
type Backlog struct {
	Queued int `json:"queued"`
	Leased int `json:"leased"`
	// Failed counts jobs failed in the last week (three leases, each
	// lapsed or released, without a report).
	Failed int `json:"failed_last_week"`
	// Unclaimed counts jobs queued for longer than UnclaimedFor and never
	// leased.
	Unclaimed int `json:"unclaimed_3_days"`
	Open      int `json:"open_proposals"`
	// Unlabelled counts puck pieces waiting for a findability label;
	// UnlabelledByClass counts every class's (puck, attachment, chaincode).
	Unlabelled        int            `json:"unlabelled_puck_pieces"`
	UnlabelledByClass map[string]int `json:"unlabelled_pieces"`
	// OpenByType counts queued and leased jobs by type, with the oldest's
	// age; LinkHeldBack counts records held back after failed link jobs
	// (#407).
	OpenByType   map[string]OpenJobs `json:"open_by_type"`
	LinkHeldBack int                 `json:"link_records_held_back"`
}

// OpenJobs is one job type's queued and leased jobs.
type OpenJobs struct {
	Open int `json:"open"`
	// OldestAge is the oldest open job's age in seconds.
	OldestAge int64 `json:"oldest_age_seconds"`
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
		(SELECT count(*) FROM droid_jobs WHERE state = 'queued' AND lease_count = 0 AND created_at <= ?),
		(SELECT count(*) FROM proposals WHERE state = 'open')`, nanos(now.Add(-7*24*time.Hour)), nanos(now.Add(-UnclaimedFor))).Scan(&b.Queued, &b.Leased, &b.Failed, &b.Unclaimed, &b.Open)
	if err != nil {
		return b, err
	}
	// Every type is listed, with zeros when none is open, so a runner
	// reading one type's count finds 0 rather than nothing (code review L4).
	b.OpenByType = map[string]OpenJobs{}
	for _, t := range Types() {
		b.OpenByType[t] = OpenJobs{}
	}
	rows, err := store.DB().Reader().Query("SELECT type, count(*), min(created_at) FROM droid_jobs WHERE state IN ('queued','leased') GROUP BY type ORDER BY type")
	if err != nil {
		return b, err
	}
	for rows.Next() {
		var t string
		var o OpenJobs
		var oldest int64
		if err := rows.Scan(&t, &o.Open, &oldest); err != nil {
			rows.Close()
			return b, err
		}
		o.OldestAge = max(int64(now.Sub(time.Unix(0, oldest))/time.Second), 0)
		b.OpenByType[t] = o
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return b, err
	}
	if b.LinkHeldBack, err = LinkHeldBack(m, now); err != nil {
		return b, err
	}
	b.UnlabelledByClass, err = m.UnlabelledPieceCounts()
	b.Unlabelled = b.UnlabelledByClass["puck"]
	return b, err
}

// Removal candidates an audit lists (the plan's deviation on proposals):
// at most AuditCandidates, oldest first, within AuditCandidateBytes of
// input, leaving out any with an open or declined proposal naming its
// newest citation.
const (
	AuditCandidates     = 20
	AuditCandidateBytes = 8 << 10
)

func auditCandidates(m *memory.Service, db *sql.DB, now time.Time) ([]memory.RemovalCandidate, error) {
	// The chain codes of removals the user declined, or still open from
	// before 3.4: never offered again. The table is frozen (no proposals
	// are made since 3.4), so this is one read of a small, fixed set.
	rows, err := db.Query(`SELECT DISTINCT action ->> '$.chaincode_id' FROM proposals
		WHERE state IN ('open', 'declined') AND action ->> '$.kind' = ?`, KindRemoveChaincode)
	if err != nil {
		return nil, err
	}
	declined := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		declined = append(declined, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	all, err := m.RemovalCandidates(now, AuditCandidates, declined)
	if err != nil {
		return nil, err
	}
	out := []memory.RemovalCandidate{}
	size := 0
	for _, c := range all {
		raw, _ := json.Marshal(c)
		if size += len(raw); size > AuditCandidateBytes {
			break
		}
		out = append(out, c)
	}
	return out, nil
}

// removalCandidates are an audit job's listed candidates, by chain code.
func removalCandidates(job *Job) map[string]bool {
	var in struct {
		Candidates []memory.RemovalCandidate `json:"removal_candidates"`
	}
	_ = json.Unmarshal(job.Inputs, &in)
	out := map[string]bool{}
	for _, c := range in.Candidates {
		out[c.ChaincodeID] = true
	}
	return out
}

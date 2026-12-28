package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// The droid (docs/design/3.0/11-droid.md): an installation the owner marks
// with the droid role claims upkeep jobs and reports them; since 3.4 its
// changes apply directly, each carrying its job's ID (#415).

// Installation roles (installations.role in server.db).
const (
	RoleAgent = "agent"
	RoleDroid = "droid"
)

// Droid reports whether the client is a droid installation.
func (c Client) Droid() bool { return c.Role == RoleDroid }

// droidTools are a droid's own tools; ordinary writes are refused to a
// droid, listed or not, so its writes always pass the report's checks and
// carry its job's ID (and it never decides a proposal).
var droidTools = []string{"droid_claim", "droid_report"}

// DroidConfig sets the droid's limits within droid.MaxLimits.
type DroidConfig struct {
	Limits droid.Limits `json:"limits"`
}

// limits are the configured limits, each one not set taking the design's.
func (c *DroidConfig) limits() droid.Limits {
	l := droid.DefaultLimits
	if c == nil {
		return l
	}
	for _, f := range []struct{ set, into *int }{{&c.Limits.Revisions, &l.Revisions}, {&c.Limits.Proposals, &l.Proposals},
		{&c.Limits.BountyDaily, &l.BountyDaily}, {&c.Limits.OpenProposals, &l.OpenProposals}, {&c.Limits.SignetDaily, &l.SignetDaily}} {
		if *f.set != 0 {
			*f.into = *f.set
		}
	}
	return l
}

func (c *DroidConfig) validate() error {
	if c == nil {
		return nil
	}
	return c.limits().Validate()
}

// ClaimInput is droid_claim's input.
type ClaimInput struct {
	Types []string `json:"types,omitempty" jsonschema:"The job types this droid handles; omitted means every type this server runs. A claim returns only these types."`
}

// ClaimResult is droid_claim's result: a job, or none queued.
type ClaimResult struct {
	Job          *droid.Job `json:"job"`
	Instructions string     `json:"instructions,omitempty"`
}

// ReportInput is droid_report's input.
type ReportInput struct {
	JobID   string         `json:"job_id"`
	Actions []droid.Action `json:"actions"`
	Release bool           `json:"release,omitempty" jsonschema:"Give the job back unfinished, with actions: []."`
}

// DecideInput is proposal_decide's input.
type DecideInput struct {
	ProposalID string `json:"proposal_id"`
	Decision   string `json:"decision" jsonschema:"accept or decline: the user's answer."`
}

// droidInstructions are a job type's instructions, from the Creed's droid
// section.
var droidInstructions = map[string]string{
	droid.TypeBountyUpkeep: "Keep one bounty's state current from its journal, reading with bounty_prime, search and get. Report a state action that writes the bounty's project-state record " +
		"(or corrects it, naming its current revision IDs) from the journal entries since it last changed; a file action for each signet-wide record that clearly belongs in this bounty " +
		"(its current revision and move IDs); and a describe action if the bounty has no name: a file or state action into an unnamed bounty is refused, with the whole report, unless the same report describes it. " +
		"Where several bounties could fit a record, file nothing and report a note (its reason states the finding). Correcting a state record the user directed needs evidence (droid_report says what). " +
		"Each action is applied as you report it, carrying this job's ID; the owner can revert the job.",
	droid.TypeOrganisationAudit: "Audit how the signet is organised, reading with bounty_list, bounty_prime, search and get. Report a note for each catch-all bounty, " +
		"near-duplicate bounty names, or other finding (with the record it concerns and its current revision IDs, if one); a file action, naming the bounty, for each signet-wide record that clearly belongs in a named bounty; " +
		"and a withdraw action for a record that is plainly a duplicate or obsolete (withdrawing the user's own needs evidence). " +
		"For each chain code in the inputs' removal_candidates (nothing current cites them), report remove_chaincode with its chaincode_id and a reason, unless get shows a reason to keep it: it hides the chain code, keeping its text and snapshot. " +
		"Each action is applied as you report it, carrying this job's ID; the owner can revert the job.",
	droid.TypeProbeQuestions: "Write probe questions for the records in the job's inputs, reading each with get. For each record, a probe action with 1–5 questions it answers, in other words " +
		"than the record's own; optionally a probe action without a record holding near-miss questions no record answers. They test this signet's retrieval privately.",
	droid.TypeFindability: "Label the pieces in the job's inputs (attachment and chain-code text), each given with a title and its text: for each, a label action with its item_id and one line " +
		"(at most 256 bytes) saying what the piece is about, in words someone searching for it would use that the text itself may not. Labels help search find the piece; they change nothing else.",
	droid.TypeTidy: "Tidy one bounty: find duplicates, contradictions, stale project-state records and supersessions nobody marked, reading with get, search and bounty_prime. " +
		"Report a revise action for a record a newer one replaces, saying which; a withdraw action for a duplicate or replaced record (with its visibility heads); and a note (its reason states the finding) " +
		"for anything you can't settle, such as a contradiction. Name each record's current revision IDs. A revise or withdraw of the user's own record (basis user-direction, or a decision or preference) " +
		"names evidence: newer records the user or an agent wrote that show it outdated or contradicted. Each action is applied as you report it, carrying this job's ID; the owner can revert the job. Write nothing else.",
	droid.TypeLink: droid.LinkInstructions(),
}

// maxReportBytes bounds droid_report's input: below the 64 KiB MCP body
// bound less the JSON-RPC envelope, so a report at the limit still
// arrives (#407: a link report holds up to 100 actions).
const maxReportBytes = 60 << 10

// claimSizeJob is a link job as large as a claim can show one: a job ID,
// a lease time at its longest, and the largest limits, so a job's inputs
// measured in it give the claim's whole result size.
var claimSizeJob = func() droid.Job {
	j := droid.Job{ID: "job-" + strings.Repeat("0", 32), Type: droid.TypeLink, Allowed: droid.Allowed(droid.TypeLink),
		LeaseUntil: time.Date(2999, 12, 31, 23, 59, 59, 999999999, time.FixedZone("", -(9*3600+30*60)))}
	j.Limits.Revisions, j.Limits.Proposals = droid.MaxLimits.Revisions, droid.MaxLimits.Proposals
	return j
}()

// claimBytes is the size of droid_claim's result text for a link job with
// these inputs, as result() writes it.
func claimBytes(inputs []byte) int {
	j := claimSizeJob
	j.Inputs = inputs
	b, err := json.Marshal(api.Success(ClaimResult{Job: &j, Instructions: droidInstructions[droid.TypeLink]}))
	if err != nil {
		return math.MaxInt
	}
	return len(b)
}

// queueLinks queues link jobs for the signet (droid.QueueLinks): it reads
// with no server lock held, waiting before each record's candidate
// search while a prompt lookup is in flight, then takes the signet's
// lock only for the insert. The caller must not hold s.mu. One run goes
// at a time. A claim's run (fromClaim) doesn't wait for another: it
// returns at once if a run is going or a link job is queued, and builds
// at most one job, so the claim's call stays short; the claim takes
// whatever is queued.
func (s *signet) queueLinks(ctx context.Context, fromClaim bool) (int, error) {
	if !fromClaim {
		s.linkQueueMu.Lock()
	} else if !s.linkQueueMu.TryLock() {
		return 0, nil
	}
	defer s.linkQueueMu.Unlock()
	q := droid.LinkQueue{ClaimBytes: claimBytes, Locked: func(fn func() error) error {
		// Writes in the process are serialised by the signet's lock; the
		// insert holds it for milliseconds.
		s.mu.Lock()
		defer s.mu.Unlock()
		return fn()
	}}
	room := &walRoom{path: s.config.Database}
	q.Yield = func() error {
		if err := ctx.Err(); err != nil || s.server == nil {
			return err
		}
		if err := s.server.yieldToLookups(ctx); err != nil {
			return err
		}
		if fromClaim {
			// A claim builds one job, a few reads: too few to hold the WAL,
			// and the claim's call stays short.
			return nil
		}
		return room.wait(ctx)
	}
	if fromClaim {
		if queued, err := droid.LinkQueued(s.memory); err != nil || queued {
			return 0, err
		}
		// Only the job this claim takes: the backlog is the upkeep's.
		q.MaxJobs = 1
	}
	return droid.QueueLinks(s.memory, q, s.now())
}

// beforeClaim runs before dispatch takes the signet's lock, for a droid
// that may write (L7: never for another client): when its claim takes
// link jobs and none is queued, it queues the next ones, so a runner that
// drains the queue doesn't wait for the hourly upkeep. It holds no server
// lock while it reads, and never waits for another queue run. A failure
// leaves the claim to find what is queued.
func (s *signet) beforeClaim(ctx context.Context, c Client, raw []byte) {
	if !c.Droid() || !c.CanWrite() {
		return
	}
	var in ClaimInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil || len(in.Types) > 0 && !slices.Contains(in.Types, droid.TypeLink) {
		return
	}
	_, _ = s.queueLinks(ctx, true)
}

func (s *signet) droidLimits() droid.Limits {
	if s.server == nil {
		return droid.DefaultLimits
	}
	return s.server.config.Droid.limits()
}

func (s *signet) now() time.Time {
	if s.server != nil {
		return s.server.now()
	}
	return time.Now()
}

// droidClaim serves droid_claim.
func (s *signet) droidClaim(c Client, raw []byte) api.Envelope {
	var in ClaimInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid droid_claim input.", false)
	}
	types := in.Types
	if len(types) == 0 {
		types = droid.Types()
	}
	job, err := droid.Claim(s.memory, installationKey(c), types, s.droidLimits(), s.now())
	if errors.Is(err, droid.ErrInvalid) {
		return api.Failure("input.invalid", err.Error(), false)
	}
	if err != nil {
		return api.Failure("store.unavailable", "Cannot claim a job; retry later.", true)
	}
	out := ClaimResult{Job: job}
	if job != nil {
		out.Instructions = droidInstructions[job.Type]
	}
	return api.Success(out)
}

// droidReport serves droid_report: the report is checked as a whole and
// applied in one transaction, as the droid with the job's ID in each
// write's provenance.
func (s *signet) droidReport(c Client, raw []byte) api.Envelope {
	var in ReportInput
	if len(raw) > maxReportBytes {
		return api.Failure("input.invalid", fmt.Sprintf("A droid_report is at most %d bytes; shorten the notes or reasons. Nothing was applied; the job stays leased.", maxReportBytes), false)
	}
	if strictjson.Decode(raw, &in, maxReportBytes) != nil || in.JobID == "" {
		return api.Failure("input.invalid", "Invalid droid_report input.", false)
	}
	if in.Release {
		return s.droidRelease(c, in)
	}
	author, err := s.author(c, nil)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	author.JobID = in.JobID
	m, err := s.memory.As(author)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	out, err := droid.Report(m.Typed(), installationKey(c), in.JobID, in.Actions, s.droidLimits(), s.now())
	switch {
	case errors.Is(err, droid.ErrNotLeased), errors.Is(err, droid.ErrNoJob):
		return api.Failure("droid.not_leased", err.Error()+"; claim a job first. Nothing was applied.", false)
	case errors.Is(err, droid.ErrNotAllowed), errors.Is(err, droid.ErrInvalid), errors.Is(err, droid.ErrOverLimit):
		return api.Failure("input.invalid", err.Error()+"; nothing was applied.", false)
	case err != nil:
		return saveFailure(err)
	}
	if len(out.Applied)+len(out.Proposals)+len(out.Links) > 0 {
		s.wrote()
	}
	return api.Success(out)
}

// droidRelease gives a leased job back unfinished (#413): droid_report
// with release, and no actions.
func (s *signet) droidRelease(c Client, in ReportInput) api.Envelope {
	if len(in.Actions) > 0 {
		return api.Failure("input.invalid", "A release takes no actions; report them, or release with none. Nothing was changed.", false)
	}
	out, err := droid.Release(s.memory, installationKey(c), in.JobID, s.now())
	switch {
	case errors.Is(err, droid.ErrNotLeased):
		return api.Failure("droid.not_leased", err.Error()+"; nothing was changed.", false)
	case err != nil:
		return api.Failure("store.unavailable", "Cannot release the job; retry later.", true)
	}
	return api.Success(out)
}

// proposalDecide serves proposal_decide: the user's answer to a proposal
// left open from before 3.4, recorded by the agent that asked.
func (s *signet) proposalDecide(ctx context.Context, c Client, raw []byte) api.Envelope {
	// Its own check, beside the call path's: a droid never decides, not
	// even its own proposals.
	if c.Droid() {
		return api.Failure("access.denied", "A droid installation writes only through droid_report.", false)
	}
	var in DecideInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil || in.ProposalID == "" || (in.Decision != "accept" && in.Decision != "decline") {
		return api.Failure("input.invalid", "proposal_decide needs proposal_id and decision accept or decline.", false)
	}
	author, err := s.author(c, nil)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	m, err := s.memory.As(author)
	if err != nil {
		return api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false)
	}
	d, err := droid.Decide(ctx, m.Typed(), in.ProposalID, in.Decision == "accept", s.now())
	switch {
	case errors.Is(err, droid.ErrNoProposal):
		return api.Failure("input.invalid", "No such proposal; nothing was saved.", false)
	case errors.Is(err, droid.ErrDecided):
		return api.Failure("proposal.decided", "The proposal was already decided the other way; nothing was saved.", false)
	case err != nil:
		return saveFailure(err)
	}
	s.wrote()
	return api.Success(d)
}

// proposalLines are session-start's proposal lines: one for the bounty the
// session names, and one for signet-wide proposals.
func (s *signet) proposalLines(bounty *memory.Scope) []string {
	var out []string
	if bounty != nil {
		if open, err := droid.Open(s.memory, memory.ScopeKey(*bounty), false); err == nil && len(open) > 0 {
			out = append(out, fmt.Sprintf("Mandalore: %d upkeep proposals are open for this bounty; bounty_prime lists them. Ask the user, then record each answer with proposal_decide.", len(open)))
		}
	}
	if open, err := droid.Open(s.memory, "", false); err == nil && len(open) > 0 {
		out = append(out, fmt.Sprintf("Mandalore: %d signet-wide upkeep proposals are open; ask the user, then record each answer with proposal_decide.", len(open)))
	}
	return out
}

// primeAttachments bounds bounty_prime's attachments, newest first.
const primeAttachments = 20

// bountyPrime serves bounty_prime: memory_prime's sections with the
// bounty's open proposals and attachments, all packed in one
// priority order so the returned text stays within budget_bytes (#393:
// the wrapper sections used to be added after the budget check).
func (s *signet) bountyPrime(raw []byte) api.Envelope {
	a := api.New(s.memory, true)
	var in api.PrimeInput
	if err := strictjson.Decode(raw, &in, api.MaxInputBytes); err != nil {
		return a.Fail("memory_prime", err)
	}
	open, err := droid.Open(s.memory, memory.ScopeKey(in.Scope), false)
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read the bounty's proposals; retry.", true)
	}
	if open == nil {
		open = []droid.Proposal{}
	}
	ids := make([]string, len(open))
	for i, o := range open {
		ids[i] = o.ID
	}
	newest, err := droid.NewestFirst(s.memory, ids)
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read the bounty's proposals; retry.", true)
	}
	// The k newest proposals, listed in Open's order as 3.1 listed them.
	proposals := func(k int) []droid.Proposal {
		if k == len(open) {
			return open
		}
		keep := map[string]bool{}
		for _, id := range newest[:k] {
			keep[id] = true
		}
		out := []droid.Proposal{}
		for _, o := range open {
			if keep[o.ID] {
				out = append(out, o)
			}
		}
		return out
	}
	attachments, err := s.memory.BountyAttachments(in.Scope, primeAttachments)
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read the bounty's attachments; retry.", true)
	}
	answer := func(p memory.PrimePacket, k memory.PrimeExtras) api.Envelope {
		// Embedded, so the packet's own fields keep their order.
		return api.Success(struct {
			memory.PrimePacket
			// Only while proposals from before 3.4 remain open (#415).
			Proposals   []droid.Proposal           `json:"proposals,omitempty"`
			Attachments []memory.AttachmentReceipt `json:"attachments"`
		}{p, proposals(k.Proposals), attachments[:k.Attachments]})
	}
	budget := api.PrimeBudget
	if in.BudgetBytes != nil {
		budget = *in.BudgetBytes
	}
	p, kept, err := s.memory.PrimeSized(in.Scope, budget, memory.PrimeExtras{Proposals: len(open), Attachments: len(attachments)},
		func(p memory.PrimePacket, k memory.PrimeExtras) int {
			data, err := json.Marshal(answer(p, k))
			if err != nil {
				return math.MaxInt
			}
			return len(data)
		})
	if err != nil {
		return a.Fail("memory_prime", err)
	}
	return answer(p, kept)
}

// refusedToDroid reports whether the call path refuses name to c: a droid
// writes only through droid_report, and only a droid claims or reports.
func refusedToDroid(c Client, name string) bool {
	if slices.Contains(droidTools, name) {
		return !c.Droid()
	}
	return c.Droid() && (isWrite(name) || name == "proposal_decide")
}

// RevertJob undoes a droid job's changes in one signet (`mandalore upkeep
// revert`), as the owner on the signet's server device (droid.Revert).
func RevertJob(c Config, slug, jobID string) ([]droid.Reverted, error) {
	m, err := ownerService(c, slug)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	return droid.Revert(m.Typed(), jobID)
}

// JobChanges lists the droid's changes in one signet since a time
// (`mandalore upkeep changes`), every page.
func JobChanges(c Config, slug string, since time.Time) ([]droid.Change, error) {
	m, err := ownerService(c, slug)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	out := []droid.Change{}
	cursor := ""
	for {
		page, err := droid.Changes(m.Typed(), since, cursor)
		if err != nil {
			return out, err
		}
		out = append(out, page.Changes...)
		if page.Cursor == "" {
			return out, nil
		}
		cursor = page.Cursor
	}
}

// ChangesInput is upkeep_changes' input.
type ChangesInput struct {
	Since  string `json:"since" jsonschema:"An RFC 3339 time: changes at or after it."`
	Cursor string `json:"cursor,omitempty" jsonschema:"A page's cursor, for the next page."`
}

// upkeepChanges serves upkeep_changes: what the droid changed.
func (s *signet) upkeepChanges(raw []byte) api.Envelope {
	var in ChangesInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "upkeep_changes needs since, an RFC 3339 time, and optionally cursor.", false)
	}
	since, err := time.Parse(time.RFC3339Nano, in.Since)
	if err != nil {
		return api.Failure("input.invalid", "since must be an RFC 3339 time, such as 2026-12-01T00:00:00Z.", false)
	}
	out, err := droid.Changes(s.memory, since, in.Cursor)
	if errors.Is(err, droid.ErrInvalid) {
		return api.Failure("input.invalid", "Unknown cursor: pass one a page returned, with the same since.", false)
	}
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read the droid's changes; retry.", true)
	}
	return api.Success(out)
}

// RequeueJobs reverts link jobs with requeue (`mandalore upkeep revert
// --requeue`, #410), as RevertJob does.
func RequeueJobs(c Config, slug string, jobIDs []string) ([]droid.Requeued, error) {
	m, err := ownerService(c, slug)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	return droid.RevertRequeue(m.Typed(), jobIDs)
}

// ownerService opens a signet as the owner on its server device, for the
// upkeep commands.
func ownerService(c Config, slug string) (*memory.Service, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	var sc *SignetConfig
	for i := range c.Signets {
		if c.Signets[i].Slug == slug || slug == "" && len(c.Signets) == 1 {
			sc = &c.Signets[i]
		}
	}
	if sc == nil {
		return nil, fmt.Errorf("name the signet with --signet: one of the configuration's slugs")
	}
	store, err := memory.OpenDB(sc.Database, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		return nil, err
	}
	device, err := store.DB().Meta(bg, "server_device_id")
	store.Close()
	if err != nil {
		return nil, err
	}
	return memory.OpenServiceDB(sc.Database, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: "mandalore upkeep revert"}, memory.DBOptions{Via: signetdb.ViaCLI})
}

// The link queue reads each unlinked record in its own short read, back to
// back. Run like that, the reads keep a reader one commit behind every
// checkpoint, so the WAL never restarts and grows with every save for as
// long as the run lasts: gigabytes on a large backlog (#446). So between
// records, holding no read, the queue waits while the WAL holds more than
// linkWALFrames frames in use, until the WAL restarts. The checkpoint
// that lets it restart is the database's own: a save's (SelfCheckpoint)
// without a backup, the shipper's with one. The queue never checkpoints:
// the shipper must stay a backed-up database's only checkpointer.
//
// It counts frames in use, not the file's size: with a backup the file is
// never cut, so its size stays at its high-water mark.
const (
	// linkWALCap is the longest one wait lasts.
	linkWALCap = time.Second
	// linkWALIdle ends a wait once nothing has committed for that long:
	// with no saves, nothing needs the room.
	linkWALIdle = 100 * time.Millisecond
	linkWALPoll = 5 * time.Millisecond
)

// linkWALFrames is the frames in use past which the queue waits: 8 MiB of
// 4 KiB pages, twice what a save's own checkpoint leaves. Tests lower it.
var linkWALFrames int64 = 2048

// How a wait for room in the WAL ended.
type walWaitEnd int

const (
	walRestarted walWaitEnd = iota // the frames in use fell
	walIdle                        // nothing committed for linkWALIdle
	walCapped                      // linkWALCap passed
)

// afterWALWait sees how each wait ended; a test sets it.
var afterWALWait func(walWaitEnd)

// walRoom waits, as above, for room in the WAL of the database at path,
// for one queue run.
type walRoom struct {
	path string
	// settled is the frames in use when a wait last ended without a
	// restart. While the count stays there nothing has committed, so
	// nothing needs room and the queue doesn't wait again: after saves stop
	// with the WAL over the threshold, a complete checkpoint restarts it
	// only at the next write.
	settled int64
}

// wait waits for room before the queue's next read. A count can be wrong
// once while a commit or restart is being written; it is read again every
// linkWALPoll, so a wrong one only ends a wait early or late. After a
// rolled-back transaction that spilled pages to the WAL, the count can stay
// too high until the next restart (FramesInUse). That never changes the
// database: it costs at most one wait, which ends once the count has stayed
// unchanged for linkWALIdle while commits land under it, or at linkWALCap,
// and then settled skips waits while commits refill the frames up to the
// stale count, which are within the file's size, so the WAL doesn't grow.
func (w *walRoom) wait(ctx context.Context) error {
	n := sqlstore.FramesInUse(w.path)
	if n <= linkWALFrames || n == w.settled {
		return nil
	}
	end, last, err := walWait(ctx, w.path, n)
	if err != nil {
		return err
	}
	w.settled = -1
	if end != walRestarted {
		w.settled = last
	}
	if afterWALWait != nil {
		afterWALWait(end)
	}
	return nil
}

// walWait waits from n frames in use until they fall, stop growing for
// linkWALIdle, or linkWALCap passes, and returns how it ended and the last
// count.
func walWait(ctx context.Context, path string, n int64) (walWaitEnd, int64, error) {
	began := time.Now()
	grew := began
	tick := time.NewTicker(linkWALPoll)
	defer tick.Stop()
	for time.Since(began) < linkWALCap {
		select {
		case <-ctx.Done():
			return walCapped, n, ctx.Err()
		case <-tick.C:
		}
		switch m := sqlstore.FramesInUse(path); {
		case m < n:
			return walRestarted, m, nil
		case m > n:
			n, grew = m, time.Now()
		case time.Since(grew) >= linkWALIdle:
			return walIdle, n, nil
		}
	}
	return walCapped, n, nil
}

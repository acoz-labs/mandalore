package droid

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// linkJobs are the link jobs in droid_jobs, oldest first, with their
// inputs.
func (f *fixture) linkJobs(states ...string) map[string]LinkInput {
	f.t.Helper()
	store, err := f.m.Store()
	if err != nil {
		f.t.Fatal(err)
	}
	rows, err := store.DB().Reader().Query("SELECT job_id, state, inputs FROM droid_jobs WHERE type = 'link' ORDER BY created_at, job_id")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]LinkInput{}
	for rows.Next() {
		var id, state, raw string
		if err := rows.Scan(&id, &state, &raw); err != nil {
			f.t.Fatal(err)
		}
		if len(states) > 0 && !slices.Contains(states, state) {
			continue
		}
		var in LinkInput
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			f.t.Fatal(err)
		}
		out[id] = in
	}
	return out
}

// openRecords lists the records in open link jobs, failing on one in two.
func (f *fixture) openRecords() map[string]bool {
	f.t.Helper()
	out := map[string]bool{}
	for id, in := range f.linkJobs("queued", "leased") {
		for _, r := range in.Records {
			if out[r.RecordID] {
				f.t.Fatalf("record %s is in two open link jobs (one is %s)", r.RecordID, id)
			}
			out[r.RecordID] = true
		}
	}
	return out
}

func (f *fixture) queueLinks() int {
	f.t.Helper()
	n, err := QueueLinks(f.m, LinkQueue{}, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) claimLink(droid string) (*Job, LinkInput) {
	f.t.Helper()
	job, err := Claim(f.m, droid, []string{TypeLink}, DefaultLimits, f.now)
	if err != nil || job == nil {
		f.t.Fatalf("claim: %v, %v", job, err)
	}
	var in LinkInput
	if err := json.Unmarshal(job.Inputs, &in); err != nil {
		f.t.Fatal(err)
	}
	return job, in
}

// unlinked lists the records a link job may offer now.
func (f *fixture) unlinked() []string {
	f.t.Helper()
	u, err := f.m.LinkableUnlinked()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, r := range u {
		out = append(out, r.RecordID)
	}
	return out
}

// withdraw withdraws a record as the owner, from its current heads.
func (f *fixture) withdraw(recordID string) { f.t.Helper(); f.visibility("withdraw", recordID) }

// restore restores a withdrawn record as the owner.
func (f *fixture) restore(recordID string) { f.t.Helper(); f.visibility("restore", recordID) }

func (f *fixture) visibility(action, recordID string) {
	f.t.Helper()
	store, err := f.m.Store()
	if err != nil {
		f.t.Fatal(err)
	}
	var heads string
	if err := store.DB().Reader().QueryRow("SELECT heads FROM record_state WHERE record_id = ?", recordID).Scan(&heads); err != nil {
		f.t.Fatal(err)
	}
	content, _ := memory.ParseHeads(heads)
	h, err := f.m.VisibilityHistory(recordID, 0, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.m.ChangeVisibility(f.t.Context(), action, memory.VisibilityWrite{RecordID: recordID, ContentHeads: content, VisibilityHeads: h.State.VisibilityHeads, Reason: "a test"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) link(from, to, typ string) string {
	f.t.Helper()
	r, err := f.m.Link(memory.LinkAdd{From: from, To: to, Type: typ, Note: "an owner's link"})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.LinkID
}

// Acceptance 1 (#407): a job's input is byte-identical when built twice
// from one state, and from a copy of the database file; it holds every
// unlinked record, with candidates that exclude the record and records
// that can't be linked, never a linked record.
func TestLinkInputIsDeterministic(t *testing.T) {
	f := newFixture(t)
	withdrawn := f.records["dup"]
	f.withdraw(withdrawn.RecordID)
	f.link(f.records["fact"].RecordID, f.records["newer"].RecordID, "contradicts")
	// Multi-byte text across the 2 KiB cut.
	long, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "Cedar beds, long notes", Body: strings.Repeat("cedar é ", 400), Basis: "observation", Reason: "Synthetic", Scope: &garden})
	if err != nil {
		t.Fatal(err)
	}
	build := func(m *memory.Service) []byte {
		t.Helper()
		jobs, err := buildLinkJobs(m, LinkQueue{}, f.now)
		if err != nil {
			t.Fatal(err)
		}
		var out []byte
		for _, j := range jobs {
			raw, err := json.Marshal(linkInput(j))
			if err != nil {
				t.Fatal(err)
			}
			out = append(append(out, raw...), '\n')
		}
		return out
	}
	first, second := build(f.m), build(f.m)
	if string(first) != string(second) {
		t.Fatalf("two builds differ:\n%s\n%s", first, second)
	}
	// A copy of the database file, taken with the service closed.
	path := f.m.Root()
	f.m.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(copyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := memory.OpenServiceDB(copyPath, memory.Authorship{DeviceID: f.device, Actor: "Synthetic Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(t.TempDir(), "local")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if third := build(c); string(third) != string(first) {
		t.Fatalf("a copy builds another input:\n%s\n%s", first, third)
	}

	var in LinkInput
	if err := json.Unmarshal(first[:strings.IndexByte(string(first), '\n')], &in); err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, r := range in.Records {
		offered[r.RecordID] = true
		if slices.Contains(r.Candidates, r.RecordID) || slices.Contains(r.Candidates, withdrawn.RecordID) || len(r.Candidates) > LinkCandidates {
			t.Errorf("record %s's candidates %v", r.RecordID, r.Candidates)
		}
	}
	for _, name := range []string{"fact", "newer", "dup"} {
		if offered[f.records[name].RecordID] {
			t.Errorf("%s (linked or withdrawn) was offered", name)
		}
	}
	for _, name := range []string{"decision", "user", "howto"} {
		if !offered[f.records[name].RecordID] {
			t.Errorf("%s (unlinked) wasn't offered", name)
		}
	}
	for _, r := range in.Records {
		if r.RecordID == long.RecordID && (len(r.Body) > LinkBodyBytes || len(r.Body) < LinkBodyBytes-1 || !strings.HasPrefix(strings.Repeat("cedar é ", 400), r.Body)) {
			t.Errorf("the long body was cut to %d bytes", len(r.Body))
		}
	}
	if len(in.LinkTypes) != len(memory.LinkTypes) || in.LinkTypes[0].Meaning != memory.LinkTypes[0].Meaning {
		t.Errorf("link types %v", in.LinkTypes)
	}
	// Each candidate listed once, with the links it has.
	seen := map[string]bool{}
	for _, c := range in.Candidates {
		if seen[c.RecordID] {
			t.Errorf("candidate %s listed twice", c.RecordID)
		}
		seen[c.RecordID] = true
	}
}

// Acceptance 1 and the rests: a record a report checked isn't offered
// again within 30 days unless it changes; a new revision or day 31
// offers it again.
func TestLinkJobRestsCheckedRecords(t *testing.T) {
	f := newFixture(t)
	if n := f.queueLinks(); n != 1 {
		t.Fatalf("%d jobs queued", n)
	}
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("a second run queued %d jobs for records already in one", n)
	}
	job, in := f.claimLink("droid-a")
	if len(in.Records) != 6 {
		t.Fatalf("%d records offered", len(in.Records))
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("checked records queued again: %d jobs", n)
	}
	f.now = f.now.Add(29 * 24 * time.Hour)
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("checked records queued again on day 29: %d", n)
	}
	// A new revision ends one record's rest.
	r := f.records["howto"]
	if _, err := f.m.Remember(memory.Write{RecordID: r.RecordID, Kind: r.Kind, Summary: "Oil the beds each April", Body: "Oil the cedar beds each April.", Basis: "observation", Reason: "corrected", Supersedes: []string{r.ID}, Scope: &garden}); err != nil {
		t.Fatal(err)
	}
	if n := f.queueLinks(); n != 1 {
		t.Fatalf("%d jobs for the revised record", n)
	}
	for _, in := range f.linkJobs("queued") {
		if len(in.Records) != 1 || in.Records[0].RecordID != r.RecordID {
			t.Fatalf("queued %v, want only the revised record", in.Records)
		}
	}
	f.now = f.now.Add(2 * 24 * time.Hour)
	if n := f.queueLinks(); n != 1 || len(f.openRecords()) != 6 {
		t.Fatalf("day 31: %d jobs, %d records open", n, len(f.openRecords()))
	}
}

// Acceptance 2: a report mixing valid and invalid link actions applies only
// the valid ones, each with the job's ID in its write, and lists every
// rejection with its index and reason; the database check stays clean.
func TestLinkReportAppliesOnlyValidActions(t *testing.T) {
	f := newFixture(t)
	for i := range 6 {
		if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: fmt.Sprintf("Cedar beds note %d", i), Body: "The cedar beds and the pine beds and the oil.", Basis: "observation", Reason: "Synthetic", Scope: &garden}); err != nil {
			t.Fatal(err)
		}
	}
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	recs := in.Records
	if len(recs) != 12 {
		t.Fatalf("%d records", len(recs))
	}
	for _, r := range recs {
		if len(r.Candidates) < 5 {
			t.Fatalf("record %s has candidates %v", r.RecordID, r.Candidates)
		}
	}
	r0, r1, r2, r3, r4 := recs[0], recs[1], recs[2], recs[3], recs[4]
	// After the claim: an end withdrawn, and a link the owner makes.
	used := []string{r0.RecordID, r1.RecordID, r2.RecordID, r3.RecordID, r4.RecordID, r0.Candidates[0], r1.Candidates[0], r1.Candidates[1], r2.Candidates[0], r3.Candidates[0]}
	gone := ""
	for _, c := range r2.Candidates[1:] {
		if !slices.Contains(used, c) {
			gone = c
			break
		}
	}
	if gone == "" {
		t.Fatalf("no candidate of r2 to withdraw: %v", r2.Candidates)
	}
	f.withdraw(gone)
	f.link(r2.RecordID, r2.Candidates[0], "refines")
	link := func(r memory.LinkJobRecord, to, typ, note string) Action {
		return Action{Kind: KindLink, From: r.RecordID, To: to, Type: typ, Note: note}
	}
	notCandidate := ""
	for _, r := range recs {
		if r.RecordID != r3.RecordID && !slices.Contains(r3.Candidates, r.RecordID) {
			notCandidate = r.RecordID
		}
	}
	if notCandidate == "" {
		t.Fatal("every record is r3's candidate")
	}
	actions := []Action{
		link(r0, r0.Candidates[0], "see-also", "both about the beds"),                                                   // 0 valid
		{Kind: KindRevise, RecordID: r0.RecordID},                                                                       // 1 wrong kind
		{Kind: KindLink, From: "rec-00000000000000000000000000", To: r0.Candidates[0], Type: "see-also", Note: "x"},     // 2 foreign from
		link(r1, r1.Candidates[0], "related", "x"),                                                                      // 3 unknown type
		link(r1, r1.Candidates[0], "because", ""),                                                                       // 4 no note
		link(r1, r1.Candidates[1], "because", "two\nlines"),                                                             // 5 two lines
		link(r0, r0.Candidates[0], "see-also", "again"),                                                                 // 6 repeat
		link(r2, r2.Candidates[0], "refines", "the owner made it"),                                                      // 7 already current
		link(r2, gone, "see-also", "withdrawn since"),                                                                   // 8 withdrawn end
		{Kind: KindLink, From: r3.RecordID, To: r3.Candidates[0], Type: "depends-on", Note: "x", RecordID: r3.RecordID}, // 9 extra field
		link(r3, notCandidate, "see-also", "not offered"),                                                               // 10 not a candidate
	}
	// r4: five valid (one candidate may be the withdrawn record), then a sixth.
	var valid4 []string
	for _, c := range r4.Candidates {
		if c != gone {
			valid4 = append(valid4, c)
		}
	}
	for i := range 5 {
		actions = append(actions, link(r4, valid4[i%len(valid4)], memory.LinkTypes[i].Name, fmt.Sprintf("reason %d", i)))
	}
	actions = append(actions, link(r4, valid4[0], "because", "a sixth")) // 16
	out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
	if err != nil {
		t.Fatal(err)
	}
	var rejected []int
	for _, r := range out.Rejected {
		rejected = append(rejected, r.Index)
		if r.Reason == "" {
			t.Errorf("rejection %d has no reason", r.Index)
		}
	}
	if want := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 16}; !slices.Equal(rejected, want) {
		t.Fatalf("rejected %v, want %v: %+v", rejected, want, out.Rejected)
	}
	if len(out.Links) != len(actions)-len(out.Rejected) {
		t.Fatalf("%d links for %d actions and %d rejections", len(out.Links), len(actions), len(out.Rejected))
	}
	store, _ := f.m.Store()
	for _, id := range out.Links {
		var jobID string
		if err := store.DB().Reader().QueryRow("SELECT w.job_id FROM record_links l JOIN writes w ON w.write_id = l.write_id WHERE l.link_id = ?", id).Scan(&jobID); err != nil || jobID != job.ID {
			t.Errorf("link %s: job %q, %v", id, jobID, err)
		}
	}
	// Records no action named are checked; the five named are not, even
	// r1, whose actions were all rejected.
	named := []string{r0.RecordID, r1.RecordID, r2.RecordID, r3.RecordID, r4.RecordID}
	for _, c := range out.Checked {
		if slices.Contains(named, c.RecordID) {
			t.Errorf("%s was named but is checked", c.RecordID)
		}
	}
	// Nor is a record withdrawn since the claim (gone, when it is one of
	// the job's records).
	want := len(in.Records) - len(named)
	for _, r := range in.Records {
		if r.RecordID == gone {
			want--
		}
	}
	for _, c := range out.Checked {
		if c.RecordID == gone {
			t.Error("the withdrawn record is checked")
		}
	}
	if len(out.Checked) != want {
		t.Errorf("%d checked of %d records, want %d", len(out.Checked), len(in.Records), want)
	}
	check, err := memory.CheckDB(f.m.Root())
	if err != nil || !check.OK() {
		t.Fatalf("database check: %+v, %v", check, err)
	}
}

// Acceptance 3: withdrawing by job ID withdraws every link the job applied
// and no other, through memory_link's withdraw_job and upkeep revert;
// memory_compile answers as before the job.
func TestWithdrawJobWithdrawsOnlyItsLinks(t *testing.T) {
	f := newFixture(t)
	fact, newer := f.records["fact"].RecordID, f.records["newer"].RecordID
	owner := f.link(fact, newer, "contradicts")
	compile := func() string {
		t.Helper()
		var parts []string
		for _, in := range []memory.CompileInput{{Seeds: []string{fact}}, {Seeds: []string{f.records["decision"].RecordID, f.records["howto"].RecordID}}, {Scope: &garden}} {
			r, err := f.m.Compile(in, func(r memory.CompileResult) int { b, _ := json.Marshal(r); return len(b) })
			if err != nil {
				t.Fatal(err)
			}
			parts = append(parts, r.Text)
		}
		return strings.Join(parts, "\n---\n")
	}
	before := compile()
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	var actions []Action
	for _, r := range in.Records {
		for i, to := range r.Candidates[:min(2, len(r.Candidates))] {
			actions = append(actions, Action{Kind: KindLink, From: r.RecordID, To: to, Type: []string{"see-also", "refines"}[i], Note: "synthetic"})
		}
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
	if err != nil || len(out.Links) == 0 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	// The owner makes a link with the same ends as one the job made.
	var same memory.LinkReceipt
	for _, a := range actions {
		if r, err := f.m.Link(memory.LinkAdd{From: a.From, To: a.To, Type: "depends-on", Note: "the owner's own"}); err == nil {
			same = r
			break
		}
	}
	if same.LinkID == "" {
		t.Fatal("no owner link beside the job's")
	}
	if compile() == before {
		t.Fatal("the job's links didn't change compile")
	}
	// A forged entry in the job's outcome: the owner's link ID. The
	// provenance join leaves it alone.
	if err := f.m.Batch(func(b *memory.Batch) error {
		// And a repeated ID of the job's own: withdrawn once (review L2).
		_, err := b.Exec("UPDATE droid_jobs SET outcome = json_insert(outcome, '$.links[#]', ?, '$.links[#]', ?) WHERE job_id = ?", owner, out.Links[0], job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r, err := f.m.WithdrawJobLinksIdempotent("withdraw-job-request-1", job.ID, "a bad run", false)
	if err != nil || !slices.Equal(r.Withdrawn, sorted(out.Links)) || len(r.AlreadyWithdrawn) != 0 {
		t.Fatalf("withdraw_job: %+v, %v (applied %v)", r, err, out.Links)
	}
	// The owner's link with the same ends as a job link is still current.
	page, err := f.m.RecordLinks(same.From, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(page.Outgoing, func(l memory.LinkView) bool { return l.LinkID == same.LinkID }) {
		t.Fatalf("withdraw_job withdrew the owner's same-ends link: %+v", page.Outgoing)
	}
	if _, err := f.m.WithdrawLink(same.LinkID, "the owner's own, gone"); err != nil {
		t.Fatal(err)
	}
	if got := compile(); got != before {
		t.Fatalf("compile after withdraw_job differs:\n%s\n---- before\n%s", got, before)
	}
	// The owner's earlier link stands; a replay returns the receipt.
	page, err = f.m.RecordLinks(fact, "", 20)
	if err != nil || page.OutgoingCount != 1 || page.Outgoing[0].LinkID != owner {
		t.Fatalf("the owner's link: %+v, %v", page, err)
	}
	again, err := f.m.WithdrawJobLinksIdempotent("withdraw-job-request-1", job.ID, "a bad run", false)
	if err != nil || !slices.Equal(again.Withdrawn, r.Withdrawn) {
		t.Fatalf("replay: %+v, %v", again, err)
	}
	if _, err := f.m.WithdrawJobLinksIdempotent("withdraw-job-request-1", job.ID, "another reason", false); !errors.Is(err, memory.ErrRequestMismatch) {
		t.Fatalf("a changed retry: %v", err)
	}
	second, err := f.m.WithdrawJobLinks(job.ID, "again", false)
	if err != nil || len(second.Withdrawn) != 0 || !slices.Equal(second.AlreadyWithdrawn, r.Withdrawn) {
		t.Fatalf("a second withdraw_job: %+v, %v", second, err)
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != len(r.Withdrawn) || !reverted[0].Already || reverted[0].Kind != "link" {
		t.Fatalf("revert after withdraw_job: %+v, %v", reverted, err)
	}
	// Not a link job; no job.
	tidy := f.claim("droid-b")
	if _, err := f.m.WithdrawJobLinks(tidy.ID, "", false); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("a tidy job: %v", err)
	}
	if _, err := f.m.WithdrawJobLinks("job-00000000000000000000000000000000", "", false); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("no job: %v", err)
	}
	// The rolled-back records rest: none is queued.
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("%d jobs right after the rollback", n)
	}
}

// upkeep revert withdraws a link job's links as withdraw_job does.
func TestRevertWithdrawsALinkJobsLinks(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	r := in.Records[0]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 1 || reverted[0].Link != out.Links[0] || reverted[0].Already {
		t.Fatalf("revert: %+v, %v", reverted, err)
	}
	if st, err := f.m.LinkStatus(f.now); err != nil || st.Current != 0 {
		t.Fatalf("after revert: %+v, %v", st, err)
	}
}

// Plan review M1: a second withdraw_job never moves or erases the first's
// rest; the rest ends 30 days after the withdrawal that made it.
func TestWithdrawJobKeepsTheFirstRest(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	var actions []Action
	ends := map[string]bool{}
	for _, r := range in.Records[:2] {
		actions = append(actions, Action{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"})
		ends[r.RecordID], ends[r.Candidates[0]] = true, true
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.WithdrawJobLinks(job.ID, "a bad run", false); err != nil {
		t.Fatal(err)
	}
	store, _ := f.m.Store()
	var outcome string
	read := func() string {
		t.Helper()
		if err := store.DB().Reader().QueryRow("SELECT outcome FROM droid_jobs WHERE job_id = ?", job.ID).Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		return outcome
	}
	first := read()
	f.now = f.now.Add(10 * 24 * time.Hour)
	if r, err := f.m.WithdrawJobLinks(job.ID, "again, ten days on", false); err != nil || len(r.Withdrawn) != 0 {
		t.Fatalf("second: %+v, %v", r, err)
	}
	if read() != first {
		t.Fatalf("a call that withdrew nothing changed the outcome:\n%s\n%s", first, outcome)
	}
	// Every end rests (the job's checked records too) until day 30.
	f.now = f.now.Add(19 * 24 * time.Hour)
	f.queueLinks()
	open := f.openRecords()
	for id := range ends {
		if open[id] {
			t.Errorf("%s queued on day 29", id)
		}
	}
	f.now = f.now.Add(2 * 24 * time.Hour)
	f.queueLinks()
	open = f.openRecords()
	for id := range ends {
		if !open[id] {
			t.Errorf("%s not queued on day 31", id)
		}
	}
}

// Plan review M2: withdraw_job refuses a job not yet reported, writing
// nothing, and the job's later report applies as usual.
func TestWithdrawJobRefusesAnOpenJob(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	var queued string
	for id := range f.linkJobs("queued") {
		queued = id
	}
	if _, err := f.m.WithdrawJobLinks(queued, "", false); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "hasn't reported yet") {
		t.Fatalf("a queued job: %v", err)
	}
	job, in := f.claimLink("droid-a")
	if _, err := f.m.WithdrawJobLinks(job.ID, "", false); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("a leased job: %v", err)
	}
	r := in.Records[0]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 {
		t.Fatalf("report after a refused withdraw_job: %+v, %v", out, err)
	}
}

// failLinkJob leases the next link job three times without a report.
func (f *fixture) failLinkJob() LinkInput {
	f.t.Helper()
	var in LinkInput
	for i := range MaxLeases {
		var job *Job
		job, in = f.claimLink(fmt.Sprintf("droid-%d", i))
		_ = job
		f.now = f.now.Add(Lease + time.Minute)
		if err := Expire(f.m, f.now); err != nil {
			f.t.Fatal(err)
		}
	}
	return in
}

// The requester's ruling on failed jobs (#407): a record in two failed
// link jobs is held back for 7 days, while the other records of those
// jobs are offered again; health counts the held-back records.
func TestLinkRecordInTwoFailedJobsIsHeldBack(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	first := f.failLinkJob()
	if len(first.Records) != 6 {
		t.Fatalf("%d records", len(first.Records))
	}
	// The other records get linked or rest; one record fails twice.
	if n := f.queueLinks(); n != 1 {
		t.Fatalf("after the first failure: %d jobs", n)
	}
	second := f.failLinkJob()
	if len(second.Records) != 6 {
		t.Fatalf("%d records the second time", len(second.Records))
	}
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("records in two failed jobs were queued: %d jobs", n)
	}
	if b, err := Queue(f.m, f.now); err != nil || b.LinkHeldBack != 6 {
		t.Fatalf("held back: %+v, %v", b, err)
	}
	// A third record set: a new record, never failed, is offered alone.
	fresh, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "The shed door is green", Body: "Green.", Basis: "observation", Reason: "Synthetic", Scope: &garden})
	if err != nil {
		t.Fatal(err)
	}
	f.queueLinks()
	if open := f.openRecords(); len(open) != 1 || !open[fresh.RecordID] {
		t.Fatalf("open %v, want only the new record", open)
	}
	f.now = f.now.Add(LinkFailedRest + time.Minute)
	f.queueLinks()
	if open := f.openRecords(); len(open) != 7 {
		t.Fatalf("after 7 days: %d records open", len(open))
	}
}

// The requester's ruling, as stated: the other records of the failed jobs
// are offered again while the one in both is held back.
func TestOnlyTheTwiceFailedRecordIsHeldBack(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	f.failLinkJob()
	// All but one record are linked by the owner, then unlinked again by
	// withdrawal, so the second job holds only that one.
	keep := f.records["howto"].RecordID
	var links []string
	for name, r := range f.records {
		if name != "howto" && name != "fact" {
			links = append(links, f.link(r.RecordID, f.records["fact"].RecordID, "see-also"))
		}
	}
	f.queueLinks()
	second := f.failLinkJob()
	if len(second.Records) != 1 || second.Records[0].RecordID != keep {
		t.Fatalf("second job %v", second.Records)
	}
	for _, id := range links {
		if _, err := f.m.WithdrawLink(id, "a test"); err != nil {
			t.Fatal(err)
		}
	}
	f.queueLinks()
	open := f.openRecords()
	if open[keep] || len(open) != 5 {
		t.Fatalf("open %v: want the five records of one failed job, not %s", open, keep)
	}
}

// Acceptance 5: over random saves, links, reports, expiries and
// failures, after each queue run no record is in two open link jobs, and
// every linkable unlinked record that isn't resting is in one.
func TestLinkQueueCoversEveryRecordOnce(t *testing.T) {
	f := newFixture(t)
	rng := rand.New(rand.NewPCG(407, 1))
	words := strings.Fields("cedar beds oil spring shed door compost water frost gate pond soil")
	text := func() string {
		var w []string
		for range 6 {
			w = append(w, words[rng.IntN(len(words))])
		}
		return strings.Join(w, " ")
	}
	droids := []string{"droid-a", "droid-b"}
	for step := range 60 {
		switch rng.IntN(5) {
		case 0:
			for range 1 + rng.IntN(8) {
				if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: text(), Body: text(), Basis: "observation", Reason: "Synthetic", Scope: &garden}); err != nil {
					t.Fatal(err)
				}
			}
		case 1:
			if u := f.unlinked(); len(u) >= 2 {
				i := rng.IntN(len(u))
				f.link(u[i], u[(i+1+rng.IntN(len(u)-1))%len(u)], "see-also")
			}
		case 2:
			d := droids[rng.IntN(2)]
			job, err := Claim(f.m, d, []string{TypeLink}, DefaultLimits, f.now)
			if err != nil {
				t.Fatal(err)
			}
			if job != nil && rng.IntN(2) == 0 {
				var in LinkInput
				_ = json.Unmarshal(job.Inputs, &in)
				var actions []Action
				for _, r := range in.Records {
					if len(r.Candidates) > 0 && rng.IntN(2) == 0 {
						actions = append(actions, Action{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"})
					}
				}
				if _, err := Report(f.as(job.ID), d, job.ID, actions, DefaultLimits, f.now); err != nil && !errors.Is(err, ErrNotLeased) {
					t.Fatal(err)
				}
			}
		case 3:
			f.now = f.now.Add(time.Duration(rng.IntN(40)) * time.Minute)
			if err := Expire(f.m, f.now); err != nil {
				t.Fatal(err)
			}
		case 4:
			f.now = f.now.Add(time.Duration(rng.IntN(10)) * 24 * time.Hour)
		}
		f.queueLinks()
		open := f.openRecords()
		store, _ := f.m.Store()
		st, err := readLinkState(store.DB().Reader().Query, f.now)
		if err != nil {
			t.Fatal(err)
		}
		u, err := f.m.LinkableUnlinked()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range u {
			heads, _ := memory.ParseHeads(r.Heads)
			if !open[r.RecordID] && !st.waiting(r.RecordID, heads) {
				t.Fatalf("step %d: %s is unlinked, not resting and in no open job", step, r.RecordID)
			}
		}
	}
}

// A queue run whose batch finds a record linked since its reads leaves
// that record out of the job.
func TestLinkQueueDropsARecordLinkedMeanwhile(t *testing.T) {
	f := newFixture(t)
	target := f.records["howto"].RecordID
	linked := false
	q := LinkQueue{Yield: func() error {
		if !linked {
			linked = true
			f.link(target, f.records["fact"].RecordID, "see-also")
		}
		return nil
	}}
	if _, err := QueueLinks(f.m, q, f.now); err != nil {
		t.Fatal(err)
	}
	open := f.openRecords()
	if open[target] || open[f.records["fact"].RecordID] || len(open) != 4 {
		t.Fatalf("open %v", open)
	}
}

// Attacker review: withdrawing one link a link job applied, by its own
// link ID, rests its ends as withdraw_job does; withdrawing an agent's
// link rests nothing.
func TestWithdrawingOneJobLinkRestsItsEnds(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	r := in.Records[0]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	if _, err := f.m.WithdrawLink(out.Links[0], "wrong"); err != nil {
		t.Fatal(err)
	}
	f.queueLinks()
	if open := f.openRecords(); open[r.RecordID] || open[r.Candidates[0]] {
		t.Fatalf("an end of the withdrawn job link was queued again: %v", open)
	}
	// An agent's link, withdrawn, leaves its ends to the next queue run.
	agentFrom, agentTo := f.records["howto"].RecordID, f.records["decision"].RecordID
	l := f.link(agentFrom, agentTo, "see-also")
	if _, err := f.m.WithdrawLink(l, "an agent's"); err != nil {
		t.Fatal(err)
	}
	var withdrawn int
	if err := f.m.Batch(func(b *memory.Batch) error {
		return b.QueryRow("SELECT COALESCE(sum(json_array_length(inputs, '$.withdrawn')), 0) FROM droid_jobs WHERE type = 'link' AND state = 'done'").Scan(&withdrawn)
	}); err != nil {
		t.Fatal(err)
	}
	if withdrawn != 1 {
		t.Fatalf("%d rest entries, want the job link's one", withdrawn)
	}
	// Day 31: the job link's ends are offered again.
	f.now = f.now.Add(LinkRest + time.Hour)
	f.queueLinks()
	if open := f.openRecords(); !open[r.RecordID] {
		t.Fatalf("after 30 days: %v", open)
	}
}

// Attacker review: a claim serves no text of a record withdrawn since its
// job was built, neither as a job record nor as a candidate, and the
// report doesn't check it.
func TestClaimLeavesOutRecordsWithdrawnSinceQueueing(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	var built LinkInput
	if err := f.m.Batch(func(b *memory.Batch) error {
		var raw string
		if err := b.QueryRow("SELECT inputs FROM droid_jobs WHERE type = 'link'").Scan(&raw); err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw), &built)
	}); err != nil {
		t.Fatal(err)
	}
	gone := built.Records[0]
	f.withdraw(gone.RecordID)
	job, in := f.claimLink("droid-a")
	raw, _ := json.Marshal(in)
	if strings.Contains(string(raw), gone.RecordID) || strings.Contains(string(raw), gone.Body) {
		t.Fatalf("the claim served the withdrawn record: %s", raw)
	}
	if len(in.Records) != len(built.Records)-1 {
		t.Fatalf("%d records served of %d", len(in.Records), len(built.Records))
	}
	// The same lease claimed again serves the same filtered input.
	again, err := Claim(f.m, "droid-a", []string{TypeLink}, DefaultLimits, f.now)
	if err != nil || string(again.Inputs) != string(job.Inputs) {
		t.Fatalf("the held job: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now)
	if err != nil || slices.ContainsFunc(out.Checked, func(c Checked) bool { return c.RecordID == gone.RecordID }) || len(out.Checked) != len(in.Records) {
		t.Fatalf("report: %+v, %v", out, err)
	}
}

// Review: a rejected action may be corrected later in the same report,
// and a rejection quotes at most 32 bytes of an unknown kind.
func TestLinkReportCorrectionsAndShortReasons(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	r := in.Records[0]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "two\nlines"},
		{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "one line"},
		{Kind: strings.Repeat("k", 50000)},
		{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "a repeat"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 || len(out.Rejected) != 3 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	if out.Rejected[0].Index != 0 || out.Rejected[1].Index != 2 || out.Rejected[2].Index != 3 || len(out.Rejected[1].Reason) > 80 || !strings.Contains(out.Rejected[2].Reason, "repeats") {
		t.Fatalf("rejected: %+v", out.Rejected)
	}
}

// Review L3: a queue run whose batch finds a record revised since its
// reads leaves that record out.
func TestLinkQueueDropsARecordRevisedMeanwhile(t *testing.T) {
	f := newFixture(t)
	target := f.records["howto"]
	// After every read, just before the insert.
	q := LinkQueue{Locked: func(insert func() error) error {
		if _, err := f.m.Remember(memory.Write{RecordID: target.RecordID, Kind: target.Kind, Summary: target.Summary + ", revised", Body: target.Body, Basis: "observation", Reason: "corrected", Supersedes: []string{target.ID}, Scope: &garden}); err != nil {
			t.Fatal(err)
		}
		return insert()
	}}
	if _, err := QueueLinks(f.m, q, f.now); err != nil {
		t.Fatal(err)
	}
	if open := f.openRecords(); open[target.RecordID] || len(open) != 5 {
		t.Fatalf("open %v", open)
	}
	// The next run offers it with its new heads.
	f.queueLinks()
	if open := f.openRecords(); !open[target.RecordID] {
		t.Fatalf("the revised record wasn't offered next: %v", open)
	}
}

// Q4 and code review M1 (#407): a finished link job keeps, as its
// outcome's served, each record's ID, heads and candidates' IDs, and its
// inputs become {}; the stored row holds no record or candidate text. On a
// report (done) and on a third lapsed lease (failed). Withdraw-by-job
// works on the finished job, its rest going into the small inputs; the
// rest and hold-back tests above all run on finished jobs.
func TestFinishedLinkJobInputIsCompacted(t *testing.T) {
	f := newFixture(t)
	stored := func(jobID string) (string, string, string) {
		t.Helper()
		var inputs, outcome, state string
		if err := f.m.Batch(func(b *memory.Batch) error {
			return b.QueryRow("SELECT inputs, outcome, state FROM droid_jobs WHERE job_id = ?", jobID).Scan(&inputs, &outcome, &state)
		}); err != nil {
			t.Fatal(err)
		}
		return inputs, outcome, state
	}
	compacted := func(served LinkInput, inputs, outcome string) {
		t.Helper()
		if inputs != "{}" {
			t.Fatalf("a finished job's inputs: %s", inputs)
		}
		var got struct {
			Served []map[string]json.RawMessage `json:"served"`
		}
		if json.Unmarshal([]byte(outcome), &got) != nil || len(got.Served) != len(served.Records) {
			t.Fatalf("outcome: %s", outcome)
		}
		for i, r := range served.Records {
			want, _ := json.Marshal(map[string]any{"record_id": r.RecordID, "heads": r.Heads, "candidates": r.Candidates})
			have, _ := json.Marshal(got.Served[i])
			if string(have) != string(want) {
				t.Fatalf("record %d stored as %s, want %s", i, have, want)
			}
		}
		row := inputs + outcome
		for _, r := range served.Records {
			if strings.Contains(row, r.Summary) || strings.Contains(row, r.Body) {
				t.Fatalf("a record's text stayed: %s", row)
			}
		}
		for _, c := range served.Candidates {
			if strings.Contains(row, c.Summary) {
				t.Fatalf("a candidate's text stayed: %s", row)
			}
		}
	}
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	r := in.Records[0]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	inputs, outcome, state := stored(job.ID)
	if state != "done" {
		t.Fatalf("state %s", state)
	}
	compacted(in, inputs, outcome)
	w, err := f.m.WithdrawJobLinks(job.ID, "after compaction", false)
	if err != nil || !slices.Equal(w.Withdrawn, out.Links) {
		t.Fatalf("withdraw_job on a finished job: %+v, %v", w, err)
	}
	if inputs, _, _ = stored(job.ID); !strings.HasPrefix(inputs, `{"withdrawn":[{"at":`) {
		t.Fatalf("the rest after withdraw_job: %s", inputs)
	}
	// A failed job: a new record, leased three times without a report.
	if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "The shed door is green", Body: "Green paint, last spring.", Basis: "observation", Reason: "Synthetic", Scope: &garden}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(LinkRest + time.Hour)
	f.queueLinks()
	queued := f.linkJobs("queued")
	if len(queued) != 1 {
		t.Fatalf("%d queued link jobs", len(queued))
	}
	var failedJob string
	for id := range queued {
		failedJob = id
	}
	served := f.failLinkJob()
	inputs, outcome, state = stored(failedJob)
	if state != "failed" {
		t.Fatalf("state %s", state)
	}
	compacted(served, inputs, outcome)
}

// Code review L1: a record withdrawn after its job was queued, so the
// claim didn't serve it, and restored before the report is not checked:
// the droid never judged it. The claim stores what it served.
func TestRecordNotServedIsNotChecked(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	var built LinkInput
	if err := f.m.Batch(func(b *memory.Batch) error {
		var raw string
		if err := b.QueryRow("SELECT inputs FROM droid_jobs WHERE type = 'link'").Scan(&raw); err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw), &built)
	}); err != nil {
		t.Fatal(err)
	}
	hidden := built.Records[0].RecordID
	f.withdraw(hidden)
	job, in := f.claimLink("droid-a")
	f.restore(hidden)
	if slices.ContainsFunc(in.Records, func(r memory.LinkJobRecord) bool { return r.RecordID == hidden }) {
		t.Fatal("the withdrawn record was served")
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now)
	if err != nil || len(out.Checked) != len(in.Records) || slices.ContainsFunc(out.Checked, func(c Checked) bool { return c.RecordID == hidden }) {
		t.Fatalf("report: %+v, %v", out, err)
	}
	// It is offered by the next queue run.
	f.queueLinks()
	if open := f.openRecords(); !open[hidden] {
		t.Fatalf("the restored record wasn't queued again: %v", open)
	}
}

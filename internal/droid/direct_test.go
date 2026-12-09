package droid

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Rule 2 (#415 decision 2): a direct revise, withdraw or state correction
// of the user's own record names evidence, a different, current record,
// readable by the job, whose head a person or an agent wrote after the
// target's head. Each refusal refuses the report with its reason, writing
// nothing; a wrapped one is skipped with the same reason.
func TestRuleTwoEvidence(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	allotment := memory.Scope{Kind: "project", ID: "allotment"}
	if _, err := f.m.NameScope(memory.ScopeLabelWrite{Scope: allotment, Name: "Allotment", Description: "The allotment.", Reason: "Synthetic fixture"}); err != nil {
		t.Fatal(err)
	}
	save := func(m *memory.Service, summary string, scope *memory.Scope) memory.Revision {
		t.Helper()
		r, err := m.Remember(memory.Write{Kind: "fact", Scope: scope, Summary: summary, Body: summary + ".", Basis: "observation", Reason: "Synthetic fixture"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	older := save(f.m, "Compost was turned on Sundays", &garden)
	// The target: the user's own, revised after older was written.
	user := f.records["user"]
	target, err := f.m.Remember(memory.Write{RecordID: user.RecordID, Supersedes: []string{user.ID}, Kind: "fact", Scope: &garden, Summary: "Compost on Sundays, at noon",
		Body: "The user turns compost on Sundays at noon.", Basis: "user-direction", Reason: "the user"})
	if err != nil {
		t.Fatal(err)
	}
	withdrawn := save(f.m, "Compost moved to Saturdays", &garden)
	if _, err := f.m.ChangeVisibility(t.Context(), "withdraw", memory.VisibilityWrite{RecordID: withdrawn.RecordID, ContentHeads: []string{withdrawn.ID}, VisibilityHeads: []string{}, Reason: "wrong"}); err != nil {
		t.Fatal(err)
	}
	elsewhere := save(f.m, "Allotment compost on Saturdays", &allotment)
	system, err := f.m.As(memory.Authorship{DeviceID: f.device, Actor: "Synthetic system", Harness: "system", Via: signetdb.ViaSystem})
	if err != nil {
		t.Fatal(err)
	}
	bySystem := save(system, "Compost on Saturdays, by the system", &garden)
	// An adoption sync writes adopted items, never records, so no record's
	// head is an adoption write; a system write takes the same check.
	// A state record a droid job wrote.
	upkeep := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	out, err := Report(f.as(upkeep.ID), "droid-a", upkeep.ID, []Action{{Kind: KindState, Summary: "Garden: compost on Saturdays", Body: "Saturdays.", Reason: "entries"}}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	var byDroid string
	store, _ := f.m.Store()
	db := store.DB().Reader()
	db.QueryRow("SELECT record_id FROM revisions WHERE revision_id = ?", out.Applied[0]).Scan(&byDroid)
	conflicted := save(f.m, "Compost twice a week", &garden)
	fork(t, f.m, conflicted.ID)
	good := save(f.m, "Compost moved to Saturdays for good", &garden)
	signetWide := save(f.m, "Compost is turned on Saturdays now", nil)
	// A record a tidy job revised and the owner reverted: its head is
	// the revert's, newer than the target, but old content.
	reverted := save(f.m, "Compost bins are wooden", &garden)
	tidyJob := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	if out, err := Report(f.as(tidyJob.ID), "droid-a", tidyJob.ID, []Action{revise(reverted, "Compost bins are plastic")}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	if _, err := Revert(f.owner(), tidyJob.ID); err != nil {
		t.Fatal(err)
	}

	withdraw := func(evidence ...string) Action {
		return Action{Kind: KindWithdraw, RecordID: user.RecordID, ContentHeads: []string{target.ID}, VisibilityHeads: []string{}, Reason: "contradicted", Evidence: evidence}
	}
	wrap := func(a Action) Action {
		ev := a.Evidence
		a.Evidence = nil
		return Action{Kind: KindPropose, Proposal: &Proposed{Kind: a.Kind, RecordID: a.RecordID, ContentHeads: a.ContentHeads, VisibilityHeads: a.VisibilityHeads, Reason: a.Reason}, Rationale: "r", Evidence: ev}
	}
	refusals := []struct {
		name     string
		evidence []string
		want     string
	}{
		{"none", nil, "needs evidence"},
		{"itself", []string{user.RecordID}, "other records"},
		{"twice", []string{good.RecordID, good.RecordID}, "other records"},
		{"too many", []string{"a", "b", "c", "d", "e", "f"}, "at most 5"},
		{"unknown", []string{"record-unknown"}, "isn't a current record"},
		{"withdrawn", []string{withdrawn.RecordID}, "isn't a current record"},
		{"in conflict", []string{conflicted.RecordID}, "isn't a current record"},
		{"outside the bounty", []string{elsewhere.RecordID}, "outside the job's bounty"},
		{"a droid job's", []string{byDroid}, "written by a droid job"},
		{"a system write", []string{bySystem.RecordID}, "written by system"},
		{"an upkeep revert", []string{reverted.RecordID}, "written by an upkeep revert"},
		{"older", []string{older.RecordID}, "isn't newer"},
		{"one good, one older", []string{good.RecordID, older.RecordID}, "isn't newer"},
	}
	// A refused report leaves the job leased: one job takes every case.
	job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	for _, c := range refusals {
		_, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw(c.evidence...)}, DefaultLimits, f.now)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// A decision's revision and a preference's withdrawal need evidence
	// too, whatever their basis.
	pref, err := f.m.Remember(memory.Write{Kind: "preference", Scope: &garden, Summary: "Prefers cedar", Body: "Cedar.", Basis: "observation", Reason: "Synthetic fixture"})
	if err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]Action{
		"a decision's revision":     revise(f.records["decision"], "Water on dry mornings"),
		"a preference's withdrawal": {Kind: KindWithdraw, RecordID: pref.RecordID, ContentHeads: []string{pref.ID}, VisibilityHeads: []string{}, Reason: "outdated"},
	} {
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "needs evidence") {
			t.Errorf("%s without evidence: %v", name, err)
		}
	}
	// Wrapped, as a 3.3 runner sends it (a proposal names no evidence):
	// skipped, and the report applies; evidence on a proposal is refused.
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{wrap(withdraw(good.RecordID))}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("evidence on a proposal: %v", err)
	}
	out, err = Report(f.as(job.ID), "droid-a", job.ID, []Action{wrap(withdraw())}, DefaultLimits, f.now)
	if err != nil || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "needs evidence") {
		t.Errorf("wrapped: %+v %v", out, err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	if v, _ := f.m.VisibilityHistory(user.RecordID, 0, 1); v.State.State != "visible" {
		t.Fatal("a refused report withdrew the record")
	}
	// Evidence belongs to a change of a record: not to a filing or a note.
	audit := f.claimType(TypeOrganisationAudit, "", nil)
	for name, a := range map[string]Action{
		"a filing": {Kind: KindFile, RecordID: signetWide.RecordID, ContentHeads: []string{signetWide.ID}, MoveHeads: []string{}, Scope: &garden, Reason: "r", Evidence: []string{good.RecordID}},
		"a note":   {Kind: KindNote, Reason: "r", Evidence: []string{good.RecordID}},
	} {
		if _, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{a}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
			t.Errorf("evidence on %s: %v", name, err)
		}
	}
	// Good evidence, in the bounty or signet-wide: applied, with the
	// evidence in the reason and the outcome.
	for _, ev := range [][]string{{good.RecordID, signetWide.RecordID}} {
		out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw(ev...)}, DefaultLimits, f.now)
		if err != nil || len(out.Applied) != 1 || !slices.Equal(out.Evidence[out.Applied[0]], ev) {
			t.Fatalf("good evidence: %+v %v", out, err)
		}
		v, _ := f.m.VisibilityHistory(user.RecordID, 0, 5)
		if v.State.State != "withdrawn" || v.Events.Items[0].Reason != "upkeep: tidy: contradicted (evidence: "+strings.Join(ev, ", ")+")" {
			t.Errorf("withdrawal: %+v", v.Events.Items)
		}
	}
}

// fork gives a revision a second child, as a migrated 2.x fork arrives,
// so its record is in conflict (signet.db's own writes never fork).
func fork(t *testing.T, m *memory.Service, revision string) {
	t.Helper()
	store, _ := m.Store()
	db := store.DB().Writer()
	for _, q := range []string{
		`INSERT INTO revisions SELECT 'revision-fork00000000000000000000000001', record_id, summary || ' (fork)', body, sensitivity, volatility, basis, confidence,
			effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = ?`,
		`INSERT INTO revision_parents VALUES ('revision-fork00000000000000000000000001', ?)`,
		`INSERT INTO revision_sources SELECT 'revision-fork00000000000000000000000001', source_ref FROM revision_sources WHERE revision_id = ?`,
		`INSERT INTO revisions SELECT 'revision-fork00000000000000000000000002', record_id, summary || ' (other)', body, sensitivity, volatility, basis, confidence,
			effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = ?`,
		`INSERT INTO revision_parents VALUES ('revision-fork00000000000000000000000002', ?)`,
		`INSERT INTO revision_sources SELECT 'revision-fork00000000000000000000000002', source_ref FROM revision_sources WHERE revision_id = ?`,
		`UPDATE record_state SET heads = json_array('revision-fork00000000000000000000000001', 'revision-fork00000000000000000000000002'), content_conflict = 1
			WHERE record_id = (SELECT record_id FROM revisions WHERE revision_id = ?)`,
	} {
		if _, err := db.Exec(q, revision); err != nil {
			t.Fatal(err)
		}
	}
}

// The signet-wide jobs' day (C2): every change the audit applies counts,
// against signet_daily; bounty jobs count against their bounty's day
// instead. A 3.3 configuration, with no signet_daily, gets the default.
func TestSignetDailyLimit(t *testing.T) {
	f := newFixture(t)
	y, mo, d := f.now.Date()
	f.now = time.Date(y, mo, d, 1, 0, 0, 0, time.UTC)
	limits := DefaultLimits
	limits.SignetDaily = 2
	note := func(n int) Action { return Action{Kind: KindNote, Reason: fmt.Sprintf("finding %d", n)} }
	audit := f.claimType(TypeOrganisationAudit, "", nil)
	if out, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{note(1), note(2)}, limits, f.now); err != nil || len(out.Applied) != 2 {
		t.Fatal(out, err)
	}
	// A bounty job the same day isn't counted in the signet's.
	job := f.claim("droid-a")
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(f.records["fact"], "x")}, limits, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(AuditEvery / 24)
	audit = f.claimType(TypeOrganisationAudit, "", nil)
	if _, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{note(3)}, limits, f.now); !errors.Is(err, ErrOverLimit) || !strings.Contains(err.Error(), "signet-wide") {
		t.Errorf("a third change the same day: %v", err)
	}
	var old Limits
	if err := json.Unmarshal([]byte(`{"revisions":10,"proposals":10,"bounty_daily":20,"open_proposals":50}`), &old); err != nil || old.Validate() != nil || old.signetDaily() != 20 {
		t.Errorf("a 3.3 configuration: %+v %v", old, old.Validate())
	}
	over := DefaultLimits
	over.SignetDaily = MaxLimits.SignetDaily + 1
	if over.Validate() == nil {
		t.Error("signet_daily over its maximum")
	}
}

// A revision of the user's own record, made on evidence, keeps the
// user's basis, citations, puck reference and source, the board element
// it names included even once the board deleted it (#419); revert puts
// the record back exactly, and a second revert says so.
func TestRevertRestoresARevisionExactly(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	chc := fixtureChaincode(t, f, "exact-chc", "Turn compost weekly.")
	puck, block := f.puck("exact-puck", "Compost", "<p>Turn the compost each Sunday.</p><p>Bins by the shed.</p>")
	quote := "Turn compost weekly."
	cites := []memory.CiteWrite{{ChaincodeID: chc, Quote: &quote}}
	user, err := f.m.Typed().RememberIdempotent("exact-user", memory.Write{Kind: "fact", Scope: &garden, Summary: "Compost each Sunday", Body: "The user turns compost each Sunday.",
		Basis: "user-direction", Confidence: "high", Volatility: "stable", Sensitivity: "public", Reason: "the user", Cites: &cites, Puck: &memory.PuckLink{PuckID: puck, BlockID: block, Element: "text-01"}})
	if err != nil {
		t.Fatal(err)
	}
	f.editText(block, "<p>Turn the compost each Sunday.</p>") // deletes text-01
	before := readRecordState(t, f.m, user.RecordID)
	if len(before.Citations) != 1 || before.Puck != puck+"#"+block+"#text-01" {
		t.Fatalf("fixture: %+v", before)
	}
	evidence, err := f.m.Remember(memory.Write{Kind: "fact", Scope: &garden, Summary: "Compost moved to Saturdays", Body: "Saturdays now.", Basis: "user-direction", Reason: "the user"})
	if err != nil {
		t.Fatal(err)
	}
	job := f.claim("droid-a")
	a := revise(user, "Compost each Saturday")
	a.Evidence = []string{evidence.RecordID}
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	revised := readRecordState(t, f.m, user.RecordID)
	if revised.Summary != "Compost each Saturday" || revised.Basis != "user-direction" || revised.Confidence != "high" || revised.Volatility != "stable" ||
		revised.Sensitivity != "public" || revised.Puck != before.Puck || !reflect.DeepEqual(revised.Citations, before.Citations) {
		t.Errorf("the revision: %+v", revised)
	}
	r, err := Revert(f.owner(), job.ID)
	if err != nil || len(r) != 1 || r[0].By == "" {
		t.Fatalf("revert %+v %v", r, err)
	}
	sameState(t, "the user's record", before, readRecordState(t, f.m, user.RecordID))
	if again, err := Revert(f.owner(), job.ID); err != nil || len(again) != 1 || !again[0].Already || again[0].By != r[0].By {
		t.Errorf("a second revert: %+v %v", again, err)
	}
}

// chaincodeState is everything about a chain code a hide's revert must
// put back: hidden or not, its text, whether its snapshot is served, and
// its search pieces with their context labels.
type chaincodeState struct {
	Hidden bool
	Text   string
	Served bool
	Pieces []string
}

func readChaincodeState(t *testing.T, m *memory.Service, id string) chaincodeState {
	t.Helper()
	st, err := m.RemovalState(id)
	if err != nil {
		t.Fatal(err)
	}
	s := chaincodeState{Hidden: st.Hidden}
	store, _ := m.Store()
	db := store.DB().Reader()
	var sha string
	if err := db.QueryRow("SELECT t.text, c.blob_sha256 FROM chaincode_text t JOIN chaincodes c ON c.chaincode_id = t.chaincode_id WHERE t.chaincode_id = ?", id).Scan(&s.Text, &sha); err != nil {
		t.Fatal(err)
	}
	_, err = m.Blob(sha)
	s.Served = err == nil
	rows, err := db.Query("SELECT item_id, chunk, COALESCE(label, ''), summary, body FROM search_items WHERE owner_id = ? ORDER BY item_id", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var item, label, summary, body string
		var chunk int
		rows.Scan(&item, &chunk, &label, &summary, &body)
		s.Pieces = append(s.Pieces, fmt.Sprintf("%s|%d|%s|%s|%s", item, chunk, label, summary, body))
	}
	return s
}

// The withdraw-then-hide cycle: a tidy withdraws the only record citing
// a chain code, the audit then hides the chain code; reverting both, in
// either order, puts the record and the chain code back exactly, labels
// and search pieces included.
func TestWithdrawThenHideRevertedInBothOrders(t *testing.T) {
	for _, order := range []string{"withdrawal first", "hide first"} {
		t.Run(order, func(t *testing.T) {
			f := newFixture(t)
			f.nameGarden()
			chc := fixtureChaincode(t, f, "cycle-chc", "Mulch keeps moisture in.")
			cites := []memory.CiteWrite{{ChaincodeID: chc}}
			rec, err := f.m.Typed().RememberIdempotent("cycle-rec", memory.Write{Kind: "fact", Scope: &garden, Summary: "Mulch the beds", Body: "Mulch keeps moisture in.",
				Basis: "observation", Reason: "Synthetic", Cites: &cites})
			if err != nil {
				t.Fatal(err)
			}
			// Label the chain code's piece through findability.
			var tr Triggers
			if err := tr.Scan(f.m); err != nil {
				t.Fatal(err)
			}
			if _, err := tr.Queue(f.m, DefaultLimits, f.now); err != nil {
				t.Fatal(err)
			}
			fj, err := Claim(f.m, "droid-a", []string{TypeFindability}, DefaultLimits, f.now)
			if err != nil || fj == nil {
				t.Fatal(fj, err)
			}
			var in struct {
				Items []memory.Piece `json:"items"`
			}
			json.Unmarshal(fj.Inputs, &in)
			var labels []Action
			for _, p := range in.Items {
				if p.OwnerID == chc {
					labels = append(labels, Action{Kind: KindLabel, ItemID: p.ItemID, Label: "Mulch and moisture"})
				}
			}
			if out, err := Report(f.as(fj.ID), "droid-a", fj.ID, labels, DefaultLimits, f.now); err != nil || len(labels) == 0 || len(out.Labels) != len(labels) {
				t.Fatal(out, err)
			}
			// The audit queued beside it found nothing old enough: done.
			if aj, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, DefaultLimits, f.now); err != nil {
				t.Fatal(err)
			} else if aj != nil {
				if _, err := Report(f.as(aj.ID), "droid-a", aj.ID, nil, DefaultLimits, f.now); err != nil {
					t.Fatal(err)
				}
			}
			recBefore, chcBefore := readRecordState(t, f.m, rec.RecordID), readChaincodeState(t, f.m, chc)
			if !chcBefore.Served || len(chcBefore.Pieces) == 0 || !strings.Contains(chcBefore.Pieces[0], "Mulch and moisture") {
				t.Fatalf("fixture: %+v", chcBefore)
			}
			tidy := f.claim("droid-a")
			if out, err := Report(f.as(tidy.ID), "droid-a", tidy.ID, []Action{{Kind: KindWithdraw, RecordID: rec.RecordID, ContentHeads: []string{rec.ID}, VisibilityHeads: []string{},
				Reason: "a duplicate"}}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
				t.Fatal(out, err)
			}
			when := f.now.Add(memory.RemovalAge + time.Hour)
			if err := tr.Scan(f.m); err != nil {
				t.Fatal(err)
			}
			if _, err := tr.Queue(f.m, DefaultLimits, when); err != nil {
				t.Fatal(err)
			}
			audit, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, DefaultLimits, when)
			if err != nil || audit == nil || !removalCandidates(audit)[chc] {
				t.Fatalf("audit %+v %v", audit, err)
			}
			if out, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{{Kind: KindRemoveChaincode, ChaincodeID: chc, Reason: "uncited"}}, DefaultLimits, when); err != nil || len(out.Applied) != 1 {
				t.Fatal(out, err)
			}
			if s := readChaincodeState(t, f.m, chc); !s.Hidden || s.Served || len(s.Pieces) != 0 || s.Text != chcBefore.Text {
				t.Fatalf("hidden: %+v", s)
			}
			jobs := []string{tidy.ID, audit.ID}
			if order == "hide first" {
				jobs = []string{audit.ID, tidy.ID}
			}
			for _, j := range jobs {
				r, err := Revert(f.owner(), j)
				if err != nil || len(r) != 1 || r[0].By == "" {
					t.Fatalf("revert %s: %+v %v", j, r, err)
				}
			}
			sameState(t, "the record", recBefore, readRecordState(t, f.m, rec.RecordID))
			if after := readChaincodeState(t, f.m, chc); !reflect.DeepEqual(after, chcBefore) {
				t.Errorf("the chain code:\nbefore %+v\nafter  %+v", chcBefore, after)
			}
		})
	}
}

// Droid notes (#415 plan review M4) are upkeep findings, not memory: five
// in a bounty don't queue a bounty-upkeep job, where five of an agent's
// entries do; search's journal listing and the search index leave them
// out; bounty_prime's journal and get show them, with kind droid-note.
func TestDroidNotesAreNotMemory(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	key := memory.ScopeKey(garden)
	job := f.claim("droid-a")
	var notes []Action
	for i := range UpkeepEntries {
		notes = append(notes, Action{Kind: KindNote, Reason: fmt.Sprintf("finding %d about the beds", i)})
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, notes, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != UpkeepEntries {
		t.Fatal(out, err)
	}
	var tr Triggers
	queue := func() Queued {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		q, err := tr.Queue(f.m, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	// Only the droid writes that kind.
	if _, err := f.m.AppendJournal("droid-note", "posing as the droid", &garden); !errors.Is(err, memory.ErrInvalidInput) {
		t.Errorf("an agent's droid-note: %v", err)
	}
	f.now = f.now.Add(UpkeepEvery)
	if q := queue(); q[TypeBountyUpkeep] != 0 {
		t.Errorf("the droid's notes queued bounty-upkeep: %v", q)
	}
	for i := range UpkeepEntries {
		if _, err := f.m.AppendJournal("outcome", fmt.Sprintf("Oiled bed %d", i), &garden); err != nil {
			t.Fatal(err)
		}
	}
	f.now = f.now.Add(time.Minute)
	if q := queue(); q[TypeBountyUpkeep] != 1 {
		t.Errorf("an agent's five entries didn't queue bounty-upkeep: %v", q)
	}
	upkeep, err := Claim(f.m, "droid-b", []string{TypeBountyUpkeep}, DefaultLimits, f.now)
	if err != nil || upkeep == nil || upkeep.Scope != key || string(upkeep.Inputs) != `{"journal_entries":5}` {
		t.Errorf("bounty-upkeep inputs: %+v %v", upkeep, err)
	}
	listed, err := f.m.Journal("", nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range listed {
		if e.Kind == "droid-note" {
			t.Errorf("search's journal listing has a droid note: %+v", e)
		}
	}
	if found, _ := f.m.Journal("finding", nil, 50); len(found) != 0 {
		t.Errorf("a query found droid notes: %+v", found)
	}
	store, _ := f.m.Store()
	var pieces int
	store.DB().Reader().QueryRow("SELECT count(*) FROM search_items WHERE class = 'journal' AND kind = 'droid-note'").Scan(&pieces)
	if pieces != 0 {
		t.Errorf("%d droid notes in the search index", pieces)
	}
	e, err := f.m.JournalEntry(out.Applied[0])
	if err != nil || e.Kind != "droid-note" || e.Scope == nil || *e.Scope != garden {
		t.Errorf("get: %+v %v", e, err)
	}
	p, err := f.m.Prime(garden, 16384)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range p.Journal {
		kinds[e.Kind]++
	}
	if kinds["droid-note"] == 0 || kinds["outcome"] == 0 {
		t.Errorf("bounty_prime's journal: %v", kinds)
	}
}

// The audit's candidates (plan review M2): 250 chain codes hidden by real
// audit reports, half of them unhidden by revert, all older than one real
// candidate, never fill the scan's limit: the next audit lists the real
// one, and none of the 250.
func TestHiddenChaincodesDontFillTheScan(t *testing.T) {
	f := newFixture(t)
	var old []string
	for i := range 250 {
		old = append(old, fixtureChaincode(t, f, fmt.Sprintf("scan-old-%03d", i), fmt.Sprintf("Old advice %d.", i)))
	}
	real := fixtureChaincode(t, f, "scan-real", "Advice nobody cites.")
	limits := DefaultLimits
	limits.Revisions, limits.SignetDaily = MaxLimits.Revisions, MaxLimits.SignetDaily
	var tr Triggers
	when := f.now.Add(memory.RemovalAge + time.Hour)
	audit := func() *Job {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Queue(f.m, limits, when); err != nil {
			t.Fatal(err)
		}
		job, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, limits, when)
		if err != nil || job == nil {
			t.Fatalf("claim %+v %v", job, err)
		}
		return job
	}
	var jobs []string
	hidden := 0
	for hidden < len(old) {
		job := audit()
		var actions []Action
		for id := range removalCandidates(job) {
			if id != real {
				actions = append(actions, Action{Kind: KindRemoveChaincode, ChaincodeID: id, Reason: "uncited"})
			}
		}
		out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, limits, when)
		if err != nil || len(out.Applied) != len(actions) || len(actions) == 0 {
			t.Fatalf("audit %d: %d actions, %+v %v", len(jobs), len(actions), out, err)
		}
		hidden += len(actions)
		jobs = append(jobs, job.ID)
		when = when.Add(AuditEvery + time.Hour)
	}
	for _, j := range jobs[:len(jobs)/2] {
		if _, err := Revert(f.owner(), j); err != nil {
			t.Fatal(err)
		}
	}
	job := audit()
	listed := removalCandidates(job)
	if !listed[real] || len(listed) != 1 {
		t.Fatalf("the next audit lists %d candidates (the real one: %v)", len(listed), listed[real])
	}
}

// A change reason fits however long the droid's text: with five evidence
// records, and from a wrapped action whose 1,024-byte rationale is its
// reason. The droid's text is cut at a character boundary; the prefix and
// the evidence stay whole (#415 self-review).
func TestChangeReasonsFit(t *testing.T) {
	ev := []string{"rec-01kzzzzzzzzzzzzzzzzzzzzzzz", "rec-01kzzzzzzzzzzzzzzzzzzzzzz1", "rec-01kzzzzzzzzzzzzzzzzzzzzzz2", "rec-01kzzzzzzzzzzzzzzzzzzzzzz3", "rec-01kzzzzzzzzzzzzzzzzzzzzzz4"}
	for _, c := range []struct {
		text     string
		evidence []string
	}{
		{strings.Repeat("é", 472), ev},
		{strings.Repeat("x", memory.MaxReasonBytes), nil},
		{"proposal prp-1 applied at upgrade: " + strings.Repeat("ü", 600), nil},
		{"short", ev},
	} {
		r := changeReason(TypeOrganisationAudit, c.text, c.evidence)
		if len(r) > memory.MaxReasonBytes || !utf8.ValidString(r) || !strings.HasPrefix(r, "upkeep: organisation-audit: ") {
			t.Errorf("%d bytes: %.60q…", len(r), r)
		}
		if len(c.evidence) > 0 && !strings.HasSuffix(r, " (evidence: "+strings.Join(c.evidence, ", ")+")") {
			t.Errorf("the evidence was cut: %q", r[len(r)-80:])
		}
		if c.text == "short" && r != "upkeep: organisation-audit: short (evidence: "+strings.Join(ev, ", ")+")" {
			t.Errorf("a short reason changed: %q", r)
		}
	}
	// Through a report: a wrapped withdrawal whose rationale is 1,024 bytes
	// applies.
	f := newFixture(t)
	f.nameGarden()
	job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	dup := f.records["dup"]
	a := Action{Kind: KindPropose, Proposal: &Proposed{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: []string{}},
		Rationale: strings.Repeat("r", memory.MaxReasonBytes)}
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Errorf("a long rationale: %+v %v", out, err)
	}
}

// Code review round 1, M1: a report can't cite as evidence a record it
// changes itself, in tidy or the audit; a wrapped action citing one is
// skipped. L3: evidence named on a record that isn't the user's own is
// checked too.
func TestEvidenceTheReportChanges(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	user := f.records["user"]
	saved := func(summary string, scope *memory.Scope) memory.Revision {
		t.Helper()
		r, err := f.m.Remember(memory.Write{Kind: "fact", Scope: scope, Summary: summary, Body: summary + ".", Basis: "observation", Reason: "Synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	e := saved("Compost moved to Saturdays", &garden)
	withdraw := func(r memory.Revision, evidence ...string) Action {
		return Action{Kind: KindWithdraw, RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "outdated", Evidence: evidence}
	}
	job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	for name, actions := range map[string][]Action{
		"withdrawing the evidence": {withdraw(e), withdraw(user, e.RecordID)},
		"revising the evidence":    {revise(e, "Compost on Saturdays, maybe"), withdraw(user, e.RecordID)},
	} {
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "changed by this same report") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// L3: bad evidence on a record that isn't the user's own.
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw(f.records["dup"], "record-unknown")}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "isn't a current record") {
		t.Errorf("unchecked evidence: %v", err)
	}
	// Nothing was written; the evidence alone, unchanged, still serves.
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw(user, e.RecordID)}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatalf("with evidence the report leaves alone: %+v %v", out, err)
	}

	// The audit, signet-wide: the same refusal.
	loose, target := saved("Ladders are rented", nil), memory.Revision{}
	var err error
	if target, err = f.m.Remember(memory.Write{Kind: "decision", Summary: "Buy a ladder", Body: "Buy one.", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
		t.Fatal(err)
	}
	later := saved("Ladders are rented now", nil)
	audit := f.claimType(TypeOrganisationAudit, "", nil)
	if _, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{withdraw(later), withdraw(target, later.RecordID)}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "changed by this same report") {
		t.Errorf("the audit: %v", err)
	}
	// Wrapped, as a 3.3 runner sends it, the change is skipped instead;
	// evidence can't be wrapped, so a direct one cites a record the
	// wrapped withdrawal changes.
	wrapped := Action{Kind: KindPropose, Proposal: &Proposed{Kind: KindWithdraw, RecordID: later.RecordID, ContentHeads: []string{later.ID}, VisibilityHeads: []string{}, Reason: "dup"}, Rationale: "r"}
	if _, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{wrapped, withdraw(target, later.RecordID)}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a wrapped change of the evidence: %v", err)
	}
	if out, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{withdraw(loose)}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Errorf("the audit's own withdrawal: %+v %v", out, err)
	}
}

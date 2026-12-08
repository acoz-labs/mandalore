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
// user's basis, citations, puck reference and source; revert puts the
// record back exactly, and a second revert says so.
func TestRevertRestoresARevisionExactly(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	chc := fixtureChaincode(t, f, "exact-chc", "Turn compost weekly.")
	puck, block := f.puck("exact-puck", "Compost", "<p>Turn the compost each Sunday.</p>")
	quote := "Turn compost weekly."
	cites := []memory.CiteWrite{{ChaincodeID: chc, Quote: &quote}}
	user, err := f.m.Typed().RememberIdempotent("exact-user", memory.Write{Kind: "fact", Scope: &garden, Summary: "Compost each Sunday", Body: "The user turns compost each Sunday.",
		Basis: "user-direction", Confidence: "high", Volatility: "stable", Sensitivity: "public", Reason: "the user", Cites: &cites, Puck: &memory.PuckLink{PuckID: puck, BlockID: block}})
	if err != nil {
		t.Fatal(err)
	}
	before := readRecordState(t, f.m, user.RecordID)
	if len(before.Citations) != 1 || before.Puck == "" {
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

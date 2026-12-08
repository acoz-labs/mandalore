package droid

// Built into a v3.3.2 checkout by bin/droid-proposals-fixture, never into
// this tree: it makes open, declined and stale proposals through 3.3.2's
// own reports and decisions, then writes the signet and what it made to
// MANDALORE_PROPOSALS_OUT (#415, the one-time step's tests).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

func TestWriteProposalsFixture(t *testing.T) {
	dir := os.Getenv("MANDALORE_PROPOSALS_OUT")
	if dir == "" {
		t.Skip("MANDALORE_PROPOSALS_OUT is unset")
	}
	f := newFixture(t)
	f.nameGarden()
	ctx := context.Background()
	ids := map[string]string{"signet": f.m.ID(), "device": f.device}
	for name, r := range f.records {
		ids["record:"+name] = r.RecordID
	}
	report := func(job *Job, now time.Time, actions ...Action) Outcome {
		t.Helper()
		out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, now)
		if err != nil || len(out.Proposals) != len(actions) {
			t.Fatalf("report %s: %+v %v", job.Type, out, err)
		}
		return out
	}
	withdraw := func(r memory.Revision, why string) Action {
		return Action{Kind: KindWithdraw, RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: f.visibilityHeads(r), Reason: why}
	}

	// A procedure that cites a chain code and came from a puck: tidy may
	// only propose its revision.
	guideChc := fixtureChaincode(t, f, "guide-chc", "Oil cedar each spring with linseed.")
	puck, block := f.puck("guide-puck", "Oiling", "<p>Oil the cedar beds with linseed each spring.</p>")
	cites := []memory.CiteWrite{{ChaincodeID: guideChc}}
	w := memory.Write{Kind: "procedure", Scope: &garden, Summary: "Oil the cedar beds", Body: "Oil the cedar beds with linseed each spring.",
		Basis: "observation", Reason: "Synthetic fixture", Cites: &cites, Puck: &memory.PuckLink{PuckID: puck, BlockID: block}}
	guide, err := f.m.Typed().RememberIdempotent("fixture-guide", w)
	if err != nil {
		t.Fatal(err)
	}
	ids["record:guide"], ids["chaincode:guide"], ids["puck:guide"] = guide.RecordID, guideChc, puck
	pref, err := f.m.Remember(memory.Write{Kind: "preference", Summary: "Prefers cedar", Body: "The user prefers cedar.", Basis: "user-direction", Reason: "Synthetic fixture"})
	if err != nil {
		t.Fatal(err)
	}
	ids["record:pref"] = pref.RecordID

	// Tidy: a withdrawal (applied at the step), a procedure's revision
	// (applied), a decision's revision (the user's own: lapses), a
	// withdrawal the user's correction makes stale, and one declined.
	tidy := f.claim("droid-a")
	ids["job:tidy"] = tidy.ID
	out := report(tidy, f.now,
		withdraw(f.records["dup"], "duplicate of the cedar record"),
		revise(guide, "Oil the cedar beds each autumn"),
		revise(f.records["decision"], "Water on dry mornings"),
		withdraw(f.records["newer"], "superseded"),
		withdraw(f.records["fact"], "the beds are cedar now"),
	)
	for i, name := range []string{"withdraw", "revise", "protected", "stale", "declined"} {
		ids["proposal:"+name] = out.Proposals[i]
	}
	if d, err := Decide(ctx, f.m, ids["proposal:declined"], false, f.now); err != nil || d.State != "declined" {
		t.Fatalf("decline %+v %v", d, err)
	}
	newer, heads := f.head(f.records["newer"].RecordID)
	if _, err := f.m.Remember(memory.Write{RecordID: newer.RecordID, Supersedes: heads, Kind: "fact", Scope: &garden, Summary: "Beds are cedar, oiled",
		Body: "The cedar beds are oiled.", Basis: "observation", Reason: "the user"}); err != nil {
		t.Fatal(err)
	}

	// A second tidy proposes withdrawing the procedure too: two open
	// proposals on one record. The step applies the older; this one lapses
	// on its heads.
	f.now = f.now.Add(TidyEvery)
	tidy2 := f.claim("droid-a")
	ids["job:tidy2"] = tidy2.ID
	ids["proposal:second"] = report(tidy2, f.now, withdraw(guide, "folded into the oiling procedure")).Proposals[0]

	// bounty-upkeep: filing the user's preference is a proposal (it lapses
	// at the step: the user's own).
	upkeep := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	ids["job:upkeep"] = upkeep.ID
	ids["proposal:upkeep-file"] = report(upkeep, f.now, Action{Kind: KindFile, RecordID: pref.RecordID, ContentHeads: []string{pref.ID}, MoveHeads: []string{}, Reason: "about the garden"}).Proposals[0]

	// The audit, past the removal age: a filing, two notes, and four
	// removals (one fresh, one cited since, one captured since, one
	// declined).
	loose := f.loose("Ladder rental")
	ids["record:loose"] = loose.RecordID
	chc := map[string]string{}
	for _, k := range []string{"fresh", "cited", "captured", "declined"} {
		chc[k] = fixtureChaincode(t, f, "removal-"+k, "Old advice: "+k+".")
		ids["chaincode:"+k] = chc[k]
	}
	when := f.now.Add(memory.RemovalAge + time.Hour)
	ids["when"] = when.Format(time.RFC3339Nano)
	var tr Triggers
	if err := tr.Scan(f.m); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Queue(f.m, DefaultLimits, when); err != nil {
		t.Fatal(err)
	}
	audit, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, DefaultLimits, when)
	if err != nil || audit == nil {
		t.Fatalf("audit %+v %v", audit, err)
	}
	ids["job:audit"] = audit.ID
	propose := func(p Proposed, why string) Action { return Action{Kind: KindPropose, Proposal: &p, Rationale: why} }
	fact := f.records["fact"]
	out = report(audit, when,
		propose(Proposed{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Scope: &garden}, "a record with no bounty"),
		propose(Proposed{Kind: KindNote, Reason: "project:garden and project:allotment look like one bounty"}, "near-duplicate names"),
		propose(Proposed{Kind: KindNote, RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, Reason: "pine and cedar records disagree"}, "a contradiction"),
		propose(Proposed{Kind: KindRemoveChaincode, ChaincodeID: chc["fresh"]}, "nothing cites it"),
		propose(Proposed{Kind: KindRemoveChaincode, ChaincodeID: chc["cited"]}, "nothing cites it"),
		propose(Proposed{Kind: KindRemoveChaincode, ChaincodeID: chc["captured"]}, "nothing cites it"),
		propose(Proposed{Kind: KindRemoveChaincode, ChaincodeID: chc["declined"]}, "nothing cites it"),
	)
	for i, name := range []string{"file", "note", "note-record", "remove-fresh", "remove-cited", "remove-captured", "remove-declined"} {
		ids["proposal:"+name] = out.Proposals[i]
	}
	if d, err := Decide(ctx, f.m, ids["proposal:remove-declined"], false, when); err != nil || d.State != "declined" {
		t.Fatalf("decline %+v %v", d, err)
	}
	citing := []memory.CiteWrite{{ChaincodeID: chc["cited"]}}
	if _, err := f.m.Typed().RememberIdempotent("fixture-cites", memory.Write{Kind: "fact", Scope: &garden, Summary: "Hedge advice", Body: "Synthetic.",
		Basis: "observation", Reason: "Synthetic fixture", Cites: &citing}); err != nil {
		t.Fatal(err)
	}
	u, status, text := "https://example.org/mirror", 200, "Old advice: captured."
	if _, err := f.m.Typed().SaveChaincodeIdempotent("removal-captured-again", memory.ChaincodeWrite{Request: "again", Kind: "page", Title: "Again", Origin: "fetched",
		URL: &u, FinalURL: &u, Status: &status, MediaType: "text/html", Content: []byte("<p>removal-captured</p>"), Text: &text}); err != nil {
		t.Fatal(err)
	}

	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("VACUUM INTO ?", filepath.Join(dir, "signet.db")); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.MarshalIndent(ids, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestWriteManyProposals writes, for the one-time step's cost (#415), a
// signet with MANDALORE_PROPOSALS_MANY open withdrawal proposals (at most
// 200, 3.3.2's open limit), 10 a tidy job, made by 3.3.2's own reports,
// to MANDALORE_PROPOSALS_OUT. Not part of the committed fixture.
func TestWriteManyProposals(t *testing.T) {
	dir, n := os.Getenv("MANDALORE_PROPOSALS_OUT"), 0
	fmt.Sscan(os.Getenv("MANDALORE_PROPOSALS_MANY"), &n)
	if dir == "" || n < 1 || n > 200 {
		t.Skip("MANDALORE_PROPOSALS_OUT or MANDALORE_PROPOSALS_MANY (1–200) is unset")
	}
	f := newFixture(t)
	f.nameGarden()
	limits := DefaultLimits
	limits.OpenProposals = 200
	var records []memory.Revision
	for i := range n {
		r, err := f.m.Remember(memory.Write{Kind: "fact", Scope: &garden, Summary: fmt.Sprintf("Bed %d is pine", i), Body: "Synthetic.", Basis: "observation", Reason: "Synthetic fixture"})
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	for start := 0; start < n; start += 10 {
		f.now = f.now.Add(TidyEvery)
		job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
		var actions []Action
		for _, r := range records[start:min(start+10, n)] {
			actions = append(actions, Action{Kind: KindWithdraw, RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: f.visibilityHeads(r), Reason: "a duplicate"})
		}
		out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, limits, f.now)
		if err != nil || len(out.Proposals) != len(actions) {
			t.Fatalf("report: %+v %v", out, err)
		}
	}
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("VACUUM INTO ?", filepath.Join(dir, "signet.db")); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"when": f.now, "device": f.device})
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

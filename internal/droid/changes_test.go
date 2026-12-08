package droid

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// The listing (#415 acceptance 4): every kind of change, made by real
// reports, with before and after, its reason and evidence, the revert
// that undid it, and paging by whole writes.
func TestChangesListsEveryKind(t *testing.T) {
	f := newFixture(t)
	since := f.now.Add(-time.Second)
	loose := f.loose("Ladder rental")
	fact, dup, user := f.records["fact"], f.records["dup"], f.records["user"]
	evidence, err := f.m.Remember(memory.Write{Kind: "fact", Scope: &garden, Summary: "Compost on Saturdays now", Body: "Saturdays.", Basis: "user-direction", Reason: "the user"})
	if err != nil {
		t.Fatal(err)
	}
	report := func(job *Job, actions ...Action) Outcome {
		t.Helper()
		out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// bounty-upkeep: describe, state, file.
	upkeep := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	report(upkeep,
		Action{Kind: KindDescribe, Name: "Garden", Description: "The vegetable garden.", Reason: "unnamed"},
		Action{Kind: KindState, Summary: "Garden: beds rebuilt", Body: "Cedar.", Reason: "entries"},
		Action{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "the garden's"})
	// tidy: revise, withdraw with evidence, note.
	tidy := f.claim("droid-a")
	withdrawUser := Action{Kind: KindWithdraw, RecordID: user.RecordID, ContentHeads: []string{user.ID}, VisibilityHeads: []string{}, Reason: "contradicted", Evidence: []string{evidence.RecordID}}
	out := report(tidy, revise(fact, "Beds were pine"), withdrawUser,
		Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: []string{}, Reason: "duplicate"},
		Action{Kind: KindNote, Reason: "the beds' records disagree"})
	withdrawalID := out.Applied[1]
	// The audit: a hide.
	chc := fixtureChaincode(t, f, "changes-chc", "Old hedge advice.")
	when := f.now.Add(memory.RemovalAge + time.Hour)
	var tr Triggers
	if err := tr.Scan(f.m); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Queue(f.m, DefaultLimits, when); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{TypeFindability, TypeProbeQuestions, TypeOrganisationAudit} {
		job, err := Claim(f.m, "droid-a", []string{typ}, DefaultLimits, when)
		if err != nil || job == nil {
			t.Fatalf("claim %s: %v %v", typ, job, err)
		}
		var actions []Action
		switch typ {
		case TypeFindability:
			var in struct {
				Items []memory.Piece `json:"items"`
			}
			json.Unmarshal(job.Inputs, &in)
			actions = []Action{{Kind: KindLabel, ItemID: in.Items[0].ItemID, Label: "Hedge advice"}}
		case TypeProbeQuestions:
			actions = []Action{{Kind: KindProbe, RecordID: inputItems(job)[0], Questions: []string{"What wood are the beds?", "When are they oiled?"}}}
		case TypeOrganisationAudit:
			actions = []Action{{Kind: KindRemoveChaincode, ChaincodeID: chc, Reason: "uncited"}}
		}
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, when); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	// A link job.
	f.queueLinks()
	lj, in := f.claimLink("droid-a")
	// Records saved in one millisecond have no order: take one with a
	// candidate, wherever it is in the job.
	i := slices.IndexFunc(in.Records, func(r memory.LinkJobRecord) bool { return len(r.Candidates) > 0 })
	if i < 0 {
		t.Fatalf("no record with a candidate: %+v", in.Records)
	}
	r := in.Records[i]
	if _, err := Report(f.as(lj.ID), "droid-a", lj.ID, []Action{{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	// The owner reverts the tidy.
	if _, err := Revert(f.owner(), tidy.ID); err != nil {
		t.Fatal(err)
	}
	list, err := Changes(f.m, since, "")
	if err != nil || list.Cursor != "" {
		t.Fatalf("changes: %+v %v", list, err)
	}
	byKind := map[string][]Change{}
	for _, c := range list.Changes {
		if c.JobID == "" || c.JobType == "" || c.At == "" || c.ID == "" {
			t.Errorf("incomplete: %+v", c)
		}
		byKind[c.Kind] = append(byKind[c.Kind], c)
	}
	for kind, n := range map[string]int{"describe": 1, "state": 1, "move": 1, "revise": 1, "withdraw": 2, "note": 1, "label": 1, "probe": 1, "hide": 1, "link": 1} {
		if len(byKind[kind]) != n {
			t.Errorf("%d %s changes, want %d: %+v", len(byKind[kind]), kind, n, byKind[kind])
		}
	}
	rev := byKind["revise"][0]
	if rev.Before != fact.Summary || rev.After != "Beds were pine" || rev.RevertedBy == "" || rev.Reason != "upkeep: tidy: replaced by a newer record" {
		t.Errorf("revise: %+v", rev)
	}
	for _, w := range byKind["withdraw"] {
		if w.Before != "visible" || w.After != "withdrawn" || w.RevertedBy == "" {
			t.Errorf("withdraw: %+v", w)
		}
		if w.ID == withdrawalID && (len(w.Evidence) != 1 || w.Evidence[0] != evidence.RecordID || w.Summary != user.Summary) {
			t.Errorf("the withdrawal on evidence: %+v", w)
		}
	}
	if c := byKind["state"][0]; c.Before != "" || c.After != "Garden: beds rebuilt" || c.RevertedBy != "" {
		t.Errorf("state: %+v", c)
	}
	if c := byKind["move"][0]; c.Before != "signet:"+f.m.ID() || c.After != memory.ScopeKey(garden) || c.Summary != loose.Summary {
		t.Errorf("move: %+v", c)
	}
	if c := byKind["hide"][0]; c.ChaincodeID != chc || c.Before != "served" || c.After != "hidden" || !strings.Contains(c.Summary, "changes-chc") {
		t.Errorf("hide: %+v", c)
	}
	if c := byKind["note"][0]; c.After != "the beds' records disagree" || c.Bounty == "" {
		t.Errorf("note: %+v", c)
	}
	if c := byKind["probe"][0]; c.After != "2 questions" || c.RecordID == "" {
		t.Errorf("probe: %+v", c)
	}
	if c := byKind["link"][0]; c.LinkID == "" || !strings.Contains(c.After, "see-also") {
		t.Errorf("link: %+v", c)
	}
	// Paging by whole writes: a page ends after the write that reaches the
	// size, and the cursor reads on.
	pageSize = 2
	t.Cleanup(func() { pageSize = ChangesPage })
	var all []Change
	cursor := ""
	pages := 0
	for {
		page, err := Changes(f.m, since, cursor)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page.Changes...)
		pages++
		if page.Cursor == "" {
			break
		}
		cursor = page.Cursor
	}
	if len(all) != len(list.Changes) || pages < 4 {
		t.Errorf("%d changes in %d pages, want %d", len(all), pages, len(list.Changes))
	}
	for i := range all {
		if all[i].ID != list.Changes[i].ID {
			t.Errorf("page order differs at %d", i)
		}
	}
	// Since a later time: only what came after.
	if later, err := Changes(f.m, when.Add(time.Hour), ""); err != nil || len(later.Changes) != 0 {
		t.Errorf("since later: %+v %v", later, err)
	}
	if _, err := Changes(f.m, since, "x"); err == nil {
		t.Error("a bad cursor")
	}
}

// Code review round 1, L2: an agent's correction that borrows the revert
// reason isn't a revert: the listing shows no reverted_by, and upkeep
// revert finds the record changed since, not already reverted.
func TestARevertReasonAloneIsNoRevert(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	fact := f.records["fact"]
	since := f.now.Add(-time.Second)
	job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(fact, "Beds were pine")}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	// f.m writes through MCP, as an agent.
	if _, err := f.m.Remember(memory.Write{RecordID: fact.RecordID, Supersedes: out.Applied, Kind: "fact", Scope: &garden, Summary: fact.Summary, Body: fact.Body,
		Basis: "observation", Reason: RevertReason + job.ID}); err != nil {
		t.Fatal(err)
	}
	list, err := Changes(f.m, since, "")
	if err != nil || len(list.Changes) != 1 || list.Changes[0].RevertedBy != "" {
		t.Fatalf("listing: %+v %v", list, err)
	}
	r, err := Revert(f.owner(), job.ID)
	if err != nil || len(r) != 1 || r[0].Already || r[0].By != "" || !strings.Contains(r[0].Note, "changed since") {
		t.Fatalf("revert: %+v %v", r, err)
	}
}

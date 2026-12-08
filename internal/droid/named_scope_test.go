package droid

import (
	"errors"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// dump is every row of the fixture's signet.db.
func (f *fixture) dump() string {
	f.t.Helper()
	store, err := f.m.Store()
	if err != nil {
		f.t.Fatal(err)
	}
	return testfixture.Dump(f.t, store.DB().Reader())
}

// #389: a bounty-upkeep report that files a record into its unnamed
// bounty, or writes a new state record there, is refused whole with
// nothing written; the same report with the describe listed last applies
// all of it; the droid still revises a record in the unnamed bounty, and
// reverting its job puts the filed record back.
func TestUpkeepIntoAnUnnamedBounty(t *testing.T) {
	f := newFixture(t)
	key := memory.ScopeKey(garden)
	loose := f.loose("Ladder rental")
	job := f.claimType(TypeBountyUpkeep, key, nil)
	file := Action{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "about the garden"}
	state := Action{Kind: KindState, Summary: "Garden: beds oiled", Body: "All beds are oiled.", Reason: "the journal"}
	describe := Action{Kind: KindDescribe, Name: "Garden", Description: "The vegetable garden.", Reason: "it had no name"}
	for name, a := range map[string]Action{"filing": file, "the state record": state} {
		before := f.dump()
		_, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "scope project/garden has no bounty name") {
			t.Fatalf("%s: %v", name, err)
		}
		if f.dump() != before {
			t.Fatalf("a refused %s wrote", name)
		}
	}
	// A revision of a record already in the unnamed bounty still applies.
	fact := f.records["fact"]
	if _, err := Enqueue(f.m, TypeTidy, key, nil, f.now); err != nil {
		t.Fatal(err)
	}
	tidy, err := Claim(f.m, "droid-b", []string{TypeTidy}, DefaultLimits, f.now)
	if err != nil || tidy == nil {
		t.Fatal(tidy, err)
	}
	if out, err := Report(f.as(tidy.ID), "droid-b", tidy.ID, []Action{revise(fact, "Beds were pine")}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatalf("a revision in the unnamed bounty: %+v %v", out, err)
	}
	// The describe listed last names the bounty first.
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{state, file, describe}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 3 || !strings.HasPrefix(out.Applied[0], "label-") {
		t.Fatalf("describe last: %+v %v", out, err)
	}
	if f.placement(loose.RecordID) != garden {
		t.Fatal("the record wasn't filed")
	}
	// Reverting the job's move puts the record back where it came from.
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p := f.placement(loose.RecordID); p.Kind != "signet" {
		t.Fatalf("revert left it in %+v (%+v)", p, reverted)
	}
}

// The audit's filing into an unnamed bounty is refused with nothing
// written, or dropped with the reason when wrapped; once the bounty is
// named it applies.
func TestAuditFilingIntoAnUnnamedBounty(t *testing.T) {
	f := newFixture(t)
	allotment := memory.Scope{Kind: "project", ID: "allotment"}
	loose := f.loose("Ladder rental")
	job := f.claimType(TypeOrganisationAudit, "", nil)
	file := Action{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Scope: &allotment, Reason: "a record with no bounty"}
	before := f.dump()
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{file}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "scope project/allotment has no bounty name") {
		t.Fatalf("filing into an unnamed bounty: %v", err)
	}
	if f.dump() != before {
		t.Fatal("a refused report wrote")
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindPropose, Proposal: &Proposed{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Scope: &allotment}, Rationale: "a record with no bounty"}}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 0 || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "no bounty name") {
		t.Fatalf("a wrapped filing: %+v %v", out, err)
	}
	if _, err := f.m.NameScope(memory.ScopeLabelWrite{Scope: allotment, Name: "Allotment", Description: "The allotment.", Reason: "Named"}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(AuditEvery)
	job = f.claimType(TypeOrganisationAudit, "", nil)
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{file}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatalf("once named: %+v %v", out, err)
	}
	if f.placement(loose.RecordID) != allotment {
		t.Fatal("the filing didn't move the record")
	}
}

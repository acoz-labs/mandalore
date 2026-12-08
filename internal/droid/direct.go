package droid

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Direct application (#415): every action a job type may make is applied
// when the droid reports it, as a write carrying the job's ID. Two rules
// guard the user's own: a change to a record the user stated needs a newer
// record of theirs as evidence (rule 2), and a change the owner reverted,
// or a proposal the user declined, isn't made again until the record has a
// write of its own (decision 2a).

// MaxEvidence is how many records one action may name as evidence.
const MaxEvidence = 5

// RevertReason is the change reason of every write `upkeep revert` makes
// for a job, followed by the job's ID.
const RevertReason = "revert upkeep job "

// revertWrite is the SQL condition, on writes w, of a write `upkeep
// revert` made: through the CLI, with no job ID (its reason is checked
// beside it).
const revertWrite = "w.via = 'cli' AND w.job_id IS NULL"

// isRevert reports whether the write that made a row of table, found by
// its key column, is `upkeep revert`'s for reason. Table and key are the
// caller's constants.
func isRevert(b *memory.Batch, table, key, reasonColumn, id, reason string) bool {
	var ok bool
	err := b.QueryRow(`SELECT x.`+reasonColumn+` = ? AND `+revertWrite+` FROM `+table+` x JOIN writes w ON w.write_id = x.write_id WHERE x.`+key+` = ?`, reason, id).Scan(&ok)
	return err == nil && ok
}

// humanVia are the surfaces a person or an agent writes through: only
// their writes count as evidence or lift a refusal.
const humanVia = "('mcp','page','cli')"

// writeOrder reads a revision's write: its order in the signet, whether a
// droid job made it, its surface, and whether it is a revert's (`upkeep
// revert`: a cli write with no job ID and the revert reason).
func writeOrder(b *memory.Batch, revisionID string) (order int64, job bool, via string, revert bool, err error) {
	var reason string
	err = b.QueryRow(`SELECT w.rowid, w.job_id IS NOT NULL, w.via, v.change_reason FROM revisions v JOIN writes w ON w.write_id = v.write_id WHERE v.revision_id = ?`,
		revisionID).Scan(&order, &job, &via, &reason)
	revert = !job && via == "cli" && strings.HasPrefix(reason, RevertReason)
	return
}

// evidenceError is a rule-2 refusal: its text says why.
type evidenceError struct{ msg string }

func (e evidenceError) Error() string { return e.msg }

// needsEvidence is rule 2's refusal of a change to the user's own record
// with no evidence named.
var needsEvidence = evidenceError{"revising or withdrawing a record the user stated (basis user-direction, or a decision or preference) needs evidence: " +
	"name in evidence a newer record that shows it is outdated or contradicted"}

// checkEvidence checks rule 2 for a change to target, whose current head
// is head: each evidence record is a different record, recallable now
// (visible, one head, no placement conflict), one the job can read, and
// no action of the same report changes it (changing), and
// its current head was written after head by a write no droid job made,
// through mcp, page or cli, and not by `upkeep revert`: a revert puts
// back old content, so it shows nothing newer (#415 self-review).
func checkEvidence(b *memory.Batch, job *Job, target string, head memory.Revision, recallable map[string]memory.Revision, changing map[string]bool, evidence []string) error {
	if len(evidence) == 0 {
		return needsEvidence
	}
	after, _, _, _, err := writeOrder(b, head.ID)
	if err != nil {
		return err
	}
	for _, id := range evidence {
		r, ok := recallable[id]
		switch {
		case id == target:
			return evidenceError{"evidence " + id + " is the record being changed; name a different, newer record"}
		case changing[id]:
			return evidenceError{"evidence " + id + " is changed by this same report; name a record the report leaves as it is"}
		case !ok:
			return evidenceError{"evidence " + id + " isn't a current record: it is unknown, withdrawn, or in conflict"}
		case job.Scope != "" && memory.ScopeKey(r.Scope) != job.Scope && r.Scope.Kind != "signet":
			return evidenceError{"evidence " + id + " is outside the job's bounty"}
		}
		order, byJob, via, revert, err := writeOrder(b, r.ID)
		if err != nil {
			return err
		}
		switch {
		case byJob:
			return evidenceError{"evidence " + id + " was written by a droid job; name a record the user or an agent wrote"}
		case revert:
			return evidenceError{"evidence " + id + " was last written by an upkeep revert, which restores old content; name a record the user or an agent wrote"}
		case !strings.Contains(humanVia, "'"+via+"'"):
			return evidenceError{"evidence " + id + " was written by " + via + ", not by the user or an agent"}
		case order <= after:
			return evidenceError{"evidence " + id + " isn't newer than the record being changed"}
		}
	}
	return nil
}

// Groups of record changes a revert or a decline refuses again.
const (
	groupContent    = "content"    // revise, state correction
	groupVisibility = "visibility" // withdraw
	groupMove       = "move"       // file
)

// groupOf is the group of an action kind.
func groupOf(kind string) string {
	switch kind {
	case KindWithdraw:
		return groupVisibility
	case KindFile:
		return groupMove
	}
	return groupContent
}

// refusals are, per group, the newest write order of a revert or a
// decline of that group on one record.
type refusals map[string]int64

// The record's writes recordRefusals reads, by the per-record indexes
// (TestRefusalQueriesUseTheirIndexes).
const (
	sqlRecordRevisions  = `SELECT w.rowid, x.change_reason, w.job_id IS NULL, w.via FROM revisions x JOIN writes w ON w.write_id = x.write_id WHERE x.record_id = ?`
	sqlRecordVisibility = `SELECT w.rowid, x.reason, w.job_id IS NULL, w.via FROM visibility_events x JOIN writes w ON w.write_id = x.write_id WHERE x.record_id = ?`
	sqlRecordMoves      = `SELECT w.rowid, x.reason, w.job_id IS NULL, w.via FROM record_moves x JOIN writes w ON w.write_id = x.write_id WHERE x.record_id = ?`
)

// recordRefusals reads a record's reverts (writes `upkeep revert` made:
// the revert reason on a cli write with no job ID) and declined proposals,
// by group, with the newest qualifying write since: a revision, visibility
// event or move of the record by a person's or agent's write that isn't a
// revert. It returns the reason an action of kind is refused, or "".
func recordRefusals(b *memory.Batch, recordID, kind string) (string, error) {
	type event struct {
		group  string
		order  int64
		revert bool
		human  bool
	}
	var events []event
	for _, q := range []struct{ group, sql string }{
		{groupContent, sqlRecordRevisions}, {groupVisibility, sqlRecordVisibility}, {groupMove, sqlRecordMoves},
	} {
		rows, err := b.Query(q.sql, recordID)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var e event
			var reason, via string
			var noJob bool
			if err := rows.Scan(&e.order, &reason, &noJob, &via); err != nil {
				rows.Close()
				return "", err
			}
			e.group = q.group
			e.revert = noJob && via == "cli" && strings.HasPrefix(reason, RevertReason)
			e.human = noJob && strings.Contains(humanVia, "'"+via+"'") && !e.revert
			events = append(events, e)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return "", err
		}
	}
	// Declined proposals on the record, by the write that declined them.
	// The proposals table is frozen since 3.4: no proposal is made.
	rows, err := b.Query(`SELECT p.action ->> '$.kind', w.rowid FROM proposals p JOIN writes w ON w.write_id = p.decided_write
		WHERE p.state = 'declined' AND p.action ->> '$.record_id' = ?`, recordID)
	if err != nil {
		return "", err
	}
	declined := map[string]int64{}
	for rows.Next() {
		var k string
		var order int64
		if err := rows.Scan(&k, &order); err != nil {
			rows.Close()
			return "", err
		}
		if k == KindRevise || k == KindWithdraw || k == KindFile {
			declined[groupOf(k)] = max(declined[groupOf(k)], order)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", err
	}
	var lastHuman int64
	reverted := refusals{}
	for _, e := range events {
		if e.human {
			lastHuman = max(lastHuman, e.order)
		}
		if e.revert {
			reverted[e.group] = max(reverted[e.group], e.order)
		}
	}
	group := groupOf(kind)
	// A reverted revision also refuses a withdrawal (plan review L5): the
	// owner kept the record's content.
	revert := reverted[group]
	if group == groupVisibility {
		revert = max(revert, reverted[groupContent])
	}
	switch {
	case revert > lastHuman:
		return "reverted by the owner: a " + kind + " of this record waits for a write of the user's or an agent's to it", nil
	case declined[group] > lastHuman:
		return "declined by the user: a " + kind + " of this record waits for a write of the user's or an agent's to it", nil
	}
	return "", nil
}

// Skipped is an action dropped without refusing the report: a wrapped
// proposal the job can't make directly or that fails rule 2, or a change
// the owner reverted or the user declined.
type Skipped struct {
	Kind        string `json:"kind"`
	RecordID    string `json:"record_id,omitempty"`
	ChaincodeID string `json:"chaincode_id,omitempty"`
	Reason      string `json:"reason"`
}

// direct lists, per job type, the kinds it applies directly; a propose
// action is applied as the kind it wraps when that kind is listed here.
var direct = map[string][]string{
	TypeTidy:              {KindRevise, KindWithdraw, KindNote},
	TypeBountyUpkeep:      {KindState, KindFile, KindDescribe, KindNote},
	TypeOrganisationAudit: {KindWithdraw, KindFile, KindRemoveChaincode, KindNote},
	TypeProbeQuestions:    {KindProbe},
	TypeFindability:       {KindLabel},
	TypeLink:              {KindLink},
}

// noteScope is where a note goes: the job's bounty, or for a signet-wide
// job the named record's bounty, or signet-wide.
func noteScope(job *Job, t target, known bool) *memory.Scope {
	if s, ok := bountyOf(job.Scope); ok {
		return &s
	}
	if known && bountyScope(t.head.Scope) {
		s := t.head.Scope
		return &s
	}
	return nil
}

// noteText is a note's journal text: the finding, and the record it is
// about.
func noteText(a Action) string {
	if a.RecordID == "" {
		return a.Reason
	}
	return fmt.Sprintf("%s (record %s)", a.Reason, a.RecordID)
}

// isKind reports whether kind is one of kinds.
func isKind(kind string, kinds ...string) bool { return slices.Contains(kinds, kind) }

// puckRef is the puck a revision's takeaway came from, if any.
func puckRef(b *memory.Batch, revisionID string) (*memory.PuckLink, error) {
	var p memory.PuckLink
	var block sql.NullString
	err := b.QueryRow("SELECT puck_id, block_id FROM puck_refs WHERE revision_id = ?", revisionID).Scan(&p.PuckID, &block)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	p.BlockID = block.String
	return &p, err
}

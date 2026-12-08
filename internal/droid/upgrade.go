package droid

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The one-time step (#415, plan decision 6): proposals still open when a
// signet first runs 3.4 are applied as their job would apply them now, or
// lapse. It runs in the droid's upkeep, under the signet's lock, one
// transaction per proposal, oldest first, so a crash leaves each proposal
// done or open and the next pass continues. Each applied write carries the
// proposal's job and its creating write's author, via system, so revert
// and the changes listing find it by the job's ID.

// UpgradeReason starts the change reason of a write the step makes, after
// "upkeep: <type>: " and before the proposal's own reason.
const UpgradeReason = "applied at upgrade: "

// errLapse rolls a proposal's transaction back so it lapses instead.
var errLapse = errors.New("the proposal lapses")

// openProposal is an open proposal and what the step needs to apply it.
type openProposal struct {
	Proposal
	jobID, jobType, jobScope string
	author                   memory.Authorship
}

// ApplyOpen applies or lapses every open proposal, at now. With none open
// it is one count query.
func ApplyOpen(m *memory.Service, now time.Time) (applied, lapsed int, err error) {
	r, err := ApplyOpenUnder(m, now, nil, map[string]int{})
	return r.Applied, r.Lapsed, err
}

// MaxStepAttempts is how many times the one-time step tries a proposal
// that fails with an error before lapsing it (code review round 1, M2).
const MaxStepAttempts = 3

// StepResult is what one run of the one-time step did. Lapsed counts the
// proposals lapsed after MaxStepAttempts failures too (GaveUp); Failed
// are the proposals that failed this run and stay open.
type StepResult struct {
	Applied, Lapsed, Failed, GaveUp int
}

// ApplyOpenUnder is ApplyOpen holding lock (when not nil) for each
// proposal's transaction and no longer: the server passes its signet lock,
// so tool writes wait for one proposal, not the whole step (about 86 ms
// each, 17 s for 200 open proposals, in #415's measurement). A proposal
// that fails doesn't stop the rest: its failure is counted in attempts
// (by proposal ID, kept by the caller across runs) and joined into the
// error, and on its MaxStepAttempts-th failure it lapses.
func ApplyOpenUnder(m *memory.Service, now time.Time, lock sync.Locker, attempts map[string]int) (StepResult, error) {
	var r StepResult
	store, err := m.Store()
	if err != nil {
		return r, err
	}
	db := store.DB().Reader()
	var open int
	if err := db.QueryRow("SELECT count(*) FROM proposals WHERE state = 'open'").Scan(&open); err != nil || open == 0 {
		return r, err
	}
	ps, err := openProposals(db)
	if err != nil {
		return r, err
	}
	var errs []error
	for _, p := range ps {
		if lock != nil {
			lock.Lock()
		}
		ok, err := applyOne(m, p, now)
		if errors.Is(err, errLapse) || err == nil && !ok {
			ok, err = false, lapse(m, p.ID)
		}
		gaveUp := false
		if err != nil && !errors.Is(err, errLapse) {
			attempts[p.ID]++
			if attempts[p.ID] >= MaxStepAttempts {
				if lerr := lapse(m, p.ID); lerr == nil {
					gaveUp, ok = true, false
					err = fmt.Errorf("proposal %s lapsed after %d failed attempts: %w", p.ID, attempts[p.ID], err)
				}
			}
		}
		if lock != nil {
			lock.Unlock()
		}
		switch {
		case gaveUp:
			delete(attempts, p.ID)
			r.Lapsed++
			r.GaveUp++
			errs = append(errs, err)
		case err != nil:
			r.Failed++
			errs = append(errs, fmt.Errorf("proposal %s (attempt %d of %d): %w", p.ID, attempts[p.ID], MaxStepAttempts, err))
		case ok:
			delete(attempts, p.ID)
			r.Applied++
		default:
			delete(attempts, p.ID)
			r.Lapsed++
		}
	}
	return r, errors.Join(errs...)
}

// openProposals lists the open proposals, oldest first by their creating
// write, with their job and that write's author.
func openProposals(db *sql.DB) ([]openProposal, error) {
	rows, err := db.Query(`SELECT p.proposal_id, p.action, p.rationale, COALESCE(p.job_id, w.job_id, ''), COALESCE(j.type, ''), COALESCE(j.scope, ''),
		w.device_id, COALESCE(w.actor, ''), COALESCE(w.harness, ''), w.model
		FROM proposals p JOIN writes w ON w.write_id = p.created_write LEFT JOIN droid_jobs j ON j.job_id = COALESCE(p.job_id, w.job_id)
		WHERE p.state = 'open' ORDER BY w.rowid, p.rowid`)
	if err != nil {
		return nil, err
	}
	var out []openProposal
	for rows.Next() {
		var p openProposal
		var action string
		var model sql.NullString
		if err := rows.Scan(&p.ID, &action, &p.Rationale, &p.jobID, &p.jobType, &p.jobScope,
			&p.author.DeviceID, &p.author.Actor, &p.author.Harness, &model); err != nil {
			rows.Close()
			return nil, err
		}
		if model.Valid {
			p.author.Model = &model.String
		}
		p.author.JobID, p.author.Via = p.jobID, signetdb.ViaSystem
		// An action that doesn't read lapses: it can't be applied.
		if json.Unmarshal([]byte(action), &p.Action) != nil {
			p.Action = Action{}
		}
		out = append(out, p)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// sqlDeclinedRemoval is whether the user declined removing a chain code.
const sqlDeclinedRemoval = `SELECT EXISTS (SELECT 1 FROM proposals WHERE state = 'declined'
	AND action ->> '$.kind' = 'remove_chaincode' AND action ->> '$.chaincode_id' = ?)`

// applyOne applies one proposal and marks it accepted in the same
// transaction, if it can be applied now: its heads unchanged, its job's
// type makes its kind directly, its record not the user's own, and no
// decline standing on the record. It reports false, writing nothing, when
// the proposal lapses instead.
func applyOne(m *memory.Service, p openProposal, now time.Time) (bool, error) {
	a := p.Action
	if p.jobType == "" || !isKind(a.Kind, direct[p.jobType]...) {
		return false, nil
	}
	if ok, err := unchanged(m, p.Proposal); err != nil || !ok {
		return false, err
	}
	if a.Kind == KindRemoveChaincode {
		// Still old enough: its age runs from its newest capture.
		st, err := m.RemovalState(a.ChaincodeID)
		if err != nil || now.Sub(st.CapturedAt) < memory.RemovalAge {
			return false, err
		}
	}
	job := &Job{ID: p.jobID, Type: p.jobType, Scope: p.jobScope}
	var t target
	known := false
	if a.RecordID != "" {
		recallable, err := m.RecallableRecordsAll()
		if err != nil {
			return false, err
		}
		ts, err := targets(m, recallable, []Action{a})
		if err != nil {
			return false, err
		}
		if t, known = ts[a.RecordID]; !known || !placed(job, a.Kind, t.head, m.ID()) || protected(t.head) {
			return false, nil
		}
	}
	as, err := m.As(p.author)
	if err != nil {
		return false, nil
	}
	bounty, _ := bountyOf(job.Scope)
	// A note's text is its finding; a change's reason names the proposal.
	a.Reason = cmpOr(a.Reason, p.Rationale)
	if a.Kind != KindNote {
		a.Reason = "proposal " + p.ID + " " + UpgradeReason + a.Reason
	}
	f := fix{action: a, target: t}
	switch a.Kind {
	case KindNote:
		f.scope = noteScope(job, t, known)
	case KindFile:
		// A bounty job files only into its own bounty.
		if a.Scope == nil || job.Scope != "" && memory.ScopeKey(*a.Scope) != job.Scope {
			return false, nil
		}
		f.into = *a.Scope
	}
	err = as.Batch(func(b *memory.Batch) error {
		if a.Kind == KindRemoveChaincode {
			// 3.3 proposed a declined removal again once the chain code's
			// citations changed; the user's no stands (#415 self-review).
			var declined bool
			if err := b.QueryRow(sqlDeclinedRemoval, a.ChaincodeID).Scan(&declined); err != nil {
				return err
			}
			if declined {
				return errLapse
			}
		}
		if a.RecordID != "" && a.Kind != KindNote {
			why, err := recordRefusals(b, a.RecordID, a.Kind)
			if err != nil {
				return err
			}
			if why != "" {
				return errLapse
			}
		}
		out := newOutcome(job.ID)
		if err := apply(b, job, f, bounty, &out); errors.Is(err, ErrInvalid) {
			return errLapse // a file into a bounty unnamed now
		} else if err != nil {
			return err
		}
		if len(out.Applied) == 0 {
			return errLapse // stale at the write: moved, cited or hidden
		}
		write, err := b.WriteID()
		if err != nil {
			return err
		}
		res, err := b.Exec("UPDATE proposals SET state = 'accepted', decided_write = ? WHERE proposal_id = ? AND state = 'open'", write, p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errLapse
		}
		return nil
	})
	return err == nil, err
}

// lapse marks an open proposal lapsed; a lapse has no write.
func lapse(m *memory.Service, id string) error {
	return m.Batch(func(b *memory.Batch) error {
		_, err := b.Exec("UPDATE proposals SET state = 'lapsed' WHERE proposal_id = ? AND state = 'open'", id)
		return err
	})
}

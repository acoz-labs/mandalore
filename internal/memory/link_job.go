package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The droid's link job (#407, 11-droid.md): the reads that build its
// input, the checks and inserts that apply its report, and the
// withdrawal of everything one job applied.

// linkableUnlinked is true for record_state row s when a link job may
// offer it: visible, in no content or move conflict (the link write path
// refuses a conflicted end, so such a record waits until it is settled),
// and with no shown link either way.
const linkableUnlinked = `s.visibility = 'visible' AND s.content_conflict = 0 AND s.move_conflict = 0
	AND NOT EXISTS (SELECT 1` + linkEnds + `WHERE l.from_record = s.record_id AND ` + shownLink + `)
	AND NOT EXISTS (SELECT 1` + linkEnds + `WHERE l.to_record = s.record_id AND ` + shownLink + `)`

// UnlinkedRecord is a record a link job may offer, with its heads as
// stored (a JSON list), which a check compares later.
type UnlinkedRecord struct {
	RecordID string
	Heads    string
}

// ParseHeads reads record_state's heads, sorted, so two reads of one
// record's heads compare equal whatever order they were stored in.
func ParseHeads(stored string) ([]string, error) {
	var h []string
	if err := json.Unmarshal([]byte(stored), &h); err != nil {
		return nil, err
	}
	slices.Sort(h)
	return h, nil
}

// LinkableUnlinked lists every record a link job may offer, by record_id
// (a ULID, so oldest first), in one statement.
func (s *Service) LinkableUnlinked() ([]UnlinkedRecord, error) {
	if s.store.db == nil {
		return nil, nil
	}
	return readTx(s.store.db, func(q querier) ([]UnlinkedRecord, error) {
		return unlinkedRows(q, "SELECT s.record_id, s.heads FROM record_state s WHERE "+linkableUnlinked+" ORDER BY s.record_id")
	})
}

// Unlinked lists which of ids a link job may still offer, with their
// heads, read in the batch's transaction (the queue's recheck).
func (b *Batch) Unlinked(ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := unlinkedRows(tx, "SELECT s.record_id, s.heads FROM record_state s WHERE s.record_id IN ("+placeholders(len(ids))+") AND "+linkableUnlinked, args...)
	for _, r := range rows {
		out[r.RecordID] = r.Heads
	}
	return out, err
}

// Visible returns which of ids name records that are visible now, read
// under the batch's writer lock.
func (b *Batch) Visible(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := tx.QueryContext(bg, "SELECT record_id FROM record_state WHERE visibility = 'visible' AND record_id IN ("+placeholders(len(ids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func unlinkedRows(q querier, query string, args ...any) ([]UnlinkedRecord, error) {
	rows, err := q.QueryContext(bg, query, args...)
	if err != nil {
		return nil, err
	}
	var out []UnlinkedRecord
	for rows.Next() {
		var r UnlinkedRecord
		if err := rows.Scan(&r.RecordID, &r.Heads); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// LinkJobRecord is one record of a link job's input: its current text,
// the body cut at the job's bound, its heads, and its candidates' IDs in
// rank order.
type LinkJobRecord struct {
	RecordID   string   `json:"record_id"`
	Kind       string   `json:"kind"`
	Scope      string   `json:"scope"`
	Summary    string   `json:"summary"`
	Body       string   `json:"body"`
	Heads      []string `json:"heads"`
	Candidates []string `json:"candidates"`
}

// LinkJobCandidate is a record a job record may link to: its text cut at
// the job's bound, and its first shown links with their total.
type LinkJobCandidate struct {
	RecordID  string        `json:"record_id"`
	Kind      string        `json:"kind"`
	Scope     string        `json:"scope"`
	Summary   string        `json:"summary"`
	Links     []LinkJobLink `json:"links"`
	LinkCount int           `json:"link_count"`
}

// LinkJobLink is one of a candidate's shown links: its type, whether it
// goes out of the candidate or comes in, and the other record.
type LinkJobLink struct {
	Type      string `json:"type"`
	Direction string `json:"direction"`
	RecordID  string `json:"record_id"`
}

// LinkJobBounds are the sizes a link job's input is cut to.
type LinkJobBounds struct {
	BodyBytes, SummaryBytes, Candidates, CandidateLinks int
}

// cutUTF8 cuts text to at most n bytes, on a rune boundary.
func cutUTF8(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// candidateHits is how many full-text pieces a record's candidate search
// reads: the record itself and records that can't be linked are dropped
// from them before the first Candidates are kept.
const candidateHits = searchindex.KeywordLimit

// LinkJobRecord reads one record's part of a link job's input in one read
// transaction of its own: the record, if a link job may still offer it,
// and its candidates. Candidates are the best full-text matches for its
// summary and cut body over every scope, folded to records in Keyword's
// order, less itself and any record a link can't name (withdrawn or in a
// conflict); the record has no shown link, so none is left out as already
// linked. ok is false when the record may no longer be offered.
func (s *Service) LinkJobRecord(recordID string, bounds LinkJobBounds) (LinkJobRecord, []LinkJobCandidate, bool, error) {
	type read struct {
		rec   LinkJobRecord
		cands []LinkJobCandidate
		ok    bool
	}
	r, err := readTx(s.store.db, func(q querier) (read, error) {
		var out read
		var heads string
		err := q.QueryRowContext(bg, `SELECT s.heads, r.kind, COALESCE(s.current_scope, ''), v.summary, v.body
			FROM record_state s JOIN records r ON r.record_id = s.record_id JOIN revisions v ON v.revision_id = json_extract(s.heads, '$[0]')
			WHERE s.record_id = ? AND `+linkableUnlinked, recordID).Scan(&heads, &out.rec.Kind, &out.rec.Scope, &out.rec.Summary, &out.rec.Body)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if out.rec.Heads, err = ParseHeads(heads); err != nil {
			return out, err
		}
		out.ok, out.rec.RecordID = true, recordID
		out.rec.Body = cutUTF8(out.rec.Body, bounds.BodyBytes)
		out.rec.Candidates = []string{}
		hits, err := searchindex.Keyword(bg, q, out.rec.Summary+" "+out.rec.Body, searchindex.Filter{Classes: []string{searchindex.ClassRecord}, AllScopes: true, Limit: candidateHits})
		if err != nil {
			return out, err
		}
		var owners []string
		folded := map[string]bool{recordID: true}
		for _, h := range hits {
			if !folded[h.OwnerID] {
				folded[h.OwnerID] = true
				owners = append(owners, h.OwnerID)
			}
		}
		if len(owners) == 0 {
			return out, nil
		}
		usable := map[string]LinkJobCandidate{}
		args := make([]any, len(owners))
		for i, id := range owners {
			args[i] = id
		}
		rows, err := q.QueryContext(bg, `SELECT s.record_id, r.kind, COALESCE(s.current_scope, ''), v.summary
			FROM record_state s JOIN records r ON r.record_id = s.record_id JOIN revisions v ON v.revision_id = json_extract(s.heads, '$[0]')
			WHERE s.record_id IN (`+placeholders(len(owners))+`) AND s.visibility = 'visible' AND s.content_conflict = 0 AND s.move_conflict = 0`, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var c LinkJobCandidate
			if err := rows.Scan(&c.RecordID, &c.Kind, &c.Scope, &c.Summary); err != nil {
				rows.Close()
				return out, err
			}
			c.Summary = cutUTF8(c.Summary, bounds.SummaryBytes)
			usable[c.RecordID] = c
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for _, id := range owners {
			c, ok := usable[id]
			if !ok {
				continue
			}
			if len(out.cands) == bounds.Candidates {
				break
			}
			var outCount, inCount int
			if err := q.QueryRowContext(bg, sqlLinkTotals, id).Scan(&outCount, &inCount); err != nil {
				return out, err
			}
			c.LinkCount = min(outCount+inCount, MaxLinkCount)
			c.Links = []LinkJobLink{}
			for _, half := range []struct{ own, other, direction string }{{"from_record", "to_record", "outgoing"}, {"to_record", "from_record", "incoming"}} {
				room := bounds.CandidateLinks - len(c.Links)
				if room == 0 {
					break
				}
				views, err := linkRows(q, half.own, half.other, id, "", room)
				if err != nil {
					return out, err
				}
				for _, v := range views {
					c.Links = append(c.Links, LinkJobLink{Type: v.Type, Direction: half.direction, RecordID: v.RecordID})
				}
			}
			out.rec.Candidates = append(out.rec.Candidates, id)
			out.cands = append(out.cands, c)
		}
		return out, nil
	})
	return r.rec, r.cands, r.ok, err
}

// CheckLink checks one link a link job's report asks for, as memory_link
// checks an add, with a note required: its input, then both ends and the
// links already current, read from committed state. A batch checks every
// link before it puts any, since its reads don't see its own inserts.
func (b *Batch) CheckLink(from string, l LinkWrite) error {
	if !identifier.MatchString(from) {
		return invalidInput("from must be a record_id")
	}
	if l.Note == "" {
		return invalidInput("note is required: one line saying why the link holds")
	}
	if err := checkLinkInput(from, []LinkWrite{l}); err != nil {
		return linkFieldError(err)
	}
	return linkFieldError(b.s.store.db.checkLinkTargets(from, []LinkWrite{l}, true))
}

// PutLinks stores links from one record under the batch's write, which
// carries the batch's author (a droid job's ID among it), and returns
// their IDs in order.
func (b *Batch) PutLinks(from string, links []LinkWrite) ([]string, error) {
	if _, err := b.WriteID(); err != nil {
		return nil, err
	}
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	return putLinks(tx, from, links)
}

// JobLinksReceipt is memory_link's withdraw_job receipt: the links the
// call withdrew, and those of the job already withdrawn before it.
type JobLinksReceipt struct {
	SignetID         string   `json:"signet_id"`
	JobID            string   `json:"job_id"`
	Withdrawn        []string `json:"withdrawn"`
	AlreadyWithdrawn []string `json:"already_withdrawn"`
	// Requeued says the call asked for requeue (#410): the job's records
	// are offered to link jobs again without their earlier rests.
	Requeued bool `json:"requeued,omitempty"`
}

// LinkJobType is the link job's type in droid_jobs.
const LinkJobType = "link"

// WithdrawJobLinks withdraws every current link a link job applied,
// without idempotency; with requeue, its records are offered again at
// once (#410).
func (s *Service) WithdrawJobLinks(jobID, reason string, requeue bool) (JobLinksReceipt, error) {
	return s.withdrawJobLinks("", jobID, reason, requeue)
}

// WithdrawJobLinksIdempotent withdraws a job's links at most once for a
// key.
func (s *Service) WithdrawJobLinksIdempotent(key, jobID, reason string, requeue bool) (JobLinksReceipt, error) {
	return s.withdrawJobLinks(key, jobID, reason, requeue)
}

// jobLink is a link a job applied, with its last event.
type jobLink struct {
	id, from, to string
	head         linkEvent
}

// withdrawJobLinks is withdraw_job. The links come from the job's outcome
// and count only when their write names the job, so no other link is
// ever reached. A job not yet reported is refused, so no report applies
// links after the rollback. The link events, the job's rest entry (every
// record at either end of a link withdrawn now, with its heads, under the
// write's time) and the receipt go in one transaction; a call that
// withdraws nothing writes nothing, so an earlier rest is never moved.
//
// With requeue (#410) the call writes no rest entry. Instead, unless the
// job has one already, it sets the row's inputs.requeued to the call's
// time, with or without links left to withdraw: the link rule then
// ignores, for the job's served records and both ends of its links, every
// rest and failure dated at or before that time. A later requeue of the
// same job writes nothing, so its cutoff never moves.
func (s *Service) withdrawJobLinks(key, jobID, reason string, requeue bool) (JobLinksReceipt, error) {
	out := JobLinksReceipt{SignetID: s.ID(), JobID: jobID, Withdrawn: []string{}, AlreadyWithdrawn: []string{}, Requeued: requeue}
	if s.store.db == nil {
		return out, invalidInput("links need a signet.db signet")
	}
	if !identifier.MatchString(jobID) {
		return out, invalidInput("withdraw_job must be a job_id")
	}
	if !linkReasonOK(reason) {
		return out, invalidInput("reason must be at most %d UTF-8 bytes, without NUL", MaxLinkReasonBytes)
	}
	b := s.store.db
	err := s.store.withLock(func() error {
		var request, digest string
		if key != "" {
			var err error
			args := []string{"withdraw_job", jobID, reason}
			if requeue {
				// Only then, so every 3.3.0 key keeps its digest.
				args = append(args, "requeue")
			}
			if request, digest, err = s.intent(key, "link", args); err != nil {
				return err
			}
			var intent writeIntent
			err = s.store.readIntent(request, &intent)
			if err == nil {
				if intent.Digest != digest || intent.JobLinks == nil {
					return ErrRequestMismatch
				}
				out = *intent.JobLinks
				return nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		links, ends, requeued, err := b.jobLinks(jobID)
		if err != nil {
			return err
		}
		at := s.writeTime()
		var current []jobLink
		for _, l := range links {
			if l.head.action == "withdraw" {
				out.AlreadyWithdrawn = append(out.AlreadyWithdrawn, l.id)
			} else {
				current = append(current, l)
			}
		}
		if len(current) > 0 {
			tx, err := b.writing()
			if err != nil {
				return err
			}
			if err := b.record(tx, s.author, at); err != nil {
				return err
			}
			var rests []linkRest
			seen := map[string]bool{}
			for _, l := range current {
				if _, err := tx.ExecContext(bg, "INSERT INTO link_events (event_id, link_id, parent_id, action, reason, write_id) VALUES (?, ?, ?, 'withdraw', ?, ?)",
					signetdb.NewID("lev"), l.id, text(l.head.eventID), reason, tx.WriteID); err != nil {
					return err
				}
				out.Withdrawn = append(out.Withdrawn, l.id)
				for _, id := range []string{l.from, l.to} {
					if !seen[id] {
						seen[id] = true
						rests = append(rests, linkRest{id, ends[id]})
					}
				}
			}
			if !requeue {
				if err := appendLinkRest(tx, jobID, rests); err != nil {
					return err
				}
			}
		}
		if requeue && !requeued {
			tx, err := b.writing()
			if err != nil {
				return err
			}
			ns, err := nanos(at)
			if err != nil {
				return err
			}
			// Straight on the row, like a report's update: a requeue with
			// nothing to withdraw records no writes row.
			if _, err := tx.ExecContext(bg, "UPDATE droid_jobs SET inputs = json_set(inputs, '$.requeued', ?) WHERE job_id = ?", ns, jobID); err != nil {
				return err
			}
		}
		if key != "" {
			receipt := out
			return s.store.writeIntent(request, "link", writeIntent{Digest: digest, JobLinks: &receipt})
		}
		return nil
	})
	if err != nil {
		return JobLinksReceipt{SignetID: s.ID(), JobID: jobID, Withdrawn: []string{}, AlreadyWithdrawn: []string{}}, err
	}
	return out, nil
}

// linkRest is a record at an end of a withdrawn job link, with its heads
// then: it rests 30 days unless they change.
type linkRest struct {
	RecordID string   `json:"record_id"`
	Heads    []string `json:"heads"`
}

// appendLinkRest appends {at, records} to the finished job's inputs list
// withdrawn, at the write's time. Entries are only ever appended.
func appendLinkRest(tx *signetdb.Tx, jobID string, rests []linkRest) error {
	entry, err := json.Marshal(rests)
	if err != nil {
		return err
	}
	// In the finished row's small inputs, not its outcome: the rest rule
	// reads every reported link job's withdrawals (code review M1).
	_, err = tx.ExecContext(bg, `UPDATE droid_jobs SET inputs = json_set(inputs, '$.withdrawn',
		json_insert(COALESCE(json_extract(inputs, '$.withdrawn'), json('[]')), '$[#]',
		  json_object('at', (SELECT at FROM writes WHERE write_id = ?), 'records', json(?))))
		WHERE job_id = ?`, tx.WriteID, string(entry), jobID)
	return err
}

// linkJobRests reads, for a link a link job applied, the job's ID and its
// ends with their heads now; for any other link, no job.
func (b *sqliteStore) linkJobRests(linkID string) (string, []linkRest, error) {
	type read struct {
		job   string
		rests []linkRest
	}
	r, err := readTx(b, func(q querier) (read, error) {
		var out read
		var from, to string
		err := q.QueryRowContext(bg, `SELECT j.job_id, l.from_record, l.to_record FROM record_links l
			JOIN writes w ON w.write_id = l.write_id JOIN droid_jobs j ON j.job_id = w.job_id
			WHERE l.link_id = ? AND j.type = ?`, linkID, LinkJobType).Scan(&out.job, &from, &to)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		for _, id := range []string{from, to} {
			var heads string
			if err := q.QueryRowContext(bg, "SELECT heads FROM record_state WHERE record_id = ?", id).Scan(&heads); err != nil {
				return out, err
			}
			h, err := ParseHeads(heads)
			if err != nil {
				return out, err
			}
			out.rests = append(out.rests, linkRest{id, h})
		}
		return out, nil
	})
	return r.job, r.rests, err
}

// jobLinks reads a reported link job's links, by link_id, each with its
// last event, and the current heads of every record at their ends, before
// the write's first insert, and whether the job was requeued already.
func (b *sqliteStore) jobLinks(jobID string) ([]jobLink, map[string][]string, bool, error) {
	type read struct {
		links    []jobLink
		ends     map[string][]string
		requeued bool
	}
	r, err := readTx(b, func(q querier) (read, error) {
		out := read{ends: map[string][]string{}}
		var jobType, state string
		var outcome sql.NullString
		err := q.QueryRowContext(bg, "SELECT type, state, outcome, inputs ->> '$.requeued' IS NOT NULL FROM droid_jobs WHERE job_id = ?", jobID).Scan(&jobType, &state, &outcome, &out.requeued)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return out, invalidInput("no droid job has the ID %s", jobID)
		case err != nil:
			return out, err
		case jobType != LinkJobType:
			return out, invalidInput("the job %s is a %s job; withdraw_job takes a link job", jobID, jobType)
		case state == "queued" || state == "leased":
			return out, invalidInput("the job %s hasn't reported yet; nothing was withdrawn", jobID)
		}
		// DISTINCT: an ID the outcome repeats is withdrawn once (code
		// review L2).
		rows, err := q.QueryContext(bg, `SELECT DISTINCT l.link_id, l.from_record, l.to_record FROM json_each(?, '$.links') j
			JOIN record_links l ON l.link_id = j.value JOIN writes w ON w.write_id = l.write_id
			WHERE w.job_id = ? ORDER BY l.link_id`, outcome.String, jobID)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var l jobLink
			if err := rows.Scan(&l.id, &l.from, &l.to); err != nil {
				rows.Close()
				return out, err
			}
			out.links = append(out.links, l)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for i, l := range out.links {
			err := q.QueryRowContext(bg, `SELECT e.event_id, e.action FROM link_events e WHERE e.link_id = ?
				AND NOT EXISTS (SELECT 1 FROM link_events c WHERE c.parent_id = e.event_id)`, l.id).Scan(&out.links[i].head.eventID, &out.links[i].head.action)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return out, err
			}
			for _, id := range []string{l.from, l.to} {
				if _, ok := out.ends[id]; ok {
					continue
				}
				var heads string
				if err := q.QueryRowContext(bg, "SELECT heads FROM record_state WHERE record_id = ?", id).Scan(&heads); err != nil {
					return out, err
				}
				h, err := ParseHeads(heads)
				if err != nil {
					return out, err
				}
				out.ends[id] = h
			}
		}
		return out, nil
	})
	return r.links, r.ends, r.requeued, err
}

// linkJobsApplied sums the links link jobs finished at or after since
// applied, including any withdrawn later, from their outcomes.
func linkJobsApplied(q querier, since int64) (int, error) {
	var n int
	err := q.QueryRowContext(bg, `SELECT COALESCE(sum(json_array_length(outcome, '$.links')), 0) FROM droid_jobs
		WHERE type = ? AND state = 'done' AND finished_at >= ?`, LinkJobType, since).Scan(&n)
	return n, err
}

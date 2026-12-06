package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Record-to-record links (#392): a typed link from one record to another,
// kept as history (record_links, link_events). A link names records, not
// revisions, so it outlives corrections of either end; withdrawing it is
// an event, never a delete.

// LinkType is one of the five link types, with its one-line meaning.
type LinkType struct{ Name, Meaning string }

// LinkTypes are the link types, closed and checked here and by the
// database check. Direction is from the record saved (or named as from)
// to the target.
var LinkTypes = []LinkType{
	{"depends-on", "the source only holds if the target holds"},
	{"because", "the target is the reason for the source"},
	{"refines", "the source narrows or adds detail to the target"},
	{"contradicts", "the two conflict and both stay visible"},
	{"see-also", "related, no stronger claim"},
}

// LinkTypesText is the types as tool descriptions give them, one line each.
func LinkTypesText() string {
	lines := make([]string, len(LinkTypes))
	for i, t := range LinkTypes {
		lines[i] = t.Name + ": " + t.Meaning
	}
	return strings.Join(lines, "; ")
}

func knownLinkType(name string) bool {
	return slices.ContainsFunc(LinkTypes, func(t LinkType) bool { return t.Name == name })
}

const (
	// MaxLinks is how many links one save may add.
	MaxLinks = 16
	// MaxLinkNoteBytes bounds a link's note.
	MaxLinkNoteBytes = 256
	// MaxLinkReasonBytes bounds a withdrawal's reason, as other visibility
	// decisions' reasons are bounded.
	MaxLinkReasonBytes = 4096
)

// linkNoteOK is the rule for a stored note, shared by the write path and
// the database check: 1–256 bytes of valid UTF-8, not blank, one line (no
// control character, so no ANSI escape, and no U+2028 or U+2029).
func linkNoteOK(note string) bool {
	return textWithin(note, MaxLinkNoteBytes) && utf8.ValidString(note) && oneLine(note)
}

// linkReasonOK is the rule for a stored withdrawal reason: at most 4096
// bytes of valid UTF-8 with no NUL. An omitted reason is stored empty.
func linkReasonOK(reason string) bool {
	return len(reason) <= MaxLinkReasonBytes && utf8.ValidString(reason) && !strings.ContainsRune(reason, 0)
}

// LinkWrite is one link a save adds, from the record saved.
type LinkWrite struct {
	To   string `json:"to" jsonschema:"The target record's record_id (from search or get), not a revision ID."`
	Type string `json:"type" jsonschema:"depends-on, because, refines, contradicts or see-also."`
	Note string `json:"note,omitempty" jsonschema:"Why the link holds, one line, at most 256 bytes."`
}

// LinkAdd is memory_link's add: a link between two existing records.
type LinkAdd struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type"`
	Note string `json:"note,omitempty"`
}

// LinkReceipt is memory_link's receipt: the link as it now stands.
type LinkReceipt struct {
	SignetID string `json:"signet_id"`
	LinkID   string `json:"link_id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Type     string `json:"type"`
	Note     string `json:"note,omitempty"`
	State    string `json:"state"`
}

// linkSpec is a save's links, carried on its revision into the write's
// transaction, and the IDs they were stored under.
type linkSpec struct {
	links []LinkWrite
	ids   []string
}

// LinkIDs are the IDs of the links a save added, in the order given.
func (r Revision) LinkIDs() []string {
	if r.link == nil {
		return nil
	}
	return r.link.ids
}

// checkLinkInput checks a save's or memory_link's links on their own:
// count, target, type, note, and no repeated target and type.
func checkLinkInput(from string, links []LinkWrite) error {
	if len(links) > MaxLinks {
		return invalidInput("links lists %d links; the limit is %d", len(links), MaxLinks)
	}
	seen := map[[2]string]bool{}
	for i, l := range links {
		switch {
		case !identifier.MatchString(l.To):
			return invalidInput("links[%d].to must be a record_id", i)
		case !knownLinkType(l.Type):
			return invalidInput("links[%d].type must be depends-on, because, refines, contradicts or see-also", i)
		case l.Note != "" && !linkNoteOK(l.Note):
			return invalidInput("links[%d].note must be one line of 1–%d UTF-8 bytes, without control characters", i, MaxLinkNoteBytes)
		case l.To == from:
			return invalidInput("links[%d] links the record to itself", i)
		case seen[[2]string{l.To, l.Type}]:
			return invalidInput("links[%d] repeats an earlier link's target and type", i)
		}
		seen[[2]string{l.To, l.Type}] = true
	}
	return nil
}

// linkCurrent is true while link l's event chain is empty or ends in a
// restore: no withdraw event without a later one.
const linkCurrent = `NOT EXISTS (SELECT 1 FROM link_events e WHERE e.link_id = l.link_id AND e.action = 'withdraw'
  AND NOT EXISTS (SELECT 1 FROM link_events c WHERE c.parent_id = e.event_id))`

// linkState is what a link check needs of a record: record_state's row.
type linkState struct {
	visibility      string
	content, moving bool
}

// usable is a record a link may name: visible, in no content or move
// conflict.
func (s linkState) usable() bool { return s.visibility == "visible" && !s.content && !s.moving }

// checkLinkTargets refuses links whose records can't be linked, and links
// equal to a current link from the same record. It reads before the
// write's first insert, through the reader (the write's own view until
// then), in two statements whatever the number of links: the records'
// states and the current links equal to any requested. Each statement's
// rows are read and closed before the next. When fromToo, the source
// record's state is checked as well (memory_link; a save checks the record
// it saves from its own history).
func (b *sqliteStore) checkLinkTargets(from string, links []LinkWrite, fromToo bool) error {
	// Each record once: the state query returns one row per record, and
	// fewer rows than IDs means a missing target (#392 review: two links
	// to one target skipped the duplicate check).
	ids := make([]string, 0, len(links)+1)
	for _, l := range links {
		if !slices.Contains(ids, l.To) {
			ids = append(ids, l.To)
		}
	}
	if fromToo && !slices.Contains(ids, from) {
		ids = append(ids, from)
	}
	type found struct {
		states    map[string]linkState
		revisions map[string]string
		current   map[[2]string]bool
	}
	f, err := readTx(b, func(q querier) (found, error) {
		f := found{states: map[string]linkState{}, revisions: map[string]string{}, current: map[[2]string]bool{}}
		marks := placeholders(len(ids))
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := q.QueryContext(bg, sqlLinkStates(len(ids)), args...)
		if err != nil {
			return f, err
		}
		for rows.Next() {
			var id string
			var st linkState
			if err := rows.Scan(&id, &st.visibility, &st.content, &st.moving); err != nil {
				rows.Close()
				return f, err
			}
			f.states[id] = st
			work.linkRows.Add(1)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return f, err
		}
		if len(f.states) < len(ids) {
			// Name a revision ID given as a target: the message says to
			// give its record_id. Only a refused write reads this.
			rows, err := q.QueryContext(bg, "SELECT revision_id, record_id FROM revisions WHERE revision_id IN ("+marks+")", args...)
			if err != nil {
				return f, err
			}
			for rows.Next() {
				var rev, rec string
				if err := rows.Scan(&rev, &rec); err != nil {
					rows.Close()
					return f, err
				}
				f.revisions[rev] = rec
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return f, err
			}
			return f, nil
		}
		if len(links) == 0 {
			return f, nil
		}
		tos := make([]any, 0, len(links)+1)
		tos = append(tos, from)
		for _, l := range links {
			tos = append(tos, l.To)
		}
		rows, err = q.QueryContext(bg, sqlCurrentLinksTo(len(links)), tos...)
		if err != nil {
			return f, err
		}
		for rows.Next() {
			var to, typ string
			if err := rows.Scan(&to, &typ); err != nil {
				rows.Close()
				return f, err
			}
			f.current[[2]string{to, typ}] = true
			work.linkRows.Add(1)
		}
		return f, errors.Join(rows.Err(), rows.Close())
	})
	if err != nil {
		return err
	}
	if fromToo {
		if err := refuseLinked("from", from, f.states, f.revisions); err != nil {
			return err
		}
	}
	for i, l := range links {
		if err := refuseLinked(fmt.Sprintf("links[%d].to", i), l.To, f.states, f.revisions); err != nil {
			return err
		}
		if f.current[[2]string{l.To, l.Type}] {
			return invalidInput("links[%d] is already a current link from this record to that one with the same type", i)
		}
	}
	return nil
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// sqlLinkStates reads n records' record_state rows by primary key.
func sqlLinkStates(n int) string {
	return "SELECT record_id, visibility, content_conflict, move_conflict FROM record_state WHERE record_id IN (" + placeholders(n) + ")"
}

// sqlCurrentLinksTo finds the current links from one record to any of n
// others, through record_links_by_pair.
func sqlCurrentLinksTo(n int) string {
	return "SELECT l.to_record, l.type FROM record_links l WHERE l.from_record = ? AND l.to_record IN (" + placeholders(n) + ") AND " + linkCurrent
}

// refuseLinked refuses a link end that is missing, a revision, withdrawn
// or in a conflict.
func refuseLinked(field, id string, states map[string]linkState, revisions map[string]string) error {
	st, ok := states[id]
	switch {
	case !ok && revisions[id] != "":
		return invalidInput("%s is a revision ID; give its record_id, %s", field, revisions[id])
	case !ok:
		return invalidInput("%s names no record", field)
	case st.visibility == "withdrawn":
		return invalidInput("%s names a withdrawn record", field)
	case !st.usable():
		return invalidInput("%s names a record in a conflict; settle it first", field)
	}
	return nil
}

// putLinks stores a save's links from the record, under the write, dated
// by it.
func putLinks(tx *signetdb.Tx, from string, links []LinkWrite) ([]string, error) {
	var at int64
	if err := tx.QueryRowContext(bg, "SELECT at FROM writes WHERE write_id = ?", tx.WriteID).Scan(&at); err != nil {
		return nil, err
	}
	ids := make([]string, len(links))
	for i, l := range links {
		ids[i] = signetdb.NewID("lnk")
		if _, err := tx.ExecContext(bg, "INSERT INTO record_links (link_id, from_record, to_record, type, note, write_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
			ids[i], from, l.To, l.Type, text(l.Note), tx.WriteID, at); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// savedLinkIDs are the links a stored save added, in the order it gave
// them, for a replay's receipt.
func savedLinkIDs(q querier, revisionID string) ([]string, error) {
	rows, err := q.QueryContext(bg, `SELECT l.link_id FROM record_links l JOIN revisions r ON r.write_id = l.write_id AND r.record_id = l.from_record
		WHERE r.revision_id = ? ORDER BY l.rowid`, revisionID)
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, id)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// Link adds a link between two existing records, without idempotency.
func (s *Service) Link(in LinkAdd) (LinkReceipt, error) { return s.linkWrite("", in, "", "") }

// LinkIdempotent adds a link at most once for a principal-namespaced key.
func (s *Service) LinkIdempotent(key string, in LinkAdd) (LinkReceipt, error) {
	return s.linkWrite(key, in, "", "")
}

// WithdrawLink withdraws a current link, without idempotency. The ends'
// state isn't checked: a link to a withdrawn record can be withdrawn.
func (s *Service) WithdrawLink(linkID, reason string) (LinkReceipt, error) {
	return s.linkWrite("", LinkAdd{}, linkID, reason)
}

// WithdrawLinkIdempotent withdraws a link at most once for a key.
func (s *Service) WithdrawLinkIdempotent(key, linkID, reason string) (LinkReceipt, error) {
	return s.linkWrite(key, LinkAdd{}, linkID, reason)
}

// linkWrite is memory_link: an add, or the withdrawal of withdraw. Every
// read happens before the write's first insert; a refusal writes nothing.
func (s *Service) linkWrite(key string, in LinkAdd, withdraw, reason string) (LinkReceipt, error) {
	out := LinkReceipt{SignetID: s.ID()}
	if s.store.db == nil {
		return out, invalidInput("links need a signet.db signet")
	}
	var payload any
	if withdraw != "" {
		if !identifier.MatchString(withdraw) {
			return out, invalidInput("withdraw must be a link_id")
		}
		if !linkReasonOK(reason) {
			return out, invalidInput("reason must be at most %d UTF-8 bytes, without NUL", MaxLinkReasonBytes)
		}
		payload = []string{"withdraw", withdraw, reason}
	} else {
		if !identifier.MatchString(in.From) {
			return out, invalidInput("from must be a record_id")
		}
		if err := checkLinkInput(in.From, []LinkWrite{{To: in.To, Type: in.Type, Note: in.Note}}); err != nil {
			return out, linkFieldError(err)
		}
		payload = []any{"add", in}
	}
	b := s.store.db
	err := s.store.withLock(func() error {
		var request, digest string
		if key != "" {
			var err error
			if request, digest, err = s.intent(key, "link", payload); err != nil {
				return err
			}
			var intent writeIntent
			err = s.store.readIntent(request, &intent)
			if err == nil {
				if intent.Digest != digest || intent.Link == nil || intent.Revision != nil || intent.Visibility != nil || intent.Move != nil {
					return ErrRequestMismatch
				}
				out = *intent.Link
				return nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		var publish func(tx *signetdb.Tx) error
		if withdraw != "" {
			link, head, err := b.linkHead(withdraw)
			if err != nil {
				return err
			}
			if head.action == "withdraw" {
				return invalidInput("the link %s is already withdrawn", withdraw)
			}
			out.LinkID, out.From, out.To, out.Type, out.Note, out.State = withdraw, link.From, link.To, link.Type, link.Note, "withdrawn"
			// A link a droid link job applied rests its ends as
			// withdraw_job does, so the droid doesn't offer it again (#407).
			job, rests, err := b.linkJobRests(withdraw)
			if err != nil {
				return err
			}
			publish = func(tx *signetdb.Tx) error {
				if _, err := tx.ExecContext(bg, "INSERT INTO link_events (event_id, link_id, parent_id, action, reason, write_id) VALUES (?, ?, ?, 'withdraw', ?, ?)",
					signetdb.NewID("lev"), withdraw, text(head.eventID), reason, tx.WriteID); err != nil {
					return err
				}
				if job == "" {
					return nil
				}
				return appendLinkRest(tx, job, rests)
			}
		} else {
			if err := b.checkLinkTargets(in.From, []LinkWrite{{To: in.To, Type: in.Type, Note: in.Note}}, true); err != nil {
				return linkFieldError(err)
			}
			out.From, out.To, out.Type, out.Note, out.State = in.From, in.To, in.Type, in.Note, "current"
			publish = func(tx *signetdb.Tx) error {
				ids, err := putLinks(tx, in.From, []LinkWrite{{To: in.To, Type: in.Type, Note: in.Note}})
				if err == nil {
					out.LinkID = ids[0]
				}
				return err
			}
		}
		tx, err := b.writing()
		if err != nil {
			return err
		}
		if err := b.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if err := publish(tx); err != nil {
			return err
		}
		if key != "" {
			receipt := out
			return s.store.writeIntent(request, "link", writeIntent{Digest: digest, Link: &receipt})
		}
		return nil
	})
	if err != nil {
		return LinkReceipt{SignetID: s.ID()}, err
	}
	return out, nil
}

// linkFieldError renames a single link's "links[0]" field for memory_link.
func linkFieldError(err error) error {
	var in inputError
	if errors.As(err, &in) {
		return inputError(strings.ReplaceAll(strings.ReplaceAll(string(in), "links[0].", ""), "links[0]", "the link"))
	}
	return err
}

// storedLink is a record_links row; linkEvent a link's last event.
type storedLink struct{ From, To, Type, Note string }

type linkEvent struct{ eventID, action string }

// linkHead reads a link and its last event (none: an empty event) before
// the write's first insert.
func (b *sqliteStore) linkHead(id string) (storedLink, linkEvent, error) {
	type both struct {
		link storedLink
		head linkEvent
	}
	r, err := readTx(b, func(q querier) (both, error) {
		var r both
		var note sql.NullString
		err := q.QueryRowContext(bg, "SELECT from_record, to_record, type, note FROM record_links WHERE link_id = ?", id).Scan(&r.link.From, &r.link.To, &r.link.Type, &note)
		if errors.Is(err, sql.ErrNoRows) {
			return r, invalidInput("no link has the ID %s", id)
		}
		if err != nil {
			return r, err
		}
		r.link.Note = note.String
		err = q.QueryRowContext(bg, `SELECT e.event_id, e.action FROM link_events e WHERE e.link_id = ?
			AND NOT EXISTS (SELECT 1 FROM link_events c WHERE c.parent_id = e.event_id)`, id).Scan(&r.head.eventID, &r.head.action)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return r, err
	})
	return r.link, r.head, err
}

// LinkView is one shown link as get lists it: the other record, with its
// current summary, or conflict when it has several heads (a migrated 2.x
// conflict).
type LinkView struct {
	LinkID   string `json:"link_id"`
	Type     string `json:"type"`
	RecordID string `json:"record_id"`
	Summary  string `json:"summary,omitempty"`
	Conflict bool   `json:"conflict,omitempty"`
	Note     string `json:"note,omitempty"`
}

// LinkPage is a page of a record's shown links: outgoing first, then
// backlinks, each by link_id, from a cursor. The counts are the totals.
type LinkPage struct {
	OutgoingCount int        `json:"outgoing_count"`
	BacklinkCount int        `json:"backlink_count"`
	Outgoing      []LinkView `json:"outgoing"`
	Backlinks     []LinkView `json:"backlinks"`
	NextAfter     string     `json:"next_after,omitempty"`
}

// shownLink is true while link l is current and both its ends are
// visible (content conflicts are visible); f and t are its ends'
// record_state rows.
const shownLink = linkCurrent + ` AND f.visibility = 'visible' AND t.visibility = 'visible'`

// linkEnds joins a link's two ends' record_state rows.
const linkEnds = ` FROM record_links l JOIN record_state f ON f.record_id = l.from_record JOIN record_state t ON t.record_id = l.to_record `

// ErrBadLinkCursor is a link_after that isn't one of the record's links in
// the half it names.
var ErrBadLinkCursor = errors.New("link_after must be outgoing:<link_id> or backlinks:<link_id> naming one of this record's links")

// RecordLinks is a page of at most n of a record's shown links after the
// cursor (empty: from the start), in one read transaction.
func (s *Service) RecordLinks(recordID, after string, n int) (LinkPage, error) {
	out := LinkPage{Outgoing: []LinkView{}, Backlinks: []LinkView{}}
	if s.store.db == nil || n < 1 {
		return out, nil
	}
	half, cursor := "outgoing", ""
	if after != "" {
		var ok bool
		half, cursor, ok = strings.Cut(after, ":")
		if !ok || (half != "outgoing" && half != "backlinks") || !identifier.MatchString(cursor) {
			return out, ErrBadLinkCursor
		}
	}
	return readTx(s.store.db, func(q querier) (LinkPage, error) {
		if err := q.QueryRowContext(bg, sqlLinkTotals, recordID).Scan(&out.OutgoingCount, &out.BacklinkCount); err != nil {
			return out, err
		}
		if cursor != "" {
			column := map[string]string{"outgoing": "from_record", "backlinks": "to_record"}[half]
			var one int
			err := q.QueryRowContext(bg, "SELECT 1 FROM record_links WHERE link_id = ? AND "+column+" = ?", cursor, recordID).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return out, ErrBadLinkCursor
			}
			if err != nil {
				return out, err
			}
		}
		if half == "outgoing" {
			rows, err := linkRows(q, "from_record", "to_record", recordID, cursor, n+1)
			if err != nil {
				return out, err
			}
			if len(rows) > n {
				out.Outgoing = rows[:n]
				out.NextAfter = "outgoing:" + rows[n-1].LinkID
				return out, nil
			}
			out.Outgoing, cursor = rows, ""
		}
		room := n - len(out.Outgoing)
		rows, err := linkRows(q, "to_record", "from_record", recordID, cursor, room+1)
		if err != nil {
			return out, err
		}
		if len(rows) > room {
			out.Backlinks = rows[:room]
			if room > 0 {
				out.NextAfter = "backlinks:" + rows[room-1].LinkID
			} else {
				out.NextAfter = "outgoing:" + out.Outgoing[len(out.Outgoing)-1].LinkID
			}
			return out, nil
		}
		out.Backlinks = rows
		return out, nil
	})
}

// sqlLinkTotals counts a record's shown outgoing links and backlinks.
const sqlLinkTotals = `SELECT
	(SELECT count(*)` + linkEnds + `WHERE l.from_record = ?1 AND ` + shownLink + `),
	(SELECT count(*)` + linkEnds + `WHERE l.to_record = ?1 AND ` + shownLink + `)`

// sqlLinkRows reads a record's shown links whose own end is in column own,
// after a link_id, with the other end's record and current summary.
func sqlLinkRows(own, other string) string {
	end := map[string]string{"to_record": "t", "from_record": "f"}[other]
	return `SELECT l.link_id, l.type, l.` + other + `, l.note, ` + end + `.content_conflict,
		CASE WHEN ` + end + `.content_conflict THEN NULL ELSE (SELECT r.summary FROM revisions r WHERE r.revision_id = json_extract(` + end + `.heads, '$[0]')) END` +
		linkEnds + `WHERE l.` + own + ` = ? AND l.link_id > ? AND ` + shownLink + ` ORDER BY l.link_id LIMIT ?`
}

// linkRows reads at most limit shown links whose own end is in column,
// after the cursor, with the other end's record and current summary in
// the same statement.
func linkRows(q querier, own, other, recordID, after string, limit int) ([]LinkView, error) {
	rows, err := q.QueryContext(bg, sqlLinkRows(own, other), recordID, after, limit)
	if err != nil {
		return nil, err
	}
	out := []LinkView{}
	for rows.Next() {
		var v LinkView
		var note, summary sql.NullString
		if err := rows.Scan(&v.LinkID, &v.Type, &v.RecordID, &note, &v.Conflict, &summary); err != nil {
			rows.Close()
			return nil, err
		}
		v.Note, v.Summary = note.String, summary.String
		out = append(out, v)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// MaxLinkCount caps a search hit's link count: "1000 or more".
const MaxLinkCount = 1000

// LinkCounts counts each visible record's shown links, both directions,
// capped at MaxLinkCount, in one statement for every ID; a record with
// none, or not visible, is absent.
func (s *Service) LinkCounts(recordIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if s.store.db == nil || len(recordIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(recordIDs))
	for i, id := range recordIDs {
		args[i] = id
	}
	return readTx(s.store.db, func(q querier) (map[string]int, error) {
		work.linkCounts.Add(1)
		rows, err := q.QueryContext(bg, sqlLinkCounts(len(recordIDs)), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, err
			}
			if n > 0 {
				out[id] = min(n, MaxLinkCount)
			}
		}
		return out, errors.Join(rows.Err(), rows.Close())
	})
}

// sqlLinkCounts counts n records' shown links both ways, each direction
// stopping at MaxLinkCount.
func sqlLinkCounts(n int) string {
	return fmt.Sprintf(`WITH ids(id) AS (VALUES %[1]s)
	SELECT ids.id,
	  (SELECT count(*) FROM (SELECT 1%[2]sWHERE l.from_record = ids.id AND %[3]s LIMIT %[4]d))
	+ (SELECT count(*) FROM (SELECT 1%[2]sWHERE l.to_record = ids.id AND %[3]s LIMIT %[4]d))
	FROM ids`, strings.TrimSuffix(strings.Repeat("(?),", n), ","), linkEnds, shownLink, MaxLinkCount)
}

// LinkStatus is signet_status's links: current links shown, visible
// records with no shown link either way, how old the oldest of those is,
// and how many links link jobs applied in the last 7 days, withdrawn
// since or not (#407).
type LinkStatus struct {
	Current  int `json:"current"`
	Unlinked int `json:"unlinked"`
	// OldestUnlinkedAge is in seconds, omitted with nothing unlinked.
	OldestUnlinkedAge *int64 `json:"oldest_unlinked_age_seconds,omitempty"`
	AppliedByDroid    int    `json:"applied_by_droid_7_days"`
}

// LinkStatus counts the signet's shown links and unlinked records in one
// statement, and the links link jobs applied since now less 7 days.
func (s *Service) LinkStatus(now time.Time) (LinkStatus, error) {
	var out LinkStatus
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) (LinkStatus, error) {
		var oldest sql.NullInt64
		err := q.QueryRowContext(bg, `WITH unlinked AS (SELECT s.record_id FROM record_state s WHERE s.visibility = 'visible'
			  AND NOT EXISTS (SELECT 1`+linkEnds+`WHERE l.from_record = s.record_id AND `+shownLink+`)
			  AND NOT EXISTS (SELECT 1`+linkEnds+`WHERE l.to_record = s.record_id AND `+shownLink+`))
			SELECT (SELECT count(*)`+linkEnds+`WHERE `+shownLink+`),
			(SELECT count(*) FROM unlinked),
			(SELECT min(w.at) FROM unlinked u JOIN records r ON r.record_id = u.record_id JOIN writes w ON w.write_id = r.created_write)`).Scan(&out.Current, &out.Unlinked, &oldest)
		if err != nil {
			return out, err
		}
		if oldest.Valid {
			age := max(int64(now.Sub(time.Unix(0, oldest.Int64))/time.Second), 0)
			out.OldestUnlinkedAge = &age
		}
		out.AppliedByDroid, err = linkJobsApplied(q, now.Add(-7*24*time.Hour).UnixNano())
		return out, err
	})
}

// linkRules are the database check's rules over links that SQL states
// (item_checks.go's itemRules); checkLinkText applies the text rules.
func linkRules() []struct{ name, query string } {
	types := make([]string, len(LinkTypes))
	for i, t := range LinkTypes {
		types[i] = "'" + t.Name + "'"
	}
	return []struct{ name, query string }{
		{"link of an unknown type", "SELECT link_id FROM record_links WHERE type NOT IN (" + strings.Join(types, ", ") + ")"},
		{"link dated other than its write", `SELECT l.link_id FROM record_links l JOIN writes w ON w.write_id = l.write_id WHERE w.at <> l.created_at`},
		{"link event whose parent is another link's", `SELECT e.event_id FROM link_events e JOIN link_events p ON p.event_id = e.parent_id WHERE p.link_id <> e.link_id`},
		{"link with two first events", `SELECT link_id FROM link_events WHERE parent_id IS NULL GROUP BY link_id HAVING count(*) > 1`},
		{"link whose events have no first event", `SELECT link_id FROM link_events GROUP BY link_id HAVING sum(parent_id IS NULL) = 0`},
		{"link event that doesn't follow its parent (a first restore, or two withdrawals or restores in a row)", `SELECT e.event_id FROM link_events e
			LEFT JOIN link_events p ON p.event_id = e.parent_id
			WHERE (p.event_id IS NULL AND e.action <> 'withdraw') OR p.action = e.action`},
		{"two current links with the same records and type", `SELECT min(l.link_id) FROM record_links l WHERE ` + linkCurrent + `
			GROUP BY l.from_record, l.to_record, l.type HAVING count(*) > 1`},
	}
}

// checkLinkText lists notes and reasons the tools would refuse, by the
// same rules the write path applies, so an import can't plant one. Each
// statement's rows are read and closed before the next.
func checkLinkText(ctx context.Context, q querier) ([]string, error) {
	var out []string
	for _, c := range []struct {
		name, query string
		ok          func(string) bool
	}{
		{"link note that isn't one line of 1–256 UTF-8 bytes", "SELECT link_id, note FROM record_links WHERE note IS NOT NULL", linkNoteOK},
		{"link event reason over 4096 bytes, with NUL or not UTF-8", "SELECT event_id, reason FROM link_events", linkReasonOK},
		// Withdraw and link_after take only identifiers.
		{"link ID that isn't an identifier", "SELECT link_id, link_id FROM record_links", identifier.MatchString},
		{"link event ID that isn't an identifier", "SELECT event_id, event_id FROM link_events", identifier.MatchString},
	} {
		rows, err := q.QueryContext(ctx, c.query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var value []byte
			if err := rows.Scan(&id, &value); err != nil {
				rows.Close()
				return nil, err
			}
			if !c.ok(string(value)) {
				out = append(out, c.name+": "+id)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

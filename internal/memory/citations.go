package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/textformat"
)

// Citations (docs/design/3.0/12-chain-codes.md, Citations): a revision or a
// puck block version citing a chain code, at a page, a heading path, a
// range of its text, or whole, with an optional quote verified against
// the text.

// Citation limits.
const (
	MaxCitesPerWrite = 20
	MaxQuoteBytes    = 500
)

// CiteWrite is one citation as a write gives it. Exactly one of Page,
// Heading and Range narrows it, or none for the whole chain code; Quote,
// if given, must appear in the text (within the page or section when one
// is named), and the stored citation holds its exact range.
type CiteWrite struct {
	ChaincodeID string   `json:"chaincode_id"`
	Page        *int     `json:"page,omitempty" jsonschema:"A PDF page, 1-based."`
	Heading     []string `json:"heading,omitempty" jsonschema:"A heading path, outermost first, as get and chaincode_capture's headings show."`
	Range       *[2]int  `json:"range,omitempty" jsonschema:"A range of the text in Unicode code points, start inclusive, end exclusive."`
	Quote       *string  `json:"quote,omitempty" jsonschema:"At most 500 bytes that must appear in the text, white space aside."`
}

// Locator is where a stored citation points: the page or heading path it
// was given, and the exact range of its quote or of its range; empty for
// the whole chain code.
type Locator struct {
	Page    int      `json:"page,omitempty"`
	Heading []string `json:"heading,omitempty"`
	Start   *int     `json:"start,omitempty"`
	End     *int     `json:"end,omitempty"`
}

// Citation is a stored citation.
type Citation struct {
	CitationID  string  `json:"citation_id"`
	ChaincodeID string  `json:"chaincode_id"`
	Locator     Locator `json:"locator"`
	Quote       *string `json:"quote,omitempty"`
}

// A heading path's limits: the text's headings are 1–6 levels deep.
const (
	maxHeadingDepth = 6
	maxHeadingBytes = 1024
)

func headingBytes(path []string) int {
	n := 0
	for _, h := range path {
		n += len(h)
	}
	return n
}

func checkCites(cites *[]CiteWrite) error {
	if cites == nil {
		return nil
	}
	if len(*cites) > MaxCitesPerWrite {
		return invalidInput("cites lists %d citations; the limit is %d", len(*cites), MaxCitesPerWrite)
	}
	for i, c := range *cites {
		narrowed := 0
		for _, set := range []bool{c.Page != nil, len(c.Heading) > 0, c.Range != nil} {
			if set {
				narrowed++
			}
		}
		switch {
		case c.ChaincodeID == "":
			return invalidInput("cites[%d] needs chaincode_id", i)
		case narrowed > 1:
			return invalidInput("cites[%d] names one of page, heading and range, or none", i)
		case c.Quote != nil && (strings.TrimSpace(*c.Quote) == "" || len(*c.Quote) > MaxQuoteBytes || !utf8.ValidString(*c.Quote)):
			return invalidInput("cites[%d].quote is 1–%d UTF-8 bytes", i, MaxQuoteBytes)
		case c.Page != nil && *c.Page < 1:
			return invalidInput("cites[%d].page is 1 or more", i)
		case len(c.Heading) > maxHeadingDepth || headingBytes(c.Heading) > maxHeadingBytes:
			return invalidInput("cites[%d].heading is at most %d headings of %d bytes in all", i, maxHeadingDepth, maxHeadingBytes)
		case c.Range != nil && c.Quote != nil:
			return invalidInput("cites[%d] gives a range or a quote, not both: a quote's range is found", i)
		}
	}
	return nil
}

// citedText is a chain code's text as citations read it. A save reads it
// once per chain code and normalizes it once, however many quotes it
// resolves: positions are bytes, turned into code points only for the
// stored range.
type citedText struct {
	text    string
	kind    string
	removed bool
	has     bool
	runes   int // the text's length in code points
	// norm is the text with white space runs as one space and the ends
	// trimmed; at maps each of norm's bytes to its byte in text.
	norm     string
	at       []int32
	headings []textformat.Heading
	read     bool
}

func loadCitedText(q querier, id string) (*citedText, error) {
	out := &citedText{}
	err := q.QueryRowContext(bg, `SELECT c.kind, EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) FROM chaincodes c WHERE c.chaincode_id = ?`, id).Scan(&out.kind, &out.removed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidInput("cites names a chain code this signet doesn't have")
	}
	if err != nil {
		return nil, err
	}
	err = q.QueryRowContext(bg, "SELECT text FROM chaincode_text WHERE chaincode_id = ?", id).Scan(&out.text)
	if err == nil {
		out.has, out.runes = true, utf8.RuneCountInString(out.text)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return out, nil
}

// prepare normalizes the text and reads its headings, once.
func (t *citedText) prepare() {
	if t.read {
		return
	}
	t.read = true
	t.norm, t.at = normalizeBytes(t.text)
	t.headings = textformat.Headings(t.text)
}

// normalizeBytes is s with each run of white space as one space and the
// ends trimmed, with each output byte's byte offset in s.
func normalizeBytes(s string) (string, []int32) {
	var b strings.Builder
	b.Grow(len(s))
	at := make([]int32, 0, len(s))
	space, lastSpace := false, 0
	for i, r := range s {
		if unicode.IsSpace(r) {
			space, lastSpace = true, i
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
			at = append(at, int32(lastSpace))
		}
		space = false
		n := utf8.RuneLen(r)
		if r == utf8.RuneError {
			n = 1
			if i+1 <= len(s) {
				_, n = utf8.DecodeRuneInString(s[i:])
			}
		}
		b.WriteString(s[i : i+n])
		for j := range n {
			at = append(at, int32(i+j))
		}
	}
	return b.String(), at
}

// byteAt is the byte offset of code point cp in s.
func byteAt(s string, cp int) int {
	n := 0
	for i := range s {
		if n == cp {
			return i
		}
		n++
	}
	return len(s)
}

// region is a page's or a heading section's span of the text, in bytes;
// the whole text without either. A PDF's text has pages, one more than
// its form feeds, so a one-page PDF has page 1 (#342 review M1); other
// text has pages only if it has form feeds.
func (t *citedText) region(page int, heading []string) (int, int, error) {
	if page > 0 {
		start, n := 0, 1
		for i := 0; i < len(t.text); i++ {
			if t.text[i] == '\f' {
				if n == page {
					return start, i, nil
				}
				n++
				start = i + 1
			}
		}
		if n == page && (n > 1 || t.kind == "pdf") {
			return start, len(t.text), nil
		}
		return 0, 0, invalidInput("the chain code has no page %d", page)
	}
	if len(heading) > 0 {
		t.prepare()
		var path []string
		var levels []int
		for i, h := range t.headings {
			for len(levels) > 0 && levels[len(levels)-1] >= h.Level {
				levels, path = levels[:len(levels)-1], path[:len(path)-1]
			}
			levels, path = append(levels, h.Level), append(path, h.Title)
			if !slices.Equal(path, heading) {
				continue
			}
			end := t.runes
			for _, next := range t.headings[i+1:] {
				if next.Level <= h.Level {
					end = next.Offset
					break
				}
			}
			return byteAt(t.text, h.Offset), byteAt(t.text, end), nil
		}
		return 0, 0, invalidInput("the chain code has no section at that heading path; get lists its headings")
	}
	return 0, len(t.text), nil
}

// normalized is runes with runs of white space as one space and the ends
// trimmed; the integrity check compares a stored range's text with its
// quote by it.
func normalized(runes []rune) []rune {
	out := make([]rune, 0, len(runes))
	space := false
	for _, r := range runes {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && len(out) > 0 {
			out = append(out, ' ')
		}
		space = false
		out = append(out, r)
	}
	return out
}

// findQuote returns the code-point range of quote's first match in the
// text's bytes [from, to), white space aside.
func (t *citedText) findQuote(from, to int, quote string) (int, int, bool) {
	t.prepare()
	needle, _ := normalizeBytes(quote)
	if needle == "" {
		return 0, 0, false
	}
	lo := sort.Search(len(t.at), func(k int) bool { return int(t.at[k]) >= from })
	hi := sort.Search(len(t.at), func(k int) bool { return int(t.at[k]) >= to })
	i := strings.Index(t.norm[lo:hi], needle)
	if i < 0 {
		return 0, 0, false
	}
	startB := int(t.at[lo+i])
	endB := int(t.at[lo+i+len(needle)-1]) + 1
	start := utf8.RuneCountInString(t.text[:startB])
	return start, start + utf8.RuneCountInString(t.text[startB:endB]), true
}

// resolve turns a citation as written into a stored one, verified against
// the chain code's text.
func resolve(t *citedText, c CiteWrite) (Locator, error) {
	if t.removed {
		return Locator{}, invalidInput("the chain code %s was removed; capture the source again to cite it", c.ChaincodeID)
	}
	loc := Locator{Heading: c.Heading}
	if c.Page != nil {
		loc.Page = *c.Page
	}
	narrowed := c.Page != nil || len(c.Heading) > 0 || c.Range != nil
	if !t.has {
		if narrowed || c.Quote != nil {
			return Locator{}, invalidInput("the chain code %s has no text; cite it whole, without a locator or quote", c.ChaincodeID)
		}
		return loc, nil
	}
	if c.Range != nil {
		s, e := c.Range[0], c.Range[1]
		if s < 0 || e <= s || e > t.runes {
			return Locator{}, invalidInput("cites range %d–%d is outside the chain code's %d characters", s, e, t.runes)
		}
		loc.Start, loc.End = &s, &e
		return loc, nil
	}
	from, to, err := t.region(loc.Page, loc.Heading)
	if err != nil {
		return Locator{}, err
	}
	if c.Quote != nil {
		s, e, ok := t.findQuote(from, to, *c.Quote)
		if !ok {
			return Locator{}, invalidInput("the quote isn't in the chain code %s's text", c.ChaincodeID)
		}
		loc.Start, loc.End = &s, &e
	}
	return loc, nil
}

// citeSpec is a new version's citations: cites as written (nil carries
// the parents'), and, after the write, the chain codes carry-forward
// dropped because they were removed.
type citeSpec struct {
	cites   *[]CiteWrite
	dropped []string
	// carryFrom, when set, names the revisions whose citations a version
	// with no cites carries instead of its parents': a revert carries the
	// citations of the revision it puts back (#415).
	carryFrom []string
}

// DroppedCitations names the chain codes whose citations a save didn't
// carry forward because they were removed since.
func (r Revision) DroppedCitations() []string {
	if r.cite == nil {
		return nil
	}
	return r.cite.dropped
}

// droppedCitations recomputes, for a replay, the removed chain codes a
// revision's parents cited and it doesn't.
func droppedCitations(q querier, r Revision) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, p := range r.Supersedes {
		rows, err := q.QueryContext(bg, sqlDroppedSince, p, r.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// owner names what a citation belongs to: a revision or a block version.
type citeOwner struct {
	revision, blockVersion string
}

func (o citeOwner) args() (any, any) {
	var r, b any
	if o.revision != "" {
		r = o.revision
	}
	if o.blockVersion != "" {
		b = o.blockVersion
	}
	return r, b
}

// putCitations stores a new version's citations: those written, verified
// against each chain code's text, or, when cites is nil, its parents'
// (copied to name the new version, the same chain code and locator once,
// dropping any of a chain code removed since). It returns what it dropped.
func putCitations(tx *signetdb.Tx, owner citeOwner, cites *[]CiteWrite, parents []citeOwner) ([]string, error) {
	type row struct {
		chaincode string
		loc       Locator
		quote     *string
	}
	var rows []row
	var dropped []string
	if cites != nil {
		texts := map[string]*citedText{}
		seen := map[string]bool{}
		for _, c := range *cites {
			t, ok := texts[c.ChaincodeID]
			if !ok {
				var err error
				if t, err = loadCitedText(tx, c.ChaincodeID); err != nil {
					return nil, err
				}
				texts[c.ChaincodeID] = t
			}
			loc, err := resolve(t, c)
			if err != nil {
				return nil, err
			}
			// The same chain code and locator once, as carrying does.
			raw, _ := json.Marshal(loc)
			if k := c.ChaincodeID + "\x00" + string(raw); !seen[k] {
				seen[k] = true
				rows = append(rows, row{c.ChaincodeID, loc, c.Quote})
			}
		}
	} else {
		// One read per parent, removals joined in: a record may carry
		// thousands of citations (a bookmark import's record).
		seen := map[string]bool{}
		gone := map[string]bool{}
		for _, p := range parents {
			query, arg := sqlCarriedOfRevision, p.revision
			if p.blockVersion != "" {
				query, arg = sqlCarriedOfBlockVersion, p.blockVersion
			}
			err := func() error {
				rs, err := tx.QueryContext(bg, query, arg)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var r row
					var raw string
					var quote sql.NullString
					var removed bool
					if err := rs.Scan(&r.chaincode, &raw, &quote, &removed); err != nil {
						return err
					}
					if removed {
						if !gone[r.chaincode] {
							gone[r.chaincode] = true
							dropped = append(dropped, r.chaincode)
						}
						continue
					}
					if k := r.chaincode + "\x00" + raw; !seen[k] {
						seen[k] = true
						if err := json.Unmarshal([]byte(raw), &r.loc); err != nil {
							return err
						}
						r.quote = ptr(quote)
						rows = append(rows, r)
					}
				}
				return rs.Err()
			}()
			if err != nil {
				return nil, err
			}
		}
	}
	rev, blk := owner.args()
	for _, r := range rows {
		raw, err := json.Marshal(r.loc)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO citations (citation_id, chaincode_id, revision_id, block_version_id, locator, quote, write_id)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, signetdb.NewID("cit"), r.chaincode, rev, blk, string(raw), textPtr(r.quote), tx.WriteID); err != nil {
			return nil, err
		}
	}
	// A hidden chain code cited again is served again (#415).
	var cited []string
	for _, r := range rows {
		if !slices.Contains(cited, r.chaincode) {
			cited = append(cited, r.chaincode)
		}
	}
	return dropped, unhideAmong(tx, cited)
}

// The queries citations read by (TestItemQueriesUseTheirIndexes).
const (
	sqlCitationsOfRevision     = "SELECT citation_id, chaincode_id, locator, quote FROM citations WHERE revision_id = ? ORDER BY rowid"
	sqlCitationsOfBlockVersion = "SELECT citation_id, chaincode_id, locator, quote FROM citations WHERE block_version_id = ? ORDER BY rowid"
	sqlDroppedSince            = `SELECT DISTINCT c.chaincode_id FROM citations c
		WHERE c.revision_id = ? AND EXISTS (SELECT 1 FROM chaincode_removals x WHERE x.chaincode_id = c.chaincode_id)
		AND NOT EXISTS (SELECT 1 FROM citations n WHERE n.revision_id = ? AND n.chaincode_id = c.chaincode_id) ORDER BY c.chaincode_id`
	sqlCarriedOfRevision     = "SELECT c.chaincode_id, c.locator, c.quote, EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) FROM citations c WHERE c.revision_id = ? ORDER BY c.rowid"
	sqlCarriedOfBlockVersion = "SELECT c.chaincode_id, c.locator, c.quote, EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) FROM citations c WHERE c.block_version_id = ? ORDER BY c.rowid"
)

// citationsOf reads a revision's or block version's citations, in order.
func citationsOf(q querier, o citeOwner) ([]Citation, error) {
	query, arg := sqlCitationsOfRevision, o.revision
	if o.blockVersion != "" {
		query, arg = sqlCitationsOfBlockVersion, o.blockVersion
	}
	rows, err := q.QueryContext(bg, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Citation{}
	for rows.Next() {
		c, err := scanCitation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func scanCitation(rows *sql.Rows) (Citation, error) {
	var c Citation
	var raw string
	var quote sql.NullString
	if err := rows.Scan(&c.CitationID, &c.ChaincodeID, &raw, &quote); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(raw), &c.Locator); err != nil {
		return c, err
	}
	c.Quote = ptr(quote)
	return c, nil
}

// CitationPage is a page of one version's citations.
type CitationPage struct {
	Citations  []Citation `json:"citations"`
	Count      int        `json:"count"`
	NextOffset *int       `json:"next_offset,omitempty"`
}

// RevisionCitations reads the citations of revisions, by revision ID, in
// full; tests and small reads only (a record may cite thousands).
func (s *Service) RevisionCitations(ids []string) (map[string][]Citation, error) {
	out := map[string][]Citation{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) (map[string][]Citation, error) {
		for _, id := range ids {
			cs, err := citationsOf(q, citeOwner{revision: id})
			if err != nil {
				return out, err
			}
			if len(cs) > 0 {
				out[id] = cs
			}
		}
		return out, nil
	})
}

// BlockCitations reads a block version's citations in full.
func (s *Service) BlockCitations(versionID string) ([]Citation, error) {
	if s.store.db == nil {
		return []Citation{}, nil
	}
	return readTx(s.store.db, func(q querier) ([]Citation, error) {
		return citationsOf(q, citeOwner{blockVersion: versionID})
	})
}

// The paged reads (TestItemQueriesUseTheirIndexes).
const (
	sqlCitationCountOfRevision     = "SELECT count(*) FROM citations WHERE revision_id = ?"
	sqlCitationCountOfBlockVersion = "SELECT count(*) FROM citations WHERE block_version_id = ?"
)

// CitationsPage reads a page of a revision's (block false) or a block
// version's (block true) citations, in the order they were written.
func (s *Service) CitationsPage(id string, block bool, offset, limit int) (CitationPage, error) {
	out := CitationPage{Citations: []Citation{}}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) (CitationPage, error) { return citationPage(q, id, block, offset, limit) })
}

// citationPage is CitationsPage inside a read.
func citationPage(q querier, id string, block bool, offset, limit int) (CitationPage, error) {
	out := CitationPage{Citations: []Citation{}}
	count, query := sqlCitationCountOfRevision, sqlCitationsOfRevision
	if block {
		count, query = sqlCitationCountOfBlockVersion, sqlCitationsOfBlockVersion
	}
	if err := q.QueryRowContext(bg, count, id).Scan(&out.Count); err != nil {
		return out, err
	}
	rows, err := q.QueryContext(bg, query+" LIMIT ? OFFSET ?", id, limit, offset)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanCitation(rows)
		if err != nil {
			return out, err
		}
		out.Citations = append(out.Citations, c)
	}
	if next := offset + len(out.Citations); next < out.Count {
		out.NextOffset = &next
	}
	return out, rows.Err()
}

// CitationByID reads one citation; os.ErrNotExist if there is none.
func (s *Service) CitationByID(id string) (Citation, error) {
	if s.store.db == nil {
		return Citation{}, os.ErrNotExist
	}
	return readTx(s.store.db, func(q querier) (Citation, error) {
		rows, err := q.QueryContext(bg, "SELECT citation_id, chaincode_id, locator, quote FROM citations WHERE citation_id = ?", id)
		if err != nil {
			return Citation{}, err
		}
		defer rows.Close()
		if !rows.Next() {
			return Citation{}, errors.Join(os.ErrNotExist, rows.Err())
		}
		return scanCitation(rows)
	})
}

// checkCitations verifies every citation of a chain code that still has
// its text: the stored range inside the text, and a quote matching its
// range. It reads each text once, citations grouped by chain code.
func checkCitations(q querier) ([]string, error) {
	rows, err := q.QueryContext(bg, `SELECT c.citation_id, c.chaincode_id, c.locator, c.quote FROM citations c
		WHERE EXISTS (SELECT 1 FROM chaincode_text t WHERE t.chaincode_id = c.chaincode_id) ORDER BY c.chaincode_id`)
	if err != nil {
		return nil, err
	}
	type cit struct {
		id, chaincode, locator string
		quote                  sql.NullString
	}
	var all []cit
	for rows.Next() {
		var c cit
		if err := rows.Scan(&c.id, &c.chaincode, &c.locator, &c.quote); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var broken []string
	var cur string
	var runes []rune
	for _, c := range all {
		if c.chaincode != cur {
			var text string
			if err := q.QueryRowContext(bg, "SELECT text FROM chaincode_text WHERE chaincode_id = ?", c.chaincode).Scan(&text); err != nil {
				return nil, err
			}
			cur, runes = c.chaincode, []rune(text)
		}
		var loc Locator
		if json.Unmarshal([]byte(c.locator), &loc) != nil {
			broken = append(broken, "citation with an unreadable locator: "+c.id)
			continue
		}
		if (loc.Start == nil) != (loc.End == nil) || loc.Start != nil && (*loc.Start < 0 || *loc.End <= *loc.Start || *loc.End > len(runes)) {
			broken = append(broken, "citation whose range is outside its chain code's text: "+c.id)
			continue
		}
		if c.quote.Valid {
			if loc.Start == nil {
				broken = append(broken, "citation with a quote and no range: "+c.id)
				continue
			}
			got := normalized(runes[*loc.Start:*loc.End])
			want := normalized([]rune(c.quote.String))
			if string(got) != string(want) {
				broken = append(broken, "citation whose quote doesn't match its range: "+c.id)
			}
		}
	}
	return broken, nil
}

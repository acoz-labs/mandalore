package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// memory_compile (#393): the records connected to some seeds by typed
// links, assembled into one budgeted Markdown text. Selection
// (compileGraph) is shared with bounty_prime's linked records; rendering
// is separate. No model and no vector ranking take part, so the same
// state and inputs give the same bytes.

// CompileInput is memory_compile's input.
type CompileInput struct {
	Seeds       []string `json:"seeds,omitempty" jsonschema:"Record IDs to start from, at most 16."`
	Query       string   `json:"query,omitempty" jsonschema:"Full-text query, at most 2048 bytes: its 5 best records start the compile. Every scope unless scope is given."`
	Scope       *Scope   `json:"scope,omitempty" jsonschema:"A bounty (project, account or task scope): its project-state records and 5 newest records start the compile, and a query searches only it."`
	Hops        *int     `json:"hops,omitempty" jsonschema:"How many links to follow from a start, 1–3; default 2."`
	BudgetBytes *int     `json:"budget_bytes,omitempty" jsonschema:"The most bytes the answer takes, 2048–32768; default 16384."`
}

// CompileResult is memory_compile's result.
type CompileResult struct {
	SignetID string `json:"signet_id"`
	Text     string `json:"text"`
}

const (
	maxCompileSeeds = 16
	// compileQuerySeeds and compileScopeNewest are how many records a
	// query's hits and a bounty's newest records give.
	compileQuerySeeds  = 5
	compileScopeNewest = 5
	// compileInlineLinks is how many links a full record lists.
	compileInlineLinks = 20
	// compileEchoBytes clips the query the header repeats.
	compileEchoBytes = 200
	// compileVersionTries is how often a compile reloads the graph when a
	// write lands between the graph and the traversal.
	compileVersionTries = 3
)

// compileFrontier bounds the records one hop expands; compileReach the
// records a compile keeps. Both only bound work: the budget shows a few
// hundred records at most. Variables so tests can lower them.
var (
	compileFrontier = 1000
	compileReach    = 5000
)

// afterCompileGraph runs between a compile's graph load and its
// traversal, in tests only, to land a write there.
var afterCompileGraph func()

// linkWeights are the type weights a path multiplies in (#393).
var linkWeights = map[string]float64{"because": 1.0, "depends-on": 1.0, "refines": 0.9, "contradicts": 0.9, "see-also": 0.5}

// compileEdge is one shown link.
type compileEdge struct {
	id, from, to, typ string
}

// line is the edge as seen from record id: "→ type other" or
// "← type other".
func (e compileEdge) line(id string) string {
	if e.from == id {
		return "→ " + e.typ + " " + e.to
	}
	return "← " + e.typ + " " + e.from
}

// outgoingFirst orders a record's edges as get does: outgoing, then
// backlinks, each by link_id.
func outgoingFirst(id string, edges []compileEdge) {
	sort.Slice(edges, func(i, j int) bool {
		oi, oj := edges[i].from == id, edges[j].from == id
		if oi != oj {
			return oi
		}
		return edges[i].id < edges[j].id
	})
}

// reached is a record a compile reached: its effective heads, best score,
// and the edges by which it was reached.
type reached struct {
	id     string
	heads  []Revision // sorted by revision ID
	newest Revision   // the newest head: recency, kind, scope
	at     time.Time  // newest.RecordedAt
	place  Placement
	score  float64
	via    []compileEdge
}

// before is compile order: score descending, then recency, then record
// ID.
func (r *reached) before(o *reached) bool {
	if r.score != o.score {
		return r.score > o.score
	}
	if !r.at.Equal(o.at) {
		return r.at.After(o.at)
	}
	return r.id < o.id
}

// compileState is the graph a compile reads: effective, visible heads by
// record, and placements, with the signet version it was loaded at.
type compileState struct {
	heads   map[string][]Revision
	states  map[string]VisibilityState
	version int64
}

func newReached(id string, hs []Revision, st VisibilityState) *reached {
	sorted := append([]Revision{}, hs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	newest := sorted[0]
	for _, h := range sorted[1:] {
		if newestFirst(h.RecordedAt, newest.RecordedAt, h.ID, newest.ID) {
			newest = h
		}
	}
	at, _ := time.Parse(time.RFC3339Nano, newest.RecordedAt)
	return &reached{id: id, heads: sorted, newest: newest, at: at, place: st.Placement}
}

// compileTraversal is a compile's selection: every record reached, in
// compile order, and whether a cap stopped it.
type compileTraversal struct {
	records []*reached
	capped  bool
	// edges are the shown links read per record, for inline links.
	edges map[string][]compileEdge
}

// errGraphMoved is a write landing between the graph's load and the
// traversal's read transaction.
var errGraphMoved = errors.New("signet changed during the compile")

// compileGraph follows shown links from seeds (record ID → score) up to
// hops, in one read transaction whose signet version must equal the
// graph's (#393 plan review M2), then runs finish in the same
// transaction. A path scores its seed's score × 0.5 per link × each
// link's type weight; a record keeps its best path.
func (b *sqliteStore) compileGraph(g compileState, seeds map[string]float64, hops int, finish func(querier, compileTraversal) error) error {
	_, err := readTx(b, func(q querier) (struct{}, error) {
		out := compileTraversal{edges: map[string][]compileEdge{}}
		var version sql.NullInt64
		if err := q.QueryRowContext(bg, "SELECT max(rowid) FROM writes").Scan(&version); err != nil {
			return struct{}{}, err
		}
		if version.Int64 != g.version {
			return struct{}{}, errGraphMoved
		}
		all := map[string]*reached{}
		get := func(id string) *reached {
			if r, ok := all[id]; ok {
				return r
			}
			hs, ok := g.heads[id]
			if !ok {
				// SQL reached a record the graph doesn't hold: not reached.
				return nil
			}
			r := newReached(id, hs, g.states[id])
			all[id] = r
			return r
		}
		layer := map[string]float64{}
		for id, s := range seeds {
			if r := get(id); r != nil {
				r.score = max(r.score, s)
				layer[id] = max(layer[id], s)
			}
		}
		// best is each record's best score over earlier layers: a layer
		// expands only records it improves, since an earlier layer with a
		// score as good has more hops left.
		best := map[string]float64{}
		for k := 1; k <= hops && len(layer) > 0; k++ {
			frontier := make([]*reached, 0, len(layer))
			for id, s := range layer {
				if s > best[id] {
					frontier = append(frontier, all[id])
				}
			}
			for _, r := range frontier {
				best[r.id] = layer[r.id]
			}
			sort.Slice(frontier, func(i, j int) bool {
				a, b := frontier[i], frontier[j]
				if layer[a.id] != layer[b.id] {
					return layer[a.id] > layer[b.id]
				}
				return a.before(b)
			})
			if len(frontier) > compileFrontier {
				frontier, out.capped = frontier[:compileFrontier], true
			}
			var unread []string
			for _, r := range frontier {
				if _, ok := out.edges[r.id]; !ok {
					unread = append(unread, r.id)
				}
			}
			if err := readEdges(q, unread, out.edges); err != nil {
				return struct{}{}, err
			}
			next := map[string]float64{}
			for _, r := range frontier {
				for _, e := range out.edges[r.id] {
					other := e.to
					if other == r.id {
						other = e.from
					}
					o := get(other)
					if o == nil {
						continue
					}
					s := layer[r.id] * 0.5 * linkWeights[e.typ]
					o.via = append(o.via, e)
					next[other] = max(next[other], s)
					o.score = max(o.score, s)
				}
			}
			layer = next
		}
		for _, r := range all {
			out.records = append(out.records, r)
		}
		sort.Slice(out.records, func(i, j int) bool { return out.records[i].before(out.records[j]) })
		if len(out.records) > compileReach {
			out.records, out.capped = out.records[:compileReach], true
		}
		for _, r := range out.records {
			r.via = uniqueEdges(r.via)
		}
		return struct{}{}, finish(q, out)
	})
	return err
}

// uniqueEdges sorts edges by link_id and drops repeats.
func uniqueEdges(edges []compileEdge) []compileEdge {
	sort.Slice(edges, func(i, j int) bool { return edges[i].id < edges[j].id })
	out := edges[:0]
	for i, e := range edges {
		if i == 0 || e.id != edges[i-1].id {
			out = append(out, e)
		}
	}
	return out
}

// sqlCompileEdges reads n records' shown links, both directions, through
// record_links_by_from and record_links_by_to.
func sqlCompileEdges(n int) string {
	ids := `WITH ids(id) AS (VALUES ` + strings.TrimSuffix(strings.Repeat("(?),", n), ",") + `)`
	half := func(own string) string {
		return `SELECT l.link_id, l.from_record, l.to_record, l.type FROM ids JOIN record_links l ON l.` + own + ` = ids.id
	JOIN record_state f ON f.record_id = l.from_record JOIN record_state t ON t.record_id = l.to_record WHERE ` + shownLink
	}
	return ids + "\n" + half("from_record") + "\nUNION ALL\n" + half("to_record")
}

// readEdges reads the shown links of ids into edges, keyed by each of
// ids (a record with none gets an empty entry, so it isn't read again).
func readEdges(q querier, ids []string, edges map[string][]compileEdge) error {
	if len(ids) == 0 {
		return nil
	}
	want := map[string]bool{}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i], want[id] = id, true
		edges[id] = []compileEdge{}
	}
	rows, err := q.QueryContext(bg, sqlCompileEdges(len(ids)), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e compileEdge
		if err := rows.Scan(&e.id, &e.from, &e.to, &e.typ); err != nil {
			rows.Close()
			return err
		}
		work.compileLinkRows.Add(1)
		for _, end := range []string{e.from, e.to} {
			if want[end] {
				edges[end] = append(edges[end], e)
			}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for id := range want {
		edges[id] = uniqueEdges(edges[id])
	}
	return nil
}

// compileGraphState loads the graph with the version it was loaded at.
func (s *Store) compileGraphState(now time.Time) (compileState, error) {
	records, states, version, err := s.graphAt()
	if err != nil {
		return compileState{}, err
	}
	return compileState{heads: RecallableHeads(records, states, now), states: states, version: version}, nil
}

// traverse runs compileGraph with seeds from seedsOf, loading the graph
// again when a write lands between it and the traversal.
func (s *Store) traverse(seedsOf func(compileState) (map[string]float64, error), hops int, finish func(querier, compileState, compileTraversal) error) error {
	for range compileVersionTries {
		g, err := s.compileGraphState(time.Now())
		if err != nil {
			return err
		}
		seeds, err := seedsOf(g)
		if err != nil {
			return err
		}
		if afterCompileGraph != nil {
			afterCompileGraph()
		}
		err = s.db.compileGraph(g, seeds, hops, func(q querier, t compileTraversal) error { return finish(q, g, t) })
		if !errors.Is(err, errGraphMoved) {
			return err
		}
	}
	return ErrCompileBusy
}

// ErrCompileBusy is a compile that kept meeting new writes; retry.
var ErrCompileBusy = errors.New("the signet kept changing during the compile; retry")

// Compile assembles memory_compile's text within the budget, as measured
// by size: the bytes of the answer the caller returns for a result (its
// whole envelope).
func (s *Service) Compile(in CompileInput, size func(CompileResult) int) (CompileResult, error) {
	out := CompileResult{SignetID: s.ID()}
	hops, budget := 2, 16384
	if in.Hops != nil {
		hops = *in.Hops
	}
	if in.BudgetBytes != nil {
		budget = *in.BudgetBytes
	}
	switch {
	case len(in.Seeds) == 0 && strings.TrimSpace(in.Query) == "" && in.Scope == nil:
		return out, invalidInput("memory_compile needs seeds, query or scope")
	case len(in.Seeds) > maxCompileSeeds:
		return out, invalidInput("seeds takes at most %d record IDs", maxCompileSeeds)
	case len(in.Query) > 2048:
		return out, invalidInput("query is %d bytes; the limit is 2048", len(in.Query))
	case hops < 1 || hops > 3:
		return out, invalidInput("hops must be 1–3")
	case budget < 2048 || budget > 32768:
		return out, invalidInput("budget_bytes must be 2048–32768")
	case in.Scope != nil && !topicScope(*in.Scope):
		return out, invalidInput("scope must be a project, account or task scope; find it with bounty_list")
	}
	if s.store.db == nil {
		return out, errors.New("memory_compile needs a SQLite signet")
	}
	err := s.store.traverse(func(g compileState) (map[string]float64, error) { return s.compileSeeds(g, in) }, hops,
		func(q querier, _ compileState, t compileTraversal) error {
			text, err := s.renderCompile(q, in, hops, budget, t, size)
			out.Text = text
			return err
		})
	return out, err
}

// compileSeeds are the compile's entry points: given IDs at 1.0, a
// query's best records at 1.0 down to 0.6 by rank, and a bounty's
// project-state records at 1.0 and its 5 newest other records at 0.7; a
// record from several keeps its best.
func (s *Service) compileSeeds(g compileState, in CompileInput) (map[string]float64, error) {
	seeds := map[string]float64{}
	add := func(id string, score float64) { seeds[id] = max(seeds[id], score) }
	for _, id := range in.Seeds {
		if _, ok := g.states[id]; !ok {
			return nil, invalidInput("seed %q isn't a record ID (get gives a revision's record_id)", id)
		}
		if _, ok := g.heads[id]; !ok {
			return nil, invalidInput("seed %s is withdrawn, in a visibility conflict or not yet in effect", id)
		}
		add(id, 1.0)
	}
	if strings.TrimSpace(in.Query) != "" {
		ids, err := s.store.db.querySeeds(g, in.Query, in.Scope)
		if err != nil {
			return nil, err
		}
		for i, id := range ids {
			add(id, 1.0-0.1*float64(i))
		}
	}
	if in.Scope != nil {
		var others []*reached
		for id, hs := range g.heads {
			st := g.states[id]
			if !st.Placement.In(*in.Scope) {
				continue
			}
			r := newReached(id, hs, st)
			if slices.ContainsFunc(r.heads, func(h Revision) bool { return h.Kind == "project-state" }) {
				add(id, 1.0)
				continue
			}
			others = append(others, r)
		}
		sort.Slice(others, func(i, j int) bool { return others[i].before(others[j]) })
		for _, r := range others[:min(len(others), compileScopeNewest)] {
			add(r.id, 0.7)
		}
	}
	return seeds, nil
}

// querySeeds are the records of a query's best full-text pieces (#393):
// Keyword's own order over at most KeywordLimit record pieces, in every
// scope or in one; a piece counts while its record is visible with its
// effective heads indexed. The first compileQuerySeeds distinct records.
func (b *sqliteStore) querySeeds(g compileState, query string, scope *Scope) ([]string, error) {
	return readTx(b, func(q querier) ([]string, error) {
		f := searchindex.Filter{Classes: []string{searchindex.ClassRecord}, AllScopes: scope == nil, Limit: searchindex.KeywordLimit}
		if scope != nil {
			f.Scopes = []string{scopeKey(*scope)}
		}
		hits, err := searchindex.Keyword(bg, q, query, f)
		if err != nil {
			return nil, err
		}
		var out []string
		seen := map[string]bool{}
		for _, h := range hits {
			if seen[h.OwnerID] || len(out) == compileQuerySeeds {
				continue
			}
			hs, ok := g.heads[h.OwnerID]
			// The index holds the content heads; while they aren't the
			// effective heads it holds text not yet in effect.
			if !ok || !sameHeads(revisionIDs(hs), g.states[h.OwnerID].ContentHeads) {
				continue
			}
			seen[h.OwnerID] = true
			out = append(out, h.OwnerID)
		}
		return out, nil
	})
}

// scopeText is a scope as the compile writes it.
func scopeText(s Scope) string {
	if s.Kind == "signet" {
		return "signet"
	}
	return scopeKey(s)
}

// placeText is a record's scope, or its conflicting moves' scopes.
// kind is the record's kind, or "" when its conflicting heads disagree
// (#393 code review L2: nothing picks a side).
func (r *reached) kind() string {
	for _, h := range r.heads {
		if h.Kind != r.heads[0].Kind {
			return ""
		}
	}
	return r.heads[0].Kind
}

// kindText is kind for a heading: the heads' kinds, sorted and joined,
// when they disagree.
func (r *reached) kindText() string {
	if k := r.kind(); k != "" {
		return k
	}
	var kinds []string
	for _, h := range r.heads {
		if !slices.Contains(kinds, h.Kind) {
			kinds = append(kinds, h.Kind)
		}
	}
	slices.Sort(kinds)
	return strings.Join(kinds, " | ")
}

func (r *reached) placeText() string {
	if r.place.Conflicted() {
		var parts []string
		for _, s := range r.place.Conflict {
			parts = append(parts, scopeText(s))
		}
		return "move conflict: " + strings.Join(parts, " | ")
	}
	return scopeText(r.newest.Scope)
}

// clipRunes cuts text to at most n bytes at a rune boundary.
func clipRunes(text string, n int) string {
	if len(text) <= n {
		return text
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

// escapedLen is the bytes text takes inside a JSON string, as
// encoding/json writes it. JSON escapes each rune alone, so the lengths
// of a text's pieces add up.
func escapedLen(text string) int {
	data, _ := json.Marshal(text)
	return len(data) - 2
}

// compileHeader is the header with the given counts.
func compileHeader(in CompileInput, hops, budget, full, summaries, omitted int, capped bool) string {
	var parts []string
	if len(in.Seeds) > 0 {
		parts = append(parts, "Seeds: "+strings.Join(in.Seeds, ", ")+".")
	}
	if strings.TrimSpace(in.Query) != "" {
		parts = append(parts, "Query: "+echoQuery(in.Query)+".")
	}
	if in.Scope != nil {
		parts = append(parts, "Scope: "+scopeText(*in.Scope)+".")
	}
	parts = append(parts, fmt.Sprintf("Hops: %d. Budget: %d bytes.", hops, budget))
	h := "# Compile\n" + strings.Join(parts, " ") + "\n" +
		fmt.Sprintf("Records: %d in full, %d as summaries, %d omitted.\n", full, summaries, omitted)
	if capped {
		h += fmt.Sprintf("Traversal capped: at most %d records expanded per hop and %d kept.\n", compileFrontier, compileReach)
	}
	return h
}

// fullBlock is a record in full, with its inline links.
func fullBlock(r *reached, edges []compileEdge, inSet map[string]bool) string {
	var b strings.Builder
	if len(r.heads) > 1 {
		// Each head with its own kind and time (#393 code review L2).
		fmt.Fprintf(&b, "\n## %s · %s · %s — conflict: %d heads, not resolved\n", r.id, r.kindText(), r.placeText(), len(r.heads))
		for _, h := range r.heads {
			fmt.Fprintf(&b, "- %s · %s · %s · %s\n", h.ID, h.Kind, h.RecordedAt, oneLineText(h.Summary))
		}
	} else {
		fmt.Fprintf(&b, "\n## %s · %s · %s · %s\n%s\n%s\n", r.id, r.newest.Kind, r.placeText(), r.newest.RecordedAt, plainLine(oneLineText(r.newest.Summary)), bodyText(r.newest.Body))
	}
	listed := 0
	for _, e := range edges {
		other := e.to
		if other == r.id {
			other = e.from
		}
		if !inSet[other] || listed == compileInlineLinks {
			continue
		}
		b.WriteString(e.line(r.id) + "\n")
		listed++
	}
	if more := len(edges) - listed; more > 0 {
		fmt.Fprintf(&b, "+%d more links (get pages them)\n", more)
	}
	return b.String()
}

// summaryLine is a record as one line.
func summaryLine(r *reached) string {
	if len(r.heads) > 1 {
		return fmt.Sprintf("- %s · %s · %s · conflict: %d heads, not resolved\n", r.id, r.kindText(), r.placeText(), len(r.heads))
	}
	return fmt.Sprintf("- %s · %s · %s · %s\n", r.id, r.newest.Kind, r.placeText(), oneLineText(r.newest.Summary))
}

// oneLineText folds a summary's line breaks (a migrated 2.x summary may
// hold some) so a line stays one line.
func oneLineText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// bodyText is a record's body inside a compile, every line through
// plainLine, so a body can't make a heading that reads as another record
// or the summaries (#393 review, code review L1).
func bodyText(body string) string {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	for i, l := range lines {
		lines[i] = plainLine(l)
	}
	return strings.Join(lines, "\n")
}

// plainLine escapes a line of record text that CommonMark would read as a
// heading: an ATX heading ("#" after at most three spaces) or a setext
// underline (only "=" or only "-", after at most three spaces), which
// would make the line above it a heading. A backslash before the first
// mark makes either plain text.
func plainLine(l string) string {
	text := strings.TrimLeft(l, " ")
	indent := len(l) - len(text)
	if indent > 3 || text == "" {
		return l
	}
	mark := strings.TrimRight(text, " \t")
	if text[0] == '#' || strings.Trim(mark, "=") == "" || strings.Trim(mark, "-") == "" {
		return l[:indent] + "\\" + text
	}
	return l
}

// echoQuery is the header's echo of a query: one line, clipped so its
// quoted form takes at most twice compileEchoBytes, however many bytes
// quoting adds (a control character takes six), so the header always fits
// the smallest budget (#393 review).
func echoQuery(q string) string {
	q = oneLineText(q)
	for n := compileEchoBytes; ; n -= 16 {
		e := strconv.Quote(clipRunes(q, max(n, 0)))
		if escapedLen(e) <= 2*compileEchoBytes || n <= 0 {
			return e
		}
	}
}

const summariesHeading = "\n## Summaries\n"

// renderCompile packs the compile's text: records in compile order in
// full while that fits, then from the first that doesn't, as summary
// lines while they fit; the rest are omitted. The header is sized with
// every count at the total, its widest form, so the final header is
// never longer.
func (s *Service) renderCompile(q querier, in CompileInput, hops, budget int, t compileTraversal, size func(CompileResult) int) (string, error) {
	total := len(t.records)
	room := budget - size(CompileResult{SignetID: s.ID()}) - escapedLen(compileHeader(in, hops, budget, total, total, total, t.capped))
	if room < 0 {
		return "", errors.New("memory_compile's header doesn't fit the budget")
	}
	inSet := map[string]bool{}
	for _, r := range t.records {
		inSet[r.id] = true
	}
	var body strings.Builder
	full, summaries := 0, 0
	summarising := false
	for _, r := range t.records {
		if !summarising {
			if _, ok := t.edges[r.id]; !ok {
				if err := readEdges(q, []string{r.id}, t.edges); err != nil {
					return "", err
				}
			}
			edges := append([]compileEdge{}, t.edges[r.id]...)
			outgoingFirst(r.id, edges)
			block := fullBlock(r, edges, inSet)
			if n := escapedLen(block); n <= room {
				body.WriteString(block)
				room -= n
				full++
				continue
			}
			summarising = true
		}
		line := summaryLine(r)
		if summaries == 0 {
			line = summariesHeading + line
		}
		n := escapedLen(line)
		if n > room {
			break
		}
		body.WriteString(line)
		room -= n
		summaries++
	}
	text := compileHeader(in, hops, budget, full, summaries, total-full-summaries, t.capped) + body.String()
	if size(CompileResult{SignetID: s.ID(), Text: text}) > budget {
		return "", errors.New("memory_compile's answer exceeds its budget")
	}
	return text, nil
}

// revisionIDs are revisions' IDs.
func revisionIDs(rs []Revision) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.ID
	}
	return out
}

package searchindex

import (
	"context"
	"regexp"
	"sort"
	"strings"
)

// Keyword search ranks by FTS5's BM25 over the text columns with 2.x's
// weights (summary 4, body 1) and 2 for droid context labels. Identifiers
// (2.x weighs them 8) never match through the porter stemmer: they are
// matched as whole 2.x terms by a separate query, and a piece with more
// exact identifier matches ranks ahead of every piece with fewer, so
// versions, hostnames and IDs never match by stem.
const (
	weightSummary = 4.0
	weightBody    = 1.0
	weightLabel   = 2.0
	// KeywordLimit is how many pieces each search list takes before
	// fusion (docs/design/3.0/02-retrieval.md, fusion and ranking).
	KeywordLimit = 50
	// textCandidates is how many BM25 hits per requested piece are read
	// before exact identifier matches are merged in.
	textCandidates = 4
	// identifierCandidates caps the pieces the identifier query reads; a
	// term shared by more pieces (a busy scope's ID) leaves the rest to
	// the text ranking.
	identifierCandidates = 1000
)

// words is 2.x's tokenizer (internal/memory): internal dots, hyphens and
// underscores stay part of a word, so "2.5.1" and "memory.example.com"
// are single terms.
var words = regexp.MustCompile(`[\pL\pN][\pL\pN._-]*`)

// Terms are a text's lowercase 2.x terms, without a sentence's final dot.
func Terms(text string) []string {
	tokens := words.FindAllString(strings.ToLower(text), -1)
	for i := range tokens {
		tokens[i] = strings.TrimRight(tokens[i], ".")
	}
	return tokens
}

// Filter limits a search. Scopes are scope keys ('project:garden'); with
// AllScopes false, only pieces in one of them are returned, and a record
// in move conflict (no current scope) only by an all-scope search or with
// Unscoped.
type Filter struct {
	Classes   []string
	Scopes    []string
	AllScopes bool
	// Unscoped adds pieces with no scope (a record in move conflict) to a
	// search of Scopes (#393, evaluation fix 2).
	Unscoped bool
	// TextOnly are query terms that match text but never count as exact
	// identifiers: the main parts of dotted names (#473).
	TextOnly map[string]bool
	Limit    int
}

// Hit is one ranked piece.
type Hit struct {
	ItemID, OwnerID, Class string
	Scope, Kind            string
	// BM25 is FTS5's text score, lower is better, 0 when only identifiers
	// matched; ExactIdentifiers counts the query's distinct terms found
	// exactly among the piece's identifiers.
	BM25             float64
	ExactIdentifiers int
	text             bool
}

// phrases quotes each distinct term as an FTS5 phrase and joins them with
// OR, so no prompt text is read as FTS5 query syntax.
func phrases(terms []string) string {
	seen := map[string]bool{}
	var parts []string
	for _, t := range terms {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		parts = append(parts, `"`+strings.ReplaceAll(t, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " OR ")
}

// Keyword returns up to f.Limit pieces (KeywordLimit when zero) whose text
// matches any of the query's terms or whose identifiers hold one exactly,
// best first.
func Keyword(ctx context.Context, q Reader, query string, f Filter) ([]Hit, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = KeywordLimit
	}
	terms := Terms(query)
	match := phrases(terms)
	if match == "" || !f.AllScopes && len(f.Scopes) == 0 {
		return []Hit{}, nil
	}
	classes := f.Classes
	if len(classes) == 0 {
		classes = []string{ClassRecord}
	}
	filter, filterArgs := " AND i.class IN ("+placeholders(len(classes))+")", []any{}
	for _, c := range classes {
		filterArgs = append(filterArgs, c)
	}
	if !f.AllScopes {
		unscoped := ""
		if f.Unscoped {
			unscoped = " OR i.scope IS NULL"
		}
		filter += " AND (i.scope IN (" + placeholders(len(f.Scopes)) + ")" + unscoped + ")"
		for _, s := range f.Scopes {
			filterArgs = append(filterArgs, s)
		}
	}
	const from = ` FROM search_fts JOIN search_items i ON i.rowid = search_fts.rowid WHERE search_fts MATCH ?`
	byID := map[string]*Hit{}
	var hits []*Hit
	read := func(sqlText string, args []any, text bool) (map[string]string, error) {
		rows, err := q.QueryContext(ctx, sqlText, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		identifiers := map[string]string{}
		for rows.Next() {
			var h Hit
			var ids string
			if err := rows.Scan(&h.ItemID, &h.OwnerID, &h.Class, &h.Scope, &h.Kind, &ids, &h.BM25); err != nil {
				return nil, err
			}
			if byID[h.ItemID] != nil {
				continue
			}
			h.text = text
			byID[h.ItemID] = &h
			hits = append(hits, &h)
			identifiers[h.ItemID] = ids
		}
		return identifiers, rows.Err()
	}
	columns := `SELECT i.item_id, i.owner_id, i.class, COALESCE(i.scope, ''), COALESCE(i.kind, ''), i.identifiers, `
	// The column filter is ours, so the prompt's phrases stay data.
	textIDs, err := read(columns+`bm25(search_fts, ?, ?, 0.0, ?)`+from+filter+` ORDER BY 7, i.item_id LIMIT ?`,
		append(append([]any{weightSummary, weightBody, weightLabel, "{summary body label} : (" + match + ")"}, filterArgs...), limit*textCandidates), true)
	if err != nil {
		return nil, err
	}
	// The identifier column's tokens are stemmed and split on hyphens and
	// dots, so this finds candidates; the exact check below decides.
	want := map[string]bool{}
	var exact []string
	for _, t := range terms {
		if !f.TextOnly[t] {
			want[t] = true
			exact = append(exact, t)
		}
	}
	identIDs := map[string]string{}
	if match := phrases(exact); match != "" {
		identIDs, err = read(columns+`0.0`+from+filter+` ORDER BY i.item_id LIMIT ?`,
			append(append([]any{"{identifiers} : (" + match + ")"}, filterArgs...), identifierCandidates), false)
		if err != nil {
			return nil, err
		}
	}
	out := []Hit{}
	for _, h := range hits {
		ids, ok := textIDs[h.ItemID]
		if !ok {
			ids = identIDs[h.ItemID]
		}
		seen := map[string]bool{}
		for _, t := range Terms(ids) {
			if want[t] && !seen[t] {
				seen[t] = true
				h.ExactIdentifiers++
			}
		}
		if h.text || h.ExactIdentifiers > 0 {
			out = append(out, *h)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return Before(out[i], out[j]) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Holding are the owners, among owners, of indexed pieces that hold any of
// names, each matched as one phrase in any column (#473).
func Holding(ctx context.Context, q Reader, names, owners []string) (map[string]bool, error) {
	out := map[string]bool{}
	match := phrases(names)
	if match == "" || len(owners) == 0 {
		return out, nil
	}
	args := []any{match}
	for _, o := range owners {
		args = append(args, o)
	}
	rows, err := q.QueryContext(ctx, `SELECT i.owner_id FROM search_fts JOIN search_items i ON i.rowid = search_fts.rowid WHERE search_fts MATCH ? AND i.owner_id IN (`+placeholders(len(owners))+`)`, args...)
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

// Before is Keyword's order: more of the query's terms exact among the
// identifiers, then a text match, then the better BM25, then the item ID.
// BM25 doesn't depend on the filter, so hits from two Keyword calls on one
// snapshot merge in this order.
func Before(a, b Hit) bool {
	if a.ExactIdentifiers != b.ExactIdentifiers {
		return a.ExactIdentifiers > b.ExactIdentifiers
	}
	if a.text != b.text {
		return a.text
	}
	if a.BM25 != b.BM25 {
		return a.BM25 < b.BM25
	}
	return a.ItemID < b.ItemID
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

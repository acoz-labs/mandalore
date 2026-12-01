package searchindex

import (
	"context"
	"regexp"
	"sort"
	"strings"
)

// Keyword search ranks by FTS5's BM25 with 2.x's column weights (summary
// 4, body 1) and 2 for droid context labels. Identifiers (2.x weighs them
// 8) are matched exactly rather than through the porter stemmer, so
// versions, hostnames and IDs never match by stem: an exact identifier
// match ranks a piece ahead of every piece without one.
const (
	weightSummary = 4.0
	weightBody    = 1.0
	weightLabel   = 2.0
	// KeywordLimit is how many pieces each search list takes before
	// fusion (docs/design/3.0/02-retrieval.md, fusion and ranking).
	KeywordLimit = 50
	// candidates is how many BM25 hits are read before the exact
	// identifier check reorders them.
	candidateFactor = 4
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
// in move conflict (no current scope) only by an all-scope search.
type Filter struct {
	Classes   []string
	Scopes    []string
	AllScopes bool
	Limit     int
}

// Hit is one ranked piece.
type Hit struct {
	ItemID, OwnerID, Class string
	Scope, Kind            string
	// BM25 is FTS5's score, lower is better; ExactIdentifiers counts the
	// query's distinct terms found exactly among the piece's identifiers.
	BM25             float64
	ExactIdentifiers int
}

// matchQuery quotes each distinct term as an FTS5 phrase and joins them
// with OR, so no prompt text is read as FTS5 query syntax.
func matchQuery(terms []string) string {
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

// Keyword returns up to f.Limit pieces (KeywordLimit when zero) matching
// any of the query's terms, best first.
func Keyword(ctx context.Context, q Querier, query string, f Filter) ([]Hit, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = KeywordLimit
	}
	terms := Terms(query)
	match := matchQuery(terms)
	if match == "" {
		return []Hit{}, nil
	}
	classes := f.Classes
	if len(classes) == 0 {
		classes = []string{ClassRecord}
	}
	sqlText := `SELECT i.item_id, i.owner_id, i.class, COALESCE(i.scope, ''), COALESCE(i.kind, ''), i.identifiers,
		bm25(search_fts, ?, ?, 0.0, ?) AS score
		FROM search_fts JOIN search_items i ON i.rowid = search_fts.rowid
		WHERE search_fts MATCH ? AND i.class IN (` + placeholders(len(classes)) + `)`
	args := []any{weightSummary, weightBody, weightLabel, match}
	for _, c := range classes {
		args = append(args, c)
	}
	if !f.AllScopes {
		if len(f.Scopes) == 0 {
			return []Hit{}, nil
		}
		sqlText += ` AND i.scope IN (` + placeholders(len(f.Scopes)) + `)`
		for _, s := range f.Scopes {
			args = append(args, s)
		}
	}
	sqlText += ` ORDER BY score, i.item_id LIMIT ?`
	args = append(args, limit*candidateFactor)
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, t := range terms {
		want[t] = true
	}
	hits := []Hit{}
	for rows.Next() {
		var h Hit
		var identifiers string
		if err := rows.Scan(&h.ItemID, &h.OwnerID, &h.Class, &h.Scope, &h.Kind, &identifiers, &h.BM25); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, t := range Terms(identifiers) {
			if want[t] && !seen[t] {
				seen[t] = true
				h.ExactIdentifiers++
			}
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].ExactIdentifiers > hits[j].ExactIdentifiers })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

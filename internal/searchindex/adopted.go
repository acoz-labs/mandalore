package searchindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// adoptedItems are an adopted item's pieces: its text split into sections
// and chunks as a chain code's is, under its title. Adopted items have no
// bounty, so their pieces have no scope; the source's topic is data, kept
// with the item (08-adopting-foundlings.md).
func adoptedItems(ctx context.Context, q Reader, itemID string) ([]item, error) {
	var title, body, kind, externalID string
	err := q.QueryRowContext(ctx, "SELECT title, body, kind, external_id FROM adopted_items WHERE item_id = ?", itemID).Scan(&title, &body, &kind, &externalID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []item
	n := 0
	for _, sec := range Sections(body) {
		summary := title
		if sec.Path != "" {
			summary += " › " + sec.Path
		}
		for _, chunk := range chunks(sec.Text, pieceChunkBytes) {
			out = append(out, item{ItemID: fmt.Sprintf("%s#%d", itemID, n), OwnerID: itemID, Class: ClassAdopted,
				Kind: sql.NullString{String: kind, Valid: true}, Chunk: n, Summary: summary, Body: chunk,
				Identifiers: strings.TrimSpace(itemID + " " + externalID)})
			n++
		}
	}
	if len(out) == 0 { // an item with an empty body is still found by its title
		out = append(out, item{ItemID: itemID + "#0", OwnerID: itemID, Class: ClassAdopted,
			Kind: sql.NullString{String: kind, Valid: true}, Summary: title, Identifiers: strings.TrimSpace(itemID + " " + externalID)})
	}
	return out, nil
}

// IndexAdopted replaces an adopted item's pieces with its current text, in
// the transaction that stored it; for an item that is gone it removes
// them. Every path that deletes an adopted item calls it.
func IndexAdopted(ctx context.Context, tx Querier, itemID string) error {
	items, err := adoptedItems(ctx, tx, itemID)
	if err != nil {
		return err
	}
	return replace(ctx, tx, ClassAdopted, itemID, items)
}

// AdoptedHit is one adopted item search ranked: its best piece.
type AdoptedHit struct {
	OwnerID, ItemID string
	BM25            float64
}

// AdoptedKeyword ranks adopted items by their best piece's BM25, one hit
// per item, with the text columns' weights and the identifiers (item and
// external ID) weighed as a summary. The source filter (sources, when
// given) and inContextOnly are applied inside the query, by each matched
// piece's item, so neither a filter nor a document with many matching
// pieces can push a real hit out of the limit.
func AdoptedKeyword(ctx context.Context, q Reader, query string, sources []string, inContextOnly bool, limit int) ([]AdoptedHit, error) {
	match := phrases(Terms(query))
	out := []AdoptedHit{}
	if match == "" || limit <= 0 {
		return out, nil
	}
	cond, args := "", []any{weightSummary, weightBody, weightSummary, weightLabel, "{summary body identifiers label} : (" + match + ")", ClassAdopted}
	if len(sources) > 0 || inContextOnly {
		cond = ` AND EXISTS (SELECT 1 FROM adopted_items a JOIN adoption_sources s ON s.source_id = a.source_id WHERE a.item_id = i.owner_id`
		if len(sources) > 0 {
			cond += " AND a.source_id IN (" + placeholders(len(sources)) + ")"
			for _, s := range sources {
				args = append(args, s)
			}
		}
		if inContextOnly {
			cond += " AND s.in_context = 1"
		}
		cond += ")"
	}
	// bm25 can't run inside an aggregate, so pieces are scored first, in a
	// materialized step the planner can't fold into the grouping; SQLite
	// then takes a bare column from the row that gave min(): each item's
	// best piece. Ranking by BM25 scores every match either way.
	rows, err := q.QueryContext(ctx, `WITH scored AS MATERIALIZED (
		SELECT i.owner_id, i.item_id, bm25(search_fts, ?, ?, ?, ?) AS score
		FROM search_fts JOIN search_items i ON i.rowid = search_fts.rowid
		WHERE search_fts MATCH ? AND i.class = ?`+cond+`)
		SELECT owner_id, item_id, min(score) AS best FROM scored
		GROUP BY owner_id ORDER BY best, owner_id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h AdoptedHit
		if err := rows.Scan(&h.OwnerID, &h.ItemID, &h.BM25); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

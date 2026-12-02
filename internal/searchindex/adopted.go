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
		for _, chunk := range chunks(sec.Text, puckChunkBytes) {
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

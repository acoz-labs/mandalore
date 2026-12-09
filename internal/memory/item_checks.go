package memory

import (
	"context"
	"errors"
	"strings"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// itemRules are cross-row rules over items a single save
// can't break but an import or a damaged file could (docs/repository.md:
// rules spanning rows go in CheckDB, import and migrate verify). Each
// query lists the IDs that break its rule.
var itemRules = []struct{ name, query string }{
	{"todos block that isn't removed (to-dos aren't part of 3.0)", `SELECT b.block_id FROM puck_blocks b
		WHERE b.type = 'todos' AND EXISTS (SELECT 1 FROM block_versions v WHERE v.block_id = b.block_id AND v.removed = 0
		  AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id))`},
	// One canvas per topic (#419): what create, unarchive and step 11
	// leave, checked so a bug or a hand edit can't stay silent.
	{"topic with more than one unarchived puck", `SELECT p.scope FROM pucks p
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
		WHERE v.archived = 0 GROUP BY p.scope HAVING count(*) > 1`},
	{"puck with a live block that isn't its board, or a second live board", `SELECT b.puck_id FROM puck_blocks b
		JOIN block_versions v ON v.block_id = b.block_id AND v.removed = 0
		  AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		GROUP BY b.puck_id HAVING sum(b.type <> 'board') > 0 OR sum(b.type = 'board') > 1`},
	{"unarchived puck with no live board", `SELECT p.puck_id FROM pucks p
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
		WHERE v.archived = 0 AND NOT EXISTS (SELECT 1 FROM puck_blocks b JOIN block_versions bv ON bv.block_id = b.block_id AND bv.removed = 0
		  AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = bv.version_id)
		  WHERE b.puck_id = p.puck_id AND b.type = 'board')`},
	{"attachment without exactly one first version", `SELECT a.attachment_id FROM attachments a
		WHERE (SELECT count(*) FROM attachment_versions v WHERE v.attachment_id = a.attachment_id AND v.parent_id IS NULL) <> 1`},
	{"attachment version whose parent is another attachment's", `SELECT v.version_id FROM attachment_versions v
		JOIN attachment_versions p ON p.version_id = v.parent_id WHERE p.attachment_id <> v.attachment_id`},
	{"attachment text not written by a version of its attachment naming its bytes", `SELECT x.attachment_id FROM attachment_text x
		LEFT JOIN attachment_versions v ON v.version_id = x.version_id
		WHERE v.version_id IS NULL OR v.attachment_id <> x.attachment_id OR v.blob_sha256 IS NOT x.blob_sha256`},
	{"chain code with no capture", `SELECT c.chaincode_id FROM chaincodes c
		WHERE NOT EXISTS (SELECT 1 FROM chaincode_captures x WHERE x.chaincode_id = c.chaincode_id)`},
	{"chain code whose kind and snapshot disagree (a bookmark has none, every other kind has one)", `SELECT chaincode_id FROM chaincodes
		WHERE (kind = 'bookmark') <> (blob_sha256 IS NULL)`},
	{"citation of a chain code this signet doesn't have", `SELECT c.citation_id FROM citations c
		WHERE NOT EXISTS (SELECT 1 FROM chaincodes x WHERE x.chaincode_id = c.chaincode_id)`},
	{"citation with a range or quote of a chain code that never had text", `SELECT c.citation_id FROM citations c
		WHERE (c.quote IS NOT NULL OR (json_valid(c.locator) AND json_extract(c.locator, '$.start') IS NOT NULL))
		AND NOT EXISTS (SELECT 1 FROM chaincode_text t WHERE t.chaincode_id = c.chaincode_id)
		AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id)`},
	{"removed chain code that still has text", `SELECT r.chaincode_id FROM chaincode_removals r
		WHERE EXISTS (SELECT 1 FROM chaincode_text t WHERE t.chaincode_id = r.chaincode_id)`},
	// A hide keeps the text, and anything that cites a hidden chain code
	// again unhides it in the same write (#415).
	{"hidden chain code that is removed", `SELECT DISTINCT h.chaincode_id FROM chaincode_hides h
		WHERE EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = h.chaincode_id)`},
	{"hidden chain code that a current version cites", `SELECT c.chaincode_id FROM chaincodes c
		WHERE ` + searchindex.HiddenChaincode("c.chaincode_id") + ` AND ` + citedBy("c.chaincode_id")},
	// One chain of hide events per chain code, as link events have, so an
	// import can't plant two and let the readers disagree (#415 code
	// review round 1, M3).
	{"hide event whose parent is another chain code's", `SELECT e.event_id FROM chaincode_hides e
		JOIN chaincode_hides p ON p.event_id = e.parent_id WHERE p.chaincode_id <> e.chaincode_id`},
	{"chain code with two first hide events", `SELECT chaincode_id FROM chaincode_hides WHERE parent_id IS NULL
		GROUP BY chaincode_id HAVING count(*) > 1`},
	{"chain code whose hide events have no first event", `SELECT chaincode_id FROM chaincode_hides
		GROUP BY chaincode_id HAVING sum(parent_id IS NULL) = 0`},
	{"hide event that doesn't follow its parent (a first unhide, or two hides or unhides in a row)", `SELECT e.event_id FROM chaincode_hides e
		LEFT JOIN chaincode_hides p ON p.event_id = e.parent_id
		WHERE (p.event_id IS NULL AND e.action <> 'hide') OR p.action = e.action`},
	{"hide event of a chain code this signet doesn't have", `SELECT e.event_id FROM chaincode_hides e
		WHERE NOT EXISTS (SELECT 1 FROM chaincodes c WHERE c.chaincode_id = e.chaincode_id)`},
}

// checkItems lists every broken item rule as "<rule>: <id>".
func checkItems(ctx context.Context, q querier) ([]string, error) {
	out := []string{}
	for _, r := range append(append([]struct{ name, query string }{}, itemRules...), linkRules()...) {
		rows, err := q.QueryContext(ctx, r.query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, r.name+": "+id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	// Each citation of a chain code with text matches its range and quote.
	broken, err := checkCitations(q)
	if err != nil {
		return nil, err
	}
	out = append(out, broken...)
	// Link notes and reasons meet the write path's rules (#392).
	broken, err = checkLinkText(ctx, q)
	if err != nil {
		return nil, err
	}
	return append(out, broken...), nil
}

// validateItems is checkItems as an error, for import.
func validateItems(ctx context.Context, q querier) error {
	broken, err := checkItems(ctx, q)
	if err != nil {
		return err
	}
	if len(broken) > 0 {
		return errors.New("invalid items: " + strings.Join(broken, "; "))
	}
	return nil
}

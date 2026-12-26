package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// Replay is the meaning gate's answer to one prompt, for `mandalore eval
// replay` (#478): today's picks, what the gate kept and added and why, and
// any fallback reason. It holds record IDs and figures, never prompt text.
type Replay struct {
	ModelVersion string           `json:"model_version"`
	Fallback     string           `json:"fallback,omitempty"`
	Long         bool             `json:"long_prompt"`
	Picks        []MeaningOutcome `json:"picks"`
	Kept         []MeaningOutcome `json:"kept"`
	Added        []MeaningOutcome `json:"added"`
	// Ranked is how many records the ranking holds; Refused how many
	// records the embedder refused while the replay embedded the signet.
	Ranked  int `json:"ranked"`
	Refused int `json:"refused_records"`
}

// replayQueryDeadline bounds the replay's prompt embedding: generous, like
// the evaluation's, so a slow machine replays the same decision.
const replayQueryDeadline = 30 * time.Second

// ReplayPrompt works out the meaning gate's answer to prompt on m's signet,
// as a server with the gate on and its first fill done would, in a session
// that was already given the records in given (record IDs). Stored vectors
// of client's model whose text hash still matches are reused; the rest are
// embedded as the server's worker embeds them, cuts included. client must
// be embeddinggemma's, version its configuration's Version().
func ReplayPrompt(ctx context.Context, m *memory.Service, client *embedder.Client, version, prompt string, given []string) (Replay, error) {
	out := Replay{ModelVersion: version, Picks: []MeaningOutcome{}, Kept: []MeaningOutcome{}, Added: []MeaningOutcome{}}
	if client.Model().Name != embedder.EmbeddingGemma.Name {
		return out, fmt.Errorf("the meaning gate's thresholds were measured with %s; this embedder isn't it", embedder.EmbeddingGemma.Name)
	}
	store, err := m.Store()
	if err != nil {
		return out, err
	}
	matrix, refused, err := replayMatrix(ctx, client, version, store.DB().Reader())
	if err != nil {
		return out, err
	}
	out.Refused = refused
	recallable, err := m.RecallableRecordsAll()
	if err != nil {
		return out, err
	}
	session := &contextSession{injected: map[string]bool{}}
	for _, id := range given {
		r, ok := recallable[id]
		if !ok {
			return out, fmt.Errorf("given record %s isn't a current record of this signet", id)
		}
		session.injected[r.ID] = true
	}
	qctx, cancel := context.WithTimeout(ctx, replayQueryDeadline)
	q, err := client.Query(qctx, embedder.Clip(prompt, contextMaxPromptBytes))
	cancel()
	if err != nil {
		// The server would answer with 4.0.2's no-embedder picks: listed,
		// with no scores.
		out.Fallback = fallbackError
		t, err := todaysPicks(m, prompt, session)
		if err != nil {
			return out, err
		}
		for _, r := range t.picks {
			out.Picks = append(out.Picks, MeaningOutcome{RecordID: r.RecordID, EitherOr: t.eitherOr[r.ID]})
		}
		return out, nil
	}
	c, err := meaningChoose(m, prompt, session, matrix, q)
	if err != nil {
		return out, err
	}
	out.Ranked, out.Long = len(c.rank.ranked), c.decision.Long
	for _, r := range c.picks {
		s, ok := c.rank.byRecord[r.RecordID]
		out.Picks = append(out.Picks, MeaningOutcome{RecordID: r.RecordID, Score: s.score, Place: s.place, HasVector: ok, EitherOr: c.eitherOr[r.ID]})
	}
	out.Kept = append(out.Kept, c.decision.Kept...)
	out.Added = append(out.Added, c.decision.Added...)
	return out, nil
}

// replayMatrix is the signet's matrix for the replay: each embedded piece's
// stored vector of version when its text hash matches, and otherwise a new
// one made as the worker makes it. A piece the model refuses stays out and,
// for a record, is counted.
func replayMatrix(ctx context.Context, client *embedder.Client, version string, db *sql.DB) (*embedder.Matrix, int, error) {
	model := client.Model()
	rows, err := db.QueryContext(ctx, `SELECT i.item_id, i.class, COALESCE(i.owner_id, ''), i.summary, i.body, i.label, COALESCE(i.scope, ''), e.content_sha256, e.vector
		FROM search_items i LEFT JOIN embeddings e ON e.item_id = i.item_id AND e.model_version = ?
		WHERE i.class IN (`+searchindex.EmbeddedSQL+`) ORDER BY i.item_id`, version)
	if err != nil {
		return nil, 0, err
	}
	type piece struct{ id, owner, text, modelText, scope string }
	matrix := embedder.NewMatrix(model.Dimensions)
	var missing []piece
	for rows.Next() {
		var id, class, owner, summary, body, scope string
		var label, sha sql.NullString
		var raw []byte
		if err := rows.Scan(&id, &class, &owner, &summary, &body, &label, &scope, &sha, &raw); err != nil {
			rows.Close()
			return nil, 0, err
		}
		text := searchindex.EmbedText(summary, body, label)
		if sha.Valid && sha.String == searchindex.ContentSHA256(text) {
			if v, err := decodeVector(raw, model.Dimensions); err == nil {
				matrix.Set(id, sha.String, scope, v)
				continue
			}
		}
		p := piece{id: id, text: text, modelText: text, scope: scope}
		if class == searchindex.ClassRecord {
			p.owner, p.modelText = owner, summary+"\n"+body
		}
		missing = append(missing, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	refused := map[string]bool{}
	for _, p := range missing {
		v, err := embedItem(ctx, client, p.modelText)
		var status *embedder.HTTPError
		switch {
		case err == nil:
			matrix.Set(p.id, searchindex.ContentSHA256(p.text), p.scope, v)
		case embedder.TooLong(err) || errors.As(err, &status) && status.Status >= 400 && status.Status < 500:
			if p.owner != "" {
				refused[p.owner] = true
			}
		default:
			return nil, 0, fmt.Errorf("embedding the signet: %w", err)
		}
	}
	return matrix, len(refused), nil
}

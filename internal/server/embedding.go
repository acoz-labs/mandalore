package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/retrieval"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// Embedding (docs/design/3.0/02-retrieval.md, indexing yields to lookups):
// one background worker drains each signet's embed_queue through the
// embedder, two items per request, and before each request waits while a
// per-prompt lookup is in flight. A new or changed item is searchable by
// keyword at once; until its vector arrives it can't be found by meaning.

// embedIdle is how long the worker sleeps when no signet has work or the
// embedder is down.
const embedIdle = 2 * time.Second

// embedderDownWarn is how long the embedder may be down before health
// warns (10-upkeep.md, thresholds); flappingDowns downs within that time
// warn too, so an embedder that keeps restarting can't stay "ok".
const (
	embedderDownWarn = 5 * time.Minute
	flappingDowns    = 3
)

func encodeVector(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

// decodeVector reads a stored vector of dims values; a stored vector of
// another length (another model's) is an error.
func decodeVector(b []byte, dims int) ([]float32, error) {
	if len(b) != 4*dims {
		return nil, errors.New("stored vector has the wrong length")
	}
	v := make([]float32, dims)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, nil
}

// embedLoop is the worker. It runs until ctx ends.
func (s *Server) embedLoop(ctx context.Context) {
	idle := s.timing.embedIdle
	if idle == 0 {
		idle = embedIdle
	}
	failed := map[string]bool{}
	for ctx.Err() == nil {
		worked := false
		for _, g := range s.signets {
			n, err := s.embedSome(ctx, g)
			if err != nil && !failed[g.config.Slug] {
				// Logged once per run of failures; the queue keeps the work.
				s.log.Printf("embedding %s: %v", g.config.Slug, err)
			}
			failed[g.config.Slug] = err != nil
			worked = worked || n > 0
		}
		if !worked {
			select {
			case <-ctx.Done():
			case <-time.After(idle):
			}
		}
	}
}

type queued struct {
	itemID, version string
	enqueuedAt      int64
	// text is the piece's embedding text (searchindex.EmbedText), whose
	// hash sha the stored vector carries; modelText is what the model is
	// given for it before the model's prefix and cuts: text, except that
	// embeddinggemma reads a record as its summary, a newline and its body
	// (#478 rule 5).
	text, modelText, sha string
	scope                string
	// owner is the record a record piece belongs to, "" for other pieces.
	owner  string
	exists bool
}

// parkedItem is what s.unembeddable holds for an item the embedder refused:
// the record it belongs to, "" for a piece that isn't a record's, so health
// can count refused records (#478).
type parkedItem struct{ record string }

// embedSome embeds up to one batch of g's queue and returns how many queue
// rows it settled.
func (s *Server) embedSome(ctx context.Context, g *signet) (int, error) {
	// With the embedder down the worker still settles removals (rows whose
	// piece is gone), so the matrix never keeps a withdrawn piece for long.
	client := s.embed.Client()
	version := s.embed.Version()
	if version == "" {
		return 0, nil
	}
	store, err := g.memory.Store()
	if err != nil {
		return 0, err
	}
	db := store.DB()
	gemma := s.embed.Settings().Name == embedder.EmbeddingGemma.Name
	rows, err := db.Reader().QueryContext(ctx, `SELECT q.item_id, q.model_version, q.enqueued_at, i.summary, i.body, i.label, COALESCE(i.scope, ''), i.item_id IS NOT NULL,
		COALESCE(i.class, ''), COALESCE(i.owner_id, '')
		FROM embed_queue q LEFT JOIN search_items i ON i.item_id = q.item_id
		WHERE q.model_version IN (?, ?) ORDER BY q.priority, q.enqueued_at, q.item_id LIMIT ?`, searchindex.AnyModel, version, embedder.BatchSize)
	if err != nil {
		return 0, err
	}
	var batch []queued
	for rows.Next() {
		var q queued
		var summary, body sql.NullString
		var label sql.NullString
		var class, owner string
		if err := rows.Scan(&q.itemID, &q.version, &q.enqueuedAt, &summary, &body, &label, &q.scope, &q.exists, &class, &owner); err != nil {
			rows.Close()
			return 0, err
		}
		if q.exists {
			q.text = searchindex.EmbedText(summary.String, body.String, label)
			q.sha = searchindex.ContentSHA256(q.text)
			q.modelText = q.text
			if class == searchindex.ClassRecord {
				q.owner = owner
				if gemma {
					q.modelText = summary.String + "\n" + body.String
				}
			}
		}
		batch = append(batch, q)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if client == nil {
		batch = slices.DeleteFunc(batch, func(q queued) bool { return q.exists })
	}
	if len(batch) == 0 {
		return 0, nil
	}
	// A vector already stored for identical text is reused, not recomputed
	// or rewritten.
	vectors := make([][]float32, len(batch))
	reused := make([]bool, len(batch))
	var need []int
	for i, q := range batch {
		if !q.exists {
			continue
		}
		var sha string
		var raw []byte
		err := db.Reader().QueryRowContext(ctx, "SELECT content_sha256, vector FROM embeddings WHERE item_id = ? AND model_version = ?", q.itemID, version).Scan(&sha, &raw)
		if err == nil && sha == q.sha {
			if v, err := decodeVector(raw, s.embed.Settings().Dimensions); err == nil {
				vectors[i], reused[i] = v, true
				continue
			}
		}
		need = append(need, i)
	}
	parked, held, err := s.embedBatch(ctx, client, batch, need, vectors)
	if err != nil {
		return 0, err
	}
	// The batch was read, and embedded, outside the lock: a write may have
	// withdrawn or changed a piece since. Inside the write transaction a
	// vector is stored only for a piece that is still indexed with the text
	// it was made from; a piece that is gone loses every stored vector.
	current := make([]bool, len(batch))
	g.mu.Lock()
	err = db.Transact(ctx, func(tx *signetdb.Tx) error {
		for i, q := range batch {
			if held[i] {
				continue // tried again on a later pass
			}
			if !q.exists {
				if _, err := tx.ExecContext(ctx, "DELETE FROM embeddings WHERE item_id = ?", q.itemID); err != nil {
					return err
				}
			} else {
				var summary, body string
				var label sql.NullString
				err := tx.QueryRowContext(ctx, "SELECT summary, body, label FROM search_items WHERE item_id = ?", q.itemID).Scan(&summary, &body, &label)
				switch {
				case errors.Is(err, sql.ErrNoRows):
				case err != nil:
					return err
				default:
					current[i] = searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label)) == q.sha
				}
			}
			if current[i] && !reused[i] && !parked[i] {
				if _, err := tx.ExecContext(ctx, `INSERT INTO embeddings (item_id, model_version, content_sha256, vector) VALUES (?, ?, ?, ?)
					ON CONFLICT (item_id, model_version) DO UPDATE SET content_sha256 = excluded.content_sha256, vector = excluded.vector`,
					q.itemID, version, q.sha, encodeVector(vectors[i])); err != nil {
					return err
				}
			}
			// A row queued again since it was read (its text changed) stays.
			if _, err := tx.ExecContext(ctx, "DELETE FROM embed_queue WHERE item_id = ? AND model_version = ? AND enqueued_at = ?", q.itemID, q.version, q.enqueuedAt); err != nil {
				return err
			}
		}
		return nil
	})
	g.mu.Unlock()
	if err != nil {
		return 0, err
	}
	settled := 0
	for i, q := range batch {
		if held[i] {
			continue
		}
		settled++
		key := g.config.Slug + "\x00" + q.itemID
		if q.exists == current[i] && g.gate != nil {
			g.gate.settled(q.itemID) // embedded, refused or gone
		}
		switch {
		case !q.exists:
			// The piece is gone (withdrawn, superseded, moved to fewer heads).
			g.matrix.Remove(q.itemID)
			s.unembeddable.Delete(key)
		case !current[i]:
			// Gone or changed since it was read; its own queue row (queued
			// by that write) settles it.
			g.matrix.Remove(q.itemID)
		case parked[i]:
			g.matrix.Remove(q.itemID)
			s.unembeddable.Store(key, parkedItem{record: q.owner})
		default:
			g.matrix.Set(q.itemID, q.sha, q.scope, vectors[i])
			s.unembeddable.Delete(key)
		}
	}
	return settled, nil
}

// embedBatch fills vectors for the batch's indexes in need. When a request
// fails, each item is tried alone; an item that fails alone while the
// embedder still answers its health check is parked (it stays keyword-only
// and is counted in health), so one bad item can't stall the queue. Any
// other failure is returned and the batch stays queued.
//
// A model with cuts (embeddinggemma, #478) is given each item cut to its
// first cut, and an item alone is sent again at the next cut only when the
// model refuses it as too long; refused at the last cut, or with any other
// 4xx, it is parked. After a timeout, a lost connection or another 5xx while
// health answers, the item is held: it stays queued for a later pass while
// the rest of the batch is stored, and a passing failure never cuts a record
// shorter than it needs. The same item failing so itemFailLimit times in a
// row is parked, so it can't stall the queue. Qwen3 parks an item after one
// failure alone, as before.
func (s *Server) embedBatch(ctx context.Context, client *embedder.Client, batch []queued, need []int, vectors [][]float32) (parked, held map[int]bool, err error) {
	parked, held = map[int]bool{}, map[int]bool{}
	if len(need) == 0 {
		return parked, held, nil
	}
	model := client.Model()
	texts := make([]string, len(need))
	for j, i := range need {
		texts[j], _ = model.ItemText(batch[i].modelText, 0)
	}
	if err := s.yieldToLookups(ctx); err != nil {
		return nil, nil, err
	}
	got, err := client.Embed(ctx, texts)
	if err == nil {
		for j, i := range need {
			vectors[i] = got[j]
			s.itemFailures.Delete(batch[i].itemID)
		}
		return parked, held, nil
	}
	for _, i := range need {
		if err := s.yieldToLookups(ctx); err != nil {
			return nil, nil, err
		}
		v, err := embedItem(ctx, client, batch[i].modelText)
		if err == nil {
			vectors[i] = v
			s.itemFailures.Delete(batch[i].itemID)
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		herr := client.Health(hctx)
		cancel()
		if herr != nil {
			return nil, nil, err
		}
		var status *embedder.HTTPError
		refused := embedder.TooLong(err) || errors.As(err, &status) && status.Status >= 400 && status.Status < 500
		if len(model.Cuts) > 0 && !refused {
			n, _ := s.itemFailures.LoadOrStore(batch[i].itemID, new(atomic.Int32))
			if n.(*atomic.Int32).Add(1) < itemFailLimit {
				held[i] = true
				continue
			}
		}
		s.itemFailures.Delete(batch[i].itemID)
		parked[i] = true
	}
	return parked, held, nil
}

// itemFailLimit is how many times in a row an item may fail alone with a
// timeout, a lost connection or a 5xx, while health answers, before it is
// parked (#478).
const itemFailLimit = 3

// embedItem embeds one item's text at the model's first cut, and at each
// next cut while the model refuses it as too long.
func embedItem(ctx context.Context, client *embedder.Client, text string) ([]float32, error) {
	model := client.Model()
	var err error
	for step := 0; ; step++ {
		t, ok := model.ItemText(text, step)
		if !ok {
			return nil, err
		}
		var v [][]float32
		if v, err = client.Embed(ctx, []string{t}); err == nil {
			return v[0], nil
		}
		if !embedder.TooLong(err) {
			return nil, err
		}
	}
}

// yieldToLookups waits while any per-prompt lookup is in flight, so
// embedding never delays a prompt (02-retrieval.md).
func (s *Server) yieldToLookups(ctx context.Context) error {
	if s.yielding != nil {
		s.yielding()
	}
	for s.lookups.Load() > 0 {
		if s.yielded != nil {
			s.yielded()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}

// loadVectors fills g's matrix with the current version's vectors whose
// text still matches, and queues every item without one for re-indexing
// (priority 1), which covers a changed model version and items indexed
// while no embedder ran. Vectors of other versions stay stored until the
// index upkeep finds the current version covers every item.
//
// It loads into matrix, g's own or a fresh one the caller swaps in, and
// returns the record pieces it queued: at start, the meaning gate's first
// fill (#478).
func (s *Server) loadVectors(ctx context.Context, g *signet, matrix *embedder.Matrix) ([]string, error) {
	version := s.embed.Version()
	if version == "" {
		return nil, nil
	}
	store, err := g.memory.Store()
	if err != nil {
		return nil, err
	}
	db := store.DB()
	rows, err := db.Reader().QueryContext(ctx, `SELECT i.item_id, i.class, i.summary, i.body, i.label, COALESCE(i.scope, ''), e.content_sha256, e.vector
		FROM search_items i LEFT JOIN embeddings e ON e.item_id = i.item_id AND e.model_version = ?
		WHERE i.class IN (`+searchindex.EmbeddedSQL+`)`, version)
	if err != nil {
		return nil, err
	}
	var missing, records []string
	for rows.Next() {
		var id, class, summary, body, scope string
		var label, sha sql.NullString
		var raw []byte
		if err := rows.Scan(&id, &class, &summary, &body, &label, &scope, &sha, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if sha.Valid && sha.String == searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label)) {
			if v, err := decodeVector(raw, s.embed.Settings().Dimensions); err == nil {
				matrix.Set(id, sha.String, scope, v)
				continue
			}
		}
		missing = append(missing, id)
		if class == searchindex.ClassRecord {
			records = append(records, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now().UnixNano()
	return records, db.Transact(ctx, func(tx *signetdb.Tx) error {
		// Rows queued for a model version no longer configured would never
		// be taken; drop them.
		if _, err := tx.ExecContext(ctx, "DELETE FROM embed_queue WHERE model_version NOT IN (?, ?)", searchindex.AnyModel, version); err != nil {
			return err
		}
		for _, id := range missing {
			// An item already waiting (a fresh save's row) isn't queued twice.
			if _, err := tx.ExecContext(ctx, `INSERT INTO embed_queue (item_id, model_version, priority, enqueued_at)
				SELECT ?, ?, 1, ? WHERE NOT EXISTS (SELECT 1 FROM embed_queue WHERE item_id = ? AND model_version IN (?, ?))`,
				id, version, now, id, searchindex.AnyModel, version); err != nil {
				return err
			}
		}
		return nil
	})
}

// embedderHealth is the embedder check's result: a configured embedder
// down for embedderDownWarn warns; none configured is fine, keyword-only.
// Messages carry no signet content and no local path.
func embedderHealth(st embedder.Status, now time.Time, backlog, unembeddable int) *upkeep.Result {
	switch {
	case !st.Configured:
		return &upkeep.Result{State: serverdb.HealthOK, Message: "not configured; keyword-only"}
	case st.Up && st.RecentDowns >= flappingDowns:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("up, but went down %d times in the last %s; search is keyword-only while it restarts", st.RecentDowns, embedderDownWarn)}
	case st.Up && unembeddable > 0:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("up; %d items couldn't be embedded and are found by keyword only; %d waiting", unembeddable, backlog)}
	case st.Up:
		return &upkeep.Result{State: serverdb.HealthOK, Message: fmt.Sprintf("up; %d items waiting for vectors", backlog)}
	case st.Refused:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "not started: " + st.Message + "; search is keyword-only"}
	case now.Sub(st.Since) >= embedderDownWarn:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("down since %s (%s); search is keyword-only", st.Since.UTC().Format(time.RFC3339), st.Message)}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: "starting or restarting; search is keyword-only meanwhile"}
}

// refusedRecords is how many of slug's records have a piece the embedder
// refused alone: records, not items, and no journal entry (#478).
func (s *Server) refusedRecords(slug string) int {
	records := map[string]bool{}
	s.unembeddable.Range(func(k, v any) bool {
		if p, ok := v.(parkedItem); ok && p.record != "" && strings.HasPrefix(k.(string), slug+"\x00") {
			records[p.record] = true
		}
		return true
	})
	return len(records)
}

// unembeddableCount is how many items the embedder refused alone.
func (s *Server) unembeddableCount() int {
	n := 0
	s.unembeddable.Range(func(any, any) bool { n++; return true })
	return n
}

// embedBacklog counts queued items across signets.
func (s *Server) embedBacklog(ctx context.Context) int {
	total := 0
	for _, g := range s.signets {
		store, err := g.memory.Store()
		if err != nil {
			continue
		}
		var n int
		if store.DB().Reader().QueryRowContext(ctx, "SELECT count(*) FROM embed_queue").Scan(&n) == nil {
			total += n
		}
	}
	return total
}

// indexUpkeep is the nightly index task for one signet: check the index
// against history and FTS5's own check, rebuilding it if either differs
// (it is derived, so a rebuild loses nothing); optimize FTS5; prune vectors
// of removed items, and of other model versions once the current one
// covers every item; reload the matrix.
func (s *Server) indexUpkeep(ctx context.Context, g *signet) *upkeep.Result {
	store, err := g.memory.Store()
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the search index couldn't be checked"}
	}
	db := store.DB()
	tx, err := db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the search index couldn't be checked"}
	}
	diffs, err := searchindex.Check(ctx, tx)
	tx.Rollback()
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the search index couldn't be checked"}
	}
	version := s.embed.Version()
	rebuilt := false
	g.mu.Lock()
	err = db.Transact(ctx, func(tx *signetdb.Tx) error {
		if len(diffs) > 0 || searchindex.CheckFTS(ctx, tx) != nil {
			rebuilt = true
			if err := searchindex.Rebuild(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO search_fts (search_fts) VALUES ('optimize')"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM embeddings WHERE item_id NOT IN (SELECT item_id FROM search_items)"); err != nil {
			return err
		}
		if version != "" {
			var uncovered int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM search_items i WHERE i.class IN (`+searchindex.EmbeddedSQL+`) AND NOT EXISTS
				(SELECT 1 FROM embeddings e WHERE e.item_id = i.item_id AND e.model_version = ?)`, version).Scan(&uncovered); err != nil {
				return err
			}
			if uncovered == 0 {
				if _, err := tx.ExecContext(ctx, "DELETE FROM embeddings WHERE model_version <> ?", version); err != nil {
					return err
				}
			}
		}
		return nil
	})
	g.mu.Unlock()
	if err != nil {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the search index upkeep failed; it retries within the hour"}
	}
	// A fresh matrix, swapped in whole: a prompt never scores against a
	// half-loaded one (#478). The worker's changes meanwhile are kept.
	g.matrix.BeginReload()
	fresh := embedder.NewMatrix(g.matrix.Dimensions())
	if _, err := s.loadVectors(ctx, g, fresh); err != nil {
		g.matrix.EndReload()
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the search index was checked, but vectors couldn't be reloaded"}
	}
	if hook := s.reloading.Load(); hook != nil {
		(*hook)()
	}
	g.matrix.Replace(fresh)
	if rebuilt {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: fmt.Sprintf("the search index differed from history (%d pieces) and was rebuilt", len(diffs))}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: "search index checks clean and is optimized"}
}

// vectorDeadline bounds a query's embedding: past it the lookup goes on
// keyword-only, so meaning search never costs a prompt more than this. A
// variable so tests can lengthen it.
var vectorDeadline = 150 * time.Millisecond

// vectorRanks ranks record IDs by meaning for query in this signet (see
// rankByMeaning). It returns nil when there is no embedder or it is down:
// ranking is then keyword search alone (02-retrieval.md, when the embedder
// is down).
func (g *signet) vectorRanks(ctx context.Context, query string, allow func(scope string) bool) []string {
	return g.vectorScores(ctx, query, allow).ids
}

// vectorScores is vectorRanks with each record's cosine similarity.
func (g *signet) vectorScores(ctx context.Context, query string, allow func(scope string) bool) meaning {
	if g.embed == nil || g.matrix == nil {
		return meaning{}
	}
	client := g.embed.Client()
	if client == nil {
		return meaning{}
	}
	store, err := g.memory.Store()
	if err != nil {
		return meaning{}
	}
	m, _ := rankByMeaningScored(ctx, client, g.matrix, store.DB().Reader(), query, allow, vectorDeadline)
	return m
}

// rankByMeaning embeds query (within deadline) and returns the records of
// the matrix's best pieces whose text still matches their vector, whose
// class is a record and whose scope allow accepts, best first, each record
// once, at most retrieval.ListLimit. A failed embedding, a missed deadline
// included, returns nil and the error: the caller ranks by keyword alone.
func rankByMeaning(ctx context.Context, client *embedder.Client, matrix *embedder.Matrix, db *sql.DB, query string, allow func(scope string) bool, deadline time.Duration) ([]string, error) {
	m, err := rankByMeaningScored(ctx, client, matrix, db, query, allow, deadline)
	return m.ids, err
}

// rankByMeaningScored is rankByMeaning with each record's cosine
// similarity: its best piece's, the first one ranked.
func rankByMeaningScored(ctx context.Context, client *embedder.Client, matrix *embedder.Matrix, db *sql.DB, query string, allow func(scope string) bool, deadline time.Duration) (meaning, error) {
	if matrix.Len() == 0 {
		return meaning{}, nil
	}
	qctx, cancel := context.WithTimeout(ctx, deadline)
	q, err := client.Query(qctx, query)
	cancel()
	if err != nil {
		return meaning{}, err
	}
	// Scope first, then rank: a small bounty in a large signet still gets
	// its own nearest pieces (#304 review). More hits than a list needs,
	// since staleness filters some.
	hits := matrix.Search(q, 4*retrieval.ListLimit, allow)
	var out meaning
	seen := map[string]bool{}
	for _, h := range hits {
		var owner, class string
		var scope, label sql.NullString
		var summary, body string
		if err := db.QueryRowContext(ctx, "SELECT owner_id, class, scope, summary, body, label FROM search_items WHERE item_id = ?", h.ItemID).
			Scan(&owner, &class, &scope, &summary, &body, &label); err != nil {
			continue // removed since the vector was made
		}
		if class != searchindex.ClassRecord || seen[owner] || !scope.Valid || !allow(scope.String) {
			continue
		}
		if searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label)) != h.ContentSHA256 {
			continue // changed since; its new vector is queued
		}
		seen[owner] = true
		out.ids = append(out.ids, owner)
		out.cosines = append(out.cosines, float64(h.Score))
		if len(out.ids) == retrieval.ListLimit {
			break
		}
	}
	return out, nil
}

// embedAll fills matrix with a vector for every piece in db, as the worker
// would, in one pass: the evaluation's hybrid run uses it on a fresh signet.
func embedAll(ctx context.Context, client *embedder.Client, matrix *embedder.Matrix, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT item_id, summary, body, label, COALESCE(scope, '') FROM search_items WHERE class IN ("+searchindex.EmbeddedSQL+") ORDER BY item_id")
	if err != nil {
		return err
	}
	type piece struct{ id, text, scope string }
	var pieces []piece
	for rows.Next() {
		var id, summary, body, scope string
		var label sql.NullString
		if err := rows.Scan(&id, &summary, &body, &label, &scope); err != nil {
			rows.Close()
			return err
		}
		pieces = append(pieces, piece{id, searchindex.EmbedText(summary, body, label), scope})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for i := 0; i < len(pieces); i += embedder.BatchSize {
		batch := pieces[i:min(i+embedder.BatchSize, len(pieces))]
		texts := make([]string, len(batch))
		for j, p := range batch {
			texts[j] = p.text
		}
		vs, err := client.Embed(ctx, texts)
		if err != nil {
			return err
		}
		for j, p := range batch {
			matrix.Set(p.id, searchindex.ContentSHA256(p.text), p.scope, vs[j])
		}
	}
	return nil
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// Push ingest (docs/design/3.0/08-adopting-foundlings.md, Push and pull):
// POST /ingest/<source-id> with the source's ingest token. The route is
// separate from MCP and OAuth in both directions: it reads only
// ingest_tokens, never OAuth tokens or loopback trust, and the MCP
// verifier never reads ingest_tokens.
//
// Order: the token (looked up whatever else is happening, so a valid one
// always passes), then the source's rate (authenticated requests only),
// then its run lock (refused at once if held), then one of the server's
// push slots (likewise), and only then the body, under a size limit and a
// read deadline.

const (
	ingestPrefix = "/ingest/"
	// maxIngestBody bounds one request's body: 1,000 items of the default
	// text limit would be 256 MiB, so a request carries at most 16 MiB.
	maxIngestBody = 16 << 20
	// maxConcurrentPushes bounds push bodies read or applied at once,
	// server-wide: a 16 MiB push takes about 80 MiB of heap, so pushes
	// hold at most about 320 MiB together.
	maxConcurrentPushes = 4
	// ingestFailuresPerMinute bounds refused requests server-wide; past
	// it, a refusal is a bare 429 with no body, and its log is sampled.
	ingestFailuresPerMinute = 600
)

// ingestReadDeadline bounds reading one body; a test lowers it.
var ingestReadDeadline = 60 * time.Second

// ingestGate holds push ingest's counters, in server memory: a restart
// resets them.
type ingestGate struct {
	mu        sync.Mutex
	seconds   [60]int   // refusals in each of the last 60 seconds
	stamps    [60]int64 // the Unix second each slot counts
	loggedAt  time.Time
	perSource map[string][]time.Time // slug, NUL, source → accepted requests in the last minute
}

// failed counts a refused request and says whether the server-wide bound
// (refusals in the last 60 seconds, a sliding window) still allows a full
// answer, and whether to log this one.
func (g *ingestGate) failed(now time.Time) (answer, log bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sec := now.Unix()
	slot := int(sec % 60)
	if g.stamps[slot] != sec {
		g.stamps[slot], g.seconds[slot] = sec, 0
	}
	g.seconds[slot]++
	total := 0
	for i := range g.seconds {
		if sec-g.stamps[i] < 60 {
			total += g.seconds[i]
		}
	}
	if now.Sub(g.loggedAt) >= time.Second {
		g.loggedAt, log = now, true
	}
	return total <= ingestFailuresPerMinute, log
}

// allow counts an authenticated request against its source's budget.
func (g *ingestGate) allow(key string, limit int, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.perSource == nil {
		g.perSource = map[string][]time.Time{}
	}
	kept := g.perSource[key][:0]
	for _, at := range g.perSource[key] {
		if now.Sub(at) < time.Minute {
			kept = append(kept, at)
		}
	}
	if len(kept) >= limit {
		g.perSource[key] = kept
		return false
	}
	g.perSource[key] = append(kept, now)
	return true
}

// ingestRequest is a request's body: a batch (upserts and deletes), or
// one step of a full replace (begin, stage items, commit, abort).
type ingestRequest struct {
	Upserts     []adoption.Item `json:"upserts,omitempty"`
	Deletes     []string        `json:"deletes,omitempty"`
	FullReplace string          `json:"full_replace,omitempty"`
	RunID       string          `json:"run_id,omitempty"`
	Items       []adoption.Item `json:"items,omitempty"`
}

func ingestReply(w http.ResponseWriter, status int, v api.Envelope) {
	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
		w.Header().Set("Connection", "close")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func ingestFailure(w http.ResponseWriter, status int, code, message string) {
	out := api.Failure(code, message, false)
	if code == "source.busy" || code == "limit.exceeded" && status == http.StatusTooManyRequests {
		out.Error.Retryable = true
	}
	ingestReply(w, status, out)
}

// serveIngest answers POST /ingest/<source-id>.
func (s *Server) serveIngest(w http.ResponseWriter, r *http.Request) {
	if !s.hosts[strings.ToLower(r.Host)] {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// A push client isn't a browser; no page may post here.
	if len(r.Header.Values("Origin")) > 0 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	now := time.Now()
	sourceID := strings.TrimPrefix(r.URL.Path, ingestPrefix)
	slug, g, ok := s.ingestAuth(r, sourceID)
	if !ok {
		answer, log := s.ingest.failed(now)
		if log {
			s.log.Printf("ingest: refused a request for %q (unknown, mismatched or missing token)", logText(sourceID))
		}
		if !answer {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		ingestFailure(w, http.StatusUnauthorized, "unauthorized", "A valid ingest token for this source is required.")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		ingestFailure(w, http.StatusMethodNotAllowed, "input.invalid", "Only POST.")
		return
	}
	src, err := g.adoption.Store().AdoptionSourceByID(sourceID)
	if err != nil || src.State != "active" || src.Adapter != "push" {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.Printf("ingest %s/%s: reading the source: %v", slug, sourceID, err)
		}
		ingestFailure(w, http.StatusConflict, "source.unavailable", "This source doesn't accept pushes now.")
		return
	}
	limits := g.adoption.Limits()
	if !s.ingest.allow(slug+"\x00"+sourceID, limits.PushPerMinute, now) {
		ingestFailure(w, http.StatusTooManyRequests, "limit.exceeded", "Too many batches for this source this minute.")
		return
	}
	unlock, ok := g.adoption.TryLock(sourceID)
	if !ok {
		ingestFailure(w, http.StatusConflict, "source.busy", "This source has a run in progress; retry shortly.")
		return
	}
	defer unlock()
	// A server-wide slot, held until the request ends, before any body
	// byte is read; none free is source.busy, the body unread.
	var releaseSlot sync.Once
	release := func() { releaseSlot.Do(func() { <-s.pushSlots }) }
	select {
	case s.pushSlots <- struct{}{}:
		defer release()
	default:
		ingestFailure(w, http.StatusConflict, "source.busy", "The server is taking as many pushes as it can at once; retry shortly.")
		return
	}
	raw, ok := s.readIngestBody(w, r)
	if !ok {
		return
	}
	var in ingestRequest
	if err := strictjson.Decode(raw, &in, maxIngestBody); err != nil {
		ingestFailure(w, http.StatusBadRequest, "input.invalid", "The body must be one JSON object with only the documented fields.")
		return
	}
	// A slot bounds the heap a body holds. A begin, commit or abort carries
	// no items, so it gives its slot back once decoded: a large commit's
	// minutes of slices don't keep other sources' pushes out (#360 review).
	if len(in.Upserts) == 0 && len(in.Deletes) == 0 && len(in.Items) == 0 {
		raw = nil
		release()
	}
	// The apply, a commit's slices above all, runs on the server's
	// lifetime: a client that goes away mid-commit doesn't stop it part
	// way. It stops between slices only when the server stops (and resumes
	// from staging at the next start).
	life := s.life
	if life == nil {
		life = context.Background()
	}
	result, err := s.applyIngest(life, g, sourceID, in)
	if err != nil {
		s.ingestError(w, slug, sourceID, err)
		return
	}
	ingestReply(w, http.StatusOK, api.Success(result))
}

// ingestAuth looks the bearer token up in ingest_tokens alone and returns
// the signet it may push to, when it names this source of a served signet.
func (s *Server) ingestAuth(r *http.Request, sourceID string) (string, *signet, bool) {
	if !foundlings.ValidID(sourceID) {
		return "", nil, false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, IngestTokenPrefix) || len(token) > 256 {
		return "", nil, false
	}
	slug, source, err := s.state.IngestToken(r.Context(), hashSecret(token))
	if err != nil {
		if !errors.Is(err, serverdb.ErrNoIngestToken) {
			s.log.Printf("ingest: token lookup: %v", err)
		}
		return "", nil, false
	}
	if source != sourceID {
		return "", nil, false
	}
	if g := s.signetBySlug(slug); g != nil {
		return slug, g, true
	}
	return "", nil, false
}

// readIngestBody reads the body under its size limit and read deadline.
func (s *Server) readIngestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(ingestReadDeadline)); err != nil {
		ingestFailure(w, http.StatusInternalServerError, "internal", "This request's read can't be bounded.")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxIngestBody+1))
	switch {
	case err != nil:
		// The deadline stays: net/http drains what's left of the body
		// after the reply, and the deadline ends that drain, so a sender
		// still trickling is cut off and its connection closed.
		ingestFailure(w, http.StatusRequestTimeout, "input.invalid", "The body didn't arrive in time.")
		return nil, false
	case len(raw) > maxIngestBody:
		ingestFailure(w, http.StatusRequestEntityTooLarge, "limit.exceeded", "The body is over 16 MiB.")
		return nil, false
	}
	// The whole body is in: the apply that follows isn't bound by it.
	_ = rc.SetReadDeadline(time.Time{})
	return raw, true
}

// ingestResult is a successful request's receipt.
type ingestResult struct {
	RunID  string                 `json:"run_id,omitempty"`
	Counts *memory.AdoptionCounts `json:"counts,omitempty"`
}

// applyIngest runs one request: a batch, or one step of a full replace.
// A commit left part way by an earlier request is finished first.
func (s *Server) applyIngest(ctx context.Context, g *signet, sourceID string, in ingestRequest) (ingestResult, error) {
	var out ingestResult
	run := g.adoption
	if id, pending, err := run.Pending(ctx, sourceID); err != nil {
		return out, err
	} else if pending {
		c, err := run.Finish(ctx, id)
		if err != nil {
			return out, err
		}
		if in.FullReplace == "commit" && in.RunID == id {
			// A retried commit of the run just finished: its answer.
			out.RunID, out.Counts = id, &c
			return out, nil
		}
	}
	batch := len(in.Upserts) > 0 || len(in.Deletes) > 0
	switch {
	case in.FullReplace == "" && batch && in.RunID == "" && len(in.Items) == 0:
		if len(in.Upserts)+len(in.Deletes) > adoption.MaxBatchOps {
			return out, &adoption.LimitError{Limit: "operations per batch"}
		}
		c, err := run.Batch(ctx, sourceID, in.Upserts, in.Deletes)
		out.Counts = &c
		return out, err
	case batch:
		return out, &adoption.InvalidError{Field: "upserts", Reason: "a batch can't be part of a full replace"}
	case in.FullReplace == "begin" && in.RunID == "" && len(in.Items) == 0:
		r, err := run.Begin(ctx, sourceID, true)
		out.RunID = r.RunID
		return out, err
	case in.FullReplace == "stage" && len(in.Items) > 0:
		if len(in.Items) > adoption.MaxBatchOps {
			return out, &adoption.LimitError{Limit: "items per request"}
		}
		if err := ownRun(ctx, run, in.RunID, sourceID); err != nil {
			return out, err
		}
		out.RunID = in.RunID
		return out, run.Stage(ctx, in.RunID, in.Items, 0)
	case (in.FullReplace == "commit" || in.FullReplace == "abort") && len(in.Items) == 0:
		if err := ownRun(ctx, run, in.RunID, sourceID); err != nil {
			// A retried commit of a run already done answers as it did.
			if source, r, rerr := run.Store().AdoptionRunByID(in.RunID); in.FullReplace == "commit" && rerr == nil && source == sourceID &&
				r.State == "done" && r.Kind == "full-replace" {
				out.RunID, out.Counts = in.RunID, r.Counts
				return out, nil
			}
			return out, err
		}
		out.RunID = in.RunID
		if in.FullReplace == "abort" {
			return out, run.Abort(ctx, in.RunID, "aborted", adoption.CodeAborted, nil)
		}
		c, err := run.Commit(ctx, in.RunID)
		out.Counts = &c
		return out, err
	}
	return out, &adoption.InvalidError{Field: "full_replace", Reason: "send upserts and deletes, or full_replace begin, stage (run_id, items), commit or abort (run_id)"}
}

// ownRun refuses a run that isn't this source's (or isn't staging).
func ownRun(ctx context.Context, run *adoption.Runner, runID, sourceID string) error {
	owner, err := run.RunSource(ctx, runID)
	if err != nil || owner != sourceID {
		return adoption.ErrNoRun
	}
	return nil
}

// ingestError answers a failed request with a generic code; the detail
// goes to the log.
func (s *Server) ingestError(w http.ResponseWriter, slug, sourceID string, err error) {
	var inv *adoption.InvalidError
	var lim *adoption.LimitError
	switch {
	case errors.As(err, &inv):
		ingestFailure(w, http.StatusBadRequest, "input.invalid", inv.Error())
	case errors.As(err, &lim):
		ingestFailure(w, http.StatusRequestEntityTooLarge, "limit.exceeded", lim.Error())
	case errors.Is(err, memory.ErrRunActive):
		msg := "This source has a run in progress; retry shortly."
		if g := s.signetBySlug(slug); g != nil {
			if id, ok, _ := g.adoption.Store().RunningAdoptionRun(sourceID); ok {
				msg = "This source's full replace " + id + " is in progress: stage and commit it, abort it, or let it pass its deadline."
			}
		}
		ingestFailure(w, http.StatusConflict, "source.busy", msg)
	case errors.Is(err, adoption.ErrBusy), errors.Is(err, adoption.ErrCommitPending), errors.Is(err, memory.ErrWriterBusy):
		ingestFailure(w, http.StatusConflict, "source.busy", "This source has a run in progress; retry shortly.")
	case errors.Is(err, adoption.ErrNoRun), errors.Is(err, memory.ErrRunEnded), errors.Is(err, adoption.ErrDeadline):
		ingestFailure(w, http.StatusConflict, "run.ended", "That full replace isn't running (never begun, ended, aborted or past its deadline); begin another.")
	case errors.Is(err, memory.ErrSourceInactive):
		ingestFailure(w, http.StatusConflict, "source.unavailable", "This source doesn't accept pushes now.")
	default:
		s.log.Printf("ingest %s/%s: %v", slug, sourceID, err)
		ingestFailure(w, http.StatusInternalServerError, "internal", "The push couldn't be applied.")
	}
}

// logText is untrusted text cut for one log line: at most 128 bytes on a
// character boundary, with control, separator and format characters
// replaced.
func logText(s string) string {
	for len(s) > 128 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) || r == utf8.RuneError {
			return '?'
		}
		return r
	}, s)
}

// signetBySlug is the served signet with this slug, or nil.
func (s *Server) signetBySlug(slug string) *signet {
	for _, g := range s.signets {
		if g.config.Slug == slug {
			return g
		}
	}
	return nil
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/strictjson"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The Creed and what the server observes of each installation
// (docs/design/3.0/06-creed-and-armorer.md).

// CreedURI is the MCP resource holding the Creed.
const CreedURI = "mandalore://creed"

// CreedResult is creed_get's result.
type CreedResult struct {
	CreedVersion int          `json:"creed_version"`
	Revision     int          `json:"revision"`
	Text         string       `json:"text"`
	Duties       []creed.Duty `json:"duties"`
}

func creedResult() CreedResult {
	return CreedResult{CreedVersion: creed.Version, Revision: creed.Revision, Text: creed.Text(), Duties: creed.Duties}
}

// installationKey names a client in observations: its installation, or its
// client ID when it has none (a test or local client).
func installationKey(c Client) string {
	if c.Installation != "" {
		return c.Installation
	}
	if c.ID != "" {
		return c.ID
	}
	return "local"
}

// observations counts calls and errors per installation, signet, UTC day,
// tool and memory_context event, and keeps each installation's reported
// Creed version and last Creed read. Nothing else: no prompts, arguments,
// results, session IDs or addresses. Counts are kept in memory and flushed
// to server.db once a minute and at close: every server.db write is shipped
// by its backup stream, so a write per call would keep it busy.
type observations struct {
	mu      sync.Mutex
	pending map[obsKey]*obsCount
	// flushMu makes a flush and a read of the counts exclude each other,
	// so a reader never sees counts after they leave memory and before
	// their write commits.
	flushMu sync.RWMutex
	fit     map[fitKey]*fitState
	// unhealthy and nudged hold session-start bookkeeping in memory only,
	// per installation and signet: the non-ok checks a session start has
	// reported, and the UTC day of the last Creed pointer.
	unhealthy map[string]bool
	nudged    map[string]string
}

type obsKey struct{ installation, slug, day, tool, event string }

type obsCount struct{ calls, errors int }

type fitKey struct{ installation, slug string }

type fitState struct {
	version *int
	readAt  *int64
	dirty   bool
}

func newObservations() *observations {
	return &observations{pending: map[obsKey]*obsCount{}, fit: map[fitKey]*fitState{}, unhealthy: map[string]bool{}, nudged: map[string]string{}}
}

func (o *observations) record(installation, slug, tool, event string, failed bool, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := obsKey{installation, slug, now.UTC().Format(time.DateOnly), tool, event}
	c := o.pending[k]
	if c == nil {
		c = &obsCount{}
		o.pending[k] = c
	}
	c.calls++
	if failed {
		c.errors++
	}
}

func (o *observations) fitOf(k fitKey) *fitState {
	f := o.fit[k]
	if f == nil {
		f = &fitState{}
		o.fit[k] = f
	}
	return f
}

func (o *observations) reportVersion(installation, slug string, v int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.fitOf(fitKey{installation, slug})
	f.version, f.dirty = &v, true
}

func (o *observations) readCreed(installation, slug string, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.fitOf(fitKey{installation, slug})
	at := now.UnixNano()
	f.readAt, f.dirty = &at, true
}

// flush adds the pending counts to client_observations and writes changed
// fits to installation_fit, in one transaction.
func (o *observations) flush(ctx context.Context, db *serverdb.Store) error {
	o.flushMu.Lock()
	defer o.flushMu.Unlock()
	o.mu.Lock()
	pending := o.pending
	o.pending = map[obsKey]*obsCount{}
	fits := map[fitKey]fitState{}
	for k, f := range o.fit {
		if f.dirty {
			fits[k] = *f
			f.dirty = false
		}
	}
	o.mu.Unlock()
	if len(pending) == 0 && len(fits) == 0 {
		return nil
	}
	err := db.DB.Transact(ctx, func(tx *sql.Tx) error {
		for k, c := range pending {
			if _, err := tx.ExecContext(ctx, `INSERT INTO client_observations (installation_id, signet_slug, day, tool, event, calls, errors) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (installation_id, signet_slug, day, tool, event) DO UPDATE SET calls = calls + excluded.calls, errors = errors + excluded.errors`,
				k.installation, k.slug, k.day, k.tool, k.event, c.calls, c.errors); err != nil {
				return err
			}
		}
		for k, f := range fits {
			if _, err := tx.ExecContext(ctx, `INSERT INTO installation_fit (installation_id, signet_slug, creed_version, creed_read_at) VALUES (?, ?, ?, ?)
				ON CONFLICT (installation_id, signet_slug) DO UPDATE SET creed_version = coalesce(excluded.creed_version, creed_version), creed_read_at = coalesce(excluded.creed_read_at, creed_read_at)`,
				k.installation, k.slug, f.version, f.readAt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// Put the counts back, so a failed flush loses nothing.
		o.mu.Lock()
		for k, c := range pending {
			p := o.pending[k]
			if p == nil {
				p = &obsCount{}
				o.pending[k] = p
			}
			p.calls, p.errors = p.calls+c.calls, p.errors+c.errors
		}
		for k := range fits {
			o.fitOf(k).dirty = true
		}
		o.mu.Unlock()
	}
	return err
}

// observedTools sums an installation's calls and errors on a signet over
// the last days, by tool (memory_context by "memory_context:<event>"),
// flushed and pending.
func (o *observations) observedTools(ctx context.Context, db *serverdb.Store, installation, slug string, since time.Time) (calls, errors map[string]int, err error) {
	o.flushMu.RLock()
	defer o.flushMu.RUnlock()
	calls, errors = map[string]int{}, map[string]int{}
	name := func(tool, event string) string {
		if event != "" {
			return tool + ":" + event
		}
		return tool
	}
	rows, err := db.DB.Reader.QueryContext(ctx, "SELECT tool, event, sum(calls), sum(errors) FROM client_observations WHERE installation_id = ? AND signet_slug = ? AND day >= ? GROUP BY tool, event",
		installation, slug, since.UTC().Format(time.DateOnly))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var tool, event string
		var c, e int
		if err := rows.Scan(&tool, &event, &c, &e); err != nil {
			rows.Close()
			return nil, nil, err
		}
		calls[name(tool, event)] += c
		errors[name(tool, event)] += e
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	day := since.UTC().Format(time.DateOnly)
	for k, c := range o.pending {
		if k.installation == installation && k.slug == slug && k.day >= day {
			calls[name(k.tool, k.event)] += c.calls
			errors[name(k.tool, k.event)] += c.errors
		}
	}
	return calls, errors, nil
}

// fitted is an installation's reported Creed version and last Creed read,
// pending or flushed.
func (o *observations) fitted(ctx context.Context, db *serverdb.Store, installation, slug string) (version *int, readAt *int64) {
	var v sql.NullInt64
	var r sql.NullInt64
	if db.DB.Reader.QueryRowContext(ctx, "SELECT creed_version, creed_read_at FROM installation_fit WHERE installation_id = ? AND signet_slug = ?", installation, slug).Scan(&v, &r) == nil {
		if v.Valid {
			n := int(v.Int64)
			version = &n
		}
		if r.Valid {
			readAt = &r.Int64
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if f := o.fit[fitKey{installation, slug}]; f != nil {
		if f.version != nil {
			version = f.version
		}
		if f.readAt != nil {
			readAt = f.readAt
		}
	}
	return version, readAt
}

// dutyEvidence maps each duty to the observed calls that show it wired.
var dutyEvidence = map[string][]string{
	"session-start": {"memory_context:start", "memory_context:session-start"},
	"prompt":        {"memory_context:prompt"},
	"decision":      {"memory_save", "memory_save:derived"},
	"derive":        {"memory_save:derived"},
	"pre-compact":   {"memory_context:pre-compact"},
	"work-outcome":  {"journal_add"},
	"proposals":     {"proposal_decide"},
	"show":          {"puck_save"},
	"cite":          {"chaincode_capture"},
}

// observeWindow is how far back signet_status looks for a harness's calls.
const observeWindow = 14 * 24 * time.Hour

// SignetStatusResult is signet_status's result.
type SignetStatusResult struct {
	SignetID        string               `json:"signet_id"`
	Overall         string               `json:"overall"`
	Health          []serverdb.HealthRow `json:"health"`
	Backup          string               `json:"backup"`
	Embedder        EmbedderStatus       `json:"embedder"`
	AdoptionSources []AdoptionSource     `json:"adoption_sources"`
	Upkeep          UpkeepBacklog        `json:"upkeep"`
	Installation    InstallationFit      `json:"installation"`
}

// EmbedderStatus is meaning search's state: up, down, refused or off.
type EmbedderStatus struct {
	State        string `json:"state"`
	ModelVersion string `json:"model_version,omitempty"`
	Message      string `json:"message"`
}

// AdoptionSource is one adoption source as signet_status shows it (what
// 2.x's foundling_status and foundling_list showed): its settings, item
// count, last successful sync and last run, whose error is a generic code.
type AdoptionSource struct {
	SourceID    string                     `json:"source_id"`
	Name        string                     `json:"name"`
	Description string                     `json:"description"`
	Adapter     string                     `json:"adapter"`
	Mode        string                     `json:"mode"`
	State       string                     `json:"state"`
	InContext   bool                       `json:"in_context"`
	Pin         string                     `json:"pin,omitempty"`
	Items       int                        `json:"items"`
	LastSync    *int64                     `json:"last_sync_at,omitempty"`
	LastRun     *memory.AdoptionRunSummary `json:"last_run,omitempty"`
	// Credential and MissingSettings as in AdoptListItem.
	Credential      string   `json:"credential"`
	MissingSettings []string `json:"missing_settings,omitempty"`
}

// UpkeepBacklog is work waiting: pieces without a vector, and the droid's
// jobs and open proposals.
type UpkeepBacklog struct {
	EmbedQueue int           `json:"embed_queue"`
	Droid      droid.Backlog `json:"droid"`
}

// InstallationFit is what the server has seen of the calling installation
// over the last 14 days: duties it has seen carried out and not, the Creed
// version it reported, and calls and errors by tool.
type InstallationFit struct {
	CreedVersion   *int           `json:"creed_version,omitempty"`
	CurrentCreed   int            `json:"current_creed_version"`
	Fitted         bool           `json:"fitted_to_current"`
	CreedReadAt    *int64         `json:"creed_read_at,omitempty"`
	DutiesObserved []string       `json:"duties_observed"`
	DutiesMissing  []string       `json:"duties_missing"`
	Calls          map[string]int `json:"calls"`
	Errors         map[string]int `json:"errors"`
	Notice         string         `json:"notice"`
}

func (s *signet) signetStatus(ctx context.Context, c Client) api.Envelope {
	srv := s.server
	out := SignetStatusResult{SignetID: s.memory.ID(), Health: []serverdb.HealthRow{}, AdoptionSources: []AdoptionSource{}, Backup: backupOff}
	rows, err := srv.upkeep.Health(ctx)
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read health.", true)
	}
	for _, r := range rows {
		if r.Scope == s.config.Slug || r.Scope == serverdb.HealthScopeServer {
			out.Health = append(out.Health, r)
		}
	}
	out.Overall = serverdb.Overall(out.Health)
	if s.ship != nil {
		out.Backup = backupPending
		if streamFailing(s.upkeep, s.config.Slug, s.destinations) {
			out.Backup = backupFailing
		}
	}
	st := srv.embed.Status()
	switch {
	case !st.Configured:
		out.Embedder = EmbedderStatus{State: "off", Message: st.Message}
	case st.Up:
		out.Embedder = EmbedderStatus{State: "up", ModelVersion: srv.embed.Version(), Message: "up"}
	case st.Refused:
		out.Embedder = EmbedderStatus{State: "refused", ModelVersion: srv.embed.Version(), Message: st.Message}
	default:
		out.Embedder = EmbedderStatus{State: "down", ModelVersion: srv.embed.Version(), Message: st.Message + "; search is keyword-only"}
	}
	if store, err := s.memory.Store(); err == nil {
		db := store.DB().Reader()
		db.QueryRowContext(ctx, "SELECT count(*) FROM embed_queue").Scan(&out.Upkeep.EmbedQueue)
		out.Upkeep.Droid, _ = droid.Queue(s.memory, srv.now())
		if sources, err := store.AdoptionSources(); err == nil {
			for _, src := range sources {
				a := AdoptionSource{SourceID: src.ID, Name: src.Name, Description: src.Description, Adapter: src.Adapter, Mode: src.Mode,
					State: src.State, InContext: src.InContext, Pin: src.Pin}
				var last sql.NullInt64
				if db.QueryRowContext(ctx, "SELECT max(finished_at) FROM adoption_runs WHERE source_id = ? AND state = 'done'", src.ID).Scan(&last) == nil && last.Valid {
					a.LastSync = &last.Int64
				}
				a.Items, a.LastRun, _ = store.AdoptionSummary(src.ID)
				a.Credential, a.MissingSettings = s.config.credential(src)
				out.AdoptionSources = append(out.AdoptionSources, a)
			}
		}
	}
	key := installationKey(c)
	calls, errs, err := srv.observations.observedTools(ctx, srv.state, key, s.config.Slug, srv.now().Add(-observeWindow))
	if err != nil {
		return api.Failure("store.unavailable", "Cannot read observations.", true)
	}
	fit := InstallationFit{CurrentCreed: creed.Version, Calls: calls, Errors: errs, DutiesObserved: []string{}, DutiesMissing: []string{},
		Notice: "Counts of calls by tool and memory_context event over the last 14 days; nothing of what was sent."}
	fit.CreedVersion, fit.CreedReadAt = srv.observations.fitted(ctx, srv.state, key, s.config.Slug)
	fit.Fitted = fit.CreedVersion != nil && *fit.CreedVersion == creed.Version
	for _, d := range creed.Duties {
		seen := slices.ContainsFunc(dutyEvidence[d.ID], func(name string) bool { return calls[name] > 0 })
		if seen {
			fit.DutiesObserved = append(fit.DutiesObserved, d.ID)
		} else {
			fit.DutiesMissing = append(fit.DutiesMissing, d.ID)
		}
	}
	out.Installation = fit
	return api.Success(out)
}

// startNotices are the lines a session start gets (10-upkeep.md, surfacing
// to agents; 06-creed-and-armorer.md, versioning): one per failing check,
// one for all warnings, a one-time line for a check that recovered since a
// session start reported it, the Creed-change line while the harness
// reports an older version, and, once a day per installation, a pointer to
// the Creed for a harness that reports none. No signet content.
func (s *signet) startNotices(ctx context.Context, c Client, in ContextInput) []string {
	srv := s.server
	if srv == nil {
		return nil
	}
	var out []string
	key := installationKey(c)
	if rows, err := srv.upkeep.Health(ctx); err == nil {
		var warn []string
		o := srv.observations
		o.mu.Lock()
		for _, r := range rows {
			if r.Scope != s.config.Slug && r.Scope != serverdb.HealthScopeServer {
				continue
			}
			check := key + "\x00" + s.config.Slug + "\x00" + r.Scope + "\x00" + r.Check
			switch r.State {
			case serverdb.HealthFail:
				out = append(out, fmt.Sprintf("Mandalore: %s failing since %s (%s). Tell the user.", r.Check, time.Unix(0, r.Since).UTC().Format(time.DateOnly), r.Message))
				o.unhealthy[check] = true
			case serverdb.HealthWarn:
				warn = append(warn, r.Check)
				o.unhealthy[check] = true
			default:
				if o.unhealthy[check] {
					out = append(out, fmt.Sprintf("Mandalore: %s has recovered.", r.Check))
					delete(o.unhealthy, check)
				}
			}
		}
		o.mu.Unlock()
		if len(warn) > 0 {
			sort.Strings(warn)
			out = append(out, fmt.Sprintf("Mandalore: %d checks warn (%s); signet_status has details.", len(warn), strings.Join(warn, ", ")))
		}
	}
	switch {
	case in.CreedVersion != nil && *in.CreedVersion < creed.Version:
		out = append(out, fmt.Sprintf("Mandalore's Creed changed (v%d → v%d); refit this harness: call creed_get.", *in.CreedVersion, creed.Version))
	case in.CreedVersion == nil:
		who, day := key+"\x00"+s.config.Slug, srv.now().UTC().Format(time.DateOnly)
		srv.observations.mu.Lock()
		first := srv.observations.nudged[who] != day
		srv.observations.nudged[who] = day
		srv.observations.mu.Unlock()
		if first {
			out = append(out, fmt.Sprintf("Mandalore has a Creed (v%d) saying when to call which tool: call creed_get to fit this harness, then pass creed_version here.", creed.Version))
		}
	}
	// Open upkeep proposals: the session's bounty's, and the signet-wide
	// ones (11-droid.md). A droid gets none: it doesn't decide.
	if !c.Droid() {
		out = append(out, s.proposalLines(in.Bounty)...)
	}
	return out
}

// withNotices puts notice lines right after the context's header line.
func withNotices(text string, notices []string) string {
	if len(notices) == 0 {
		return text
	}
	if text == "" {
		return contextHeader + "\n" + strings.Join(notices, "\n")
	}
	head, rest, _ := strings.Cut(text, "\n")
	out := head + "\n" + strings.Join(notices, "\n")
	if rest != "" {
		out += "\n" + rest
	}
	return out
}

// observe counts one call for the calling installation.
func (s *signet) observe(c Client, name string, raw []byte, res *sdk.CallToolResult) {
	if s.server == nil {
		return
	}
	event := ""
	if name == "memory_context" {
		var in struct {
			Event        string `json:"event"`
			CreedVersion *int   `json:"creed_version"`
		}
		if json.Unmarshal(raw, &in) == nil {
			// Only the events the server knows are kept, so no client
			// text becomes a row.
			event = "invalid"
			if _, known := hookEvents[in.Event]; known {
				event = in.Event
			}
			if res != nil && !res.IsError && in.CreedVersion != nil && *in.CreedVersion > 0 && *in.CreedVersion <= 1000 {
				s.server.observations.reportVersion(installationKey(c), s.config.Slug, *in.CreedVersion)
			}
		}
	}
	if name == "memory_save" {
		// A save that names an adopted item counts for derive, keeping no
		// client text.
		var in struct {
			DerivedFrom *json.RawMessage `json:"derived_from"`
		}
		if json.Unmarshal(raw, &in) == nil && in.DerivedFrom != nil {
			event = "derived"
		}
	}
	if !countedTool(name) {
		name = "other"
	}
	s.server.observations.record(installationKey(c), s.config.Slug, name, event, res == nil || res.IsError, s.server.now())
}

// countedTool reports whether a tool is counted by name: one this server
// describes. Anything else counts as "other", so a name a client makes up
// never becomes a row.
func countedTool(name string) bool {
	_, ok := descriptions[name]
	_, ok3 := descriptions3[name]
	return ok || ok3
}

// creedGet serves creed_get and records the read.
func (s *signet) creedGet(c Client, raw []byte) api.Envelope {
	var in struct{}
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "creed_get takes no input.", false)
	}
	if s.server != nil {
		s.server.observations.readCreed(installationKey(c), s.config.Slug, s.server.now())
	}
	return api.Success(creedResult())
}

// creedResource serves mandalore://creed and records the read.
func (s *signet) creedResource(c Client) sdk.ResourceHandler {
	return func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		if s.server != nil {
			s.server.observations.readCreed(installationKey(c), s.config.Slug, s.server.now())
		}
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: CreedURI, MIMEType: "text/markdown", Text: creed.Text()}}}, nil
	}
}

// flushObservations flushes observation counts every interval until ctx
// ends, and once more at the end.
func (s *Server) flushObservations(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := s.observations.flush(context.Background(), s.state); err != nil {
				s.log.Printf("observations: the last flush failed")
			}
			return
		case <-t.C:
			if err := s.observations.flush(ctx, s.state); err != nil {
				s.log.Printf("observations: flush failed; the counts are kept for the next")
			}
		}
	}
}

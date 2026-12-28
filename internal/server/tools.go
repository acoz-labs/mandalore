package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/strictjson"
	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

var descriptions = map[string]string{
	"memory_context":  "Memory and notices for a lifecycle event: session-start, prompt or pre-compact. Hook output JSON by default (shape: text for the text alone). Hooks call it; the Creed (creed_get) says when.",
	"creed_get":       "The Mandalore Creed: what Mandalore offers and what a harness should do when, with its version and a JSON duties block. Read it to fit this harness.",
	"signet_status":   "Health, backup, the embedder, adoption sources and upkeep backlog, and what the server has seen of this harness: duties carried out and missing, the Creed version it reported, errors by tool.",
	"memory_move":     "Move a misfiled record to another scope, keeping its record_id, kind, content and history, rather than saving a copy and withdrawing the original. A project, account or task destination must be a named bounty (bounty_save). Needs the current revision IDs and move_heads from get, and a reason. Use one new request_id per move; retry an ambiguous response with identical input and the same request_id.",
	"memory_withdraw": "Withhold a record from search and context without deleting its history. Needs the current content and visibility heads from get, and a reason. Use one new request_id per decision; retry an ambiguous response with identical input and the same request_id.",
	"droid_claim":     "Claim one upkeep job (the droid only) of the types named, or of every type when types is omitted: its type, bounty, inputs, instructions, allowed actions and limits, leased for 20 minutes. Leases belong to this installation, not to one process: every process using its token shares them. If the installation already holds a lease on one of those types, that job comes back with its lease unchanged; a lease on a type not named is left alone and doesn't stop this claim. Do the job by reading with get, search and bounty_prime, then report it with droid_report, or give it back with droid_report's release; write nothing else. No job queued returns job null.",
	"droid_report":    "Report a claimed job's actions at once (the droid only), each with a reason and, for a record, its current revision IDs; the kinds are the job's allowed. The server checks the whole report against the job's contract and applies every action in one transaction, each write carrying the job's ID: upkeep_changes lists them and the owner can revert the job. A revise, withdraw or state correction of a record the user stated (basis user-direction, or a decision or preference) names evidence: 1–5 IDs of other, current records the user or an agent wrote after it that show it outdated or contradicted; without valid evidence the whole report is refused. A change the owner reverted, or a proposal the user declined, is skipped until someone writes to that record. A note is a journal entry of kind droid-note. A propose action is applied as the action it wraps, or skipped with its reason. The result lists what was applied, skipped and stale. With release: true and actions: [], it gives the job back instead: the lease ends at once, nothing is applied, and the job returns to the queue for any droid to claim. Any process of this installation may release its job. Each lease counts, released or lapsed; a job released on its third lease fails. A job no longer leased to this installation returns droid.not_leased.",
	"proposal_decide": "Record the user's answer to an upkeep proposal left open from before 3.4 (bounty_prime lists any that remain; the droid has applied its changes itself since): accept applies the proposed action as your write, decline closes it. Ask the user first; never decide for them.",
	"memory_restore":  "Restore a withdrawn record. Needs the current content and visibility heads from get, and a reason. Use one new request_id per decision; retry an ambiguous response with identical input and the same request_id.",
}

type RememberInput struct {
	RequestID string              `json:"request_id" jsonschema:"Unique 16–128 character key, new for each save; reuse it unchanged only to retry identical input."`
	Record    memory.Write        `json:"record"`
	Cites     *[]memory.CiteWrite `json:"cites,omitempty" jsonschema:"Chain codes (chaincode_capture) this revision relies on, at most 20. Omitted: a correction keeps its parents' citations; [] clears them."`
	// DerivedFrom names the adopted item a takeaway comes from.
	DerivedFrom *memory.DerivedFrom `json:"derived_from,omitempty" jsonschema:"The adopted item (search or get) this record's takeaway comes from, with the content_sha256 you read; a changed item is item.stale. The record keeps its own copy if the source changes or goes."`
	// Links are typed links from this record to others (#392).
	Links []memory.LinkWrite `json:"links,omitempty" jsonschema:"Typed links from this record to other existing records, at most 16, added with the save (memory_link adds or withdraws them later)."`
}

type NameScopeInput struct {
	RequestID string                 `json:"request_id" jsonschema:"Unique 16–128 character key, new for each save; reuse it unchanged only to retry identical input."`
	Label     memory.ScopeLabelWrite `json:"label"`
}

type MoveInput struct {
	RequestID string           `json:"request_id" jsonschema:"Unique 16–128 character key, new for each move; reuse it unchanged only to retry identical input."`
	Move      memory.MoveWrite `json:"move"`
}

// MoveReceipt is memory_move's result. Moved is false when the record was
// already in the destination; nothing was written then.
type MoveReceipt struct {
	SignetID string       `json:"signet_id"`
	ID       string       `json:"id,omitempty"`
	RecordID string       `json:"record_id"`
	Scope    memory.Scope `json:"scope"`
	Moved    bool         `json:"moved"`
	Durable  bool         `json:"durable"`
	Backup   string       `json:"backup"`
}

type JournalInput struct {
	RequestID string           `json:"request_id" jsonschema:"Unique 16–128 character key, new for each entry; reuse it unchanged only to retry identical input."`
	Entry     api.JournalWrite `json:"entry"`
}

// Receipt reports a save. Durable means committed in signet.db; backup is
// the backup's state at the time of the receipt: pending, failing, or off
// without a backup (2.x's pushed, pending and failed).
type Receipt struct {
	SignetID string `json:"signet_id"`
	ID       string `json:"id"`
	RecordID string `json:"record_id,omitempty"`
	Durable  bool   `json:"durable"`
	Backup   string `json:"backup"`
	// DroppedCitations names chain codes whose citations a correction
	// didn't carry forward because they were removed since.
	DroppedCitations []string `json:"dropped_citations,omitempty"`
	// LinkIDs are the links a save added, in the order given (#392).
	LinkIDs []string `json:"link_ids,omitempty"`
}

// requestKey namespaces a request_id by client and installation, so no two
// installations share keys (docs/design/3.0/01-data-model.md, requests).
func requestKey(c Client, id string) (string, error) {
	if len(id) < 16 || len(id) > 128 || strings.TrimSpace(id) != id {
		return "", errors.New("request_id requires 16–128 characters")
	}
	return signetdb.RequestKey(c.ID, c.Installation, id), nil
}

func catalog() map[string]api.Operation {
	ops := map[string]api.Operation{}
	for _, op := range api.Catalog() {
		ops[op.Name] = op
	}
	return ops
}

// handler returns the client's MCP handler, built once per installation and
// scope. It reads nothing of the signet's and takes only handlersMu, so it
// doesn't wait for a running tool call. The cache decides no access: the
// caller has authenticated c on this request.
func (s *signet) handler(c Client) http.Handler {
	s.handlersMu.Lock()
	// Deferred, as building can panic.
	defer s.handlersMu.Unlock()
	// The role is part of the key: a role change takes effect on the
	// installation's next request, with the tools that role gets.
	key := c.ID + "\x00" + c.Installation + "\x00" + c.Kind + "\x00" + c.Harness + "\x00" + string(c.Scope) + "\x00" + c.Role
	if h, ok := s.handlers[key]; ok {
		return h
	}
	server := s.mcpServer(c)
	// The SDK's own limit is a second bound under serve's: 11 MiB only for
	// a client offered the large-body tools, 64 KiB for every other.
	limit := int64(maxMCPBodyBytes)
	if largeAllowed(c) {
		limit = maxLargeBody
	}
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: limit, DisableLocalhostProtection: true, PropagateRequestCancellation: true})
	s.handlers[key] = h
	return h
}

func (s *signet) mcpServer(c Client) *sdk.Server {
	server := sdk.NewServer(&sdk.Implementation{Name: "mandalore", Version: "3"}, &sdk.ServerOptions{Instructions: creed.Instructions(c.CanWrite())})
	server.AddResource(&sdk.Resource{URI: CreedURI, Name: "creed", Title: "The Mandalore Creed", Description: "What Mandalore offers and what a harness should do when; the same text as creed_get.", MIMEType: "text/markdown"}, s.creedResource(c))
	ops := catalog()
	add := func(name string, schema any, readOnly bool) {
		description := descriptions[name]
		if name == "memory_link" {
			description = linkDescription
		}
		if d, ok := descriptions3[name]; ok {
			description = d
		}
		if description == "" {
			description = ops[name].Description
		}
		tool := &sdk.Tool{Name: name, Description: description, InputSchema: schema, Annotations: &sdk.ToolAnnotations{ReadOnlyHint: readOnly}}
		server.AddTool(tool, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			var h http.Header
			if req.Extra != nil {
				h = req.Extra.Header
			}
			return s.call(withSession(ctx, h), c, name, req.Params.Arguments), nil
		})
	}
	schema := func(input any) any {
		out, err := strictjson.Schema(input)
		if err != nil {
			panic(err)
		}
		return out
	}
	add("memory_context", schema(new(ContextInput)), true)
	add("creed_get", schema(new(struct{})), true)
	add("signet_status", schema(new(struct{})), true)
	add("search", maxLengths(schema(new(SearchInput)), map[string]int{"query": 2048}), true)
	add("get", maxLengths(schema(new(GetInput)), map[string]int{"id": 128, "type": 16}), true)
	add("bounty_list", ops["memory_scopes"].InputSchema, true)
	add("bounty_prime", ops["memory_prime"].InputSchema, true)
	add("memory_compile", maxLengths(ops["memory_compile"].InputSchema, map[string]int{"query": 2048}), true)
	add("upkeep_changes", maxLengths(schema(new(ChangesInput)), map[string]int{"since": 64, "cursor": 64}), true)
	if !c.CanWrite() {
		return server
	}
	if c.Droid() {
		// A droid writes only through its report.
		add("droid_claim", schema(new(ClaimInput)), false)
		add("droid_report", schema(new(ReportInput)), false)
		return server
	}
	add("proposal_decide", schema(new(DecideInput)), false)
	add("memory_withdraw", maxLengths(schema(new(VisibilityInput)), map[string]int{"reason": 4096}), false)
	add("memory_restore", maxLengths(schema(new(VisibilityInput)), map[string]int{"reason": 4096}), false)
	add("memory_move", limit(schema(new(MoveInput)), "move", map[string]int{"reason": memory.MaxReasonBytes}), false)
	add("memory_save", linkLimits(limit(schema(new(RememberInput)), "record", map[string]int{"summary": memory.MaxSummaryBytes, "body": memory.MaxBodyBytes, "reason": memory.MaxReasonBytes})), false)
	add("memory_link", maxLengths(schema(new(LinkInput)), map[string]int{"note": memory.MaxLinkNoteBytes, "reason": memory.MaxLinkReasonBytes}), false)
	add("journal_add", limit(schema(new(JournalInput)), "entry", map[string]int{"kind": memory.MaxJournalKindBytes, "summary": memory.MaxJournalSummaryBytes}), false)
	add("bounty_save", limit(schema(new(NameScopeInput)), "label", map[string]int{"name": memory.MaxScopeNameBytes, "description": memory.MaxScopeDescriptionBytes, "reason": memory.MaxReasonBytes}), false)
	add("attachment_save", schema(new(AttachmentSaveInput)), false)
	add("chaincode_capture", schema(new(ChaincodeCaptureInput)), false)
	return server
}

func isWrite(name string) bool {
	switch name {
	case "memory_move", "memory_withdraw", "memory_restore",
		"memory_save", "memory_link", "journal_add", "bounty_save", "proposal_decide", "droid_claim", "droid_report", "attachment_save", "chaincode_capture":
		return true
	}
	return false
}

func (s *signet) call(ctx context.Context, c Client, name string, raw []byte) *sdk.CallToolResult {
	// A large body was admitted for one tool; the SDK must dispatch that
	// one, whatever a duplicate key might have made it read.
	if want, ok := ctx.Value(largeToolKey{}).(string); ok && want != name {
		return result(api.Failure("input.invalid", "A request over 64 KiB is only for the tool its prefix names.", false))
	}
	res := s.dispatch(ctx, c, name, raw)
	s.observe(c, name, raw, res)
	return res
}

func (s *signet) dispatch(ctx context.Context, c Client, name string, raw []byte) *sdk.CallToolResult {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	if name == "memory_context" {
		return s.contextCall(ctx, c, raw)
	}
	if res, ok := s.uploadTool(ctx, c, name, raw); ok {
		// Extracts outside the lock, saves under it.
		return res
	}
	if name == "droid_claim" {
		// Link jobs are built before the lock: building takes seconds,
		// and every tool and prompt lookup waits on the lock (#407).
		s.beforeClaim(ctx, c, raw)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return result(api.Failure("operation.cancelled", "Cancelled before execution.", false))
	}
	if isWrite(name) && !c.CanWrite() {
		return result(api.Failure("access.denied", "This client is read-only.", false))
	}
	// Checked on every call, whatever the listing: the role comes with the
	// request's client.
	if refusedToDroid(c, name) {
		if c.Droid() {
			return result(api.Failure("access.denied", "A droid installation writes only through droid_report.", false))
		}
		return result(api.Failure("access.denied", "Only a droid installation claims and reports upkeep jobs.", false))
	}
	switch name {
	case "droid_claim":
		return result(s.droidClaim(c, raw))
	case "droid_report":
		return result(s.droidReport(c, raw))
	case "proposal_decide":
		return result(s.proposalDecide(ctx, c, raw))
	}
	switch name {
	case "creed_get":
		return result(s.creedGet(c, raw))
	case "signet_status":
		var in struct{}
		if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
			return result(api.Failure("input.invalid", "signet_status takes no input.", false))
		}
		return result(s.signetStatus(ctx, c))
	}
	if v, ok := s.call3Read(ctx, name, raw); ok {
		return result(v)
	}
	if slices.Contains(writeTools3, name) {
		// The write handlers already kick the backup for their receipt.
		v, _ := s.call3Write(ctx, c, name, raw)
		return result(v)
	}
	if !isWrite(name) {
		return result(api.New(s.memory, true).Call(ctx, name, raw))
	}
	// Every write tool is a 3.0 tool, handled above; the 2.x foundling
	// promotions are gone with the foundling tools (#349 PR 5).
	return result(api.Failure("operation.unknown", "Unknown tool "+name+".", false))
}

func (s *signet) remember(tool string, c Client, m *memory.Service, raw []byte) api.Envelope {
	var in RememberInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid "+tool+" input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	if in.Record.ExternalOrigin != nil {
		return api.Failure("input.invalid", "memory_save takes no external_origin; name an adopted item with derived_from.", false)
	}
	in.Record.Cites, in.Record.DerivedFrom, in.Record.Links = in.Cites, in.DerivedFrom, in.Links
	r, err := m.RememberIdempotent(key, in.Record)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(Receipt{SignetID: m.ID(), ID: r.ID, RecordID: r.RecordID, Durable: true, Backup: s.wrote(), DroppedCitations: r.DroppedCitations(), LinkIDs: r.LinkIDs()})
}

func (s *signet) journal(tool string, c Client, m *memory.Service, raw []byte) api.Envelope {
	var in JournalInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid "+tool+" input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	e, err := m.AppendJournalIdempotent(key, in.Entry.Kind, in.Entry.Summary, in.Entry.Scope)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(Receipt{SignetID: m.ID(), ID: e.ID, Durable: true, Backup: s.wrote()})
}

func (s *signet) nameScope(tool string, c Client, m *memory.Service, raw []byte) api.Envelope {
	var in NameScopeInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid "+tool+" input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	l, err := m.NameScopeIdempotent(key, in.Label)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(Receipt{SignetID: m.ID(), ID: l.ID, Durable: true, Backup: s.wrote()})
}

func (s *signet) move(c Client, m *memory.Service, raw []byte) api.Envelope {
	var in MoveInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid memory_move input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	r, err := m.MoveIdempotent(key, in.Move)
	if err != nil {
		return saveFailure(err)
	}
	out := MoveReceipt{SignetID: r.SignetID, ID: r.ID, RecordID: r.RecordID, Scope: r.Scope, Moved: r.Moved, Durable: true, Backup: "not-needed"}
	if r.Moved {
		out.Backup = s.wrote()
	}
	return api.Success(out)
}

// limit states the server's byte limits on an object's text fields. JSON
// Schema maxLength counts characters (code points), each 1–4 UTF-8 bytes, so
// setting it to the byte limit never refuses input the server accepts.
// It works on a copy: strictjson's schemas are cached and shared.
func limit(shared any, object string, bytes map[string]int) any {
	schema := shared.(*jsonschema.Schema).CloneSchemas()
	properties := schema.Properties[object].Properties
	for field, n := range bytes {
		p := properties[field]
		p.MinLength, p.MaxLength = jsonschema.Ptr(1), jsonschema.Ptr(n)
		p.Description = fmt.Sprintf("1–%d UTF-8 bytes, not blank. The server counts bytes; maxLength counts characters, so non-ASCII text can be refused below it.", n)
	}
	return schema
}

func saveFailure(err error) api.Envelope {
	if errors.Is(err, memory.ErrWriterBusy) {
		out := api.Failure("store.busy", "Another writer holds the signet lock; nothing was saved. Retry with the same request_id.", false)
		out.Error.Retryable = true
		return out
	}
	if errors.Is(err, memory.ErrRequestMismatch) {
		return api.Failure("request.conflict", "This request_id was already used with different input; nothing new was saved.", false)
	}
	if errors.Is(err, memory.ErrLimitExceeded) {
		return api.Failure("limit.exceeded", err.Error()+"; nothing was saved.", false)
	}
	if errors.Is(err, memory.ErrInvalidInput) {
		return api.Failure("input.invalid", err.Error()+"; nothing was saved.", false)
	}
	if errors.Is(err, memory.ErrStaleLabels) {
		return api.Failure("memory.stale_heads", memory.ErrStaleLabels.Error()+"; nothing was saved.", false)
	}
	if errors.Is(err, memory.ErrVisibilityWithheld) {
		return api.Failure("input.invalid", "A record holding this adopted item's content was withdrawn, and withdrawn stays withdrawn; nothing was saved. Ask the user, who can restore that record with memory_restore.", false)
	}
	if stale := (*memory.StaleAdoptedError)(nil); errors.As(err, &stale) {
		out := api.Failure("item.stale", stale.Error()+"; nothing was saved.", false)
		return out
	}
	if errors.Is(err, memory.ErrStaleHeads) {
		return api.Failure("memory.stale_heads", memory.ErrStaleHeads.Error()+"; nothing was saved.", false)
	}
	return api.Failure("save.incomplete", "Save failed or is incomplete; retry only identical input with the same request_id.", true)
}

func result(v api.Envelope) *sdk.CallToolResult {
	b, err := json.Marshal(v)
	if err != nil || len(b) > api.MaxOutputBytes {
		return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "Response encoding failed"}}}
	}
	return &sdk.CallToolResult{IsError: !v.OK, StructuredContent: v, Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}}
}

// arrival is when a request had been read, and the HTTP request's own
// context, which ends when the client goes: the SDK passes that on to the
// tool only from protocol 2026-07-28. serve puts one in each request's
// context.
type arrival struct {
	at      time.Time
	request context.Context
}

type arrivalKey struct{}

// contextCall serves memory_context. Meaning search ranks the prompt's
// records before the signet's lock is taken, so its embedding never holds
// up other tools; the rest runs under the lock. A prompt lookup has a hard
// deadline from when its request was read (contextDeadline), which covers
// meaning search and the wait for the lock: past it the hook gets nothing
// at once. A lookup still waiting for the lock then never runs, and one
// already running has its result dropped without counting its records as
// delivered (02-retrieval.md, the per-prompt context).
func (s *signet) contextCall(ctx context.Context, c Client, raw []byte) *sdk.CallToolResult {
	start := time.Now()
	if a, ok := ctx.Value(arrivalKey{}).(arrival); ok {
		start = a.at
	}
	if s.lookups != nil {
		// Embedding waits until this call answers. A lookup the deadline cut
		// off may still be waiting or running after that.
		s.lookups.Add(1)
		defer s.lookups.Add(-1)
	}
	if s.server != nil && s.server.looking != nil {
		s.server.looking()
	}
	var in ContextInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return result(api.Failure("input.invalid", "Invalid memory_context input.", false))
	}
	if err := checkContextInput(&in); err != nil {
		return result(api.Failure("input.invalid", err.Error(), false))
	}
	hookEvent := in.Event
	if in.Event == "session-start" {
		in.Event = "start"
	}
	// Claude Code's PreCompact hook isn't known to take hookSpecificOutput,
	// so pre-compact answers in text unless a caller asks for hook JSON.
	if in.Event == "pre-compact" && in.Shape == "" {
		in.Shape = "text"
	}
	output := func(text string) string {
		if in.Shape == "text" {
			return text
		}
		return hookOutput(hookEvent, text)
	}
	gate := defaultGate
	if s.server != nil && s.server.gate != nil {
		gate = s.server.gate
	}
	var settled atomic.Bool
	done := make(chan answer, 1)
	go func() {
		defer contextAnswered()
		var vec meaning
		switch {
		case in.Event == "prompt" && s.gate != nil:
			// The meaning gate (#478): the prompt's vector for its second check,
			// or no vectors at all, which is 4.0.2's no-embedder answer.
			mi := s.meaningQuery(ctx, in.Prompt)
			s.gate.count(mi.fallback)
			if mi.query != nil {
				in.meaning = &meaningPrompt{query: mi.query, matrix: s.matrix}
			}
		case in.Event == "prompt":
			vec = s.vectorScores(ctx, in.Prompt, func(string) bool { return true })
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if in.Event == "pre-compact" {
			// Before the answer, which lists the scopes, and whatever becomes
			// of this call: the harness compacts even when it is refused or
			// cancelled, and a record given twice costs less than one lost.
			s.contexts.session(c, in.Session).compacting()
		}
		if settled.Load() {
			// The deadline answered while this waited for the lock: nobody
			// takes the lookup, so it doesn't hold up the next caller (#483).
			return
		}
		if ctx.Err() != nil {
			if settled.CompareAndSwap(false, true) {
				done <- answer{err: errCancelled}
			}
			return
		}
		session := s.contexts.session(c, in.Session)
		a, deliver := s.contextAnswer(ctx, c, in, session, func(string) meaning { return vec }, gate)
		// Delivered only if the caller still takes the answer: only then
		// does anything count as given to the session or spend a one-time
		// notice. deliver does no I/O, so the deadline still bounds the
		// answer.
		// A caller that has gone away takes nothing, so nothing is spent.
		if ctx.Err() != nil {
			a, deliver = answer{err: errCancelled}, nil
		}
		if settled.CompareAndSwap(false, true) {
			if deliver != nil {
				deliver()
			}
			done <- a
		}
	}()
	var a answer
	if in.Event == "prompt" {
		timer := time.NewTimer(max(contextDeadline-time.Since(start), 0))
		defer timer.Stop()
		select {
		case a = <-done:
		case <-timer.C:
			if settled.CompareAndSwap(false, true) {
				s.cutOff(ctx)
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: output("")}}}
			}
			a = <-done
		}
	} else {
		a = <-done
	}
	switch {
	case errors.Is(a.err, errCancelled):
		return result(api.Failure("operation.cancelled", "Cancelled before execution.", false))
	case errors.As(a.err, new(unreadableError)):
		if s.server != nil {
			s.server.log.Printf("memory_context %s: %v", s.config.Slug, a.err)
		}
		out := api.Failure("store.unavailable", contextStoreReason, false)
		out.Error.Retryable = true
		return result(out)
	case a.err != nil:
		return result(api.Failure("input.invalid", a.err.Error(), false))
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: output(a.text)}}}
}

// cutOff counts and logs a prompt lookup the deadline cut off, unless its
// caller had already gone (#476). The line holds the signet's slug and the
// count, never the prompt, session or client. The deadline runs from when
// the request was read, so a call cut off while it waited for the signet's
// lock counts too (#483).
func (s *signet) cutOff(ctx context.Context) {
	if a, ok := ctx.Value(arrivalKey{}).(arrival); ctx.Err() != nil || ok && a.request.Err() != nil {
		return
	}
	n := s.cutOffs.Add(1)
	if s.log != nil {
		s.log.Printf("memory_context %s: a prompt lookup passed the %v deadline and returned nothing (%d since start)", s.config.Slug, contextDeadline, n)
	}
}

// answer is a memory_context answer: its text, or an error.
type answer struct {
	text string
	err  error
}

// contextAnswered runs when a memory_context lookup has finished, whether
// or not its answer was taken, and when a late lookup is skipped. Tests
// replace it to wait for a late lookup.
var contextAnswered = func() {}

// contextAnswer works out a memory_context answer under the signet's lock,
// changing nothing; deliver records what it gives the session and spends
// its one-time notices, and is nil when there is nothing to record. A
// session's first prompt, in a session that has had no session-start
// answer, also carries the session-start block (#368): the harness may be
// unable to call tools when a session starts.
func (s *signet) contextAnswer(ctx context.Context, c Client, in ContextInput, session *contextSession, vectors func(string) meaning, gate Gate) (answer, func()) {
	if in.Event == "start" || in.Event == "prompt" && session != nil && !session.started {
		b, err := s.startBlock(ctx, c, in, session)
		if err != nil {
			return answer{err: err}, nil
		}
		start, notices := b.r, b.notices
		if in.Event == "start" {
			return answer{text: start.text}, func() {
				s.spendNotices(notices)
				if b.readable {
					session.delivered(start)
				}
				session.markStarted()
			}
		}
		// On a signet that can't be read, the prompt answers as a direct
		// start does, and the next prompt tries again.
		unreadable := func() (answer, func()) {
			text, notices := b.unreadable()
			return answer{text: text}, func() { s.spendNotices(notices) }
		}
		if !b.readable {
			return unreadable()
		}
		// The scopes are listed once: by the block, when it lists them.
		view := session
		if start.listed {
			v := *session
			v.scopes = true
			view = &v
		}
		r, err := memoryContextGated(s.memory, in, view, vectors, gate)
		var unreadableErr unreadableError
		if errors.As(err, &unreadableErr) {
			return unreadable()
		}
		if err != nil {
			return answer{err: err}, nil
		}
		return answer{text: joinContext(start.text, r.text)}, func() {
			s.spendNotices(notices)
			session.delivered(start)
			session.delivered(r)
			// Without the health checks the block lacked their lines, so
			// the next prompt tries again.
			if b.healthRead {
				session.markStarted()
			}
			if s.server != nil {
				s.server.observations.sawDuty(installationKey(c), s.config.Slug, "session-start", true, s.server.now())
			}
		}
	}
	r, err := memoryContextGated(s.memory, in, session, vectors, gate)
	if err != nil {
		return answer{err: err}, nil
	}
	if in.Event == "pre-compact" {
		// pre-compact delivers nothing to the session, and contextCall has
		// reset its scopes, so the session start that follows a compaction
		// lists them.
		return answer{text: r.text}, nil
	}
	return answer{text: r.text}, func() { session.delivered(r) }
}

// startAnswer is a session-start block as startBlock works it out.
type startAnswer struct {
	r       contextResult
	notices []notice // the notices r carries
	all     []notice // every notice, before the size cap
	// readable is false on a signet that can't be read: r is then the
	// unreadable form. healthRead is false when the health checks couldn't
	// be read.
	readable, healthRead bool
}

// unreadable is the block's form on a signet that can't be read: the
// header, the unreadable line and the notices, within the size cap.
func (b startAnswer) unreadable() (string, []notice) {
	base := contextHeader + "\n" + unreadableLine
	notices := fitNotices(b.all, contextStartMaxBytes-len(base))
	return withNotices(base, notices), notices
}

// startBlock is the session-start block: the header, the notices, then the
// scopes, at most contextStartMaxBytes in all, with the notices first and
// the scopes list in the room left. A prompt's block takes the default
// budget, not the prompt's. On a signet that can't be read, the block is
// the unreadable form; other failures are errors.
func (s *signet) startBlock(ctx context.Context, c Client, in ContextInput, session *contextSession) (startAnswer, error) {
	var b startAnswer
	b.all, b.healthRead = s.startNotices(ctx, c, in)
	if in.Event != "start" {
		in.Event, in.Prompt, in.BudgetBytes = "start", "", nil
	}
	b.notices = fitNotices(b.all, contextStartMaxBytes-len(contextHeader))
	in.startRoom = max(contextStartMaxBytes-noticeBytes(b.notices), 1)
	r, err := memoryContextGated(s.memory, in, session, nil, defaultGate)
	var unreadable unreadableError
	if errors.As(err, &unreadable) {
		b.r.text, b.notices = b.unreadable()
		return b, nil
	}
	if err != nil {
		return startAnswer{}, err
	}
	r.text = withNotices(r.text, b.notices)
	b.r, b.readable = r, true
	return b, nil
}

// joinContext puts a prompt's context after the session-start block,
// under the one header.
func joinContext(start, prompt string) string {
	switch {
	case start == "":
		return prompt
	case prompt == "":
		return start
	}
	return start + "\n" + strings.TrimPrefix(prompt, contextHeader+"\n")
}

// checkContextInput checks memory_context's 3.0 inputs: shape, the bounty
// hint and the Creed version. The bounty and version are accepted now and
// used by later PRs (proposal lines, the Creed-change line).
func checkContextInput(in *ContextInput) error {
	if in.Shape != "" && in.Shape != "hook-json" && in.Shape != "text" {
		return errors.New("shape must be hook-json or text")
	}
	if b := in.Bounty; b != nil && (b.Kind != "project" && b.Kind != "account" && b.Kind != "task" || b.ID == "") {
		return errors.New("bounty must be a project, account or task scope")
	}
	if in.CreedVersion != nil && *in.CreedVersion < 1 {
		return errors.New("creed_version starts at 1")
	}
	return nil
}

var errCancelled = errors.New("cancelled before execution")

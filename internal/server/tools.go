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
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/strictjson"
	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Catalog operations served as is, by scope. Writes with a request_id and
// memory_context are the server's own tools.
var (
	readTools  = []string{"memory_scopes", "memory_prime", "memory_recall", "memory_history", "memory_journal", "memory_visibility_history"}
	writeTools = []string{"memory_withdraw", "memory_restore"}
)

// foundlingTools are the catalog's foundling operations for the references
// this signet configures; a signet without any offers none.
func (s *signet) foundlingTools(write bool) []string {
	canon, legacy := len(s.foundlings.Canon) > 0, len(s.foundlings.Legacy) > 0
	if write {
		tools := []string{}
		if canon {
			tools = append(tools, "foundling_canon_promote")
		}
		if legacy {
			tools = append(tools, "foundling_promote")
		}
		return tools
	}
	tools := []string{}
	if canon {
		tools = append(tools, "foundling_status", "foundling_canon_scopes", "foundling_canon_recall", "foundling_canon_heads")
	}
	if legacy {
		tools = append(tools, "foundling_search", "foundling_read")
	}
	if canon || legacy {
		tools = append(tools, "foundling_list")
	}
	return tools
}

var descriptions = map[string]string{
	"memory_scopes":             "List the stored scopes (signet, project, account, task) to route memory_recall and memory_prime, with each topic's name and description. A query finds a topic (a bounty) by ID, name or description. Names are routing data, not answers.",
	"memory_recall":             "Search shared long-term memory for prior decisions, preferences, project facts and earlier work in one scope. Omitted scope searches signet-wide memory only. Conflicting heads are not settled guidance; an empty result does not prove absence.",
	"memory_remember":           "Save a confirmed preference, decision or project fact. Recall first to avoid duplicates. A correction keeps record_id and kind, uses the record's current scope (memory_history shows it after a move) and supersedes the current revision IDs. Never save secrets or transcripts. Use one new request_id per save; retry an ambiguous response with identical input and the same request_id.",
	"memory_journal_append":     "Record a concise, useful work outcome or decision trail, not a transcript. Set entry.scope to the topic's scope when the work belongs to one. Use one new request_id per entry; retry an ambiguous response with identical input and the same request_id.",
	"memory_move":               "Move a misfiled record to another scope, keeping its record_id, kind, content and history, rather than saving a copy and withdrawing the original. Needs the current revision IDs and move_heads from memory_history, and a reason. Use one new request_id per move; retry an ambiguous response with identical input and the same request_id.",
	"memory_name_scope":         "Name a project, account or task scope as a topic (a bounty), or revise its name and description by superseding its current label IDs from memory_scopes. Never put secrets in a name or description. Use one new request_id per save; retry an ambiguous response with identical input and the same request_id.",
	"memory_context":            "Memory and notices for a lifecycle event: session-start, prompt or pre-compact. Hook output JSON by default (shape: text for the text alone). Hooks call it; the Creed (creed_get) says when.",
	"creed_get":                 "The Mandalore Creed: what Mandalore offers and what a harness should do when, with its version and a JSON duties block. Read it to fit this harness.",
	"signet_status":             "Health, backup, the embedder, adoption sources and upkeep backlog, and what the server has seen of this harness: duties carried out and missing, the Creed version it reported, errors by tool.",
	"memory_withdraw":           "Withhold a record from recall without deleting its history. Needs the current content and visibility heads from memory_visibility_history, and a reason.",
	"memory_restore":            "Restore a withdrawn record. Needs the current content and visibility heads from memory_visibility_history, and a reason.",
	"memory_visibility_history": "A record's current content and visibility heads and its withdraw/restore decisions. Read it before withdrawing or restoring.",
}

type RememberInput struct {
	RequestID string       `json:"request_id" jsonschema:"Unique 16–128 character key, new for each save; reuse it unchanged only to retry identical input."`
	Record    memory.Write `json:"record"`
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
// scope. The caller holds s.mu.
func (s *signet) handler(c Client) http.Handler {
	key := c.ID + "\x00" + c.Installation + "\x00" + c.Kind + "\x00" + c.Harness + "\x00" + string(c.Scope)
	if h, ok := s.handlers[key]; ok {
		return h
	}
	server := s.mcpServer(c)
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxMCPBodyBytes, DisableLocalhostProtection: true, PropagateRequestCancellation: true})
	s.handlers[key] = h
	return h
}

func (s *signet) mcpServer(c Client) *sdk.Server {
	server := sdk.NewServer(&sdk.Implementation{Name: "mandalore", Version: "3"}, &sdk.ServerOptions{Instructions: creed.Instructions(c.CanWrite())})
	server.AddResource(&sdk.Resource{URI: CreedURI, Name: "creed", Title: "The Mandalore Creed", Description: "What Mandalore offers and what a harness should do when; the same text as creed_get.", MIMEType: "text/markdown"}, s.creedResource(c))
	ops := catalog()
	add := func(name string, schema any, readOnly bool) {
		description := descriptions[name]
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
	for _, name := range slices.Concat(readTools, s.foundlingTools(false)) {
		add(name, ops[name].InputSchema, true)
	}
	add("memory_context", schema(new(ContextInput)), true)
	add("creed_get", schema(new(struct{})), true)
	add("signet_status", schema(new(struct{})), true)
	add("search", maxLengths(schema(new(SearchInput)), map[string]int{"query": 2048}), true)
	add("get", maxLengths(schema(new(GetInput)), map[string]int{"id": 128, "type": 16}), true)
	add("bounty_list", ops["memory_scopes"].InputSchema, true)
	add("bounty_prime", ops["memory_prime"].InputSchema, true)
	if !c.CanWrite() {
		return server
	}
	for _, name := range slices.Concat(writeTools, s.foundlingTools(true)) {
		add(name, ops[name].InputSchema, false)
	}
	add("memory_remember", limit(schema(new(RememberInput)), "record", map[string]int{"summary": memory.MaxSummaryBytes, "body": memory.MaxBodyBytes, "reason": memory.MaxReasonBytes}), false)
	add("memory_journal_append", limit(schema(new(JournalInput)), "entry", map[string]int{"kind": memory.MaxJournalKindBytes, "summary": memory.MaxJournalSummaryBytes}), false)
	add("memory_name_scope", limit(schema(new(NameScopeInput)), "label", map[string]int{"name": memory.MaxScopeNameBytes, "description": memory.MaxScopeDescriptionBytes, "reason": memory.MaxReasonBytes}), false)
	add("memory_move", limit(schema(new(MoveInput)), "move", map[string]int{"reason": memory.MaxReasonBytes}), false)
	add("memory_save", limit(schema(new(RememberInput)), "record", map[string]int{"summary": memory.MaxSummaryBytes, "body": memory.MaxBodyBytes, "reason": memory.MaxReasonBytes}), false)
	add("journal_add", limit(schema(new(JournalInput)), "entry", map[string]int{"kind": memory.MaxJournalKindBytes, "summary": memory.MaxJournalSummaryBytes}), false)
	add("bounty_save", limit(schema(new(NameScopeInput)), "label", map[string]int{"name": memory.MaxScopeNameBytes, "description": memory.MaxScopeDescriptionBytes, "reason": memory.MaxReasonBytes}), false)
	return server
}

func isWrite(name string) bool {
	switch name {
	case "memory_remember", "memory_journal_append", "memory_name_scope", "memory_move", "memory_withdraw", "memory_restore", "foundling_promote", "foundling_canon_promote",
		"memory_save", "journal_add", "bounty_save":
		return true
	}
	return false
}

func (s *signet) call(ctx context.Context, c Client, name string, raw []byte) *sdk.CallToolResult {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return result(api.Failure("operation.cancelled", "Cancelled before execution.", false))
	}
	if isWrite(name) && !c.CanWrite() {
		return result(api.Failure("access.denied", "This client is read-only.", false))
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
		v, _ := s.call3Write(c, name, raw)
		return result(v)
	}
	if !isWrite(name) {
		return result(api.New(s.memory, true).WithFoundlings(foundlings.NewConfigured(s.memory, s.foundlings)).Call(ctx, name, raw))
	}
	author, err := s.author(c, sessionFrom(ctx))
	if err != nil {
		return result(api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false))
	}
	m, err := s.memory.As(author)
	if err != nil {
		return result(api.Failure("client.unenrolled", "Cannot record this client's device; nothing was saved.", false))
	}
	var v api.Envelope
	switch name {
	case "memory_remember":
		v = s.remember(name, c, m, raw)
	case "memory_journal_append":
		v = s.journal(name, c, m, raw)
	case "memory_name_scope":
		v = s.nameScope(name, c, m, raw)
	case "memory_move":
		v = s.move(c, m, raw)
	default:
		// Promotions record the client like every other write.
		v = api.New(m, false).WithFoundlings(foundlings.NewConfigured(m, s.foundlings)).Call(ctx, name, raw)
		if v.OK {
			s.wrote()
		}
	}
	return result(v)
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
	r, err := m.RememberIdempotent(key, in.Record)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(Receipt{SignetID: m.ID(), ID: r.ID, RecordID: r.RecordID, Durable: true, Backup: s.wrote()})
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
	if errors.Is(err, memory.ErrInvalidInput) {
		return api.Failure("input.invalid", err.Error()+"; nothing was saved.", false)
	}
	if errors.Is(err, memory.ErrStaleLabels) {
		return api.Failure("memory.stale_heads", memory.ErrStaleLabels.Error()+"; nothing was saved.", false)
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

// contextCall serves memory_context. Meaning search ranks the prompt's
// records before the signet's lock is taken, so its embedding never holds
// up other tools; the rest runs under the lock. A prompt lookup has a hard
// deadline from when the call arrives (contextDeadline): past it the hook
// gets nothing at once, and the late result is dropped without counting its
// records as delivered (02-retrieval.md, the per-prompt context).
func (s *signet) contextCall(ctx context.Context, c Client, raw []byte) *sdk.CallToolResult {
	start := time.Now()
	if s.lookups != nil {
		// Embedding waits while a prompt lookup is waiting or running.
		s.lookups.Add(1)
		defer s.lookups.Add(-1)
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
	var vec meaning
	if in.Event == "prompt" {
		vec = s.vectorScores(ctx, in.Prompt, func(string) bool { return true })
	}
	gate := defaultGate
	if s.server != nil && s.server.gate != nil {
		gate = s.server.gate
	}
	type answer struct {
		text string
		err  error
	}
	var settled atomic.Bool
	done := make(chan answer, 1)
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil {
			if settled.CompareAndSwap(false, true) {
				done <- answer{err: errCancelled}
			}
			return
		}
		session := s.contexts.session(c, in.Session)
		r, err := memoryContextGated(s.memory, in, session, func(string) meaning { return vec }, gate)
		// Delivered only if the caller still takes the answer.
		if settled.CompareAndSwap(false, true) {
			// The notices are worked out only for an answer that is
			// delivered, so a dropped one spends no one-time line.
			if err == nil && in.Event == "start" {
				r.text = withNotices(r.text, s.startNotices(ctx, c, in))
			}
			// pre-compact delivers nothing to the session: the session start
			// that follows a compaction still lists the scopes.
			if err == nil && in.Event != "pre-compact" {
				session.delivered(r)
			}
			done <- answer{r.text, err}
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
	case a.err != nil:
		return result(api.Failure("input.invalid", a.err.Error(), false))
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: output(a.text)}}}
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

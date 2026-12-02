package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func failure(t *testing.T, text string) api.MemoryError {
	t.Helper()
	var v struct {
		OK    bool             `json:"ok"`
		Error *api.MemoryError `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil || v.OK || v.Error == nil {
		t.Fatalf("not a failure: %s", text)
	}
	return *v.Error
}

// signetRows counts what a save leaves behind: its write, history rows and
// request keys. Callers measure after the client's first save, which
// enrolls its device (a write of its own).
func signetRows(t *testing.T, database string) int {
	t.Helper()
	n := 0
	for _, table := range []string{"writes", "revisions", "journal_entries", "bounty_labels", "record_moves", "evidence_sources", "requests"} {
		n += count(t, database, table)
	}
	return n
}

// #243: an over-limit field is the caller's to fix, not an ambiguous save.
func TestRememberInputLimitsOverMCP(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	session := connect(t, h, "/mcp", writeToken)
	// The client's first save enrolls its device; the refusals below are
	// measured after it.
	receipt(t, mustText(t, session, rememberArgs("limit-request-enrolls1", "Enrolls the client.")))
	for _, f := range []struct {
		field string
		limit int
	}{{"summary", 256}, {"body", 8192}, {"reason", 1024}} {
		args := rememberArgs("limit-request-"+f.field+"-01", "Use synthetic fixtures.")
		record := args["record"].(map[string]any)
		record[f.field] = strings.Repeat("x", f.limit+1)
		before := signetRows(t, a.Database)
		r, text := call(t, session, "memory_save", args)
		e := failure(t, text)
		want := f.field + " is " + strconv.Itoa(f.limit+1) + " bytes; the limit is " + strconv.Itoa(f.limit) + " UTF-8 bytes"
		if !r.IsError || e.Code != "input.invalid" || e.Retryable || e.WriteMayHaveOccurred || e.InspectBeforeRetry || !strings.Contains(e.Message, want) {
			t.Fatalf("%s over its limit: %s", f.field, text)
		}
		if signetRows(t, a.Database) != before {
			t.Fatalf("%s over its limit wrote rows", f.field)
		}
		// Nothing was stored, so the same request_id takes corrected input.
		record[f.field] = strings.Repeat("x", f.limit)
		_, text = call(t, session, "memory_save", args)
		receipt(t, text)
	}
	// The issue's case: 363 characters of ASCII.
	args := rememberArgs("limit-request-issue-01", "Use synthetic fixtures.")
	args["record"].(map[string]any)["summary"] = strings.Repeat("s", 363)
	if e := failure(t, mustText(t, session, args)); e.Code != "input.invalid" || !strings.Contains(e.Message, "summary is 363 bytes; the limit is 256") {
		t.Fatal(e)
	}
	// 129 characters is under maxLength 256 but 258 bytes.
	args = rememberArgs("limit-request-multibyte", "Use synthetic fixtures.")
	args["record"].(map[string]any)["summary"] = strings.Repeat("é", 129)
	if e := failure(t, mustText(t, session, args)); e.Code != "input.invalid" || !strings.Contains(e.Message, "summary is 258 bytes") {
		t.Fatal(e)
	}
	args["record"].(map[string]any)["summary"] = strings.Repeat("é", 128)
	receipt(t, mustText(t, session, args))
	// Other pre-write validation, without echoing input text.
	args = rememberArgs("limit-request-kind-0001", "PRIVATE_BODY_CANARY")
	args["record"].(map[string]any)["kind"] = "unsupported"
	if text := mustText(t, session, args); failure(t, text).Code != "input.invalid" || strings.Contains(text, "PRIVATE_BODY_CANARY") {
		t.Fatal(text)
	}
	args = rememberArgs("limit-request-basis-001", "Use synthetic fixtures.")
	args["record"].(map[string]any)["basis"] = " "
	if e := failure(t, mustText(t, session, args)); e.Code != "input.invalid" || e.WriteMayHaveOccurred || !strings.Contains(e.Message, "basis") {
		t.Fatal(e)
	}
	journal := map[string]any{"request_id": "limit-journal-request-01", "entry": map[string]any{"kind": "outcome", "summary": strings.Repeat("j", 4097)}}
	_, text := call(t, session, "journal_add", journal)
	if e := failure(t, text); e.Code != "input.invalid" || e.WriteMayHaveOccurred || !strings.Contains(e.Message, "summary is 4097 bytes; the limit is 4096") {
		t.Fatal(e)
	}
}

// A save that finds another process holding the write lock waits the
// server's write wait, then refuses as store.busy with nothing saved; the
// same request_id saves once the lock is free. On 3.0 a save is one
// transaction, so 2.x's save.incomplete after a partial write can't occur.
func TestSecondWriterMakesASaveBusyThenRetries(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	session := connect(t, h, "/mcp", writeToken)
	// The client's device is enrolled by its first save.
	receipt(t, mustText(t, session, rememberArgs("busy-request-enrolls01", "Enrolls the client.")))
	// The test's own lock may wait for a brief writer (the server's upkeep
	// queues droid jobs at start); the server's save is what must be busy.
	admin, err := sql.Open("sqlite", "file:"+a.Database+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	tx, err := admin.Begin()
	if err != nil {
		t.Fatal(err)
	}
	before := signetRows(t, a.Database)
	args := rememberArgs("busy-request-00000001", "Use synthetic fixtures.")
	start := time.Now()
	e := failure(t, mustText(t, session, args))
	waited := time.Since(start)
	if e.Code != "store.busy" || !e.Retryable || e.WriteMayHaveOccurred {
		t.Fatal(e)
	}
	if waited < serverWriteWait || waited > 4*time.Second {
		t.Fatalf("waited %s for the write lock, want about %s", waited, serverWriteWait)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if signetRows(t, a.Database) != before {
		t.Fatal("a busy save left rows behind")
	}
	receipt(t, mustText(t, session, args))
}

func TestWriteSchemasStateByteLimits(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	tools, err := connect(t, h, "/mcp", writeToken).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]float64{
		"memory_save": {"record.summary": 256, "record.body": 8192, "record.reason": 1024},
		"journal_add": {"entry.kind": 64, "entry.summary": 4096},
	}
	for _, tool := range tools.Tools {
		b, _ := json.Marshal(tool.InputSchema)
		var schema map[string]any
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		for path, limit := range want[tool.Name] {
			object, field, _ := strings.Cut(path, ".")
			p := schema["properties"].(map[string]any)[object].(map[string]any)["properties"].(map[string]any)[field].(map[string]any)
			if p["maxLength"] != limit || p["minLength"] != float64(1) || !strings.Contains(p["description"].(string), "UTF-8 bytes") || !strings.Contains(p["description"].(string), "maxLength counts characters") {
				t.Fatalf("%s %s: %v", tool.Name, path, p)
			}
		}
		delete(want, tool.Name)
	}
	if len(want) != 0 {
		t.Fatalf("tools missing: %v", want)
	}
}

func mustText(t *testing.T, session *sdk.ClientSession, args map[string]any) string {
	t.Helper()
	_, text := call(t, session, "memory_save", args)
	return text
}

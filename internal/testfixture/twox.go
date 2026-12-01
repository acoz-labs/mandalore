package testfixture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/go-webauthn/webauthn/webauthn"
)

// TwoXServer is a synthetic, stopped 2.x server: its configuration, state
// directory and signet checkouts, each pushed to a bare remote. Every value
// is synthetic.
type TwoXServer struct {
	Config, StateDir, Listen string
	Signets                  map[string]TwoXSignet
}

// TwoXSignet is one signet of a TwoXServer.
type TwoXSignet struct {
	Slug, Root, SignetID, DeviceID, RemoteDir string
}

// twoXFixtures are the released format 2 signets the server's signets start
// from; the second signet of a server starts from the second fixture.
var twoXFixtures = []string{"format2", "v2.2.0/format2"}

func compatDir(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "memory", "testdata", "compat", filepath.FromSlash(name))
}

// NewTwoXServer builds a 2.x server with one or two signets. Each signet
// holds every object a migration maps: schema 1 and 2 revisions, sources,
// devices, both kinds of journal entry, labels, visibility events, moves
// and canon and legacy registrations. It also holds what only a second
// clone makes: content, visibility, move, label and registration
// conflicts, and a revision recorded with a non-UTC offset. The checkout
// has no .mandalore folder unless keepLocal is set.
func NewTwoXServer(t testing.TB, keepLocal bool, slugs ...string) TwoXServer {
	t.Helper()
	if len(slugs) == 0 || len(slugs) > len(twoXFixtures) {
		t.Fatal("NewTwoXServer takes one or two slugs")
	}
	base := t.TempDir()
	srv := TwoXServer{StateDir: filepath.Join(base, "state"), Signets: map[string]TwoXSignet{}}
	type signetConfig struct {
		Slug     string `json:"slug"`
		Root     string `json:"root"`
		SignetID string `json:"signet_id"`
		DeviceID string `json:"device_id"`
		Remote   string `json:"remote"`
	}
	var configs []signetConfig
	for i, slug := range slugs {
		root := filepath.Join(base, slug, "signet")
		if err := os.CopyFS(root, os.DirFS(compatDir(twoXFixtures[i]))); err != nil {
			t.Fatal(err)
		}
		store, err := memory.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		devices, err := store.DeviceIDs()
		if err != nil || len(devices) == 0 {
			t.Fatal("fixture has no device", err)
		}
		device := devices[0]
		extend(t, root, device, store.Signet.ID)
		if !keepLocal {
			if err := os.RemoveAll(filepath.Join(root, ".mandalore")); err != nil {
				t.Fatal(err)
			}
		}
		remote := filepath.Join(base, slug, "remote.git")
		Git(t, root, "init", "--initial-branch=main")
		Git(t, root, "add", "-A")
		Git(t, root, "commit", "-m", "Synthetic 2.x signet")
		Git(t, base, "init", "--bare", "--initial-branch=main", remote)
		Git(t, root, "push", "file://"+remote, "main")
		srv.Signets[slug] = TwoXSignet{Slug: slug, Root: root, SignetID: store.Signet.ID, DeviceID: device, RemoteDir: remote}
		configs = append(configs, signetConfig{slug, root, store.Signet.ID, device, "file://" + remote})
		putJSON(t, filepath.Join(srv.StateDir, "signets", slug, "backup.json"), map[string]any{"state": "pushed", "remote": "current", "pending_push": false})
		putJSON(t, filepath.Join(srv.StateDir, "signets", slug, "devices.json"), map[string]string{
			"inst-synthetic-" + slug: device, "client-dcr-synthetic": device, "local": device})
		putJSON(t, filepath.Join(srv.StateDir, "signets", slug, "migration.json"), map[string]any{
			"schema_version": 1, "slug": slug, "server_device_id": device, "lost_devices": []string{}, "pushed": true})
	}
	putJSON(t, filepath.Join(srv.StateDir, "oauth.json"), syntheticOAuth(slugs))
	srv.Config = filepath.Join(base, "server.json")
	// A port nothing listens on: the stopped server's.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	srv.Listen = "127.0.0.1:" + port
	putJSON(t, srv.Config, map[string]any{
		"listen": srv.Listen, "public_url": "http://localhost:" + port, "state_dir": srv.StateDir,
		"owner": map[string]string{"name": "Synthetic owner"}, "signets": configs})
	return srv
}

func putJSON(t testing.TB, path string, v any) {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// syntheticOAuth is a version 2 oauth.json: a DCR client and a metadata
// document client, their installations and grants, live tokens, an owner
// passkey and a pending enrollment link. Secrets are hashes, as 2.x keeps
// them.
func syntheticOAuth(slugs []string) map[string]any {
	// An hour ago, so the tokens are live when a test serves them.
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	grants := map[string]string{}
	for _, slug := range slugs {
		grants[slug] = "read-write"
	}
	return map[string]any{
		"version": 2,
		"clients": map[string]any{
			"client-dcr-synthetic":                     map[string]any{"id": "client-dcr-synthetic", "name": "Synthetic DCR client", "kind": "claude.ai", "redirect_uris": []string{"https://claude.ai/api/mcp/auth_callback"}, "registered": at},
			"https://client.example.com/metadata.json": map[string]any{"id": "https://client.example.com/metadata.json", "name": "Synthetic document client", "kind": "claude-code", "redirect_uris": []string{"http://127.0.0.1/callback"}, "metadata_document": true, "registered": at},
		},
		"installations": map[string]any{
			"inst-dcr-synthetic": map[string]any{"id": "inst-dcr-synthetic", "client": "client-dcr-synthetic", "grants": grants, "first_seen": at, "last_used": at.Add(time.Hour), "label": "Synthetic laptop"},
			"inst-synthetic-doc": map[string]any{"id": "inst-synthetic-doc", "client": "https://client.example.com/metadata.json", "grants": map[string]string{slugs[0]: "read"}, "first_seen": at, "last_used": at, "hint": "Synthetic browser"},
		},
		"tokens": map[string]any{
			hashOf("synthetic-access"):  map[string]any{"kind": "access", "client": "client-dcr-synthetic", "installation": "inst-dcr-synthetic", "signet": slugs[0], "family": "family-a", "scope": "read-write", "expires": at.Add(24 * time.Hour)},
			hashOf("synthetic-refresh"): map[string]any{"kind": "refresh", "client": "client-dcr-synthetic", "installation": "inst-dcr-synthetic", "signet": slugs[0], "family": "family-a", "scope": "read-write", "expires": at.Add(30 * 24 * time.Hour)},
			hashOf("synthetic-rotated"): map[string]any{"kind": "refresh", "client": "https://client.example.com/metadata.json", "installation": "inst-synthetic-doc", "signet": slugs[0], "family": "family-b", "scope": "read", "expires": at.Add(30 * 24 * time.Hour), "used": true},
		},
		"owner": map[string]any{
			"user_id":     []byte("synthetic-owner-handle"),
			"credentials": []webauthn.Credential{{ID: []byte("synthetic-credential"), PublicKey: []byte("synthetic-public-key"), AttestationType: "none"}},
			"enrollment":  hashOf("synthetic-enrollment-link"), "enrollment_expires": at.Add(10 * time.Minute),
		},
	}
}

// extend adds, through the 2.x engine, what the fixture lacks, then the
// documents a second clone would have made.
func extend(t testing.TB, root, device, signetID string) {
	t.Helper()
	session := "synthetic-transport-session"
	author := memory.Authorship{DeviceID: device, Actor: "Synthetic actor", Harness: "synthetic"}
	svc, err := memory.OpenService(root, author)
	if err != nil {
		t.Fatal(err)
	}
	mcp := author
	mcp.SessionID = &session
	viaMCP, err := svc.As(mcp)
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	blank := author
	blank.Model, blank.SessionID = &empty, &empty
	viaBlank, err := svc.As(blank)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	garden := memory.Scope{Kind: "project", ID: "garden"}
	bank := memory.Scope{Kind: "account", ID: "bank"}
	first, err := viaMCP.Remember(memory.Write{Kind: "decision", Summary: "Garden uses raised beds", Body: "Cedar beds.", Basis: "observation", Reason: "planned", Scope: &garden})
	must(err)
	second, err := svc.Remember(memory.Write{Kind: "decision", Summary: "Garden uses raised beds, 1.2 m wide", Body: "Cedar beds, 1.2 m.", Basis: "observation", Reason: "measured", Scope: &garden, RecordID: first.RecordID, Supersedes: []string{first.ID}})
	must(err)
	// 2.x accepts an empty model and session; they must stay empty strings.
	_, err = viaBlank.AppendJournal("note", "Recorded with an empty model", nil)
	must(err)
	bankFact, err := svc.Remember(memory.Write{Kind: "fact", Summary: "Bank branch closes Fridays", Body: "Early close.", Basis: "observation", Reason: "seen", Scope: &bank})
	must(err)
	misfiled, err := svc.Remember(memory.Write{Kind: "fact", Summary: "Seed order arrives in March", Body: "Heirloom seeds.", Basis: "observation", Reason: "ordered", Scope: &bank})
	must(err)
	label, err := svc.NameScope(memory.ScopeLabelWrite{Scope: garden, Name: "Garden", Description: "The vegetable garden.", Reason: "named"})
	must(err)
	_, err = svc.NameScope(memory.ScopeLabelWrite{Scope: garden, Name: "Kitchen garden", Description: "The vegetable garden.", Reason: "renamed", Supersedes: []string{label.ID}})
	must(err)
	_, err = svc.AppendJournal("note", "Built the raised beds", &garden)
	must(err)
	_, err = svc.AppendJournal("note", "Synthetic unscoped entry", nil)
	must(err)
	heads := func(recordID string) ([]string, []string) {
		h, err := svc.VisibilityHistory(recordID, 0, 10)
		must(err)
		return h.State.ContentHeads, h.State.VisibilityHeads
	}
	c, v := heads(bankFact.RecordID)
	_, err = svc.ChangeVisibility(t.Context(), "withdraw", memory.VisibilityWrite{RecordID: bankFact.RecordID, ContentHeads: c, VisibilityHeads: v, Reason: "outdated"})
	must(err)
	c, v = heads(bankFact.RecordID)
	_, err = svc.ChangeVisibility(t.Context(), "restore", memory.VisibilityWrite{RecordID: bankFact.RecordID, ContentHeads: c, VisibilityHeads: v, Reason: "still true"})
	must(err)
	_, err = svc.Move(memory.MoveWrite{RecordID: misfiled.RecordID, Scope: garden, ContentHeads: []string{misfiled.ID}, MoveHeads: []string{}, Reason: "misfiled"})
	must(err)
	// A correction after the restore carries visibility references.
	c, _ = heads(bankFact.RecordID)
	_, err = svc.Remember(memory.Write{Kind: "fact", Summary: "Bank branch closes Fridays at noon", Body: "Noon close.", Basis: "observation", Reason: "checked", Scope: &bank, RecordID: bankFact.RecordID, Supersedes: c})
	must(err)
	// A legacy local reference: promoted from, then disconnected.
	pin := memory.SourcePin{Algorithm: "sha256", Value: hashOf("synthetic notes")}
	local, err := svc.WriteFoundling(memory.FoundlingWrite{Name: "Synthetic notes", Description: "A folder of synthetic notes.", Source: memory.FoundlingSource{Kind: "local", Locator: "synthetic-notes"}, Pin: pin, State: "active", Reason: "added"})
	must(err)
	origin := &memory.ExternalOrigin{FoundlingID: local.FoundlingID, RegistrationRevisionID: local.ID, SourceIdentity: local.Source, SourcePin: local.Pin,
		RelativeLocator: "notes/seeds.md", ContentSHA256: hashOf("seed notes"), OriginalAuthor: "Synthetic author"}
	_, err = svc.RememberFromFoundling(memory.Write{Kind: "fact", Summary: "Seeds come from the co-op", Body: "Heirloom seeds.", Basis: "import", Reason: "promoted", ExternalOrigin: origin, Scope: &garden}, func() error { return nil })
	must(err)
	_, err = svc.WriteFoundling(memory.FoundlingWrite{FoundlingID: local.FoundlingID, Name: local.Name, Description: local.Description, Source: local.Source, Pin: local.Pin, State: "disconnected", Supersedes: []string{local.ID}, Reason: "folder gone"})
	must(err)

	// What a second clone wrote before the two synced.
	now := func(offset time.Duration) string { return time.Now().UTC().Add(offset).Format(time.RFC3339Nano) }
	put := func(rel string, v any) {
		raw, err := json.MarshalIndent(v, "", "  ")
		must(err)
		p := filepath.Join(root, filepath.FromSlash(rel))
		must(os.MkdirAll(filepath.Dir(p), 0700))
		must(os.WriteFile(p, append(raw, '\n'), 0600))
	}
	// A content conflict, recorded with an offset rather than UTC.
	plus2 := time.Now().In(time.FixedZone("", 2*3600)).Format(time.RFC3339Nano)
	clone := second
	clone.ID, clone.Body, clone.Supersedes, clone.RecordedAt, clone.EffectiveFrom = memory.NewID("revision"), "Pine beds.", []string{first.ID}, plus2, plus2
	clone.ChangeReason = "corrected on another clone"
	put("memory/records/"+clone.RecordID+"/"+clone.ID+".json", clone)
	// A visibility conflict: two decisions on the same heads.
	for _, action := range []string{"withdraw", "restore"} {
		e := memory.VisibilityEvent{Version: 1, ID: memory.NewID("visibility"), RecordID: misfiled.RecordID, Action: action, Observed: []string{misfiled.ID}, Parents: []string{}, Reason: "clone decision", RecordedAt: now(time.Second), Authorship: author}
		put("memory/visibility/"+e.RecordID+"/"+e.ID+".json", e)
	}
	// A move conflict: a second move from the same heads.
	m := memory.RecordMove{Version: 1, ID: memory.NewID("move"), RecordID: misfiled.RecordID, Scope: memory.Scope{Kind: "task", ID: "seed-order"}, Observed: []string{misfiled.ID}, Parents: []string{}, Reason: "filed on another clone", RecordedAt: now(2 * time.Second), Authorship: author}
	put("memory/moves/"+m.RecordID+"/"+m.ID+".json", m)
	// A label conflict: a second name with no predecessor.
	l := memory.ScopeLabel{Version: 1, ID: memory.NewID("label"), Scope: bank, Name: "Bank", Description: "Accounts.", RecordedAt: now(3 * time.Second), Authorship: author, Supersedes: []string{}, ChangeReason: "named on another clone"}
	put(memory.CanonicalLabelPath(l), l)
	l2 := l
	l2.ID, l2.Name, l2.ChangeReason = memory.NewID("label"), "Banking", "named on a third clone"
	put(memory.CanonicalLabelPath(l2), l2)
	// A registration with two heads: two revisions of one root.
	regs, err := svc.FoundlingsPage(0, 50)
	must(err)
	if len(regs.Items) == 0 {
		t.Fatal("fixture has no foundling")
	}
	history, err := svc.FoundlingHistoryPage(regs.Items[0].FoundlingID, 0, 50)
	must(err)
	var root0 memory.FoundlingRegistration
	for _, r := range history.Items {
		if len(r.Supersedes) == 0 {
			root0 = r
		}
	}
	for i, note := range []string{"first clone", "second clone"} {
		r := root0
		r.ID, r.Supersedes, r.RecordedAt, r.Authorship = memory.NewID("registration"), []string{root0.ID}, now(time.Duration(4+i)*time.Second), author
		r.Description, r.ChangeReason = root0.Description+" ("+note+")", "described on the "+note
		put("foundlings/registrations/"+r.FoundlingID+"/"+r.ID+".json", r)
	}
	reopened, err := memory.Open(root)
	must(err)
	must(reopened.Validate())
	_ = signetID
}

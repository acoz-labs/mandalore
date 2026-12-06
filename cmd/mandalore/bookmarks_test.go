package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

const bookmarkExport = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<TITLE>Bookmarks</TITLE><H1>Bookmarks</H1>
<DL><p>
  <DT><H3>Orchard</H3>
  <DL><p>
    <DT><A HREF="https://example.com/pruning/" TAGS="winter">Pruning</A>
    <DD>Cut to an outward bud.
    <DT><A HREF="https://EXAMPLE.com/pruning">Pruning again</A>
    <DT><A HREF="javascript:void(0)">Bookmarklet</A>
    <DT><A HREF="https://user:pw@example.org/private">Private</A>
  </DL><p>
  <DT><A HREF="http://example.org/grafting">Grafting</A>
</DL><p>
`

// trapNetwork fails the test on any name lookup or outbound connection
// the process makes through Go's resolver or HTTP client while it runs.
func trapNetwork(t *testing.T) {
	t.Helper()
	trap := errors.New("test: the network was used")
	resolver, transport := net.DefaultResolver, http.DefaultTransport.(*http.Transport).DialContext
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		t.Errorf("resolved through %s %s", network, address)
		return nil, trap
	}}
	http.DefaultTransport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		t.Errorf("dialled %s %s", network, address)
		return nil, trap
	}
	t.Cleanup(func() {
		net.DefaultResolver = resolver
		http.DefaultTransport.(*http.Transport).DialContext = transport
	})
}

// A synthetic export imports through the command with the network
// trapped (acceptance 3): bookmarks only, other schemes and user info
// skipped and counted, duplicates once, one citing record; a second run
// reuses the bookmarks.
func TestImportBookmarksCommand(t *testing.T) {
	s := testfixture.NewServerSignet(t, "bookmarks")
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": s.Database, "signet_id": s.SignetID}}})
	dir := t.TempDir()
	config, export := filepath.Join(dir, "config.json"), filepath.Join(dir, "synthetic-bookmarks.html")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(export, []byte(bookmarkExport), 0600); err != nil {
		t.Fatal(err)
	}
	nameOrchard(t, s.Database, s.DeviceID)
	trapNetwork(t)
	cli := func(args ...string) (int, map[string]any) {
		var out, errout bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &out, &errout)
		var v map[string]any
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatalf("%v: not JSON: %s", args, out.String())
		}
		return code, v
	}
	code, v := cli("chaincode", "import-bookmarks", "--config", config, "--bounty", "project:orchard", export)
	r, _ := v["result"].(map[string]any)
	if code != 0 || r["created"] != float64(2) || r["duplicates"] != float64(1) || asJSON(r["skipped"]) != `{"scheme":1,"user info":1}` {
		t.Fatalf("import: %d %v", code, v)
	}
	code, v = cli("chaincode", "import-bookmarks", "--config", config, "--bounty", "project:orchard", export)
	if again := v["result"].(map[string]any); code != 0 || again["reused"] != float64(2) || again["created"] != float64(0) {
		t.Fatalf("again: %d %v", code, v)
	}
	store, err := memory.OpenDB(s.Database, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.DB().Meta(context.Background(), "server_device_id")
	store.Close()
	if err != nil {
		t.Fatal(err)
	}
	m, err := memory.OpenServiceDB(s.Database, memory.Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	page, err := m.Typed().HistoryPage(r["record_id"].(string), 0, 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].Summary != "Bookmarks imported from synthetic-bookmarks.html on "+page.Items[0].RecordedAt[:10] || strings.Contains(page.Items[0].Body, dir) {
		t.Fatalf("record %+v %v", page.Items, err)
	}
	cites, err := m.Typed().CitationsPage(r["revision_id"].(string), false, 0, 20)
	if err != nil || cites.Count != 2 {
		t.Fatalf("citations %+v %v", cites, err)
	}
	for _, args := range [][]string{
		{"chaincode", "import-bookmarks", "--config", config, export},
		{"chaincode", "import-bookmarks", "--config", config, "--bounty", "global:x", export},
		{"chaincode", "import-bookmarks", "--config", config, "--bounty", "project:orchard"},
		{"chaincode", "import-bookmarks", "--config", config, "--bounty", "project:orchard", filepath.Join(dir, "missing.html")},
		{"chaincode", "export"},
		{"chaincode", "import-bookmarks", "--config", config, "--bounty", "project:orchard", dir},
	} {
		if code, v := cli(args...); code == 0 || v["ok"] != false || strings.Contains(asJSON(v), dir) {
			t.Errorf("%v succeeded or named the path: %v", args, v)
		}
	}
}

func asJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// nameOrchard names the bounty the import goes into (#389: an unnamed
// bounty refuses it).
func nameOrchard(t *testing.T, database, device string) {
	t.Helper()
	m, err := memory.OpenServiceDB(database, memory.Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.NameScope(memory.ScopeLabelWrite{Scope: memory.Scope{Kind: "project", ID: "orchard"}, Name: "Orchard", Description: "Fruit trees.", Reason: "Named in a synthetic test"}); err != nil {
		t.Fatal(err)
	}
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// adoptConfig is a one-signet configuration with server.db created and a
// configured folder root for the source "notes".
func adoptConfig(t *testing.T) Config {
	t.Helper()
	c := testConfig(t, testfixture.NewServerSignet(t, "adopt"))
	st, err := serverdb.Create(bg, c.ServerDB())
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	root := t.TempDir()
	c.Signets[0].Adoption = &AdoptionConfig{Sources: map[string]AdoptionSourceConfig{"notes": {Root: root}}}
	return c
}

func TestAdoptAddChecksEachAdapter(t *testing.T) {
	c := adoptConfig(t)
	add := func(in AdoptAddInput) error {
		if in.Name == "" {
			in.Name = "Synthetic"
		}
		if in.Description == "" {
			in.Description = "Synthetic source"
		}
		_, err := AdoptAdd(c, "", in, time.Now())
		return err
	}
	commit := strings.Repeat("a", 40)
	for _, in := range []AdoptAddInput{
		{ID: "canon-signet", Adapter: "signet2", Locator: "https://git.example.com/team/signet.git", ExpectedSignetID: "signet-example"},
		{ID: "pinned-docs", Adapter: "git", Locator: "git@git.example.com:team/docs.git", Pin: commit},
		{ID: "notes", Adapter: "folder"},
		{ID: "pushed", Adapter: "push"},
	} {
		if err := add(in); err != nil {
			t.Fatalf("%s: %v", in.ID, err)
		}
	}
	for name, in := range map[string]AdoptAddInput{
		"duplicate ID":            {ID: "pushed", Adapter: "push"},
		"bad ID":                  {ID: "Bad_ID", Adapter: "push"},
		"unknown adapter":         {ID: "other-a", Adapter: "ftp"},
		"git in canon":            {ID: "other-b", Adapter: "git", Mode: "canon", Locator: "https://git.example.com/a.git", Pin: commit},
		"git without pin":         {ID: "other-c", Adapter: "git", Locator: "https://git.example.com/a.git"},
		"short pin":               {ID: "other-d", Adapter: "git", Locator: "https://git.example.com/a.git", Pin: "abc123"},
		"credential in locator":   {ID: "other-e", Adapter: "git", Locator: "https://user:secret@git.example.com/a.git", Pin: commit},
		"user in https locator":   {ID: "other-f", Adapter: "git", Locator: "https://token@git.example.com/a.git", Pin: commit},
		"query in locator":        {ID: "other-g", Adapter: "git", Locator: "https://git.example.com/a.git?token=x", Pin: commit},
		"local path locator":      {ID: "other-h", Adapter: "git", Locator: "/srv/repos/a.git", Pin: commit},
		"file locator":            {ID: "other-i", Adapter: "git", Locator: "file:///srv/repos/a.git", Pin: commit},
		"ext locator":             {ID: "other-j", Adapter: "git", Locator: "ext::sh -c touch% /tmp/x", Pin: commit},
		"signet2 without ID":      {ID: "other-k", Adapter: "signet2", Locator: "https://git.example.com/a.git"},
		"signet2 bad branch":      {ID: "other-l", Adapter: "signet2", Locator: "https://git.example.com/a.git", ExpectedSignetID: "signet-x", Branch: "-x"},
		"folder without root":     {ID: "other-m", Adapter: "folder"},
		"folder with locator":     {ID: "notes", Adapter: "folder", Locator: "https://git.example.com/a.git"},
		"push with pin":           {ID: "other-n", Adapter: "push", Pin: strings.Repeat("b", 64)},
		"name on two lines":       {ID: "other-o", Adapter: "push", Name: "two\nlines"},
		"leading-dash ssh host":   {ID: "other-p", Adapter: "git", Locator: "ssh://-oProxyCommand=x/a.git", Pin: commit},
		"traversal in https path": {ID: "other-q", Adapter: "git", Locator: "https://git.example.com/a/../b.git", Pin: commit},
		"dash ssh user":           {ID: "other-r", Adapter: "git", Locator: "ssh://-oProxyCommand=touch@git.example.com/a.git", Pin: commit},
		"escaped ssh user":        {ID: "other-s", Adapter: "git", Locator: "ssh://user%0a@git.example.com/a.git", Pin: commit},
		"port out of range":       {ID: "other-t", Adapter: "git", Locator: "https://git.example.com:99999/a.git", Pin: commit},
		"NUL in path":             {ID: "other-u", Adapter: "git", Locator: "https://git.example.com/a%00.git", Pin: commit},
		"ssh password":            {ID: "other-v", Adapter: "git", Locator: "ssh://git:pw@git.example.com/a.git", Pin: commit},
	} {
		if err := add(in); err == nil {
			t.Errorf("%s: added", name)
		}
	}
	list, err := AdoptList(c, "", nil)
	if err != nil || len(list) != 4 {
		t.Fatalf("%v %v", list, err)
	}
	for _, s := range list {
		if s.Adapter == "folder" && (s.Mode != "legacy" || s.Pin != "") || s.Adapter == "signet2" && s.Branch != "main" || !s.InContext || s.State != "active" {
			t.Errorf("listed %+v", s)
		}
	}
}

// A push source's token is printed once and stored only as its hash; it
// is revoked when the source is removed.
func TestPushTokenStoredHashedAndRevokedOnRemoval(t *testing.T) {
	c := adoptConfig(t)
	r, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic push source", Adapter: "push"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.IngestToken, IngestTokenPrefix) || len(r.IngestToken) < 40 || r.IngestPath != "/ingest/pushed" {
		t.Fatalf("receipt %+v", r)
	}
	raw, err := os.ReadFile(c.ServerDB())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), r.IngestToken) || strings.Contains(string(raw), strings.TrimPrefix(r.IngestToken, IngestTokenPrefix)) {
		t.Fatal("server.db holds the raw token")
	}
	st, err := serverdb.Open(bg, c.ServerDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if slug, src, err := st.IngestToken(bg, hashSecret(r.IngestToken)); err != nil || slug != "a" || src != "pushed" {
		t.Fatalf("lookup: %s %s %v", slug, src, err)
	}
	signet, err := os.ReadFile(c.Signets[0].Database)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(signet), hashSecret(r.IngestToken)) || strings.Contains(string(signet), r.IngestToken) {
		t.Fatal("the signet holds the token or its hash")
	}
	removed, err := AdoptRemove(c, "", "pushed")
	if err != nil || removed.TokensRevoked != 1 {
		t.Fatalf("%+v %v", removed, err)
	}
	if _, _, err := st.IngestToken(bg, hashSecret(r.IngestToken)); err != serverdb.ErrNoIngestToken {
		t.Fatalf("a removed source's token still resolves: %v", err)
	}
	if _, err := AdoptRemove(c, "", "pushed"); err == nil {
		t.Fatal("removed twice")
	}
}

// Removal deletes every item of the source in one step and keeps the
// source's settings history.
func TestAdoptRemoveDeletesItems(t *testing.T) {
	c := adoptConfig(t)
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic", Adapter: "push"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	store, err := memory.OpenDB(c.Signets[0].Database, memory.DBOptions{Via: "mcp"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := adoption.Open(store, c.Signets[0].Database+".local", adoption.DefaultLimits, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Batch(bg, "pushed", []adoption.Item{{ExternalID: "a", Kind: "document", Title: "A", Text: "apple"},
		{ExternalID: "b", Kind: "fact", Title: "B", Text: "birch"}}, nil); err != nil {
		t.Fatal(err)
	}
	r.Close()
	store.Close()
	removed, err := AdoptRemove(c, "", "pushed")
	if err != nil || removed.ItemsDeleted != 2 {
		t.Fatalf("%+v %v", removed, err)
	}
	db, err := sql.Open("sqlite", "file:"+c.Signets[0].Database+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for q, want := range map[string]int{
		"SELECT count(*) FROM adopted_items":                                        0,
		"SELECT count(*) FROM search_items WHERE class = 'adopted'":                 0,
		"SELECT count(*) FROM item_ids WHERE type = 'adopted'":                      0,
		"SELECT count(*) FROM adoption_source_revisions WHERE source_id = 'pushed'": 2,
		"SELECT count(*) FROM adoption_sources WHERE state = 'removed'":             1,
	} {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d (%v), want %d", q, n, err, want)
		}
	}
}

func TestAdoptRepin(t *testing.T) {
	c := adoptConfig(t)
	commit := strings.Repeat("a", 40)
	for _, in := range []AdoptAddInput{
		{ID: "pinned-docs", Name: "Docs", Description: "Synthetic", Adapter: "git", Locator: "https://git.example.com/docs.git", Pin: commit},
		{ID: "notes", Name: "Notes", Description: "Synthetic", Adapter: "folder", Pin: strings.Repeat("c", 64)},
	} {
		if _, err := AdoptAdd(c, "", in, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	next := strings.Repeat("b", 64)
	s, err := AdoptRepin(c, "", "pinned-docs", AdoptRepinInput{Pin: next})
	if err != nil || s.Pin != next || s.PinAlgorithm != "git-sha256" {
		t.Fatalf("%+v %v", s, err)
	}
	off := false
	s, err = AdoptRepin(c, "", "notes", AdoptRepinInput{ClearPin: true, InContext: &off})
	if err != nil || s.Pin != "" || s.InContext {
		t.Fatalf("%+v %v", s, err)
	}
	for name, in := range map[string]AdoptRepinInput{
		"nothing":            {},
		"clear a git pin":    {ClearPin: true},
		"pin and clear":      {Pin: commit, ClearPin: true},
		"digest as a commit": {Pin: "xyz"},
	} {
		if _, err := AdoptRepin(c, "", "pinned-docs", in); err == nil {
			t.Errorf("%s: repinned", name)
		}
	}
	if _, err := AdoptRepin(c, "", "missing", AdoptRepinInput{Resume: true}); err == nil {
		t.Error("repinned an unknown source")
	}
}

func TestAdoptionConfigRoots(t *testing.T) {
	c := adoptConfig(t)
	c.Signets[0].Adoption.Sources["inside"] = AdoptionSourceConfig{Root: filepath.Join(filepath.Dir(c.Signets[0].Database), "docs")}
	if err := c.Validate(); err == nil {
		t.Fatal("a root inside the signet's folder was accepted")
	}
	c = adoptConfig(t)
	c.Signets[0].Adoption.Sources["notes"] = AdoptionSourceConfig{Root: "/srv/notes", HTTPSTokenUser: "x-access-token"}
	if err := c.Validate(); err == nil {
		t.Fatal("a token user without a token variable was accepted")
	}
	c.Signets[0].Adoption.Sources["notes"] = AdoptionSourceConfig{HTTPSTokenEnv: "lower"}
	if err := c.Validate(); err == nil {
		t.Fatal("a bad variable name was accepted")
	}
	c.Signets[0].Adoption.Sources["notes"] = AdoptionSourceConfig{HTTPSTokenEnv: "DOCS_TOKEN", HTTPSTokenUser: "oauth2"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Signets[0].Legacy = map[string]string{"legacy-notes": "/srv/legacy"}
	if got := c.Signets[0].adoptionSource("legacy-notes").Root; got != "/srv/legacy" {
		t.Fatalf("a 2.x legacy root isn't the source's root: %q", got)
	}
}

// A push source whose token can't be stored isn't added, so no source is
// left without a token (#349 PR 1 review).
func TestPushSourceNotAddedWithoutItsToken(t *testing.T) {
	c := adoptConfig(t)
	if err := os.Remove(c.ServerDB()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.ServerDB(), 0o700); err != nil { // server.db unusable
		t.Fatal(err)
	}
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic", Adapter: "push"}, time.Now()); err == nil {
		t.Fatal("added without a token store")
	}
	list, err := AdoptList(c, "", nil)
	if err != nil || len(list) != 0 {
		t.Fatalf("a source was left: %v %v", list, err)
	}
}

func TestAdoptionRootsAvoidEverySignetAndTheStateDirectory(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "one"), testfixture.NewServerSignet(t, "two"))
	c.Signets[0].Adoption = &AdoptionConfig{Sources: map[string]AdoptionSourceConfig{"notes": {Root: filepath.Join(filepath.Dir(c.Signets[1].Database), "docs")}}}
	if err := c.Validate(); err == nil {
		t.Fatal("a root inside another signet's folder was accepted")
	}
	c.Signets[0].Adoption = &AdoptionConfig{Sources: map[string]AdoptionSourceConfig{"notes": {Root: c.StateDir}}}
	if err := c.Validate(); err == nil {
		t.Fatal("the state directory was accepted as a root")
	}
}

// The running server pulls a configured folder source on its schedule,
// and picks up a change on a later pull.
func TestServerPullsAFolderSource(t *testing.T) {
	c := adoptConfig(t)
	root := c.Signets[0].Adoption.Sources["notes"].Root
	if err := os.WriteFile(filepath.Join(root, "plan.md"), []byte("# Orchard plan\n\nPrune in winter.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "notes", Name: "Notes", Description: "Synthetic notes", Adapter: "folder", Mode: "canon"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.CanonRefreshMinutes = 1
	tm := fastTiming
	tm.adopt = 20 * time.Millisecond
	s, err := newServer(c, &syncBuffer{}, tm)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, bg, s)
	waitItems := func(want string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var body string
			err := s.signets["/mcp"].pulls.Store.DB().Reader().QueryRow("SELECT body FROM adopted_items WHERE source_id = 'notes' AND external_id = 'plan.md'").Scan(&body)
			if err == nil && strings.Contains(body, want) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("the server never adopted %q", want)
	}
	waitItems("Prune in winter")
	if err := os.WriteFile(filepath.Join(root, "plan.md"), []byte("# Orchard plan\n\nPrune in late winter.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A canon folder pulls again once its interval passes; Sync stands in
	// for the next scheduled pull rather than waiting a minute.
	for {
		_, err := s.signets["/mcp"].pulls.Sync(bg, "notes")
		if err == nil {
			break
		}
		if !errors.Is(err, adoption.ErrBusy) { // the first pull may still be finishing
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitItems("late winter")
}

// The SSH settings (#364): set together, never beside a token variable,
// clean absolute paths SSH reads literally, outside every signet's folder,
// the state directory and every adoption root.
func TestAdoptionConfigSSHSettings(t *testing.T) {
	keys := t.TempDir()
	good := AdoptionSourceConfig{SSHKeyFile: filepath.Join(keys, "deploy"), SSHKnownHosts: filepath.Join(keys, "known_hosts")}
	c := adoptConfig(t)
	c.Signets[0].Adoption.Sources["docs"] = good
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]func(c Config) AdoptionSourceConfig{
		"key alone":         func(Config) AdoptionSourceConfig { return AdoptionSourceConfig{SSHKeyFile: good.SSHKeyFile} },
		"known hosts alone": func(Config) AdoptionSourceConfig { return AdoptionSourceConfig{SSHKnownHosts: good.SSHKnownHosts} },
		"with a token variable": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: good.SSHKeyFile, SSHKnownHosts: good.SSHKnownHosts, HTTPSTokenEnv: "DOCS_TOKEN"}
		},
		"relative": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: "deploy", SSHKnownHosts: good.SSHKnownHosts}
		},
		"a space": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: good.SSHKeyFile + " x", SSHKnownHosts: good.SSHKnownHosts}
		},
		"a percent token": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: good.SSHKeyFile, SSHKnownHosts: good.SSHKnownHosts + "%h"}
		},
		"a tilde": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: "~/deploy", SSHKnownHosts: good.SSHKnownHosts}
		},
		"not clean": func(Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: keys + "/../deploy", SSHKnownHosts: good.SSHKnownHosts}
		},
		"inside the signet's folder": func(c Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: filepath.Join(filepath.Dir(c.Signets[0].Database), "deploy"), SSHKnownHosts: good.SSHKnownHosts}
		},
		"inside the state directory": func(c Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: good.SSHKeyFile, SSHKnownHosts: filepath.Join(c.StateDir, "known_hosts")}
		},
		"inside an adoption root": func(c Config) AdoptionSourceConfig {
			return AdoptionSourceConfig{SSHKeyFile: filepath.Join(c.Signets[0].Adoption.Sources["notes"].Root, "deploy"), SSHKnownHosts: good.SSHKnownHosts}
		},
	} {
		c := adoptConfig(t)
		c.Signets[0].Adoption.Sources["docs"] = src(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A 2.x legacy root protects too.
	c = adoptConfig(t)
	legacy := t.TempDir()
	c.Signets[0].Legacy = map[string]string{"old": legacy}
	c.Signets[0].Adoption.Sources["docs"] = AdoptionSourceConfig{SSHKeyFile: filepath.Join(legacy, "deploy"), SSHKnownHosts: good.SSHKnownHosts}
	if err := c.Validate(); err == nil {
		t.Error("a key inside a legacy root was accepted")
	}
	// The adapters get the settings and the protected directories.
	c = adoptConfig(t)
	c.Signets[0].Adoption.Sources["docs"] = good
	local := c.adoptionLocal(c.Signets[0])("docs")
	if local.SSHKeyFile != good.SSHKeyFile || local.SSHKnownHosts != good.SSHKnownHosts || len(local.Protected) < 3 {
		t.Fatalf("%+v", local)
	}
}

// adopt list and signet_status show each source's credential kind and any
// missing setting, never a path (#364).
func TestCredentialShownWithoutPaths(t *testing.T) {
	c := adoptConfig(t)
	keys := t.TempDir()
	c.Signets[0].Adoption.Sources["ssh-set"] = AdoptionSourceConfig{SSHKeyFile: filepath.Join(keys, "deploy"), SSHKnownHosts: filepath.Join(keys, "known_hosts")}
	c.Signets[0].Adoption.Sources["https-docs"] = AdoptionSourceConfig{HTTPSTokenEnv: "SYNTHETIC_DOCS_TOKEN"}
	pin := strings.Repeat("a", 40)
	for _, in := range []AdoptAddInput{
		{ID: "notes", Name: "Notes", Description: "Synthetic folder", Adapter: "folder", Mode: "canon"},
		{ID: "ssh-unset", Name: "SSH unset", Description: "Synthetic", Adapter: "git", Locator: "git@git.example.invalid:docs.git", Pin: pin},
		{ID: "ssh-set", Name: "SSH set", Description: "Synthetic", Adapter: "git", Locator: "ssh://git@git.example.invalid/docs.git", Pin: pin},
		{ID: "https-docs", Name: "HTTPS", Description: "Synthetic", Adapter: "git", Locator: "https://git.example.invalid/docs.git", Pin: pin},
	} {
		if _, err := AdoptAdd(c, "", in, time.Now()); err != nil {
			t.Fatalf("%s: %v", in.ID, err)
		}
	}
	list, err := AdoptList(c, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"notes": "none", "ssh-unset": "ssh_key ssh_key_file,ssh_known_hosts", "ssh-set": "ssh_key", "https-docs": "https_token"}
	for _, item := range list {
		got := strings.TrimSpace(item.Credential + " " + strings.Join(item.MissingSettings, ","))
		if got != want[item.ID] {
			t.Errorf("%s: %q, want %q", item.ID, got, want[item.ID])
		}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), keys) {
		t.Fatalf("adopt list names an SSH path: %s", raw)
	}

	// signet_status, on a started server (the SSH source without settings
	// is refused before Git runs; the others never reach the network
	// before the test ends, and their runs don't matter here).
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	g := s.signets["/mcp"]
	for name := range g.pulls.Adapters {
		g.pulls.Adapters[name] = idleAdapter{}
	}
	startUntilCleanup(t, context.Background(), s)
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	st := okResult(t, connect(t, h, "/mcp", readToken), "signet_status", map[string]any{})
	raw, _ = json.Marshal(st)
	if strings.Contains(string(raw), keys) {
		t.Fatalf("signet_status names an SSH path: %s", raw)
	}
	seen := 0
	for _, src := range st["adoption_sources"].([]any) {
		src := src.(map[string]any)
		got := src["credential"].(string)
		if m, ok := src["missing_settings"].([]any); ok {
			parts := []string{}
			for _, p := range m {
				parts = append(parts, p.(string))
			}
			got += " " + strings.Join(parts, ",")
		}
		if got != want[src["source_id"].(string)] {
			t.Errorf("signet_status %s: %q", src["source_id"], got)
		}
		seen++
	}
	if seen != len(want) {
		t.Fatalf("signet_status lists %d sources", seen)
	}
}

// idleAdapter reads nothing, so a test's server never fetches.
type idleAdapter struct{}

func (idleAdapter) Read(context.Context, adoption.Pull, func([]adoption.Item, int) error) (adoption.Pin, error) {
	return adoption.Pin{}, adoption.ErrUnavailable
}

package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// adoptionCheck runs the adoption-sources check for the first signet.
func adoptionCheck(t *testing.T, s *Server) *upkeep.Result {
	t.Helper()
	slug := s.config.Signets[0].Slug
	for _, task := range s.tasks() {
		if task.Name == taskAdoptionSources && task.Scope == slug {
			return task.Run(context.Background())
		}
	}
	t.Fatalf("no %s task for %s", taskAdoptionSources, slug)
	return nil
}

// The check's threshold, and what counts: three failed runs in a row of
// an active canon source the server pulls warn; two don't; a done run
// clears it; aborted and interrupted runs count neither way; push
// sources, paused and removed sources never warn. The message names no
// source; the log does.
func TestAdoptionSourcesCheck(t *testing.T) {
	c := adoptConfig(t)
	c.Signets[0].Adoption.Sources["old"] = AdoptionSourceConfig{Root: t.TempDir()}
	add := func(in AdoptAddInput) {
		t.Helper()
		in.Name, in.Description = "Synthetic "+in.ID, "Synthetic source"
		if _, err := AdoptAdd(c, "", in, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	add(AdoptAddInput{ID: "notes", Adapter: "folder", Mode: "canon"})
	add(AdoptAddInput{ID: "pushed", Adapter: "push"})
	add(AdoptAddInput{ID: "old", Adapter: "folder", Mode: "legacy"})
	logs := &syncBuffer{}
	s, err := newServer(c, logs, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	store := signetStore(t, s.signets["/mcp"])
	at := time.Now().UnixNano()
	run := func(source, state, code string) {
		t.Helper()
		at += int64(time.Second)
		r, err := store.BeginAdoptionRun(source, "full-replace", at)
		if err != nil {
			t.Fatal(err)
		}
		var counts *memory.AdoptionCounts
		if state == "done" {
			counts = &memory.AdoptionCounts{}
		}
		if err := store.EndAdoptionRun(r.RunID, state, counts, code, at+1); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want, why string) {
		t.Helper()
		r := adoptionCheck(t, s)
		if r.State != want {
			t.Fatalf("%s: %s (%s), want %s", why, r.State, r.Message, want)
		}
		if strings.Contains(r.Message, "notes") || strings.Contains(r.Message, "pushed") || strings.Contains(r.Message, "old") {
			t.Fatalf("the message names a source: %s", r.Message)
		}
	}

	expect(serverdb.HealthOK, "no runs")
	run("notes", "failed", "source.unavailable")
	run("notes", "failed", "source.unavailable")
	expect(serverdb.HealthOK, "two failures")
	run("notes", "failed", "deadline")
	expect(serverdb.HealthWarn, "three failures")
	if r := adoptionCheck(t, s); r.Message != "1 canon source failed its last 3 runs; signet_status lists each source's last run" {
		t.Fatalf("message: %s", r.Message)
	}
	if got := logs.String(); !strings.Contains(got, "canon sources failing their last 3 runs: notes (deadline, source.unavailable, source.unavailable)") ||
		strings.Count(got, "failing their last") != 1 {
		t.Fatalf("the log names the source and codes once:\n%s", got)
	}
	run("notes", "done", "")
	expect(serverdb.HealthOK, "a done run")
	if !strings.Contains(logs.String(), "no canon source is failing now") {
		t.Fatalf("no recovery log:\n%s", logs.String())
	}

	// A server stop, an abort, or a commit ended because its source was
	// paused under it isn't the source failing: the streak counts past
	// them.
	run("notes", "failed", "source.changed")
	run("notes", "failed", "interrupted")
	run("notes", "aborted", "aborted")
	run("notes", "failed", "aborted")
	run("notes", "failed", "source.changed")
	expect(serverdb.HealthOK, "two failures around an interruption and aborts")
	run("notes", "failed", "source.changed")
	expect(serverdb.HealthWarn, "three failures around an interruption and aborts")

	// A push source's failures are its client's, and a legacy source isn't
	// canon.
	for range 4 {
		run("pushed", "failed", "internal")
		run("old", "failed", "source.unavailable")
	}
	if r := adoptionCheck(t, s); !strings.HasPrefix(r.Message, "1 canon source failed") {
		t.Fatalf("a push or legacy source counted: %s", r.Message)
	}

	// Paused, then removed: never warns.
	var device string
	if err := store.DB().Reader().QueryRow("SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChangeAdoptionSource("notes", memory.SourceChange{Pause: true, Reason: "paused in a test"}, memory.Authorship{DeviceID: device, Actor: "Synthetic Owner"}); err != nil {
		t.Fatal(err)
	}
	expect(serverdb.HealthOK, "a paused source")
	if _, err := AdoptRepin(c, "", "notes", AdoptRepinInput{Resume: true}); err != nil {
		t.Fatal(err)
	}
	expect(serverdb.HealthWarn, "resumed, its failures still stand")
	if _, err := AdoptRemove(c, "", "notes"); err != nil {
		t.Fatal(err)
	}
	expect(serverdb.HealthOK, "a removed source")
}

// End to end: a folder source whose root is gone fails its pulls; after
// three the check warns in signet_status and once in the next session's
// start context; a successful pull clears it, and the next session start
// says it recovered.
func TestAdoptionSourcesHealthSurfaces(t *testing.T) {
	c := adoptConfig(t)
	root := c.Signets[0].Adoption.Sources["notes"].Root
	if _, err := AdoptAdd(c, "", AdoptAddInput{ID: "notes", Name: "Garden notes", Description: "Synthetic folder", Adapter: "folder", Mode: "canon"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	s, h, _ := startServer(t, c)
	g := s.signets["/mcp"]
	slug := c.Signets[0].Slug
	sync := func() error {
		t.Helper()
		for {
			_, err := g.pulls.Sync(context.Background(), "notes")
			if !errors.Is(err, adoption.ErrBusy) { // the start-time pull may hold it
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for range adoptionFailRuns {
		if err := sync(); err == nil {
			t.Fatal("a pull of a missing folder succeeded")
		}
	}
	sched := &upkeep.Scheduler{State: s.upkeep}
	checkState := func(want string) serverdb.HealthRow {
		t.Helper()
		if err := sched.DueNow(context.Background(), taskAdoptionSources, slug); err != nil {
			t.Fatal(err)
		}
		var row serverdb.HealthRow
		eventually(t, 10*time.Second, "the adoption-sources check "+want, func() bool {
			rows, err := s.upkeep.Health(context.Background())
			if err != nil {
				return false
			}
			for _, r := range rows {
				if r.Scope == slug && r.Check == taskAdoptionSources {
					row = r
					return r.State == want
				}
			}
			return false
		})
		return row
	}
	checkState(serverdb.HealthWarn)
	session := connect(t, h, "/mcp", readToken)
	st := okResult(t, session, "signet_status", map[string]any{})
	found := false
	for _, raw := range st["health"].([]any) {
		r := raw.(map[string]any)
		if r["check"] == taskAdoptionSources && r["state"] == serverdb.HealthWarn && strings.Contains(r["message"].(string), "failed its last 3 runs") {
			found = true
		}
	}
	if !found {
		t.Fatalf("signet_status: %v", st["health"])
	}
	start := func() string {
		_, text := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text"})
		return text
	}
	if text := start(); strings.Count(text, taskAdoptionSources) != 1 || !strings.Contains(text, "checks warn") || strings.Contains(text, "Garden notes") {
		t.Fatalf("start context:\n%s", text)
	}

	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/back.md", []byte("# Back\n\nThe folder is back.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	checkState(serverdb.HealthOK)
	if text := start(); !strings.Contains(text, "Mandalore: "+taskAdoptionSources+" has recovered.") {
		t.Fatalf("no recovered line:\n%s", text)
	}
	if text := start(); strings.Contains(text, taskAdoptionSources) {
		t.Fatalf("the recovered line came twice:\n%s", text)
	}
}

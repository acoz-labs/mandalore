package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// linkJob saves two records, then queues, claims and reports one link job
// linking them, through the droid's real code.
func linkJob(t *testing.T, m *memory.Service, device, word string, now time.Time) string {
	t.Helper()
	for _, s := range []string{"The " + word + " beds", "Oil the " + word + " beds"} {
		if _, err := m.Remember(memory.Write{Kind: "fact", Summary: s, Body: s + ".", Basis: "observation", Reason: "Synthetic"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := droid.QueueLinks(m, droid.LinkQueue{}, now); err != nil {
		t.Fatal(err)
	}
	job, err := droid.Claim(m, "droid-a", []string{droid.TypeLink}, droid.DefaultLimits, now)
	if err != nil || job == nil {
		t.Fatalf("claim: %v, %v", job, err)
	}
	var in droid.LinkInput
	if err := json.Unmarshal(job.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	r := in.Records[0]
	as, err := m.As(memory.Authorship{DeviceID: device, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	out, err := droid.Report(as, "droid-a", job.ID, []droid.Action{{Kind: droid.KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"}}, droid.DefaultLimits, now)
	if err != nil || len(out.Links) != 1 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	return job.ID
}

// #410: upkeep revert --requeue takes several link jobs, each once; a
// bad ID writes nothing; without --requeue it still takes one ID.
func TestUpkeepRevertRequeue(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "requeue")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Hour)
	first, second, third := linkJob(t, m, sig.DeviceID, "cedar", now), linkJob(t, m, sig.DeviceID, "pine", now), linkJob(t, m, sig.DeviceID, "oak", now)
	// The second job's requeue fails once, in its own transaction.
	store, _ := m.Store()
	if _, err := store.DB().Writer().Exec(`CREATE TRIGGER requeue_fails BEFORE UPDATE OF inputs ON droid_jobs WHEN NEW.job_id = '` + second + `' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	m.Close()
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8731", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": sig.Database, "signet_id": sig.SignetID}}})
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		OK     bool `json:"ok"`
		Result struct {
			Jobs []droid.Requeued `json:"jobs"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	cli := func(args ...string) (int, result) {
		var out, errout bytes.Buffer
		code := run(context.Background(), append([]string{"upkeep", "revert", "--config", path}, args...), strings.NewReader(""), &out, &errout)
		var v result
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatalf("%v: not JSON: %s", args, out.String())
		}
		return code, v
	}
	// Without --requeue, two IDs get 3.3.0's usage message.
	if code, v := cli(first, second); code == 0 || v.OK || !strings.Contains(v.Error.Message, "with only its documented flags") {
		t.Fatalf("two IDs without --requeue: %+v", v)
	}
	if code, v := cli("--requeue"); code == 0 || v.OK {
		t.Fatalf("--requeue with no ID: %+v", v)
	}
	if code, v := cli("--requeue", first, "job-00000000000000000000000000"); code == 0 || v.Error.Code != "upkeep.revert_failed" || !strings.Contains(v.Error.Message, "nothing was reverted") {
		t.Fatalf("an unknown ID: %d %+v", code, v)
	}
	code, v := cli("--requeue", "--signet", "primary", first, second, third)
	if code == 0 || !strings.Contains(v.Error.Message, "Reverted and requeued 1 job(s) ("+first+"); job "+second+" failed") ||
		!strings.Contains(v.Error.Message, "Not attempted: "+third+". Rerun with only the failed and not-attempted IDs: mandalore upkeep revert --requeue --config FILE --signet primary "+second+" "+third+".") {
		t.Fatalf("a failure mid-list: %d %+v", code, v)
	}
	m, err = memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	store, _ = m.Store()
	if _, err := store.DB().Writer().Exec("DROP TRIGGER requeue_fails"); err != nil {
		t.Fatal(err)
	}
	m.Close()
	code, v = cli("--requeue", second, third, second)
	if code != 0 || len(v.Result.Jobs) != 2 || v.Result.Jobs[0].JobID != second || v.Result.Jobs[1].JobID != third {
		t.Fatalf("requeue: %d %+v", code, v)
	}
	for _, j := range v.Result.Jobs {
		if !j.Requeued || len(j.Fixes) != 1 || j.Fixes[0].Already {
			t.Fatalf("job %+v", j)
		}
	}
}

// #415: upkeep changes lists what the droid changed since a time, every
// page, and upkeep revert's undo shows as reverted_by.
func TestUpkeepChanges(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "changes")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Hour)
	job := linkJob(t, m, sig.DeviceID, "cedar", now)
	m.Close()
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8731", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": sig.Database, "signet_id": sig.SignetID}}})
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	changes := func() []droid.Change {
		t.Helper()
		var out, errout bytes.Buffer
		if code := run(context.Background(), []string{"upkeep", "changes", "--config", path, "--since", now.Add(-time.Minute).Format(time.RFC3339)}, strings.NewReader(""), &out, &errout); code != 0 {
			t.Fatalf("changes: %d %s", code, out.String())
		}
		var v struct {
			OK     bool `json:"ok"`
			Result struct {
				Changes []droid.Change `json:"changes"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &v); err != nil || !v.OK {
			t.Fatalf("not a result: %s", out.String())
		}
		return v.Result.Changes
	}
	got := changes()
	if len(got) != 1 || got[0].Kind != "link" || got[0].JobID != job || got[0].RevertedBy != "" {
		t.Fatalf("changes: %+v", got)
	}
	var out, errout bytes.Buffer
	if code := run(context.Background(), []string{"upkeep", "revert", "--config", path, job}, strings.NewReader(""), &out, &errout); code != 0 {
		t.Fatalf("revert: %s", out.String())
	}
	if got := changes(); len(got) != 1 || got[0].RevertedBy == "" {
		t.Fatalf("after the revert: %+v", got)
	}
}

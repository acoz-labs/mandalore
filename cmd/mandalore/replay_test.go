package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// replaySignet saves synthetic records into a new signet and returns its
// database path, with the service still open (so its -wal holds the saves)
// and a close function.
func replaySignet(t *testing.T) (string, func()) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "replay")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic replay", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI, LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []memory.Write{
		{Kind: "fact", Summary: "Cedar raised beds", Body: "The garden beds are cedar, 1.2 m wide."},
		{Kind: "fact", Summary: "Kettle descaling", Body: "Citric acid on the first Sunday."},
	} {
		w.Basis, w.Reason = "observation", "Synthetic replay fixture"
		if _, err := m.Remember(w); err != nil {
			t.Fatal(err)
		}
	}
	return sig.Database, func() { m.Close() }
}

type fileState struct {
	sum   [32]byte
	mtime time.Time
}

func stateOf(t *testing.T, path string) (fileState, bool) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		return fileState{}, false
	}
	raw, _ := os.ReadFile(path)
	return fileState{sha256.Sum256(raw), info.ModTime()}, true
}

// recordReplayDirs returns a list that gains each working directory a replay
// makes, as the product makes it. Other replays on the machine make theirs
// under the same name in /tmp, so a listing of /tmp can't tell whose is left
// (#533).
func recordReplayDirs(t *testing.T) *[]string {
	t.Helper()
	made, product := &[]string{}, makeReplayDir
	makeReplayDir = func() (string, error) {
		dir, err := product()
		if info, statErr := os.Lstat(dir); err == nil && (statErr != nil || !info.IsDir()) {
			t.Errorf("the replay's working directory %q isn't there: %v", dir, statErr)
		}
		*made = append(*made, dir)
		return dir, err
	}
	t.Cleanup(func() { makeReplayDir = product })
	return made
}

// `mandalore eval replay` works on its own copy: the given signet's files
// keep their bytes and times, only an empty -wal and a -shm may appear beside
// them (#514), a leftover -wal's saves are replayed without being checkpointed
// into the given file, no working directory is left, and an output inside a
// Git repository is refused (#478; plan R32, L7).
func TestReplayLeavesTheSignetAlone(t *testing.T) {
	dir := embedtest.ShortDir(t)
	model := filepath.Join(dir, "embeddinggemma.gguf")
	os.WriteFile(model, []byte("synthetic gemma"), 0o600)
	sum := sha256.Sum256([]byte("synthetic gemma"))
	sha := hex.EncodeToString(sum[:])
	t.Cleanup(embedder.PinEmbeddingGemmaForTest(sha))
	conf, _ := json.Marshal(map[string]string{"binary": embedtest.Binary(t, dir, nil), "model": model, "model_sha256": sha})
	embedderFile := filepath.Join(dir, "embedder.json")
	os.WriteFile(embedderFile, conf, 0o600)
	promptFile := filepath.Join(dir, "prompt")
	os.WriteFile(promptFile, []byte("What is made of cedar?"), 0o600)

	// A leftover WAL: the signet's three files copied while the service
	// still holds them, so the saves are only in the -wal.
	live, closeLive := replaySignet(t)
	withWAL := filepath.Join(t.TempDir(), "signet.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatalf("setup: %s%s: %v", live, suffix, err)
		}
		os.WriteFile(withWAL+suffix, raw, 0o600)
	}
	closeLive()
	// The same with no -shm: as a crash can leave it.
	noSHM := filepath.Join(t.TempDir(), "signet.db")
	for _, suffix := range []string{"", "-wal"} {
		raw, _ := os.ReadFile(withWAL + suffix)
		os.WriteFile(noSHM+suffix, raw, 0o600)
	}
	// A closed signet: one file, no -wal or -shm.
	closed, closeIt := replaySignet(t)
	closeIt()
	if _, err := os.Stat(closed + "-wal"); err == nil {
		t.Fatal("setup: the closed signet kept a -wal")
	}

	// With another TMPDIR, a folder made there can't pass for one under /tmp.
	t.Setenv("TMPDIR", t.TempDir())
	made := recordReplayDirs(t)
	for name, db := range map[string]string{"leftover WAL": withWAL, "leftover WAL, no -shm": noSHM, "closed": closed} {
		before := map[string]fileState{}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if st, ok := stateOf(t, db+suffix); ok {
				before[suffix] = st
			}
		}
		*made = nil
		var out, errout bytes.Buffer
		run(t.Context(), []string{"eval", "replay", "--signet", db, "--embedder", embedderFile, "--prompt-file", promptFile}, strings.NewReader(""), &out, &errout)
		var v struct {
			OK     bool `json:"ok"`
			Result struct {
				Ranked int `json:"ranked"`
				Picks  []struct {
					RecordID string `json:"record_id"`
				} `json:"picks"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &v); err != nil || !v.OK || v.Result.Ranked != 2 || len(v.Result.Picks) != 1 {
			t.Fatalf("%s: %v: %s", name, err, out.String())
		}
		if warned := strings.HasPrefix(errout.String(), "warning: Can't tell whether"); warned != (db != closed) {
			t.Errorf("%s: stderr %q", name, errout.String())
		}
		if strings.Contains(out.String(), "cedar") {
			t.Fatalf("%s: the output holds prompt or record text", name)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			st, ok := stateOf(t, db+suffix)
			was, had := before[suffix]
			switch {
			case ok && !had && suffix == "-wal" && st.sum == sha256.Sum256(nil), !had && suffix == "-shm":
				// what any read-only reader leaves
			case ok && !had:
				t.Errorf("%s: %s%s appeared", name, filepath.Base(db), suffix)
			case suffix != "-shm" && had && (!ok || st != was):
				t.Errorf("%s: %s%s changed", name, filepath.Base(db), suffix)
			}
		}
		if len(*made) != 1 || !strings.HasPrefix((*made)[0], "/tmp/mandalore-replay-") {
			t.Fatalf("%s: made the working directories %q, want one /tmp/mandalore-replay-*", name, *made)
		}
		if _, err := os.Lstat((*made)[0]); !os.IsNotExist(err) {
			t.Errorf("%s: left its working directory %s (%v)", name, (*made)[0], err)
		}
	}

	// The embedder file as bin/fetch-embedder prints it, wrapped in an
	// "embedder" key, works as the bare object does; another wrapper, or
	// more beside it, is refused (#478 code round 2).
	for _, c := range []struct {
		name string
		body string
		ok   bool
	}{
		{"wrapped, as bin/fetch-embedder prints it", `{"embedder": ` + string(conf) + `}`, true},
		{"another key", `{"reranker": ` + string(conf) + `}`, false},
		{"more beside it", `{"embedder": ` + string(conf) + `, "gate": {}}`, false},
		{"the key twice", `{"embedder": ` + string(conf) + `, "embedder": ` + string(conf) + `}`, false},
	} {
		file := filepath.Join(dir, "embedder-form.json")
		os.WriteFile(file, []byte(c.body), 0o600)
		v := runEvalCLI(t, "replay", "--signet", closed, "--embedder", file, "--prompt-file", promptFile)
		if v["ok"] != c.ok {
			t.Fatalf("%s: ok %v, want %v: %v", c.name, v["ok"], c.ok, v)
		}
		e, _ := v["error"].(map[string]any)
		if msg, _ := e["message"].(string); !c.ok && (errorCode(v) != "eval.failed" || !strings.Contains(msg, "isn't an embedder object")) {
			t.Fatalf("%s: refused with %v", c.name, v["error"])
		}
	}

	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	v := runEvalCLI(t, "replay", "--signet", closed, "--embedder", embedderFile, "--prompt-file", promptFile, "--out", filepath.Join(repo, "out"))
	if errorCode(v) != "eval.output_refused" {
		t.Fatalf("an output inside a repository: %v", v)
	}
	if v := runEvalCLI(t, "replay", "--signet", closed); errorCode(v) != "input.invalid" {
		t.Fatalf("missing flags: %v", v)
	}
}

package testfixture

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// Evaluation is a checked-in synthetic selection set (internal/evaluation).
type Evaluation = evaluation.Set

// EvaluationPrompt is a prompt and the record that answers it.
type EvaluationPrompt = evaluation.Prompt

// EvaluationVersion is one revision's content.
type EvaluationVersion = evaluation.Version

// LoadEvaluation writes the set at path into a new signet in a test directory
// and returns a service over it. A record's earlier revisions precede it in a
// single supersession chain; a signet-kind scope is the new signet.
func LoadEvaluation(t testing.TB, path string) (*memory.Service, Evaluation) {
	t.Helper()
	return WriteEvaluation(t, path, filepath.Join(t.TempDir(), "signet"))
}

// WriteEvaluation is LoadEvaluation into the signet directory root, which
// must not exist yet.
func WriteEvaluation(t testing.TB, path, root string) (*memory.Service, Evaluation) {
	t.Helper()
	var e Evaluation
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &e)
	}
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.Create(root, "Synthetic selection evaluation", "device-evaluation", "Synthetic evaluation host")
	if err != nil {
		t.Fatal(err)
	}
	author := memory.Authorship{DeviceID: "device-evaluation", Actor: "Synthetic evaluator", Harness: "test"}
	revisions, _ := e.Revisions(store.Signet.ID)
	for _, rev := range revisions {
		rev.Authorship = author
		writeRevision(t, store.Root, rev)
	}
	if err := store.Validate(); err != nil {
		t.Fatal("invalid evaluation set", err)
	}
	service, err := memory.OpenService(store.Root, author)
	if err != nil {
		t.Fatal(err)
	}
	return service, e
}

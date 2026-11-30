package testfixture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Evaluation is a checked-in synthetic selection set: records to load and
// cases, each a question with the one record that answers it.
type Evaluation struct {
	Wrappers struct {
		Tune    []string `json:"tune"`
		HeldOut []string `json:"held_out"`
	} `json:"wrappers"`
	NoMemory struct {
		Tune    []string `json:"tune"`
		HeldOut []string `json:"held_out"`
	} `json:"no_memory"`
	// Short holds short questions whose answer hinges on one distinctive
	// word, which a record's body often holds and its summary doesn't.
	Short struct {
		Tune []struct {
			Prompt string `json:"prompt"`
			Expect string `json:"expect"`
		} `json:"tune"`
	} `json:"short"`
	// Collisions holds prompts no record answers that each share a word
	// with some record.
	Collisions struct {
		Tune []string `json:"tune"`
	} `json:"collisions"`
	// FillerShort holds short questions over existing records, each asked
	// inside Wrapper (#232's "Before we start, remind me: {q} One line is
	// fine.").
	FillerShort struct {
		Wrapper string             `json:"wrapper"`
		Tune    []EvaluationPrompt `json:"tune"`
	} `json:"filler_short"`
	// GenericTwoWord holds two-word prompts no record answers whose only
	// match with any record is a generic word in its body; GenericGuard
	// holds prompts that share a generic word with some record and a
	// distinctive word with their answer, so they should inject it.
	GenericTwoWord struct {
		Tune []string `json:"tune"`
	} `json:"generic_two_word"`
	GenericGuard struct {
		Tune []EvaluationPrompt `json:"tune"`
	} `json:"generic_guard"`
	// NamedGuard holds questions a record answers that also name something
	// no record holds, so they should inject the answer.
	NamedGuard struct {
		Tune []EvaluationPrompt `json:"tune"`
	} `json:"named_guard"`
	// EitherOrLimit holds "X or Y?" questions whose X is only in the
	// answer's body and whose Y is a name no record holds. The names rule
	// costs them their answer, a stated limit tracked at its current count.
	EitherOrLimit struct {
		Tune []EvaluationPrompt `json:"tune"`
	} `json:"either_or_limit"`
	// NewerDecisions holds queries that match both of two same-scope
	// decisions on one subject, of which Expect is the newer, and queries
	// only the older answers.
	NewerDecisions struct {
		Tune []struct {
			Prompt string `json:"prompt"`
			Expect string `json:"expect"`
			Older  string `json:"older"`
		} `json:"tune"`
		OlderOnly []EvaluationPrompt `json:"older_only"`
	} `json:"newer_decisions"`
	Session []string `json:"session"`
	// Foundlings is #276's set: references a signet serves and prompts only
	// they answer (WriteFoundlings loads it).
	Foundlings FoundlingEvaluation `json:"foundlings"`
	Cases      []struct {
		Name       string `json:"name"`
		Expect     string `json:"expect"`
		Question   string `json:"question"`
		Paraphrase string `json:"paraphrase"`
		Variant    string `json:"variant"`
	} `json:"cases"`
	Records []EvaluationRecord `json:"records"`
	// Scopes maps each record ID to its scope in the loaded signet.
	Scopes map[string]memory.Scope `json:"-"`
}

// FoundlingEvaluation is a canon signet's records, a legacy reference's
// documents, and the prompts they answer or must not.
type FoundlingEvaluation struct {
	Canon struct {
		Name    string             `json:"name"`
		Records []EvaluationRecord `json:"records"`
	} `json:"canon"`
	Legacy struct {
		Name      string            `json:"name"`
		Documents map[string]string `json:"documents"`
	} `json:"legacy"`
	// Cases are answered only by a foundling: Expect is a canon record or a
	// legacy locator, by Source.
	Cases []struct {
		Name       string `json:"name"`
		Source     string `json:"source"`
		Expect     string `json:"expect"`
		Question   string `json:"question"`
		Paraphrase string `json:"paraphrase"`
	} `json:"cases"`
	// Competing pairs an existing case with a canon record on its subject.
	Competing []struct {
		Case   string `json:"case"`
		Record string `json:"record"`
	} `json:"competing"`
	NoMemory   EvaluationSplit `json:"no_memory"`
	Collisions EvaluationSplit `json:"collisions"`
	// Substrings holds no-answer prompts whose terms occur in the legacy
	// documents only inside longer words.
	Substrings EvaluationSplit `json:"substrings"`
	// CanonScopes maps each canon record ID to its scope in the canon signet.
	CanonScopes map[string]memory.Scope `json:"-"`
}

// EvaluationSplit is a set of prompts, tuning and held out.
type EvaluationSplit struct {
	Tune    []string `json:"tune"`
	HeldOut []string `json:"held_out"`
}

// EvaluationRecord is a record with its earlier revisions, oldest first.
type EvaluationRecord struct {
	Record  string              `json:"record"`
	Kind    string              `json:"kind"`
	Scope   memory.Scope        `json:"scope"`
	History []EvaluationVersion `json:"history"`
	EvaluationVersion
}

// EvaluationPrompt is a prompt and the record that answers it.
type EvaluationPrompt struct {
	Prompt string `json:"prompt"`
	Expect string `json:"expect"`
}

// EvaluationVersion is one revision's content.
type EvaluationVersion struct {
	Summary    string `json:"summary"`
	Body       string `json:"body"`
	RecordedAt string `json:"recorded_at"`
}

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
	service, scopes := writeRecords(t, root, "Synthetic selection evaluation", "device-evaluation", e.Records)
	e.Scopes = scopes
	return service, e
}

// writeRecords creates a signet at root holding records and returns a
// service over it and each record's scope there.
func writeRecords(t testing.TB, root, name, device string, records []EvaluationRecord) (*memory.Service, map[string]memory.Scope) {
	t.Helper()
	store, err := memory.Create(root, name, device, "Synthetic evaluation host")
	if err != nil {
		t.Fatal(err)
	}
	author := memory.Authorship{DeviceID: device, Actor: "Synthetic evaluator", Harness: "test"}
	scopes := map[string]memory.Scope{}
	for _, r := range records {
		scope := r.Scope
		if scope.Kind == "signet" {
			scope.ID = store.Signet.ID
		}
		scopes[r.Record] = scope
		parent := ""
		for i, v := range append(r.History, r.EvaluationVersion) {
			rev := memory.Revision{Version: 1, ID: fmt.Sprintf("revision-%s-%d", r.Record[len("record-"):], i), RecordID: r.Record, Kind: r.Kind, Scope: scope, Summary: v.Summary, Body: v.Body, Sensitivity: "private", Volatility: "stable", RecordedAt: v.RecordedAt, EffectiveFrom: v.RecordedAt, Authorship: author, Evidence: memory.Evidence{Basis: "observation", Confidence: "high"}, Supersedes: []string{}, ChangeReason: "Synthetic evaluation revision"}
			if parent != "" {
				rev.Supersedes = []string{parent}
			}
			writeRevision(t, store.Root, rev)
			parent = rev.ID
		}
	}
	if err := store.Validate(); err != nil {
		t.Fatal("invalid evaluation set", err)
	}
	service, err := memory.OpenService(store.Root, author)
	if err != nil {
		t.Fatal(err)
	}
	return service, scopes
}

// WriteFoundlings writes the set's canon records into a new signet at
// canonRoot and its legacy documents under legacyRoot, both of which must not
// exist yet, and returns a service over the canon signet.
func WriteFoundlings(t testing.TB, e *Evaluation, canonRoot, legacyRoot string) *memory.Service {
	t.Helper()
	service, scopes := writeRecords(t, canonRoot, e.Foundlings.Canon.Name, "device-canon-evaluation", e.Foundlings.Canon.Records)
	e.Foundlings.CanonScopes = scopes
	for name, text := range e.Foundlings.Legacy.Documents {
		path := filepath.Join(legacyRoot, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return service
}

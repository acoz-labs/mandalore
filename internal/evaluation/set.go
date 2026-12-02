// Package evaluation runs a retrieval evaluation set and writes its report
// (docs/design/3.0/02-retrieval.md, evaluation reports): per-question
// results in questions.jsonl and a per-set summary in summary.json. The
// public set is synthetic and lives in this repository; a private set runs
// the same way, and its report never enters the repository.
package evaluation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Set is an evaluation set file: records to load, and groups of prompts.
type Set struct {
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
		Tune []Prompt `json:"tune"`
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
		Wrapper string   `json:"wrapper"`
		Tune    []Prompt `json:"tune"`
	} `json:"filler_short"`
	// GenericTwoWord holds two-word prompts no record answers whose only
	// match with any record is a generic word in its body; GenericGuard
	// holds prompts that share a generic word with some record and a
	// distinctive word with their answer, so they should inject it.
	GenericTwoWord struct {
		Tune []string `json:"tune"`
	} `json:"generic_two_word"`
	GenericGuard struct {
		Tune []Prompt `json:"tune"`
	} `json:"generic_guard"`
	// NamedGuard holds questions a record answers that also name something
	// no record holds, so they should inject the answer.
	NamedGuard struct {
		Tune []Prompt `json:"tune"`
	} `json:"named_guard"`
	// EitherOrLimit holds "X or Y?" questions whose X is only in the
	// answer's body and whose Y is a name no record holds. The names rule
	// costs them their answer, a stated limit tracked at its current count.
	EitherOrLimit struct {
		Tune []Prompt `json:"tune"`
	} `json:"either_or_limit"`
	// EitherOrChoice holds questions asking which of two options was
	// chosen, where a record holds the choice (#296's tuning data for the
	// fitted gate's known gap).
	EitherOrChoice struct {
		Tune []Prompt `json:"tune"`
	} `json:"either_or_choice"`
	// NewerDecisions holds queries that match both of two same-scope
	// decisions on one subject, of which Expect is the newer, and queries
	// only the older answers.
	NewerDecisions struct {
		Tune []struct {
			Prompt string `json:"prompt"`
			Expect string `json:"expect"`
			Older  string `json:"older"`
		} `json:"tune"`
		OlderOnly []Prompt `json:"older_only"`
	} `json:"newer_decisions"`
	Session []string `json:"session"`
	Cases   []struct {
		Name       string `json:"name"`
		Expect     string `json:"expect"`
		Question   string `json:"question"`
		Paraphrase string `json:"paraphrase"`
		Variant    string `json:"variant"`
	} `json:"cases"`
	Records []struct {
		Record  string       `json:"record"`
		Kind    string       `json:"kind"`
		Scope   memory.Scope `json:"scope"`
		History []Version    `json:"history"`
		Version
	} `json:"records"`
	// Scopes maps each record ID to its scope in the loaded signet.
	Scopes map[string]memory.Scope `json:"-"`
	// SHA256 is the set file's hash; question IDs are positions in it.
	SHA256 string `json:"-"`
}

// RecordIDs are the set's record IDs.
func (s *Set) RecordIDs() map[string]bool {
	ids := map[string]bool{}
	for _, r := range s.Records {
		ids[r.Record] = true
	}
	return ids
}

// Prompt is a prompt and the record that answers it.
type Prompt struct {
	Prompt string `json:"prompt"`
	Expect string `json:"expect"`
}

// Version is one revision's content.
type Version struct {
	Summary    string `json:"summary"`
	Body       string `json:"body"`
	RecordedAt string `json:"recorded_at"`
}

// Load reads a set file. Unknown keys are ignored, as v2.5.1's loader
// ignores them, so one file serves both.
func Load(path string) (Set, error) {
	var s Set
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("set %s: %w", path, err)
	}
	sum := sha256.Sum256(data)
	s.SHA256 = hex.EncodeToString(sum[:])
	if len(s.Records) == 0 {
		return s, fmt.Errorf("set %s has no records", path)
	}
	// Question IDs name cases, so two cases with one name would share IDs.
	names := map[string]bool{}
	for _, c := range s.Cases {
		if names[c.Name] {
			return s, fmt.Errorf("set %s has two cases named %q", path, c.Name)
		}
		names[c.Name] = true
	}
	return s, nil
}

// Author is the provenance of every revision a set loads.
var Author = memory.Authorship{DeviceID: "device-evaluation", Actor: "Synthetic evaluator", Harness: "evaluation"}

// Revisions are the set's revisions in write order, each with its source:
// a record's earlier revisions precede it in one supersession chain. A
// signet-kind scope is the signet signetID. It fills s.Scopes.
func (s *Set) Revisions(signetID string) ([]memory.Revision, []memory.Source) {
	s.Scopes = map[string]memory.Scope{}
	var revisions []memory.Revision
	var sources []memory.Source
	for _, r := range s.Records {
		scope := r.Scope
		if scope.Kind == "signet" {
			scope.ID = signetID
		}
		s.Scopes[r.Record] = scope
		parent := ""
		for i, v := range append(r.History, r.Version) {
			id := fmt.Sprintf("revision-%s-%d", r.Record[len("record-"):], i)
			source := memory.Source{Version: 1, ID: "source-" + id, Kind: "observation", Summary: "Synthetic checkpoint evidence", DeviceID: Author.DeviceID, RecordedAt: v.RecordedAt}
			rev := memory.Revision{Version: 1, ID: id, RecordID: r.Record, Kind: r.Kind, Scope: scope, Summary: v.Summary, Body: v.Body,
				Sensitivity: "private", Volatility: "stable", RecordedAt: v.RecordedAt, EffectiveFrom: v.RecordedAt, Authorship: Author,
				Evidence: memory.Evidence{Basis: "observation", Confidence: "high", SourceRefs: []string{source.ID}}, Supersedes: []string{}, ChangeReason: "Synthetic evaluation revision"}
			if parent != "" {
				rev.Supersedes = []string{parent}
			}
			revisions = append(revisions, rev)
			sources = append(sources, source)
			parent = id
		}
	}
	return revisions, sources
}

package memory

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func validWrite() Write {
	return Write{Kind: "fact", Summary: "Synthetic convention", Body: "Use synthetic fixtures.", Basis: "user-direction", Reason: "Confirmed in a synthetic test"}
}

// written lists every revision, source and intent file, so a refused save can
// prove it wrote nothing.
func written(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if info, err := os.Stat(root); err == nil && info.Mode().IsRegular() {
		// signet.db: the rows that stand for those files, and every write.
		db, err := sql.Open("sqlite", "file:"+root+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.Query(`SELECT revision_id FROM revisions UNION ALL SELECT source_ref FROM evidence_sources
			UNION ALL SELECT request_key FROM requests UNION ALL SELECT write_id FROM writes`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}
	for _, dir := range []string{"memory/records", "memory/sources", ".mandalore"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && d.Name() != ".gitkeep" && (dir != ".mandalore" || strings.HasPrefix(d.Name(), "operation-")) {
				out = append(out, path)
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return out
}

func formatTwoService(t *testing.T) *Service {
	t.Helper()
	s := visibilityStore(t, fixtureStore(t))
	service, err := OpenService(s.Root, Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

// sqliteService is formatTwoService's signet in signet.db, for tests that
// run on every store.
func sqliteService(t *testing.T) *Service {
	t.Helper()
	s := newDB(t, "")
	return &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"}}
}

func refused(t *testing.T, s *Service, key string, in Write, target error, wants ...string) {
	t.Helper()
	before := len(written(t, s.Root()))
	_, err := s.RememberIdempotent(key, in)
	if !errors.Is(err, target) {
		t.Fatalf("%s: got %v, want %v", key, err, target)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %q lacks %q", key, err, want)
		}
	}
	if after := written(t, s.Root()); len(after) != before {
		t.Fatalf("%s: refused save wrote %v", key, after)
	}
}

func TestRememberLimitsAreInputErrors(t *testing.T) {
	s := fixture(t)
	for _, f := range []struct {
		name  string
		limit int
		set   func(*Write, string)
	}{
		{"summary", MaxSummaryBytes, func(w *Write, v string) { w.Summary = v }},
		{"body", MaxBodyBytes, func(w *Write, v string) { w.Body = v }},
		{"reason", MaxReasonBytes, func(w *Write, v string) { w.Reason = v }},
	} {
		in := validWrite()
		f.set(&in, strings.Repeat("x", f.limit+1))
		refused(t, s, f.name+"-over", in, ErrInvalidInput, f.name+" is ", "the limit is ", "bytes")
		if _, err := s.RememberIdempotent(f.name+"-over", in); !strings.Contains(err.Error(), f.name) {
			t.Fatal(err)
		}
		// Nothing was stored, so the same key takes corrected input.
		f.set(&in, strings.Repeat("x", f.limit))
		if _, err := s.RememberIdempotent(f.name+"-over", in); err != nil {
			t.Fatalf("%s at the limit: %v", f.name, err)
		}
		for _, bad := range []string{"", "   ", "a\x00b"} {
			in := validWrite()
			f.set(&in, bad)
			refused(t, s, f.name+"-blank", in, ErrInvalidInput, f.name+" is required")
		}
	}
	in := validWrite()
	in.Summary = strings.Repeat("é", 129) // 258 bytes, 129 characters
	refused(t, s, "multibyte", in, ErrInvalidInput, "summary is 258 bytes; the limit is 256 UTF-8 bytes")
	in.Summary = strings.Repeat("é", 128)
	if _, err := s.RememberIdempotent("multibyte", in); err != nil {
		t.Fatal(err)
	}
}

func TestRememberValidationErrorsAreInputErrors(t *testing.T) {
	s := fixture(t)
	for name, change := range map[string]func(*Write){
		"blank basis":      func(w *Write) { w.Basis = " " },
		"bad basis":        func(w *Write) { w.Basis = "hearsay" },
		"bad kind":         func(w *Write) { w.Kind = "unsupported" },
		"bad sensitivity":  func(w *Write) { w.Sensitivity = "high" },
		"bad confidence":   func(w *Write) { w.Confidence = "certain" },
		"bad scope id":     func(w *Write) { w.Scope = &Scope{Kind: "project", ID: "Not An ID"} },
		"bad scope kind":   func(w *Write) { w.Scope = &Scope{Kind: "team", ID: "team-example"} },
		"record_id alone":  func(w *Write) { w.RecordID = "record-example" },
		"supersedes alone": func(w *Write) { w.Supersedes = []string{"revision-example"} },
		"33 supersedes": func(w *Write) {
			w.RecordID = "record-example"
			for i := range 33 {
				w.Supersedes = append(w.Supersedes, "revision-"+strings.Repeat("a", i+1))
			}
		},
	} {
		in := validWrite()
		change(&in)
		refused(t, s, name, in, ErrInvalidInput)
	}
	in := validWrite()
	in.Kind, in.Body = "unsupported", "PRIVATE_BODY_CANARY"
	if _, err := s.RememberIdempotent("canary", in); err == nil || !strings.Contains(err.Error(), "kind") || strings.Contains(err.Error(), "PRIVATE_BODY_CANARY") || strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("message must name the field only: %v", err)
	}
}

func TestJournalLimitsAreInputErrors(t *testing.T) {
	s := fixture(t)
	if _, err := s.AppendJournalIdempotent("journal-kind", strings.Repeat("k", 65), "Outcome", nil); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "kind is 65 bytes; the limit is 64") {
		t.Fatal(err)
	}
	if _, err := s.AppendJournalIdempotent("journal-summary", "outcome", strings.Repeat("s", 4097), nil); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "summary is 4097 bytes; the limit is 4096") {
		t.Fatal(err)
	}
	if _, err := s.AppendJournalIdempotent("journal-summary", "outcome", strings.Repeat("s", 4096), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendJournal(strings.Repeat("k", 65), "Outcome", nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
}

// Corrections, per signet format: format 2 compares supersedes with the
// current heads before the graph check.
func TestCorrectionErrorsByFormat(t *testing.T) {
	for _, format := range []struct {
		name    string
		service func(*testing.T) *Service
		missing error
	}{
		{"format 1", fixture, ErrInvalidInput},
		{"format 2", formatTwoService, ErrStaleHeads},
		{"sqlite", sqliteService, ErrStaleHeads},
	} {
		t.Run(format.name, func(t *testing.T) {
			s := format.service(t)
			first, err := s.RememberIdempotent("first", validWrite())
			if err != nil {
				t.Fatal(err)
			}
			other, err := s.RememberIdempotent("other", validWrite())
			if err != nil {
				t.Fatal(err)
			}
			correct := func(change func(*Write)) Write {
				in := validWrite()
				in.RecordID, in.Supersedes, in.Body = first.RecordID, []string{first.ID}, "Corrected"
				change(&in)
				return in
			}
			refused(t, s, "missing", correct(func(w *Write) { w.Supersedes = []string{"revision-missing"} }), format.missing)
			refused(t, s, "other record", correct(func(w *Write) { w.Supersedes = []string{other.ID} }), format.missing)
			refused(t, s, "unknown record", correct(func(w *Write) { w.RecordID = "record-unknown" }), format.missing)
			refused(t, s, "changed kind", correct(func(w *Write) { w.Kind = "decision" }), ErrInvalidInput, "check the record's history")
			// Named, so the refusal is the correction's, not the scope's (#389).
			nameBounty(t, s, Scope{Kind: "project", ID: "project-example"})
			refused(t, s, "changed scope", correct(func(w *Write) { w.Scope = &Scope{Kind: "project", ID: "project-example"} }), ErrInvalidInput, "check the record's history")
			if _, err := s.RememberIdempotent("correct", correct(func(*Write) {})); err != nil {
				t.Fatal(err)
			}
			// first is no longer a head: format 1 keeps the fork, format 2 refuses.
			stale := correct(func(w *Write) { w.Body = "Forked" })
			if format.missing == ErrStaleHeads {
				refused(t, s, "stale", stale, ErrStaleHeads)
			} else if _, err := s.RememberIdempotent("stale", stale); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A removed stored source breaks the store, on either format.
func TestBrokenStoreIsNotAnInputError(t *testing.T) {
	for name, service := range map[string]func(*testing.T) *Service{"format 1": fixture, "format 2": formatTwoService, "sqlite": sqliteService} {
		t.Run(name, func(t *testing.T) {
			s := service(t)
			r, err := s.RememberIdempotent("first", validWrite())
			if err != nil {
				t.Fatal(err)
			}
			if s.store.db != nil {
				// Damage signet.db the way a lost file damages a checkout.
				raw, err := sql.Open("sqlite", "file:"+s.Root())
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if _, err := raw.Exec("DROP TRIGGER evidence_sources_no_delete; DELETE FROM evidence_sources WHERE source_ref = ?", r.Evidence.SourceRefs[0]); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(filepath.Join(s.Root(), "memory/sources", r.Evidence.SourceRefs[0]+".json")); err != nil {
				t.Fatal(err)
			}
			next := validWrite()
			if s.store.db != nil {
				// A SQLite save checks its own record's history (#301): a
				// save into another record succeeds, and the scheduled
				// whole-graph check reports the damage.
				if _, err := s.RememberIdempotent("other", validWrite()); err != nil {
					t.Fatal(err)
				}
				next.RecordID, next.Supersedes = r.RecordID, []string{r.ID}
			}
			if _, err := s.RememberIdempotent("second", next); err == nil || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrStaleHeads) {
				t.Fatalf("a broken store was blamed on the caller: %v", err)
			}
		})
	}
}

// On format 2 the existing graph passed before the new revision was added, so
// only a read failure during the second check can be the store's.
func TestGraphReadFailureIsNotAnInputError(t *testing.T) {
	s := formatTwoService(t).store
	for name, err := range map[string]error{
		"path error": fmt.Errorf("source source-example: %w", &fs.PathError{Op: "open", Path: "source-example.json", Err: syscall.EMFILE}),
		"errno":      fmt.Errorf("read: %w", syscall.EIO),
	} {
		if got := s.newRevisionFailure(err, nil, false); got != err {
			t.Fatalf("%s: got %v", name, got)
		}
	}
	if got := s.newRevisionFailure(errors.New("missing predecessor revision-example"), nil, false); !errors.Is(got, ErrInvalidInput) {
		t.Fatalf("graph failure: got %v", got)
	}
	if err := errors.New("missing predecessor revision-example"); s.newRevisionFailure(err, nil, true) != err {
		t.Fatal("a resumed save was classified")
	}
}

// After the intent is written, a resumed save is never reported as invalid
// input or stale heads, even when the heads have since moved.
func TestResumedSaveIsNeverAnInputError(t *testing.T) {
	s := formatTwoService(t)
	first, err := s.RememberIdempotent("first", validWrite())
	if err != nil {
		t.Fatal(err)
	}
	in := validWrite()
	in.RecordID, in.Supersedes, in.Body = first.RecordID, []string{first.ID}, "Corrected"
	sources := filepath.Join(s.Root(), "memory/sources")
	if err := os.Chmod(sources, 0500); err != nil {
		t.Fatal(err)
	}
	_, err = s.RememberIdempotent("interrupted", in)
	if err := os.Chmod(sources, 0700); err != nil {
		t.Fatal(err)
	}
	if err == nil || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("interrupted save: %v", err)
	}
	moved := in
	moved.Body = "Moved the heads"
	if _, err := s.RememberIdempotent("moved", moved); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RememberIdempotent("interrupted", in); err == nil || errors.Is(err, ErrStaleHeads) || errors.Is(err, ErrInvalidInput) {
		t.Fatalf("resumed save: %v", err)
	}
}

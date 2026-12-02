package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
)

// PutSourced validates the entire proposed graph before writing either file,
// under the same lock as synchronization. A disk failure between the writes
// can leave unreferenced evidence, but never a revision with missing evidence.
func (s *Store) PutSourced(r Revision, source Source) error {
	return s.putSourced(&r, source, nil)
}

func (s *Store) putSourced(r *Revision, source Source, verify func() error) error {
	return s.withLock(func() error { return s.putSourcedLocked(r, source, verify, false) })
}

func (s *Store) putSourcedLocked(r *Revision, source Source, verify func() error, resume bool) error {

	if err := s.validateSource(source); err != nil {
		return err
	}
	if len(r.Evidence.SourceRefs) != 1 || r.Evidence.SourceRefs[0] != source.ID || r.Authorship.DeviceID != source.DeviceID {
		return errors.New("revision and source must share evidence and authorship")
	}
	if s.db != nil {
		return s.putRecordRevision(r, &source, verify, resume)
	}
	records, err := s.revisions()
	if err != nil {
		return err
	}
	// A resumed save already holds the scope it was stored with.
	if !resume {
		if err := s.placeCorrection(r, records); err != nil {
			return err
		}
	}
	var states map[string]VisibilityState
	if s.Signet.Version == 2 {
		states, err = s.validateGraphState(records, nil)
		if err != nil {
			return err
		}
	}
	if err := prepareContentWrite(r, s.Signet.Version, states); err != nil {
		return err
	}
	if err := s.validateGraphWithSources(append(records, *r), map[string]Source{source.ID: source}); err != nil {
		return s.newRevisionFailure(err, records, resume)
	}
	// Size/encoding failures are invalid input, not ambiguous partial I/O.
	// Check both documents before publishing either one.
	if _, err := encodeJSON(r); err != nil {
		return err
	}
	if _, err := encodeJSON(source); err != nil {
		return err
	}
	if verify != nil {
		if err := verify(); err != nil {
			return err
		}
	}
	if s.db != nil {
		// One transaction: a resumed save can't arise.
		return s.db.putSourced(*r, source)
	}
	dir := filepath.Join(s.Root, "memory/records", r.RecordID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid record directory")
	}
	sourcePath := filepath.Join(s.Root, "memory/sources", source.ID+".json")
	var existing Source
	err = readJSON(sourcePath, &existing)
	if resume && err == nil {
		if !reflect.DeepEqual(existing, source) {
			return errors.New("idempotency source mismatch")
		}
	} else {
		if err := writeNewJSON(sourcePath, source); err != nil {
			return err
		}
	}
	return writeNewJSON(filepath.Join(dir, r.ID+".json"), r)
}

// newRevisionFailure blames the caller for a failed whole-graph check only when
// the existing graph is valid on its own and nothing failed to read. Format 2
// validated the existing graph before the new revision; format 1 rechecks it
// here, only on failure, so a broken store is never blamed on the caller.
func (s *Store) newRevisionFailure(err error, records []Revision, resume bool) error {
	var path *fs.PathError
	var errno syscall.Errno
	if resume || errors.As(err, &path) || errors.As(err, &errno) {
		return err
	}
	if s.Signet.Version == 2 || s.validateGraphWithSources(records, nil) == nil {
		return invalidInput("record does not fit its history: a correction keeps the original record_id, kind and scope and supersedes existing revisions of that record; check the record's history")
	}
	return err
}

func (s *Store) validateRootFiles() error {
	if s.db != nil {
		return nil
	}
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "signet.json", ".gitignore", "README.md", ".DS_Store", ".git", ".mandalore", "memory", "provenance", "foundlings":
		default:
			return fmt.Errorf("unexpected signet entry %s; preserve it outside the bank before synchronization", entry.Name())
		}
		if entry.Type()&os.ModeSymlink != 0 || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return errors.New("signet entries must be regular files or directories")
		}
	}
	return nil
}

func (s *Store) ValidateAuthorship(author Authorship) error {
	return validateAuthorship(author, s.deviceExists)
}

func validateAuthorship(author Authorship, device func(string) error) error {
	if strings.TrimSpace(author.Actor) == "" || strings.TrimSpace(author.Harness) == "" {
		return errors.New("authorship requires actor and harness")
	}
	return device(author.DeviceID)
}

package signetdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Migration states (docs/design/3.0/01-data-model.md, migrations).
const (
	MigrationRunning  = "running"
	MigrationVerified = "verified"
	MigrationFailed   = "failed"
)

// ImportFile is one 2.x file kept verbatim in import_files.
type ImportFile struct {
	Path   string
	SHA256 string
	Bytes  []byte
}

// NewImportFile hashes a file's bytes.
func NewImportFile(path string, data []byte) ImportFile {
	sum := sha256.Sum256(data)
	return ImportFile{Path: path, SHA256: hex.EncodeToString(sum[:]), Bytes: data}
}

// StartMigration inserts a running migration and archives every file, in
// one transaction, and returns the migration's ID. Writes that map the
// files name that ID.
func (s *Store) StartMigration(ctx context.Context, fromFormat int, sourceCommit string, files []ImportFile) (string, error) {
	id := NewID("mig")
	err := s.Transact(ctx, func(w *Tx) error {
		if _, err := w.ExecContext(ctx, "INSERT INTO migrations (migration_id, from_format, source_commit, at, state) VALUES (?, ?, ?, ?, ?)",
			id, fromFormat, sourceCommit, s.now().UnixNano(), MigrationRunning); err != nil {
			return err
		}
		for _, f := range files {
			if NewImportFile(f.Path, f.Bytes).SHA256 != f.SHA256 {
				return errors.New("import file hash mismatch: " + f.Path)
			}
			if _, err := w.ExecContext(ctx, "INSERT INTO import_files (migration_id, path, sha256, bytes) VALUES (?, ?, ?, ?)", id, f.Path, f.SHA256, f.Bytes); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// FinishMigration ends a running migration as verified or failed, with
// its receipt. A migration's state moves forward only.
func (s *Store) FinishMigration(ctx context.Context, id, state string, receipt any) error {
	if state != MigrationVerified && state != MigrationFailed {
		return errors.New("a migration ends verified or failed")
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return s.Transact(ctx, func(w *Tx) error {
		res, err := w.ExecContext(ctx, "UPDATE migrations SET state = ?, receipt = ? WHERE migration_id = ? AND state = ?", state, string(raw), id, MigrationRunning)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("migration is not running")
		}
		return nil
	})
}

// LatestMigration returns the newest migration's ID and state; ok is false
// for a signet that was never migrated.
func (s *Store) LatestMigration(ctx context.Context) (id, state string, ok bool, err error) {
	err = s.db.Reader.QueryRowContext(ctx, "SELECT migration_id, state FROM migrations ORDER BY at DESC, migration_id DESC LIMIT 1").Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return id, state, err == nil, err
}

// ImportFiles returns a migration's archived files, by path.
func (s *Store) ImportFiles(ctx context.Context, id string) ([]ImportFile, error) {
	rows, err := s.db.Reader.QueryContext(ctx, "SELECT path, sha256, bytes FROM import_files WHERE migration_id = ? ORDER BY path", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImportFile
	for rows.Next() {
		var f ImportFile
		if err := rows.Scan(&f.Path, &f.SHA256, &f.Bytes); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

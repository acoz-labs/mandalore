package serverdb

import (
	"context"
	"database/sql"
	"errors"
)

// Ingest tokens (docs/design/3.0/04-server-state.md): one per push
// adoption source, stored only as its SHA-256, scoped to that source. The
// MCP and OAuth paths never read this table, and the ingest path reads
// nothing else, so neither kind of token works on the other's path.

// PutIngestToken stores a new ingest token's hash for one source.
func (s *Store) PutIngestToken(ctx context.Context, hash, slug, sourceID string, now int64) error {
	_, err := s.DB.Writer.ExecContext(ctx, "INSERT INTO ingest_tokens (token_hash, signet_slug, source_id, created_at) VALUES (?, ?, ?, ?)",
		hash, slug, sourceID, now)
	return err
}

// RevokeIngestTokens deletes every token of one source and says how many.
func (s *Store) RevokeIngestTokens(ctx context.Context, slug, sourceID string) (int, error) {
	res, err := s.DB.Writer.ExecContext(ctx, "DELETE FROM ingest_tokens WHERE signet_slug = ? AND source_id = ?", slug, sourceID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ErrNoIngestToken: no token has that hash.
var ErrNoIngestToken = errors.New("no such ingest token")

// IngestToken looks a token up by its hash: the signet and source it may
// push to.
func (s *Store) IngestToken(ctx context.Context, hash string) (slug, sourceID string, err error) {
	err = s.DB.Reader.QueryRowContext(ctx, "SELECT signet_slug, source_id FROM ingest_tokens WHERE token_hash = ?", hash).Scan(&slug, &sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNoIngestToken
	}
	return slug, sourceID, err
}

// DeleteIngestToken deletes one token by its hash.
func (s *Store) DeleteIngestToken(ctx context.Context, hash string) (int, error) {
	res, err := s.DB.Writer.ExecContext(ctx, "DELETE FROM ingest_tokens WHERE token_hash = ?", hash)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

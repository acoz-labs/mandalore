package migrate2x

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/acoz-labs/mandalore/internal/server"
)

// writeOAuth maps 2.x OAuth state into server.db
// (docs/design/3.0/04-server-state.md, "From 2.x"). Every secret is
// already a SHA-256 hash in 2.x; server.db's CHECKs refuse anything else.
func writeOAuth(ctx context.Context, tx *sql.Tx, st server.Migrated2xState) error {
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	if len(st.OwnerUserID) > 0 {
		if err := exec("INSERT INTO owner (id, user_id) VALUES (1, ?)", st.OwnerUserID); err != nil {
			return err
		}
	}
	for _, p := range st.Passkeys {
		// 2.x kept no enrolment time.
		if err := exec("INSERT INTO passkeys (credential_id, credential, enrolled_at) VALUES (?, ?, NULL)", p.ID, string(p.Credential)); err != nil {
			return err
		}
	}
	if e := st.Enrollment; e != nil {
		if err := exec("INSERT INTO owner_enrollments (link_hash, expires_at, replaces) VALUES (?, ?, ?)", e.LinkHash, e.Expires.UnixNano(), e.Replaces); err != nil {
			return err
		}
	}
	for _, c := range st.Clients {
		uris := c.RedirectURIs
		if uris == nil {
			uris = []string{}
		}
		raw, err := json.Marshal(uris)
		if err != nil {
			return err
		}
		if err := exec("INSERT INTO oauth_clients (client_id, name, kind, redirect_uris, metadata_document, registered_at) VALUES (?, ?, ?, ?, ?, ?)",
			c.ID, c.Name, c.Kind, string(raw), c.Document, c.Registered.UnixNano()); err != nil {
			return err
		}
	}
	for _, in := range st.Installations {
		if err := exec("INSERT INTO installations (installation_id, client_id, first_seen, last_used, label, hint, role) VALUES (?, ?, ?, ?, ?, ?, 'agent')",
			in.ID, in.Client, in.FirstSeen.UnixNano(), in.LastUsed.UnixNano(), text(in.Label), text(in.Hint)); err != nil {
			return err
		}
		for slug, scope := range in.Grants {
			if err := exec("INSERT INTO grants (installation_id, signet_slug, scope) VALUES (?, ?, ?)", in.ID, slug, scope); err != nil {
				return err
			}
		}
	}
	for _, t := range st.Tokens {
		if err := exec("INSERT INTO tokens (token_hash, kind, client_id, installation_id, signet_slug, family, scope, expires_at, used) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			t.Hash, t.Kind, t.Client, text(t.Installation), t.Signet, t.Family, t.Scope, t.Expires.UnixNano(), t.Used); err != nil {
			return err
		}
	}
	return exec("INSERT INTO state_imports (source, sha256, at) VALUES ('oauth.json', ?, CAST(unixepoch('subsec') * 1000000000 AS INTEGER))", st.SHA256)
}

func text(v string) any {
	if v == "" {
		return nil
	}
	return v
}

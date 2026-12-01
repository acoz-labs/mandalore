package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// OAuth state in server.db (docs/design/3.0/04-server-state.md). The
// in-memory oauthState stays the model every 2.x rule works on; these
// functions load it from the tables and save it back in one transaction.

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var bg = context.Background()

func nanoTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromNano(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func nullText(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func oauthVersion(q sqlQuerier) (int64, error) {
	var v int64
	err := q.QueryRowContext(bg, "SELECT version FROM oauth_meta WHERE id = 1").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

func bumpOAuthVersion(tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(bg, "INSERT INTO oauth_meta (id, version) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET version = version + 1"); err != nil {
		return 0, err
	}
	return oauthVersion(tx)
}

func loadOAuth(q sqlQuerier) (oauthState, error) {
	st := oauthState{Version: stateVersion}
	st.init()
	if err := q.QueryRowContext(bg, "SELECT user_id FROM owner WHERE id = 1").Scan(&st.Owner.UserID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	rows, err := q.QueryContext(bg, "SELECT credential FROM passkeys ORDER BY coalesce(enrolled_at, 0), credential_id")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var raw string
		var c webauthn.Credential
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return st, err
		}
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			rows.Close()
			return st, err
		}
		st.Owner.Credentials = append(st.Owner.Credentials, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return st, err
	}
	var expires int64
	err = q.QueryRowContext(bg, "SELECT link_hash, expires_at, replaces FROM owner_enrollments ORDER BY expires_at DESC LIMIT 1").Scan(&st.Owner.Enrollment, &expires, &st.Owner.EnrollmentReplaces)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	st.Owner.EnrollmentExpires = fromNano(expires)
	rows, err = q.QueryContext(bg, "SELECT client_id, name, kind, redirect_uris, metadata_document, registered_at FROM oauth_clients")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var c oauthClient
		var uris string
		var reg int64
		if err := rows.Scan(&c.ID, &c.Name, &c.Kind, &uris, &c.Document, &reg); err != nil {
			rows.Close()
			return st, err
		}
		if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
			rows.Close()
			return st, err
		}
		c.Registered = fromNano(reg)
		st.Clients[c.ID] = &c
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return st, err
	}
	rows, err = q.QueryContext(bg, "SELECT installation_id, client_id, first_seen, last_used, coalesce(label, ''), coalesce(hint, '') FROM installations")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		in := installation{Grants: map[string]Scope{}}
		var first, last int64
		if err := rows.Scan(&in.ID, &in.Client, &first, &last, &in.Label, &in.Hint); err != nil {
			rows.Close()
			return st, err
		}
		in.FirstSeen, in.LastUsed = fromNano(first), fromNano(last)
		st.Installations[in.ID] = &in
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return st, err
	}
	rows, err = q.QueryContext(bg, "SELECT installation_id, signet_slug, scope FROM grants")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var id, slug, scope string
		if err := rows.Scan(&id, &slug, &scope); err != nil {
			rows.Close()
			return st, err
		}
		if in := st.Installations[id]; in != nil {
			in.Grants[slug] = Scope(scope)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return st, err
	}
	rows, err = q.QueryContext(bg, "SELECT token_hash, kind, client_id, coalesce(installation_id, ''), signet_slug, family, scope, expires_at, used FROM tokens")
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var t oauthToken
		var hash, scope string
		var exp int64
		if err := rows.Scan(&hash, &t.Kind, &t.Client, &t.Installation, &t.Signet, &t.Family, &scope, &exp, &t.Used); err != nil {
			rows.Close()
			return st, err
		}
		t.Scope, t.Expires = Scope(scope), fromNano(exp)
		st.Tokens[hash] = &t
	}
	return st, errors.Join(rows.Err(), rows.Close())
}

// saveOAuth replaces the stored state with st. A passkey keeps its stored
// enrolment time; a new one gets now, or none when now is zero (a 2.x
// import: 2.x kept no times). Owner sessions end only when st asks; client
// devices and everything else in server.db are left as they are.
func saveOAuth(tx *sql.Tx, st oauthState, now time.Time) error {
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(bg, q, args...)
		return err
	}
	enrolled := map[string]any{}
	rows, err := tx.QueryContext(bg, "SELECT credential_id, enrolled_at FROM passkeys")
	if err != nil {
		return err
	}
	for rows.Next() {
		var id []byte
		var at sql.NullInt64
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return err
		}
		if at.Valid {
			enrolled[string(id)] = at.Int64
		} else {
			enrolled[string(id)] = nil
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	// An installation keeps its stored role; the 2.x model has none.
	roles := map[string]string{}
	if rows, err = tx.QueryContext(bg, "SELECT installation_id, role FROM installations"); err != nil {
		return err
	}
	for rows.Next() {
		var id, role string
		if err := rows.Scan(&id, &role); err != nil {
			rows.Close()
			return err
		}
		roles[id] = role
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if st.endSessions {
		if err := exec("DELETE FROM owner_sessions"); err != nil {
			return err
		}
	}
	for _, table := range []string{"tokens", "grants", "installations", "oauth_clients", "passkeys", "owner_enrollments", "owner"} {
		if err := exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	if len(st.Owner.UserID) > 0 {
		if err := exec("INSERT INTO owner (id, user_id) VALUES (1, ?)", st.Owner.UserID); err != nil {
			return err
		}
	}
	for _, c := range st.Owner.Credentials {
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		at, ok := enrolled[string(c.ID)]
		if !ok && !now.IsZero() {
			at = now.UnixNano()
		}
		if err := exec("INSERT INTO passkeys (credential_id, credential, enrolled_at) VALUES (?, ?, ?)", c.ID, string(raw), at); err != nil {
			return err
		}
	}
	if st.Owner.Enrollment != "" {
		if err := exec("INSERT INTO owner_enrollments (link_hash, expires_at, replaces) VALUES (?, ?, ?)", st.Owner.Enrollment, nanoTime(st.Owner.EnrollmentExpires), st.Owner.EnrollmentReplaces); err != nil {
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
			c.ID, c.Name, c.Kind, string(raw), c.Document, nanoTime(c.Registered)); err != nil {
			return err
		}
	}
	for _, in := range st.Installations {
		if err := exec("INSERT INTO installations (installation_id, client_id, first_seen, last_used, label, hint, role) VALUES (?, ?, ?, ?, ?, ?, ?)",
			in.ID, in.Client, nanoTime(in.FirstSeen), nanoTime(in.LastUsed), nullText(in.Label), nullText(in.Hint), cmp.Or(roles[in.ID], "agent")); err != nil {
			return err
		}
		for slug, scope := range in.Grants {
			if err := exec("INSERT INTO grants (installation_id, signet_slug, scope) VALUES (?, ?, ?)", in.ID, slug, string(scope)); err != nil {
				return err
			}
		}
	}
	for hash, t := range st.Tokens {
		if err := exec("INSERT INTO tokens (token_hash, kind, client_id, installation_id, signet_slug, family, scope, expires_at, used) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			hash, t.Kind, t.Client, nullText(t.Installation), t.Signet, t.Family, string(t.Scope), nanoTime(t.Expires), t.Used); err != nil {
			return err
		}
	}
	return nil
}

package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// importMigrated2xOAuth carries a 2.x server's oauth.json from its state
// directory into server.db, inside the caller's transaction
// (docs/design/3.0/04-server-state.md, "From 2.x"). It reads the file with
// 2.x's own state reader, so 2.0.2's in-memory conversion of older files
// applies, and saves it as the server saves its own state. Secrets stay
// hashes, as 2.x keeps them. A server.db that already imported the same
// file is left alone; one that imported a different file is refused. It
// returns the file's SHA-256 ("absent" when there is none) and whether
// this call imported it.
func importMigrated2xOAuth(ctx context.Context, tx *sql.Tx, stateDir string) (string, bool, error) {
	raw, err := os.ReadFile(filepath.Join(stateDir, oauthStateFile))
	sum := "absent"
	var st oauthState
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", false, err
	default:
		h := sha256.Sum256(raw)
		sum = hex.EncodeToString(h[:])
		// readState's decoding, from the bytes just hashed.
		if err := json.Unmarshal(raw, &st); err != nil {
			return "", false, errors.New("OAuth state unreadable")
		}
	}
	st.init()
	var recorded string
	switch err := tx.QueryRowContext(ctx, "SELECT sha256 FROM state_imports WHERE source = 'oauth.json'").Scan(&recorded); {
	case err == nil:
		if recorded != sum {
			return sum, false, errors.New("oauth.json changed since an earlier signet's migration; migrate every signet within one stop of the 2.x server")
		}
		return sum, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return sum, false, err
	}
	if err := saveOAuth(tx, st, time.Time{}); err != nil {
		return sum, false, err
	}
	if _, err := bumpOAuthVersion(tx); err != nil {
		return sum, false, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO state_imports (source, sha256, at) VALUES ('oauth.json', ?, ?)", sum, time.Now().UnixNano())
	return sum, err == nil, err
}

// ImportMigrated2x carries a 2.x server's state for one signet into
// server.db inside the caller's transaction: oauth.json (once for every
// signet; importMigrated2xOAuth) and the signet's client device registry,
// so each client keeps its 2.x device. It returns oauth.json's SHA-256,
// whether this call imported it, and the number of client devices.
func ImportMigrated2x(ctx context.Context, tx *sql.Tx, stateDir, slug string) (string, bool, int, error) {
	devices, err := readMigrated2xDevices(stateDir, slug)
	if err != nil {
		return "", false, 0, err
	}
	sum, imported, err := importMigrated2xOAuth(ctx, tx, stateDir)
	if err != nil {
		return sum, false, 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM client_devices WHERE signet_slug = ?", slug); err != nil {
		return sum, false, 0, err
	}
	for key, device := range devices {
		if _, err := tx.ExecContext(ctx, "INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES (?, ?, ?)", slug, key, device); err != nil {
			return sum, false, 0, err
		}
	}
	return sum, imported, len(devices), nil
}

// readMigrated2xDevices reads one signet's 2.x client device registry
// (state_dir/signets/<slug>/devices.json), keyed by device key.
func readMigrated2xDevices(stateDir, slug string) (map[string]string, error) {
	devices := map[string]string{}
	if !slugPattern.MatchString(slug) {
		return nil, errors.New("invalid signet slug")
	}
	if err := readState(filepath.Join(stateDir, "signets", slug, "devices.json"), &devices); err != nil {
		return nil, errors.New("client device registry unreadable")
	}
	return devices, nil
}

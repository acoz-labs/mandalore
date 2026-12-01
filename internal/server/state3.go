package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Migrated2xState is the 2.x server state a 3.0 migration carries into
// server.db (docs/design/3.0/04-server-state.md, "From 2.x"): read with
// 2.x's own state reader, so 2.0.2's in-memory conversion of older files
// applies, and exported as plain data. Secrets are hashes, as 2.x keeps them.
type Migrated2xState struct {
	// SHA256 is of oauth.json's bytes; "absent" when there is none.
	SHA256        string
	OwnerUserID   []byte
	Passkeys      []MigratedPasskey
	Enrollment    *MigratedEnrollment
	Clients       []MigratedClient
	Installations []MigratedInstallation
	Tokens        []MigratedToken
}

type MigratedPasskey struct {
	ID         []byte
	Credential json.RawMessage // webauthn.Credential as JSON
}

type MigratedEnrollment struct {
	LinkHash string
	Expires  time.Time
	Replaces bool
}

type MigratedClient struct {
	ID, Name, Kind string
	RedirectURIs   []string
	Document       bool
	Registered     time.Time
}

type MigratedInstallation struct {
	ID, Client, Label, Hint string
	FirstSeen, LastUsed     time.Time
	Grants                  map[string]string // signet slug → read | read-write
}

type MigratedToken struct {
	Hash, Kind, Client, Installation, Signet, Family, Scope string
	Expires                                                 time.Time
	Used                                                    bool
}

// ReadMigrated2xState reads a 2.x server's oauth.json from its state
// directory. It writes nothing.
func ReadMigrated2xState(stateDir string) (Migrated2xState, error) {
	var out Migrated2xState
	raw, err := os.ReadFile(filepath.Join(stateDir, oauthStateFile))
	var st oauthState
	switch {
	case errors.Is(err, os.ErrNotExist):
		out.SHA256 = "absent"
	case err != nil:
		return out, err
	default:
		sum := sha256.Sum256(raw)
		out.SHA256 = hex.EncodeToString(sum[:])
		// readState's decoding, from the bytes just hashed.
		if err := json.Unmarshal(raw, &st); err != nil {
			return out, errors.New("OAuth state unreadable")
		}
	}
	st.init()
	out.OwnerUserID = st.Owner.UserID
	for _, c := range st.Owner.Credentials {
		cred, err := json.Marshal(c)
		if err != nil {
			return out, err
		}
		out.Passkeys = append(out.Passkeys, MigratedPasskey{ID: c.ID, Credential: cred})
	}
	if st.Owner.Enrollment != "" {
		out.Enrollment = &MigratedEnrollment{LinkHash: st.Owner.Enrollment, Expires: st.Owner.EnrollmentExpires, Replaces: st.Owner.EnrollmentReplaces}
	}
	for _, c := range st.Clients {
		out.Clients = append(out.Clients, MigratedClient{ID: c.ID, Name: c.Name, Kind: c.Kind, RedirectURIs: c.RedirectURIs, Document: c.Document, Registered: c.Registered})
	}
	for _, in := range st.Installations {
		grants := map[string]string{}
		for slug, scope := range in.Grants {
			grants[slug] = string(scope)
		}
		out.Installations = append(out.Installations, MigratedInstallation{ID: in.ID, Client: in.Client, Label: in.Label, Hint: in.Hint, FirstSeen: in.FirstSeen, LastUsed: in.LastUsed, Grants: grants})
	}
	for hash, t := range st.Tokens {
		out.Tokens = append(out.Tokens, MigratedToken{Hash: hash, Kind: t.Kind, Client: t.Client, Installation: t.Installation, Signet: t.Signet, Family: t.Family, Scope: string(t.Scope), Expires: t.Expires, Used: t.Used})
	}
	sort.Slice(out.Clients, func(i, j int) bool { return out.Clients[i].ID < out.Clients[j].ID })
	sort.Slice(out.Installations, func(i, j int) bool { return out.Installations[i].ID < out.Installations[j].ID })
	sort.Slice(out.Tokens, func(i, j int) bool { return out.Tokens[i].Hash < out.Tokens[j].Hash })
	return out, nil
}

// ReadMigrated2xDevices reads one signet's 2.x client device registry
// (state_dir/signets/<slug>/devices.json), keyed by device key.
func ReadMigrated2xDevices(stateDir, slug string) (map[string]string, error) {
	devices := map[string]string{}
	if !slugPattern.MatchString(slug) {
		return nil, errors.New("invalid signet slug")
	}
	if err := readState(filepath.Join(stateDir, "signets", slug, "devices.json"), &devices); err != nil {
		return nil, errors.New("client device registry unreadable")
	}
	return devices, nil
}

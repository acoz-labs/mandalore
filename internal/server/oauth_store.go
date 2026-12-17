package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	accessTTL      = time.Hour
	refreshTTL     = 30 * 24 * time.Hour
	pendingTTL     = 24 * time.Hour
	maxPending     = 20
	enrollmentTTL  = 10 * time.Minute
	tokenAccess    = "access"
	tokenRefresh   = "refresh"
	oauthStateFile = "oauth.json"
	// stateVersion 2 keeps grants per installation. Version 1 (2.0.0 and
	// 2.0.1, which write no version) kept them per client.
	stateVersion = 2
)

// oauthState is everything OAuth keeps across restarts. Tokens and the owner
// enrollment link are stored only as SHA-256 hashes.
type oauthState struct {
	Version       int                      `json:"version,omitempty"`
	Clients       map[string]*oauthClient  `json:"clients"`
	Installations map[string]*installation `json:"installations"`
	Tokens        map[string]*oauthToken   `json:"tokens"`
	Owner         ownerState               `json:"owner"`
	// endSessions asks the save to end every owner session, as replacing
	// the passkeys does. It is never stored.
	endSessions bool
}

// oauthClient is one identity: a DCR registration or a client ID metadata
// document URL. It is pending until the owner approves an installation of it.
type oauthClient struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Kind         string    `json:"kind"`
	RedirectURIs []string  `json:"redirect_uris"`
	Document     bool      `json:"metadata_document,omitempty"`
	Registered   time.Time `json:"registered"`
	// Legacy is the per-client grant that version 1 reads: signet slug →
	// the widest scope of the client's installations. It is rewritten on
	// every save, so rolling back to 2.0.1 keeps the grants, and read only
	// to migrate a version 1 state.
	Legacy map[string]Scope `json:"grants,omitempty"`
}

// installation is one approved copy of a client, holding the owner's grants.
// Every installation of a metadata-document client shares its client_id, so
// each approval creates a new installation, and its token family is the
// installation's. A DCR registration belongs to one installation, so it has
// one, which later authorizations reuse.
type installation struct {
	ID        string           `json:"id"`
	Client    string           `json:"client"`
	Grants    map[string]Scope `json:"grants"` // signet slug → scope
	FirstSeen time.Time        `json:"first_seen"`
	// LastUsed is the last token issue or, to within lastUsedEvery, the
	// last authenticated MCP request.
	LastUsed time.Time `json:"last_used"`
	// Label is the owner's name for it, set with `server clients label`.
	Label string `json:"label,omitempty"`
	// Hint is the truncated User-Agent of the browser that approved it.
	Hint string `json:"hint,omitempty"`
}

type oauthToken struct {
	Kind         string    `json:"kind"`
	Client       string    `json:"client"`
	Installation string    `json:"installation,omitempty"`
	Signet       string    `json:"signet"`
	Family       string    `json:"family"`
	Scope        Scope     `json:"scope"`
	Expires      time.Time `json:"expires"`
	// Used marks a rotated refresh token, kept until it expires so a replay
	// can be recognised and its family revoked.
	Used bool `json:"used,omitempty"`
}

type ownerState struct {
	UserID            []byte                `json:"user_id,omitempty"`
	Credentials       []webauthn.Credential `json:"credentials,omitempty"`
	Enrollment        string                `json:"enrollment,omitempty"`
	EnrollmentExpires time.Time             `json:"enrollment_expires,omitzero"`
	// EnrollmentReplaces makes the enrolled passkey the only one.
	EnrollmentReplaces bool `json:"enrollment_replaces,omitempty"`
}

// errStore matches every failure to lock, read or save the OAuth state, so
// callers can tell the server's failure from an error fn returns.
var errStore = errors.New("OAuth state store failure")

// storeError is a store failure with the message the client sees.
type storeError string

func (e storeError) Error() string        { return string(e) }
func (e storeError) Is(target error) bool { return target == errStore }

// oauthFault fails the store's reads ("read") or saves ("save") in tests,
// as an unreadable or read-only oauth.json did in 2.x. Production never
// sets it.
var oauthFault = func(stage string) error { return nil }

// oauthStore is the OAuth state in server.db. The server and the admin CLI
// share it: each update is one write transaction, and readers reload when
// oauth_meta's version moves, so a revoke from the CLI takes effect on the
// next request. Tokens and links are stored only as SHA-256 hashes.
type oauthStore struct {
	db  *serverdb.Store
	now func() time.Time

	mu      sync.Mutex
	state   oauthState
	version int64
	loaded  bool
	owned   bool // the admin CLI's own server.db, closed with the store
}

// close releases the server.db an admin command opened for this store.
func (s *oauthStore) close() {
	if s.owned {
		s.db.Close()
	}
}

func openOAuthStore(db *serverdb.Store, now func() time.Time) (*oauthStore, error) {
	s := &oauthStore{db: db, now: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reload(); err != nil {
		return nil, errors.New("OAuth state unreadable")
	}
	return s, nil
}

// reload reads the state if another writer changed it. The caller holds mu.
func (s *oauthStore) reload() error {
	if err := oauthFault("read"); err != nil {
		return err
	}
	// One read transaction, so a concurrent save is seen whole or not at all.
	tx, err := s.db.DB.Reader.BeginTx(bg, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	version, err := oauthVersion(tx)
	if err != nil {
		return err
	}
	if s.loaded && version == s.version {
		return nil
	}
	st, err := loadOAuth(tx)
	if err != nil {
		return err
	}
	s.state, s.version, s.loaded = st, version, true
	return nil
}

func (st *oauthState) init() {
	if st.Clients == nil {
		st.Clients = map[string]*oauthClient{}
	}
	if st.Installations == nil {
		st.Installations = map[string]*installation{}
	}
	if st.Tokens == nil {
		st.Tokens = map[string]*oauthToken{}
	}
	if st.Version < stateVersion {
		st.migrate()
	}
}

// migrate turns version 1's per-client grants into installations, so every
// live token keeps working with no new consent. A DCR client becomes one
// installation holding all its tokens. A metadata-document client becomes one
// installation per live token family, each with the client's grant, since
// version 1 can't tell which installation was approved with which scope. A
// document client with no live tokens has no installation left to keep.
// Installation IDs derive from the client and family, so the server and the
// admin CLI agree on them before the migrated state is first saved.
func (st *oauthState) migrate() {
	for _, c := range st.Clients {
		if len(c.Legacy) == 0 {
			continue
		}
		install := func(key string) *installation {
			id := "inst-" + hashSecret("migrated\x00" + key)[:16]
			if st.Installations[id] == nil {
				st.Installations[id] = &installation{ID: id, Client: c.ID, Grants: maps.Clone(c.Legacy), FirstSeen: c.Registered, LastUsed: c.Registered}
			}
			return st.Installations[id]
		}
		if !c.Document {
			install(c.ID)
		}
		for _, t := range st.Tokens {
			if t.Client != c.ID {
				continue
			}
			key := c.ID
			if c.Document {
				key += "\x00" + t.Family
			}
			in := install(key)
			if issued := t.issued(); issued.After(in.LastUsed) {
				in.LastUsed = issued
			}
			t.Installation = in.ID
		}
	}
	st.Version = stateVersion
}

// issued is when a token was issued, from its fixed lifetime.
func (t *oauthToken) issued() time.Time {
	if t.Kind == tokenRefresh {
		return t.Expires.Add(-refreshTTL)
	}
	return t.Expires.Add(-accessTTL)
}

// installationsOf returns a client's installations, oldest first.
func (st *oauthState) installationsOf(client string) []*installation {
	var out []*installation
	for _, in := range st.Installations {
		if in.Client == client {
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(x, y *installation) int {
		return cmp.Or(x.FirstSeen.Compare(y.FirstSeen), strings.Compare(x.ID, y.ID))
	})
	return out
}

// newInstallation records an installation of a client with no grants yet.
func (st *oauthState) newInstallation(client string, now time.Time) *installation {
	in := &installation{ID: "inst-" + hashSecret(secret())[:16], Client: client, Grants: map[string]Scope{}, FirstSeen: now, LastUsed: now}
	st.Installations[in.ID] = in
	return in
}

// liveTokens counts each installation's tokens that can still be used.
func (st *oauthState) liveTokens(now time.Time) map[string]int {
	live := map[string]int{}
	for _, t := range st.Tokens {
		if !t.Used && now.Before(t.Expires) {
			live[t.Installation]++
		}
	}
	return live
}

// expired reports whether an installation can never be used again: one of a
// document client with no live token, past the time its approval's code
// could still be redeemed. Its next authorization is a new installation. A
// DCR installation never expires, since its client authorizes again with
// its grant.
func (st *oauthState) expired(in *installation, live map[string]int, now time.Time) bool {
	c := st.Clients[in.Client]
	return c != nil && c.Document && live[in.ID] == 0 && !now.Before(in.LastUsed.Add(codeTTL))
}

// grantFor returns a token's current grant on its signet, or "" when the
// client, the installation or the grant is gone.
func (st *oauthState) grantFor(t *oauthToken) Scope {
	in := st.Installations[t.Installation]
	if in == nil || in.Client != t.Client || st.Clients[t.Client] == nil {
		return ""
	}
	return in.Grants[t.Signet]
}

// view runs fn on the current state. fn must not modify it.
func (s *oauthStore) view(fn func(*oauthState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reload(); err != nil {
		return storeError("OAuth state unreadable")
	}
	return fn(&s.state)
}

// update applies fn to the latest state in one write transaction and saves
// it if fn succeeds. Expired tokens, pending clients and enrollments are
// pruned.
func (s *oauthStore) update(fn func(*oauthState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var next oauthState
	var version int64
	var fnErr error
	err := s.db.DB.Transact(context.Background(), func(tx *sql.Tx) error {
		if err := oauthFault("read"); err != nil {
			return storeError("OAuth state unreadable")
		}
		cur, err := loadOAuth(tx)
		if err != nil {
			return storeError("OAuth state unreadable")
		}
		next = cur.clone()
		if fnErr = fn(&next); fnErr != nil {
			return fnErr
		}
		next.prune(s.now())
		if err := oauthFault("save"); err != nil {
			return storeError("cannot save OAuth state")
		}
		if err := saveOAuth(tx, next, s.now()); err != nil {
			return storeError("cannot save OAuth state")
		}
		if version, err = bumpOAuthVersion(tx); err != nil {
			return storeError("cannot save OAuth state")
		}
		return nil
	})
	if fnErr != nil {
		return fnErr
	}
	if err != nil {
		if errors.Is(err, errStore) {
			return err
		}
		return storeError("OAuth state unavailable")
	}
	s.state, s.version, s.loaded = next, version, true
	return nil
}

// clone copies the state deeply enough that a failed update leaves the
// cached state untouched.
func (st oauthState) clone() oauthState {
	out := oauthState{Version: st.Version, Clients: map[string]*oauthClient{}, Installations: map[string]*installation{}, Tokens: map[string]*oauthToken{}, Owner: st.Owner}
	out.Owner.Credentials = append([]webauthn.Credential(nil), st.Owner.Credentials...)
	for id, c := range st.Clients {
		cp := *c
		cp.RedirectURIs = append([]string(nil), c.RedirectURIs...)
		cp.Legacy = maps.Clone(c.Legacy)
		out.Clients[id] = &cp
	}
	for id, in := range st.Installations {
		cp := *in
		cp.Grants = maps.Clone(in.Grants)
		out.Installations[id] = &cp
	}
	for h, t := range st.Tokens {
		cp := *t
		out.Tokens[h] = &cp
	}
	return out
}

// prune drops expired tokens and whatever no longer has an owner. An
// installation of a document client is its token family, so it goes once it
// has no tokens and no use for pendingTTL; a DCR installation lasts as long
// as its client, as the client's approval did in version 1.
func (st *oauthState) prune(now time.Time) {
	for id, in := range st.Installations {
		if st.Clients[in.Client] == nil {
			delete(st.Installations, id)
		}
	}
	live := map[string]bool{}
	for h, t := range st.Tokens {
		if !now.Before(t.Expires) || st.Clients[t.Client] == nil || st.Installations[t.Installation] == nil {
			delete(st.Tokens, h)
			continue
		}
		live[t.Installation] = true
	}
	for id, in := range st.Installations {
		if st.Clients[in.Client].Document && !live[id] && !now.Before(in.LastUsed.Add(pendingTTL)) {
			delete(st.Installations, id)
		}
	}
	for id, c := range st.Clients {
		if !c.approved(st) && !now.Before(c.Registered.Add(pendingTTL)) {
			delete(st.Clients, id)
		}
	}
	if !now.Before(st.Owner.EnrollmentExpires) {
		st.Owner.Enrollment, st.Owner.EnrollmentExpires, st.Owner.EnrollmentReplaces = "", time.Time{}, false
	}
}

// sweep saves the state only if a prune would remove something, so an idle
// server's hourly sweep writes nothing (and its backup ships nothing). It
// reports whether it saved.
func (s *oauthStore) sweep() (bool, error) {
	s.mu.Lock()
	if err := s.reload(); err != nil {
		s.mu.Unlock()
		return false, storeError("OAuth state unreadable")
	}
	next := s.state.clone()
	before := [4]int{len(next.Clients), len(next.Installations), len(next.Tokens), len(next.Owner.Enrollment)}
	next.prune(s.now())
	after := [4]int{len(next.Clients), len(next.Installations), len(next.Tokens), len(next.Owner.Enrollment)}
	s.mu.Unlock()
	if before == after {
		return false, nil
	}
	return true, s.update(func(*oauthState) error { return nil })
}

// evictPending makes room for one more pending client by removing the oldest
// pending ones, so registrations that are never approved can't fill the cap
// for good. A client with any grant is never touched. With maxPending at least
// registerLimit, a new registration survives at least registerWindow, longer
// than its consent request lasts.
func (st *oauthState) evictPending(now time.Time) {
	var pending []*oauthClient
	for _, c := range st.Clients {
		if !c.approved(st) && now.Before(c.Registered.Add(pendingTTL)) {
			pending = append(pending, c)
		}
	}
	if len(pending) < maxPending {
		return
	}
	slices.SortFunc(pending, func(x, y *oauthClient) int {
		return cmp.Or(x.Registered.Compare(y.Registered), strings.Compare(x.ID, y.ID))
	})
	for _, c := range pending[:len(pending)-maxPending+1] {
		delete(st.Clients, c.ID)
	}
}

// revokeFamily deletes every token issued from one authorization.
func (st *oauthState) revokeFamily(family string) {
	for h, t := range st.Tokens {
		if t.Family == family {
			delete(st.Tokens, h)
		}
	}
}

// approved reports whether the client has any installation.
func (c *oauthClient) approved(st *oauthState) bool {
	return len(st.installationsOf(c.ID)) > 0
}

// revokeClient deletes a client and its installations, and returns how many
// installations it had.
func (st *oauthState) revokeClient(id string) int {
	n := st.revokeInstallations(func(in *installation) bool { return in.Client == id })
	delete(st.Clients, id)
	return n
}

// revokeInstallations deletes the matching installations and returns how
// many there were. The prune before every save deletes their tokens.
func (st *oauthState) revokeInstallations(match func(*installation) bool) int {
	n := 0
	for id, in := range st.Installations {
		if match(in) {
			delete(st.Installations, id)
			n++
		}
	}
	return n
}

// secretLen is the length of every secret's text.
var secretLen = base64.RawURLEncoding.EncodedLen(32)

// secret returns a random URL-safe token of 32 bytes.
func secret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashSecret(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

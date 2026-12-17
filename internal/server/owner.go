package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	// sessionCookie is the owner session's cookie, except on plain-http
	// loopback (ownerCookie).
	sessionCookie = "__Host-mandalore-owner"
	sessionTTL    = 12 * time.Hour
	ceremonyTTL   = 5 * time.Minute
)

type ownerSession struct {
	csrf    string
	expires time.Time
}

// ceremony is a passkey registration or login in progress. A registration
// remembers which enrollment link started it.
type ceremony struct {
	data       webauthn.SessionData
	enrollment string
	expires    time.Time
}

// ownerServer is the owner's side of the server: passkey enrollment and
// sign-in, the owner session, and the pages' shared rendering. It knows no
// signet and no OAuth client, so a server built with it alone (auth
// loopback-trust, #428) has no client endpoint and can't put bearer
// protection on MCP; authServer adds those.
type ownerServer struct {
	owner  string      // the passkey's display name
	origin string      // Config.pagesOrigin
	cookie http.Cookie // the session cookie's name and Secure attribute
	bound  string      // pages_url, which its sessions' hashes cover, or empty
	// trusted says MCP on this origin takes loopback requests with no token
	// (auth loopback-trust), so the pages' policies keep their script off it.
	trusted   bool
	store     *oauthStore
	state     *serverdb.Store // owner sessions
	webauthn  *webauthn.WebAuthn
	now       func() time.Time
	endpoints map[string]http.Handler

	mu         sync.Mutex
	ceremonies map[string]*ceremony
}

func newOwnerServer(c Config, state *serverdb.Store, now func() time.Time) (*ownerServer, error) {
	store, err := openOAuthStore(state, now)
	if err != nil {
		return nil, err
	}
	own, _ := url.Parse(c.pagesOrigin())
	w, err := webauthn.New(&webauthn.Config{RPID: own.Hostname(), RPDisplayName: "Mandalore", RPOrigins: []string{c.pagesOrigin()}})
	if err != nil {
		return nil, errors.New("public_url cannot serve passkeys")
	}
	o := &ownerServer{owner: c.Owner.Name, origin: c.pagesOrigin(), cookie: ownerCookie(own), bound: c.PagesURL, trusted: c.auth() == AuthLoopbackTrust, store: store, state: state, webauthn: w, now: now, ceremonies: map[string]*ceremony{}}
	o.endpoints = map[string]http.Handler{
		"/owner/enroll":          http.HandlerFunc(o.enrollPage),
		"/owner/register/begin":  http.HandlerFunc(o.registerBegin),
		"/owner/register/finish": http.HandlerFunc(o.registerFinish),
		"/owner/login/begin":     http.HandlerFunc(o.loginBegin),
		"/owner/login/finish":    http.HandlerFunc(o.loginFinish),
		"/creed":                 http.HandlerFunc(o.creedPageHandler),
	}
	return o, nil
}

// ownerCookie is the session cookie's name and Secure attribute for an
// owner origin. Safari keeps no Secure cookie from http://localhost (#428), so
// plain http on loopback, and only that, goes without Secure and the __Host-
// prefix that needs it. Browsers send a localhost cookie to every port, so
// the name carries this server's: two servers don't sign each other out.
func ownerCookie(own *url.URL) http.Cookie {
	if own.Scheme != "http" || !loopbackHost(own.Hostname()) {
		return http.Cookie{Name: sessionCookie, Secure: true}
	}
	name := "mandalore-owner"
	if port := own.Port(); port != "" {
		name += "-" + port
	}
	return http.Cookie{Name: name}
}

// connectTo is an owner page's connect-src. Where MCP needs no token, the
// page's script may reach only the paths it uses, never /mcp on the same
// origin; 'self' can't carry a path, so each source names the origin.
func (o *ownerServer) connectTo(paths ...string) string {
	if !o.trusted {
		return "'self'"
	}
	sources := make([]string, len(paths))
	for i, p := range paths {
		sources[i] = o.origin + p
	}
	return strings.Join(sources, " ")
}

// isolate cuts a page off from windows it opens, where MCP needs no token:
// script on the page could otherwise open a response on this origin that has
// no policy, such as net/http's own 431, and call /mcp from that window.
func (o *ownerServer) isolate(h http.Header) {
	if o.trusted {
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
	}
}

// ownerUser is the single owner as a WebAuthn user.
type ownerUser struct {
	state ownerState
	name  string
}

func (u ownerUser) WebAuthnID() []byte                         { return u.state.UserID }
func (u ownerUser) WebAuthnName() string                       { return "owner" }
func (u ownerUser) WebAuthnDisplayName() string                { return u.name }
func (u ownerUser) WebAuthnCredentials() []webauthn.Credential { return u.state.Credentials }

// EnrollOwner creates the one-time owner enrollment link, valid for ten
// minutes. It replaces any earlier unused link. The new passkey is added, or
// with replace it becomes the only one. Shell access to the server is the
// root of trust, so this is also how a lost passkey is recovered.
func EnrollOwner(c Config, replace bool) (string, time.Time, error) {
	if err := c.Validate(); err != nil {
		return "", time.Time{}, err
	}
	if c.auth() == AuthInsecureTest {
		return "", time.Time{}, errors.New("owner passkeys exist only with auth oauth or loopback-trust")
	}
	if !c.passkeyHost() {
		return "", time.Time{}, fmt.Errorf("a passkey needs a host name, not an IP address: set public_url to %s, restart the server, then run this again", c.localhostURL())
	}
	db, err := openServerDB(c)
	if err != nil {
		return "", time.Time{}, err
	}
	defer db.Close()
	store, err := openOAuthStore(db, time.Now)
	if err != nil {
		return "", time.Time{}, err
	}
	token := secret()
	expires := time.Now().Add(enrollmentTTL)
	err = store.update(func(st *oauthState) error {
		if len(st.Owner.UserID) == 0 {
			st.Owner.UserID = make([]byte, 32)
			_, _ = rand.Read(st.Owner.UserID)
		}
		st.Owner.Enrollment, st.Owner.EnrollmentExpires, st.Owner.EnrollmentReplaces = hashSecret(token), expires, replace
		return nil
	})
	// The token travels in the fragment, which browsers never send to the
	// server or a proxy in front of it.
	return c.pagesOrigin() + "/owner/enroll#" + token, expires, err
}

func (o *ownerServer) user() (ownerUser, error) {
	var u ownerUser
	err := o.store.view(func(st *oauthState) error {
		u = ownerUser{state: st.Owner, name: o.owner}
		u.state.Credentials = append([]webauthn.Credential(nil), st.Owner.Credentials...)
		return nil
	})
	return u, err
}

// enrolled reports whether a passkey for the owner origin's host is
// enrolled, and whether one is only for another host, as after the origin
// moved. A passkey keeps its registration's client data, which names the
// origin; one without it may be for either.
func (o *ownerServer) enrolled() (here, elsewhere, unknown bool, err error) {
	own, _ := url.Parse(o.origin)
	err = o.store.view(func(st *oauthState) error {
		for _, c := range st.Owner.Credentials {
			var data struct {
				Origin string `json:"origin"`
			}
			_ = json.Unmarshal(c.Attestation.ClientDataJSON, &data)
			u, err := url.Parse(data.Origin)
			switch {
			case err != nil || u.Hostname() == "":
				unknown = true
			case strings.EqualFold(u.Hostname(), own.Hostname()):
				here = true
			default:
				elsewhere = true
			}
		}
		return nil
	})
	return here, elsewhere, unknown, err
}

// csrfFor derives a session's CSRF token from its cookie value, so a
// restarted server can render it; server.db holds only hashes of both.
func csrfFor(cookie string) string { return hashSecret("csrf\x00" + cookie) }

// sessionHash is a session's key in server.db. With pages_url set it covers
// that origin, so a cookie value taken at one origin opens nothing at
// another. Unset, it is 3.7's, and its sessions continue.
func (o *ownerServer) sessionHash(cookie string) string {
	if o.bound == "" {
		return hashSecret(cookie)
	}
	return hashSecret(o.bound + "\x00" + cookie)
}

// session returns the owner session named by the request's cookie, if any.
// Sessions live in server.db, so they outlast a restart.
func (o *ownerServer) session(r *http.Request) *ownerSession {
	// On http loopback another localhost server can set a cookie with this
	// name and a longer path, which the browser sends first: try each.
	for _, cookie := range r.CookiesNamed(o.cookie.Name) {
		if len(cookie.Value) != secretLen {
			continue
		}
		csrf := csrfFor(cookie.Value)
		var expires int64
		err := o.state.DB.Reader.QueryRowContext(bg, "SELECT expires_at FROM owner_sessions WHERE session_hash = ? AND csrf_hash = ?",
			o.sessionHash(cookie.Value), hashSecret(csrf)).Scan(&expires)
		if err == nil && o.now().Before(time.Unix(0, expires)) {
			return &ownerSession{csrf: csrf, expires: time.Unix(0, expires)}
		}
	}
	return nil
}

// errPasskeyGone refuses a session for a passkey that a replacement removed
// while its sign-in was in flight.
var errPasskeyGone = errors.New("the passkey was replaced")

// startSession saves a new owner session for the passkey that signed in,
// after dropping expired ones and, at the bound, the one closest to expiry.
// The passkey must still be enrolled in the same transaction, so a sign-in
// racing a passkey replacement gets no session.
func (o *ownerServer) startSession(w http.ResponseWriter, credential []byte) error {
	value := secret()
	now := o.now()
	err := o.state.DB.Transact(bg, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM passkeys WHERE credential_id = ?", credential).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return errPasskeyGone
		}
		if _, err := tx.ExecContext(bg, "DELETE FROM owner_sessions WHERE expires_at <= ?", now.UnixNano()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, "DELETE FROM owner_sessions WHERE session_hash NOT IN (SELECT session_hash FROM owner_sessions ORDER BY expires_at DESC LIMIT ?)", maxInFlight-1); err != nil {
			return err
		}
		_, err := tx.ExecContext(bg, "INSERT INTO owner_sessions (session_hash, csrf_hash, created_at, expires_at) VALUES (?, ?, ?, ?)",
			o.sessionHash(value), hashSecret(csrfFor(value)), now.UnixNano(), now.Add(sessionTTL).UnixNano())
		return err
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: o.cookie.Name, Value: value, Path: "/", MaxAge: int(sessionTTL.Seconds()), Secure: o.cookie.Secure, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return nil
}

func (o *ownerServer) startCeremony(c *ceremony) string {
	id := secret()
	c.expires = o.now().Add(ceremonyTTL)
	o.mu.Lock()
	now := o.now()
	maps.DeleteFunc(o.ceremonies, func(_ string, c *ceremony) bool { return !now.Before(c.expires) })
	makeRoom(o.ceremonies, func(c *ceremony) time.Time { return c.expires })
	o.ceremonies[id] = c
	o.mu.Unlock()
	return id
}

func (o *ownerServer) takeCeremony(r *http.Request) *ceremony {
	id := r.URL.Query().Get("ceremony")
	o.mu.Lock()
	defer o.mu.Unlock()
	c := o.ceremonies[id]
	delete(o.ceremonies, id)
	if c == nil || !o.now().Before(c.expires) {
		return nil
	}
	return c
}

// ownerPost admits a passkey ceremony request. The handler has already
// refused a foreign Origin.
func ownerPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

func (o *ownerServer) registerBegin(w http.ResponseWriter, r *http.Request) {
	if !ownerPost(w, r) {
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "malformed request")
		return
	}
	u, err := o.user()
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	hash := hashSecret(in.Token)
	if u.state.Enrollment == "" || subtle.ConstantTimeCompare([]byte(hash), []byte(u.state.Enrollment)) != 1 || !o.now().Before(u.state.EnrollmentExpires) {
		oauthError(w, http.StatusForbidden, "access_denied", "this enrollment link is invalid, used or expired; run mandalore server owner enroll again")
		return
	}
	exclude := []protocol.CredentialDescriptor{}
	for _, c := range u.state.Credentials {
		exclude = append(exclude, c.Descriptor())
	}
	options, data, err := o.webauthn.BeginRegistration(u, webauthn.WithExclusions(exclude),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired}))
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "cannot start passkey registration")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ceremony": o.startCeremony(&ceremony{data: *data, enrollment: hash}), "options": options})
}

func (o *ownerServer) registerFinish(w http.ResponseWriter, r *http.Request) {
	if !ownerPost(w, r) {
		return
	}
	c := o.takeCeremony(r)
	u, err := o.user()
	if c == nil || c.enrollment == "" || err != nil {
		oauthError(w, http.StatusForbidden, "access_denied", "passkey registration expired; open the enrollment link again")
		return
	}
	credential, err := o.webauthn.FinishRegistration(u, c.data, r)
	if err != nil {
		oauthError(w, http.StatusBadRequest, "access_denied", "the passkey could not be verified")
		return
	}
	err = o.store.update(func(st *oauthState) error {
		// The link is single-use: whichever ceremony finishes first consumes it.
		if st.Owner.Enrollment != c.enrollment || !o.now().Before(st.Owner.EnrollmentExpires) {
			return errors.New("this enrollment link was already used or expired")
		}
		if st.Owner.EnrollmentReplaces {
			st.Owner.Credentials = nil
			// Sessions started with a replaced passkey end too, in the same
			// transaction.
			st.endSessions = true
		}
		st.Owner.Enrollment, st.Owner.EnrollmentExpires, st.Owner.EnrollmentReplaces = "", time.Time{}, false
		st.Owner.Credentials = append(st.Owner.Credentials, *credential)
		return nil
	})
	if err != nil {
		oauthError(w, http.StatusForbidden, "access_denied", err.Error())
		return
	}
	if err := o.startSession(w, credential.ID); err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the owner session could not be saved; sign in again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (o *ownerServer) loginBegin(w http.ResponseWriter, r *http.Request) {
	if !ownerPost(w, r) {
		return
	}
	u, err := o.user()
	if err != nil || len(u.state.Credentials) == 0 {
		oauthError(w, http.StatusForbidden, "access_denied", "no owner passkey is enrolled; run mandalore server owner enroll on the server")
		return
	}
	options, data, err := o.webauthn.BeginLogin(u, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "cannot start passkey sign-in")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ceremony": o.startCeremony(&ceremony{data: *data}), "options": options})
}

func (o *ownerServer) loginFinish(w http.ResponseWriter, r *http.Request) {
	if !ownerPost(w, r) {
		return
	}
	c := o.takeCeremony(r)
	u, err := o.user()
	if c == nil || c.enrollment != "" || err != nil {
		oauthError(w, http.StatusForbidden, "access_denied", "passkey sign-in expired; try again")
		return
	}
	credential, err := o.webauthn.FinishLogin(u, c.data, r)
	if err != nil {
		oauthError(w, http.StatusForbidden, "access_denied", "the passkey could not be verified")
		return
	}
	_ = o.store.update(func(st *oauthState) error {
		for i := range st.Owner.Credentials {
			if string(st.Owner.Credentials[i].ID) == string(credential.ID) {
				st.Owner.Credentials[i].Authenticator = credential.Authenticator
			}
		}
		return nil
	})
	if err := o.startSession(w, credential.ID); err != nil {
		if errors.Is(err, errPasskeyGone) {
			oauthError(w, http.StatusForbidden, "access_denied", "this passkey was replaced; sign in with a current one")
			return
		}
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the owner session could not be saved; sign in again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (o *ownerServer) enrollPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	o.page(w, http.StatusOK, enrollPage{Pages: o.trusted})
}

func (a *authServer) loginPage(w http.ResponseWriter, client *oauthClient) {
	a.page(w, http.StatusOK, loginPage{Client: client.Name})
}

// consentPage asks the owner to approve an authorization request. another
// says other installations of the same document client are approved.
func (a *authServer) consentPage(w http.ResponseWriter, req *authRequest, id, csrf string, another bool) {
	u, _ := url.Parse(req.redirect)
	write := req.requested != ScopeRead
	// A document client names itself; the host that publishes the document
	// is what vouches for that name.
	publisher := ""
	if req.client.Document {
		publisher = req.client.Kind
	}
	a.page(w, http.StatusOK, consentPage{Client: req.client.Name, Publisher: publisher, Host: u.Host, Loopback: loopbackRedirect(u), Signet: req.signet,
		Another: another, Write: write, Request: id, CSRF: csrf})
}

type (
	errorPage  struct{ Message string }
	enrollPage struct{ Pages bool } // the passkey opens pages and approves no client
	creedPage  struct {
		Text          string
		Installations []installationRow
	}
	loginPage   struct{ Client string }
	consentPage struct {
		Client, Publisher, Host, Signet, Request, CSRF string
		Another, Loopback, Write                       bool
	}
)

// page renders an owner-facing HTML page with a strict content security
// policy. Pages may not be framed, so consent can't be clickjacked.
func (o *ownerServer) page(w http.ResponseWriter, status int, data any) {
	nonce := secret()
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'; connect-src "+o.connectTo("/owner/")+"; base-uri 'none'; frame-ancestors 'none'")
	o.isolate(h)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	var name string
	switch data.(type) {
	case errorPage:
		name = "error"
	case enrollPage:
		name = "enroll"
	case loginPage:
		name = "login"
	case consentPage:
		name = "consent"
	case creedPage:
		name = "creed"
	}
	var body strings.Builder
	if err := pages.ExecuteTemplate(&body, name, data); err != nil {
		return
	}
	_ = pages.ExecuteTemplate(w, "layout", map[string]any{"Nonce": nonce, "Body": template.HTML(body.String())})
}

var pages = template.Must(template.New("").Parse(`
{{define "layout"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mandalore</title>
<style nonce="{{.Nonce}}">
body{font:16px/1.5 system-ui,sans-serif;max-width:32rem;margin:2rem auto;padding:0 1rem;color:#1d1d1f;background:#fff}
@media (prefers-color-scheme:dark){body{color:#f2f2f2;background:#161616}}
h1{font-size:1.4rem}.host{font-size:2rem;font-weight:700;word-break:break-all;margin:.5rem 0}
.warn{border-left:4px solid #c62;padding:.5rem 1rem;background:rgba(204,102,34,.12)}
button{font:inherit;padding:.6rem 1.2rem;margin:.5rem .5rem 0 0;border-radius:.4rem;border:1px solid #888;cursor:pointer}
button.primary{background:#1d5bd8;color:#fff;border-color:#1d5bd8}label{display:block;margin:.3rem 0}
</style></head><body>{{.Body}}
<script nonce="{{.Nonce}}">
const b64 = {
  dec: s => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/")), c => c.charCodeAt(0)),
  enc: b => btoa(String.fromCharCode(...new Uint8Array(b))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, ""),
};
async function post(path, body) {
  const r = await fetch(path, {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)});
  const v = await r.json();
  if (!r.ok) throw new Error(v.error_description || "request failed");
  return v;
}
function credentialJSON(c) {
  const out = {id: c.id, rawId: b64.enc(c.rawId), type: c.type, response: {clientDataJSON: b64.enc(c.response.clientDataJSON)}};
  for (const k of ["attestationObject", "authenticatorData", "signature", "userHandle"]) {
    if (c.response[k]) out.response[k] = b64.enc(c.response[k]);
  }
  return out;
}
const say = m => { document.getElementById("status").textContent = m; };
async function enroll() {
  const begin = await post("/owner/register/begin", {token: location.hash.slice(1)});
  const o = begin.options.publicKey;
  o.challenge = b64.dec(o.challenge); o.user.id = b64.dec(o.user.id);
  (o.excludeCredentials || []).forEach(c => { c.id = b64.dec(c.id); });
  const c = await navigator.credentials.create({publicKey: o});
  await post("/owner/register/finish?ceremony=" + encodeURIComponent(begin.ceremony), credentialJSON(c));
  history.replaceState(null, "", location.pathname);
  say("Passkey saved. You can close this page.");
}
async function login() {
  const begin = await post("/owner/login/begin", {});
  const o = begin.options.publicKey;
  o.challenge = b64.dec(o.challenge);
  (o.allowCredentials || []).forEach(c => { c.id = b64.dec(c.id); });
  const c = await navigator.credentials.get({publicKey: o});
  await post("/owner/login/finish?ceremony=" + encodeURIComponent(begin.ceremony), credentialJSON(c));
  location.reload();
}
for (const [id, fn] of [["enroll", enroll], ["login", login]]) {
  const b = document.getElementById(id);
  if (b) b.addEventListener("click", () => fn().catch(e => say(e.message)));
}
</script></body></html>{{end}}

{{define "error"}}<h1>Mandalore</h1><p>{{.Message}}</p>{{end}}

{{define "creed"}}<h1>What agents are told</h1>
<p>The Creed this server gives every harness (creed_get), and what it has seen of each installation over the last 14 days: counts of calls by tool and event, never what was sent.</p>
<pre>{{.Text}}</pre>
<h2>Installations</h2>
{{if .Installations}}<table><tr><th>Installation</th><th>Signet</th><th>Creed</th><th>Calls</th><th>Errors</th><th>Duties seen</th></tr>
{{range .Installations}}<tr><td>{{.Installation}}</td><td>{{.Signet}}</td><td>{{.Creed}}</td><td>{{.Calls}}</td><td>{{.Errors}}</td><td>{{.Duties}}</td></tr>
{{end}}</table>{{else}}<p>No calls seen yet.</p>{{end}}{{end}}

{{define "enroll"}}<h1>Register the owner passkey</h1>
<p>This one-time link adds a passkey that {{if .Pages}}opens this Mandalore server's pages{{else}}approves applications for this Mandalore server{{end}}.</p>
<button id="enroll" class="primary">Create passkey</button><p id="status" role="status"></p>{{end}}

{{define "login"}}<h1>Owner sign-in</h1>
{{if .Client}}<p><strong>{{.Client}}</strong> wants to connect to your memory. Sign in with your owner passkey to review it.</p>{{else}}<p>Sign in with your owner passkey to open this page.</p>{{end}}
<button id="login" class="primary">Sign in with passkey</button><p id="status" role="status"></p>{{end}}

{{define "consent"}}<h1>Connect {{.Client}}?</h1>
{{if .Publisher}}<p>Published by <strong>{{.Publisher}}</strong>. The application chooses its own name; trust it only if you know this publisher.</p>{{end}}
{{if .Another}}<p>Other installations of this application are connected already. This is a new installation: approving it doesn't change their access, and they don't share this one.</p>{{end}}
<p>It will reach the <strong>{{.Signet}}</strong> signet and send its access to</p>
<p class="host">{{.Host}}</p>
{{if .Loopback}}<p class="warn">This address is on the device that started the connection. Any program on that device can claim it, so approve only if you started this connection yourself just now.</p>{{end}}
<form method="post" action="/consent">
<input type="hidden" name="request" value="{{.Request}}"><input type="hidden" name="csrf" value="{{.CSRF}}">
<fieldset><legend>Access</legend>
<label><input type="radio" name="scope" value="read"{{if not .Write}} checked{{end}}> Read memory</label>
<label><input type="radio" name="scope" value="read-write"{{if .Write}} checked{{end}}> Read and save memory</label>
</fieldset>
<button name="decision" value="approve" class="primary">Approve</button><button name="decision" value="deny">Deny</button>
</form>{{end}}
`))

// installationRow is one installation's line on the /creed page.
type installationRow struct {
	Installation, Signet, Creed, Duties string
	Calls, Errors                       int
}

// creedPageHandler serves GET /creed to the signed-in owner: the Creed as
// agents get it, and per installation and signet what the server has seen
// over the last 14 days (06-creed-and-armorer.md): calls, and the duties
// its calls or duty sightings show, session-start marked when a first
// prompt last covered it (#368). /creed is a new public
// path, so the 3.0.0 release adds it to the firewall allowlist.
func (o *ownerServer) creedPageHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if o.session(r) == nil {
		o.page(w, http.StatusForbidden, errorPage{Message: "Sign in as the owner to read this page."})
		return
	}
	data := creedPage{Text: creed.Text()}
	// Read before the observations query: its rows hold a read connection
	// until closed, and a second one taken meanwhile can exhaust the pool.
	sightings, err := o.dutySightings(r.Context(), o.now().Add(-observeWindow).UnixNano())
	if err != nil {
		o.page(w, http.StatusInternalServerError, errorPage{Message: "The observations couldn't be read."})
		return
	}
	since := o.now().Add(-observeWindow).UTC().Format(time.DateOnly)
	rows, err := o.state.DB.Reader.QueryContext(r.Context(), `SELECT o.installation_id, o.signet_slug, sum(o.calls), sum(o.errors),
		group_concat(DISTINCT o.tool || CASE WHEN o.event <> '' THEN ':' || o.event ELSE '' END), f.creed_version
		FROM client_observations o LEFT JOIN installation_fit f ON f.installation_id = o.installation_id AND f.signet_slug = o.signet_slug
		WHERE o.day >= ? GROUP BY o.installation_id, o.signet_slug ORDER BY o.installation_id, o.signet_slug`, since)
	if err != nil {
		o.page(w, http.StatusInternalServerError, errorPage{Message: "The observations couldn't be read."})
		return
	}
	for rows.Next() {
		var row installationRow
		var tools string
		var version sql.NullInt64
		if err := rows.Scan(&row.Installation, &row.Signet, &row.Calls, &row.Errors, &tools, &version); err != nil {
			rows.Close()
			o.page(w, http.StatusInternalServerError, errorPage{Message: "The observations couldn't be read."})
			return
		}
		row.Creed = "none reported"
		if version.Valid {
			row.Creed = fmt.Sprintf("v%d", version.Int64)
		}
		seen := strings.Split(tools, ",")
		var duties []string
		sighted := sightings[fitKey{row.Installation, row.Signet}]
		for _, d := range creed.Duties {
			last, ok := sighted[d.ID]
			switch {
			case ok && last.ViaFirstPrompt:
				duties = append(duties, d.ID+" (via first prompt)")
			case ok || slices.ContainsFunc(dutyEvidence[d.ID], func(n string) bool { return slices.Contains(seen, n) }):
				duties = append(duties, d.ID)
			}
		}
		row.Duties = strings.Join(duties, ", ")
		data.Installations = append(data.Installations, row)
	}
	rows.Close()
	o.page(w, http.StatusOK, data)
}

// dutySightings reads the flushed duty sightings since a time (Unix
// nanoseconds), by installation and signet.
func (o *ownerServer) dutySightings(ctx context.Context, since int64) (map[fitKey]map[string]DutySeen, error) {
	rows, err := o.state.DB.Reader.QueryContext(ctx, "SELECT installation_id, signet_slug, duty, seen_at, via_first_prompt FROM installation_duties WHERE seen_at >= ?", since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[fitKey]map[string]DutySeen{}
	for rows.Next() {
		var k fitKey
		var duty string
		var d DutySeen
		if err := rows.Scan(&k.installation, &k.slug, &duty, &d.SeenAt, &d.ViaFirstPrompt); err != nil {
			return nil, err
		}
		if out[k] == nil {
			out[k] = map[string]DutySeen{}
		}
		out[k][duty] = d
	}
	return out, rows.Err()
}

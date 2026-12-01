# 4. Server state

OAuth clients, installations, grants, token hashes, owner passkeys and client
observations go into one separate database, `server.db`, beside the
signets. It is backed up by the same encrypted stream as the signets, as its
own stream, and is never part of a signet export.

## Decision

### Contents

| Table | Holds | From 2.x |
| --- | --- | --- |
| `owner` | The owner's WebAuthn user handle | `oauth.json` `owner.user_id` |
| `passkeys` | Each enrolled credential (public key, sign count, flags) | `owner.credentials` |
| `owner_enrollments` | Pending one-time enrollment link hashes, expiry, replace flag | `owner.enrollment*` |
| `owner_sessions` | Hashes of owner session cookies and CSRF tokens, expiry | New: 2.x kept these in memory |
| `oauth_clients` | Client ID, name, kind, redirect URIs, document or DCR, registered, pending or approved | `clients` |
| `installations` | Installation ID, client, first seen, last used, hint, label, role (`agent` or `droid`) | `installations` |
| `grants` | Installation, signet slug, `read` or `read-write` | `installations[].grants` |
| `tokens` | Token hash, kind, installation, signet, family, scope, expiry, used | `tokens` |
| `installation_devices` | Installation and signet → the device ID that installation writes as | `signets/<slug>/devices.json` |
| `client_observations` | Per installation, signet, day, tool and event: call and error counts | New ([the Creed and the Armorer](06-creed-and-armorer.md)) |
| `ingest_tokens` | Hashes of push-ingest tokens per adoption source | New ([adopting foundlings](08-adopting-foundlings.md)) |
| `backup_state` | Per stream and destination: last segment and snapshot shipped, last drill, state | New; replaces `backup.json` |
| `health` | Per signet and check: state, since, last success, message | New ([upkeep](10-upkeep.md)) |
| `jobs_schedule` | Next run time of each scheduled upkeep task | New |

Authorization codes stay in memory, as in 2.x: they live two minutes.

### Rules

- **Separate from signets.** One server serves up to 16 signets with one
  owner and one set of installations, so its state belongs to the server,
  not to any signet.
- **No secrets at rest.** Tokens, session cookies, enrollment links and
  ingest tokens are stored only as SHA-256 hashes. Passkeys are public keys.
  The things that are secret (the backup identity, destination and source
  credentials) come from the environment the operator gives the server and
  are never written to either database.
- **Owner sessions persist.** Sessions move from memory to `server.db` so a
  restart doesn't sign the owner out of open pucks. Still 12 hours,
  `__Host-` cookie, `Secure`, `HttpOnly`, `SameSite=Lax`, and revoked by
  `server owner enroll --replace`.
- **Admin CLI** opens the same file. SQLite's locking replaces 2.x's state
  file lock and "reread when changed": a revoke commits and the next request
  reads it.
- **Backup.** Its own encrypted stream with the same destinations, retention
  and restore drill as the signets. Restoring a signet without its
  `server.db` works: clients sign in again and get new installations;
  history keeps their old device IDs.
- **Droid role.** The owner marks an installation as the droid
  (`server clients set-role --installation ID droid`); only droid
  installations can claim upkeep jobs ([the droid](11-droid.md)).

## Reasons

- Signets must stay portable and exportable without credentials. A separate
  database makes that a file boundary, not a filter someone has to keep
  right.
- The state is shared across signets; putting it in one of them would
  couple their lifecycles.
- It churns (last-used updates, token rotation) in ways that don't belong in
  a history-first store.

## Alternatives rejected

- **Server state inside each `signet.db`.** Duplicates installations and
  passkeys per signet and risks exporting them.
- **Keeping `oauth.json`.** A JSON file rewritten on every change has no
  transactions and needs its own lock and reread logic; it has had to be
  migrated in place before (2.0.2).
- **Leaving sessions in memory.** Fine for a consent page, but pucks are
  pages the owner keeps open for hours, and an upgrade restart would sign
  them out mid-edit.

## Open questions

- **Session length for pucks.** 12 hours suits consent; a puck left open
  overnight will ask for a passkey again in the morning. Longer sessions
  with re-authentication only for consent and admin pages may fit better.
- **Several owners.** 3.0 keeps one owner. Shared signets for a household or
  team would need per-person identity in `writes` and in grants; not
  designed here.

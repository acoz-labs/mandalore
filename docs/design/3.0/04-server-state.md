# 4. Server state

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

OAuth clients, installations, grants, token hashes, owner passkeys and client
observations go into one separate database, `server.db`, beside the
signets. It is backed up by the same encrypted stream as the signets, as its
own stream, and is never part of a signet export.

## Decision

### Contents

The SQL is binding in the same way as the [data model](01-data-model.md):
types, keys and constraints. A signet is named by its config **slug**
everywhere in `server.db`, as 2.x keys grants, tokens and device files by
slug; the slug's signet ID is in config and in each `signet.db`.

```sql
CREATE TABLE owner (                  -- one row
  id      INTEGER PRIMARY KEY CHECK (id = 1),
  user_id BLOB NOT NULL               -- WebAuthn user handle
) STRICT;

CREATE TABLE passkeys (
  credential_id BLOB PRIMARY KEY,
  credential    TEXT NOT NULL,        -- webauthn.Credential as JSON: public key, sign count, flags
  enrolled_at   INTEGER               -- NULL for passkeys migrated from 2.x, which kept no time
) STRICT;

CREATE TABLE owner_enrollments (      -- pending one-time enrollment links
  link_hash  TEXT PRIMARY KEY,        -- sha256 of the link secret
  expires_at INTEGER NOT NULL,
  replaces   INTEGER NOT NULL         -- 1: the new passkey becomes the only one
) STRICT;

CREATE TABLE owner_sessions (
  session_hash TEXT PRIMARY KEY,      -- sha256 of the cookie value; from 3.8, with pages_url set, of both
  csrf_hash    TEXT NOT NULL,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL
) STRICT;

CREATE TABLE oauth_clients (
  client_id         TEXT PRIMARY KEY, -- DCR ID or metadata-document URL
  name              TEXT NOT NULL,
  kind              TEXT NOT NULL,    -- the vouching host
  redirect_uris     TEXT NOT NULL,    -- JSON array
  metadata_document INTEGER NOT NULL,
  registered_at     INTEGER NOT NULL
) STRICT;
-- Pending vs approved follows from whether the client has an installation.

CREATE TABLE installations (
  installation_id TEXT PRIMARY KEY,   -- 'inst-…'
  client_id       TEXT NOT NULL REFERENCES oauth_clients ON DELETE CASCADE,
  first_seen      INTEGER NOT NULL,
  last_used       INTEGER NOT NULL,
  label           TEXT,
  hint            TEXT,
  role            TEXT NOT NULL CHECK (role IN ('agent','droid'))
) STRICT;

CREATE TABLE grants (
  installation_id TEXT NOT NULL REFERENCES installations ON DELETE CASCADE,
  signet_slug     TEXT NOT NULL,
  scope           TEXT NOT NULL CHECK (scope IN ('read','read-write')),
  PRIMARY KEY (installation_id, signet_slug)
) STRICT;

CREATE TABLE tokens (
  token_hash      TEXT PRIMARY KEY,   -- sha256 of the token, as 2.x keys them
  kind            TEXT NOT NULL CHECK (kind IN ('access','refresh')),
  client_id       TEXT NOT NULL REFERENCES oauth_clients ON DELETE CASCADE,
  installation_id TEXT REFERENCES installations ON DELETE CASCADE,
  signet_slug     TEXT NOT NULL,
  family          TEXT NOT NULL,
  scope           TEXT NOT NULL,
  expires_at      INTEGER NOT NULL,
  used            INTEGER NOT NULL    -- a rotated refresh token, kept to detect replay
) STRICT;
CREATE INDEX tokens_by_family ON tokens(family);

CREATE TABLE client_devices (         -- who writes as which device, per signet
  signet_slug TEXT NOT NULL,
  device_key  TEXT NOT NULL,          -- an installation ID, a DCR client ID, or 'local'
  device_id   TEXT NOT NULL,          -- a device in that signet's signet.db; written here first,
                                      -- and added there by the client's next save if missing (#511)
  PRIMARY KEY (signet_slug, device_key)
) STRICT;

CREATE TABLE client_observations (
  installation_id TEXT NOT NULL,      -- or 'local'
  signet_slug     TEXT NOT NULL,
  day             TEXT NOT NULL,      -- UTC 'YYYY-MM-DD'
  tool            TEXT NOT NULL,
  event           TEXT NOT NULL,      -- memory_context event, or '' for other tools
  calls           INTEGER NOT NULL,
  errors          INTEGER NOT NULL,
  PRIMARY KEY (installation_id, signet_slug, day, tool, event)
) STRICT;

CREATE TABLE installation_fit (
  installation_id TEXT NOT NULL,
  signet_slug     TEXT NOT NULL,
  creed_version   INTEGER,            -- last reported on memory_context
  creed_read_at   INTEGER,            -- last creed_get or resource read
  PRIMARY KEY (installation_id, signet_slug)
) STRICT;

CREATE TABLE installation_duties (    -- schema step 5 (#368)
  installation_id  TEXT NOT NULL,
  signet_slug      TEXT NOT NULL,
  duty             TEXT NOT NULL,     -- a Creed duty ID
  seen_at          INTEGER NOT NULL,  -- last successful call showing it
  via_first_prompt INTEGER NOT NULL CHECK (via_first_prompt IN (0, 1)),
  PRIMARY KEY (installation_id, signet_slug, duty)
) STRICT;

CREATE TABLE ingest_tokens (
  token_hash  TEXT PRIMARY KEY,
  signet_slug TEXT NOT NULL,
  source_id   TEXT NOT NULL,          -- an adoption source in that signet
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE backup_state (
  stream      TEXT NOT NULL,          -- 'server' or a signet slug
  destination TEXT NOT NULL,          -- destination name from config
  last_segment INTEGER,
  last_snapshot_at INTEGER,
  last_drill_at INTEGER,
  state       TEXT NOT NULL CHECK (state IN ('shipped','pending','failing')),
  PRIMARY KEY (stream, destination)
) STRICT;

CREATE TABLE health (
  signet_slug TEXT NOT NULL,          -- 'server' for server-wide checks
  check_name  TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('ok','warn','fail')),
  since       INTEGER NOT NULL,
  last_ok_at  INTEGER,
  message     TEXT NOT NULL,
  PRIMARY KEY (signet_slug, check_name)
) STRICT;

CREATE TABLE jobs_schedule (
  task        TEXT NOT NULL,
  signet_slug TEXT NOT NULL,          -- 'server' for server-wide tasks
  next_run_at INTEGER NOT NULL,
  PRIMARY KEY (task, signet_slug)
) STRICT;
```

`backup_state`, `health` and `jobs_schedule`, with the backup's other
bookkeeping, are kept in `upkeep.db` beside `server.db` (#283 PR 5 and PR 6;
[the reason](01-data-model.md)): `upkeep.db` uses this schema but only those
tables, and it isn't backed up.

Authorization codes stay in memory, as in 2.x: they live two minutes.

Build 1 (#283) adds three schema steps: step 2, this table; step 3,
`backup_streams` and `backup_progress` (03's build decisions; their rows
live in `upkeep.db`); and step 4, `oauth_meta`, which counts OAuth saves so
a reader reloads only after a change (01's build decisions). Step 2:

```sql
CREATE TABLE state_imports (          -- which 2.x state file a migration imported
  source TEXT PRIMARY KEY,            -- 'oauth.json'
  sha256 TEXT NOT NULL,               -- of the file's bytes, or 'absent'
  at     INTEGER NOT NULL
) STRICT;
```

The first signet's migration imports `oauth.json` and records its hash; a
later signet's migration imports nothing from it and refuses if it changed.

### From 2.x

The migration reads `oauth.json` with 2.x's own state reader, which applies
2.0.2's in-memory conversion of older files, then maps:

| 2.x | 3.0 |
| --- | --- |
| `owner.user_id`, `owner.credentials` | `owner`, `passkeys` |
| `owner.enrollment`, `enrollment_expires`, `enrollment_replaces` | `owner_enrollments` (2.x stores the link's hash) |
| `clients[]` | `oauth_clients`; the per-client `grants` field is a 2.0.1 rollback copy rebuilt from installations on every save, so it is dropped |
| `installations[]` | `installations` (role `agent`) and `grants` |
| `tokens{hash: …}` | `tokens` |
| `signets/<slug>/devices.json` | `client_devices`, key for key (below) |

**Device keys.** 2.x keys `devices.json` by the client's device key: the
installation ID for a metadata-document client, the client ID for a DCR
client, and `local` for the loopback-trust client. 3.0 keeps the same rule
and the same keys, so `client_devices` copies each entry unchanged, and
each client keeps writing as the device it wrote as in 2.x. A key whose
installation or client no longer exists is copied too: it is harmless,
and a revoked DCR client that registers again gets a new client ID anyway.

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
  `server owner enroll --replace`. From 3.7, plain http on loopback uses
  `mandalore-owner-PORT` without `Secure`, which Safari needs (#428,
  [the tradeoff](../../server.md#the-session-cookie)).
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

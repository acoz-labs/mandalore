# 3. History and portability

History moves from Git into the database's append-only tables; Git push
backup is replaced by a continuous encrypted backup with a scheduled restore
drill; and a whole signet can be exported to a portable archive and imported
into an empty one. Where backups go is operator config, never code.

## Decision

### History

Every change is a new row in a history table ([data model](01-data-model.md)):
revisions, visibility events, moves, labels, journal entries, and version
chains for attachments, to-dos, pucks and blocks. Triggers refuse `UPDATE`
and `DELETE` on them. The few mirror tables (adopted items, the current board
scene) say why they change in place, and the board keeps a change log.
`get` returns an item's whole history with each step's provenance.

### Continuous encrypted backup

- **Shape.** A full snapshot once a day plus a continuous stream of WAL
  segments in between, the way Litestream works. The server checkpoints the
  WAL itself and ships each new segment within a few seconds of the commit
  that made it, so at most a few seconds of saves can be lost with the
  server's disk. A restore takes the latest snapshot and replays the
  segments after it, up to any point in time the stream covers.
- **What is covered.** Each `signet.db` and `server.db`, each as its own
  stream.
- **Encryption.** Every snapshot and segment is encrypted on the server
  before it leaves, with age (X25519) to the recipients in operator config.
  The server holds one identity so it can run the restore drill; the owner
  keeps another copy of an identity offline, because a restore after losing
  the server needs it. The destination only ever sees ciphertext and object
  names that carry a stream ID and sequence numbers, nothing else.
- **Destinations** are operator config: a directory (for example a mounted
  volume), an SFTP target or an S3-compatible bucket. Credentials for them
  come from the environment the operator gives the server, never from the
  signet. Several destinations may be configured; each is tracked apart.
- **Retention.** Keep 30 daily snapshots and the segments since the oldest
  kept one, by default; operator config can change both.
- **A save receipt** says `durable: true` (committed locally) and
  `backup: shipped|pending|failing`, like 2.x's `pushed|pending|failed`.
  A failing backup never fails a save.
- **Restore drill.** Weekly by default, the server restores the latest backup
  of each database into a temporary directory, runs `PRAGMA
  integrity_check`, compares row counts per table and the newest write ID
  with the live database, then deletes the copy. The result and its timings
  go into health; a failed drill surfaces like any other failure
  ([upkeep](10-upkeep.md)). `mandalore backup restore --to DIR [--at TIME]`
  is the same restore, run by hand.

### Export and import

- **Export** (`mandalore signet export --out FILE`, owner only, CLI): one
  archive (`.tar.zst`) holding `manifest.json` (export format version,
  signet ID and name, the schema version it came from, per-file SHA-256 and
  row counts), one JSON Lines file per history table, adopted items and
  sources (without credentials or local paths), and `blobs/<sha256>`. It
  includes withdrawn and superseded content, because it is the whole signet.
  It leaves out derived tables (search index, embeddings, record state) and
  everything in `server.db`.
- **Import** (`mandalore signet import FILE --into DIR`) loads an archive
  into a new, empty signet only, checks every hash and count against the
  manifest, rebuilds derived tables and queues embeddings. It never merges
  into an existing signet.
- The archive format is documented and versioned apart from the database
  schema, so an archive from 3.0 imports into later versions, and it is
  readable without Mandalore.

## Reasons

- Git history was recovery material and transport; it never made writes
  safe. Append-only tables in one transactional store keep the history
  without the multi-file consistency problems 2.x documented.
- Shipping WAL segments loses seconds, not the minutes a debounced push
  could; snapshots bound restore time.
- Encrypting on the server means a backup destination never needs to be
  trusted with content, which matters once attachments and snapshots of
  outside sources are stored.
- A restore drill that runs on its own is the only proof a backup is usable;
  2.x had none.
- JSON Lines exports survive schema changes and need no SQLite to read.

## Alternatives rejected

- **Keeping a Git remote as backup** (writing rows out as files and pushing
  them). It doubles the storage model and brings back the divergence states
  2.x had to handle.
- **The SQLite file as the export format.** Tied to one schema version, and
  it would carry derived tables and caches.
- **Periodic full copies only** (`VACUUM INTO` and upload). Simple, but the
  loss window is the copy interval and large signets copy everything each
  time.
- **Destination-side encryption** (a bucket's own encryption). The provider
  holds the key, so the content is not private from it.
- **Embedding Litestream as-is.** Its approach fits; whether to embed it as a
  library or write the small subset needed is a build decision (see below),
  not a design one. The requirements are what this area fixes.

## Open questions

- **Build or embed.** Embed Litestream's Go packages (if their encryption and
  API fit the requirements above) or write the WAL shipping directly? The
  first build issue decides, with a written comparison.
- **The owner's offline key.** How does the setup make sure the owner has
  stored the offline identity before the first backup counts as protecting
  anything? Probably a setup step that refuses to finish until the owner
  re-enters the key's fingerprint.
- **Point-in-time restore granularity** is limited by how often segments are
  shipped; "a few seconds" is the target, to be measured.

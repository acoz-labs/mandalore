# 3. History and portability

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

History moves from Git into the database's append-only tables; Git push
backup is replaced by a continuous encrypted backup with a scheduled restore
drill; and a whole signet can be exported to a portable archive and imported
into an empty one. Where backups go is operator config, never code.

## Decision

### History

Every change is a new row in a history table ([data model](01-data-model.md)):
revisions, visibility events, moves, labels, journal entries, and version
chains for attachments, pucks and blocks (to-dos had one until #366 removed
them from 3.0, [why](README.md)). Triggers refuse `UPDATE`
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
  names that carry a stream ID and sequence numbers, nothing else. (As built
  in #283 PR 4, a name also carries its time-sortable generation ID.)
- **Destinations** are operator config: a directory (for example a mounted
  volume), an SFTP target or an S3-compatible bucket. Credentials for them
  come from the environment the operator gives the server, never from the
  signet. Several destinations may be configured; each is tracked apart.
- **Retention.** Keep 30 daily snapshots and the segments since the oldest
  kept one, by default; operator config can change both. (As built: 30
  whole generations, one a day and one per server start; see build
  decisions.)
- **A save receipt** says `durable: true` (committed locally) and
  `backup: shipped|pending|failing`, like 2.x's `pushed|pending|failed`.
  A failing backup never fails a save. (As built in #283 PR 5, a receipt
  says `off` when no backup is configured, and only status sees
  `shipped`.)
- **Restore drill.** Weekly by default, the server restores the latest backup
  of each database into a temporary directory, runs `PRAGMA
  integrity_check`, compares row counts per table and the newest write ID
  with the live database, then deletes the copy. (As built in #283 PR 4, it
  compares every history row's content and the rebuilt derived tables.) The result and its timings
  go into health; a failed drill surfaces like any other failure
  ([upkeep](10-upkeep.md)). `mandalore backup restore --to DIR [--at TIME]`
  is the same restore, run by hand. (As built, restore and drill also take
  `--config FILE --stream NAME`: the server configuration and the stream.)

### Export and import

- **Export** (`mandalore signet export --out FILE`, owner only, CLI; as
  built, `mandalore signet export DATABASE --out ARCHIVE`): one
  archive (`.tar.zst`) holding `manifest.json` (export format version,
  signet ID and name, the schema version it came from, per-file SHA-256 and
  row counts), one JSON Lines file per history table, adopted items and
  sources (without credentials or local paths), and `blobs/<sha256>`. It
  includes withdrawn and superseded content, because it is the whole signet.
  It leaves out derived tables (search index, embeddings, record state) and
  everything in `server.db`. As built in #301, export first runs the
  whole-graph check and reports it in its result (`validation`), but always
  writes the archive: an export is the way out of a damaged signet.
- **Import** (`mandalore signet import FILE --into DIR`) loads an archive
  into a new, empty signet only, checks every hash and count against the
  manifest, rebuilds derived tables and queues embeddings (as built in #283
  PR 7, nothing is queued: embeddings arrive with issue 2). It never merges
  into an existing signet. As built in #301, it validates the whole graph
  before committing and refuses an invalid one, so a fault in an archive
  never becomes a live signet.
- The archive format is documented and versioned apart from the database
  schema, so an archive from 3.0 imports into later versions, and it is
  readable without Mandalore. As built, import takes only an archive with
  its schema's tables: one exported by a 3.0 pre-release build before
  schema step 7 carries the to-do tables (#366) and is refused whole, so
  to-dos can't come back that way. Upgrade that signet with a current build,
  then export it again. Since 3.2 (#392), import also takes an archive from schema 8 (every
  3.0 and 3.1 release), which lacks exactly the tables a later step added
  (the record-link tables); an archive older than schema 8, or one at
  schema 8 that carries a later table or misses any other, is refused.
  Export, backup and the restore drill carry `record_links` and
  `link_events` like every other history table.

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

- **Build or embed** (settled in #283 PR 4: written here, not embedded).
  The comparison, against Litestream v0.5.18:
  - **Encryption.** Litestream's configuration reference
    (litestream.io/reference/config) documents age encryption for v0.3
    only; v0.5.x has none. The design encrypts on the server before
    anything leaves.
  - **Reads.** Its `ReplicaClient.OpenLTXFile(ctx, level, minTXID,
    maxTXID, offset, size)` reads LTX files by byte range (seen in the
    package's API at v0.5.18). Ranged reads don't fit objects encrypted
    whole, and wrapping its client to encrypt would break them.
  - **Weight.** `go list -deps` of its root package lists 105 third-party
    packages, and its module requires the AWS, Azure and Google Cloud
    storage SDKs. Mandalore's build adds age (and hpke) instead.
  - **Integrity.** It has no signature on objects; the design needs restore
    to refuse forged, dropped and reordered objects (below).

  The written subset is `internal/backup`, about 2,900 lines with comments
  once S3 and SFTP were added (#283 PR 8), whose
  rules are below.
- **The owner's offline key** (partly settled in #283 PR 4). Health warns,
  as "backup offline key", while no recipient but the server's own
  identity can decrypt. A setup step that makes the owner re-enter the
  offline key's fingerprint belongs with the 3.0 setup work.
- **Point-in-time restore granularity** (settled in #283 PR 8, measured).
  The server's loop polls every second (#283 PR 5) and seals what was
  committed since; a sealed segment is shipped in the same step. Measured
  on a developer machine (`TestMeasureBackupGranularityAndRestore`,
  `MANDALORE_MEASURE_BACKUP=1`), sealing and shipping one write took
  10–15 ms, of the same order to a directory and to local fakes of S3 and
  SFTP. So a committed write is restorable within about a second, plus the
  link's own latency to a real remote; `backup restore --at` stops at the last object
  sealed at or before the time asked for. Nothing finer is needed.

### Build decisions (#283 PR 8)

- **Remote destinations** are written here, not taken from a cloud SDK:
  - **S3-compatible**: path-style requests signed with AWS Signature
    Version 4 (checked against AWS's published example), over https, or
    http on loopback only. The access key, secret and optional session
    token come from environment variables the configuration names.
  - **SFTP** (`golang.org/x/crypto/ssh`, `github.com/pkg/sftp`): a pinned
    host key, no other accepted; the client key from an environment
    variable; a put writes a temporary file and renames it over the name;
    `fsync@openssh.com` is used where the server has it, and the server
    must offer `posix-rename@openssh.com`. The client asks for the pinned
    key's type, so a server with several host keys presents that one.
  - **Both** refuse a missing root rather than creating it, as a
    directory destination refuses an unmounted volume. The shipper keeps
    each destination's store open between uploads; a remote store
    connects on first use and again after a failure. A destination whose
    credentials are missing or that can't be reached is failing on its
    own; the others still ship, and no save waits.
  - **Deadlines.** Every remote operation ends with its context and
    within a minute plus a second per MiB of the object, a download's
    taken from its declared length (S3's `Content-Length`, SFTP's file
    size) once that arrives; an SFTP dial and handshake within 30 s.
  - **Object size.** Restore and the drill refuse an object larger than
    twice the stream's live database plus 64 MiB, at most 8 GiB, before
    reading it, or 8 GiB when no live database is there (a restore after
    losing the server), so a broken or hostile destination can't exhaust
    memory. `backup restore` and `backup drill` take `--max-object BYTES`
    to raise the bound for a larger snapshot (#294, #300); it never lowers
    it, and the largest int64 is accepted. The server's scheduled drill
    keeps the live bound. Destinations upload in parallel, so a stalled one
    holds up no other.
  - **Credentials** are read once at start with the backup keys and then
    removed from the server's environment, as the keys are; the drill
    reopens a store from the held values. A session token therefore
    lasts only until it expires.
- **Pruning moved off the snapshot.** A new generation marks a prune that
  the next upload runs, outside the snapshot's lock and the server's start.
  A destination that refuses deletes (an append-only bucket policy) keeps
  its old generations; the others still prune, and no snapshot fails for
  it. Before this, a failed delete failed the snapshot after its
  generation was cut, and the hourly retry of a failed snapshot cut a new
  generation each time.
- **Tested against local fakes only**: an in-process S3 that checks each
  request's signature and payload hash and pages its listings, and an
  in-process SSH server serving SFTP. The drill and every tampering case
  run on each.

### Build decisions (#283 PR 4)

- **Objects.** Each object is encrypted whole with age to the configured
  X25519 recipients. Its plaintext is a header, then the payload, then an
  Ed25519 signature over both. The header holds the format, stream,
  generation, sequence number, kind, the previous object's plaintext
  SHA-256, the signing key's ID, and the point the object ends at: WAL
  salts and frame, and the newest write's ID and time.
  - **Names** are `<stream>/<generation>/<20-digit sequence>.age`.
    Generation IDs sort by time.
  - **Keys.** The verification keys are a list in config, and a rotation
    starts a new generation.
  - **Restore** refuses a bad signature, an unknown key, a truncated
    object, a gap, a reordering, and an object from another stream or
    generation. It names the last verified point.
- **Snapshots are the database file itself.** Each starts under the
  write lock right after a complete checkpoint, so the file is page for
  page the database at the recorded WAL point, and segments replay onto
  it. A `VACUUM INTO` or logical copy would renumber pages. Since #312 PR
  1 the file is read after the lock is released, under a pin (below).
- **How long a snapshot held the lock** (as #283 PR 4 built it). A snapshot
  read, signed, encrypted and spooled the file while holding the write
  lock, with about three copies of it in memory at once. Measured in a
  test on a developer machine (`TestMeasureSnapshotLock`,
  `MANDALORE_MEASURE_SNAPSHOT=1`, with compressible blobs): a 64 MiB signet
  held the lock for about 355 ms, roughly 5.5 ms per MiB, so a 1 GiB
  signet would have held saves for several seconds, once a day and at
  every server start. #312 PR 1 remeasured it with random blobs (194 ms
  at 64 MiB) and moved the copy out of the lock (below).
- **The spool is durable.** Each spool object is written and synced, and
  its directory is synced, before the checkpoint that may follow. Until
  upload, the spool holds the only copy of those frames.
- **Segments are sealed under the write lock too**, briefly. The frames
  read and the newest write recorded then agree exactly. Polling still
  finds commits from other processes, which fire no hook here.
- **Continuity.**
  - Every connection Mandalore opens to a backed-up database that can
    write sets `wal_autocheckpoint=0`, and so do its read-only ones.
    `upkeep.db` isn't backed up, so its writer in the server doesn't
    (#445), and neither do the writers of `server.db` and each
    `signet.db` on a server without a backup (#446). One decision
    (`Config.selfCheckpoint`) chooses SQLite or the shippers, and
    `NewShipper` refuses a writer that checkpoints itself, so a backed-up
    database never has two checkpointers.
  - **A pin.** The shipper keeps a read transaction open on the
    database, as Litestream does, renewed after every seal and after
    every complete checkpoint of its own. While it holds, another
    process's checkpoint can't copy past it, or restart or truncate the
    WAL, so unsealed frames stay in the WAL.
  - **A stamp.** Besides the salts, frame count and running checksum, the
    mark that lets a WAL restart continue a generation records the
    database file's size and modification time. That catches a foreign
    checkpoint while the pin isn't held (between a shipper's runs), when
    the file's modification time is fine-grained enough to show the write.
    On a filesystem with coarse times, the pin is the protection.
  - A server start always starts a new generation.
  - Only Mandalore may open a live signet for writing; the operator docs
    say so.
- **Spool.**
  - **The cap and the current snapshot.** The cap bounds each
    destination's backlog, not counting the current generation's
    snapshot. A destination that answers can then always take a snapshot
    larger than the cap, and the spool holds at most the cap plus that
    one snapshot.
  - **New destinations.** A destination new to a stream takes the current
    generation if the spool still holds its snapshot.
  - **Dropped destinations.** A destination whose backlog passed its cap
    is `failing` and holds nothing of the current generation. It gets a
    new generation as soon as it accepts a probe write.
  - **Missing roots.** A directory destination's root must already
    exist, so an unmounted volume fails instead of quietly filling the
    local disk.
- **Restore** takes the newest generation whose snapshot verifies. Newer
  ones that don't verify are reported (`skipped_generations`), never
  trusted, and never block an older one. With `--at`, it stops at the
  first object past the time, so a rerun at a reported last verified
  point (printed to the nanosecond) works.
- **Retention** keeps the newest `retain_generations` generations (30) at
  each destination and deletes older ones whole. Generations start at
  every server start and, with the scheduler, daily.
- **`server.db`'s schema** gains `backup_streams` (each stream's
  continuity record) and `backup_progress` (each destination's place in a
  stream), as step 3. From #283 PR 5 their rows live in `upkeep.db`, a
  file of the same schema beside `server.db` that isn't backed up (see
  01's build decisions).
- **The drill.**
  - **Shipped point.** It reads the shipped point before restoring, so an
    upload that lands meanwhile can't look like a hidden tail.
  - **Its plaintext copy** lives beside the spool, never in it, and a
    crash's leftover is swept.
  - **Health.** Its message holds the point, the restore and compare
    timings and the kind of failure, never an error's text.
  - **History tables** compare as row sets up to the restored newest
    write, each row through the write that governs it. Tables with no
    governing write (`devices`, `signet_meta`, `import_files`, `blobs`)
    must hold every restored row, and equal it only when nothing was
    written since.
  - **Exceptions.** `probe_questions` compares without `retired_write`. A
    `blobs` or `chaincode_text` row missing live passes only when a sweep
    mark or a removal explains it.
  - **Derived tables** are rebuilt from the restored history and
    compared.
  - **State and mirror tables** compare only when nothing was written
    since the restored point.
  - **A hidden tail** is caught by the restored point falling short of the
    shipped one.
- **The loop that drives it.** The server's own loop (#283 PR 5) polls
  every second, checkpoints past 4 MiB of WAL or every minute, and uploads;
  the scheduler (#283 PR 6) adds the daily new generation and the weekly
  drill.
- **The CLI.** `mandalore backup restore --config FILE --stream NAME --to
  DIR [--at TIME] [--destination NAME] [--max-object BYTES]` and `mandalore backup drill
  --config FILE --stream NAME [--destination NAME] [--max-object BYTES]`
  read the backup section
  of the server's configuration (#283 PR 5).
- **How long a snapshot holds the lock** is measured below; issue 3
  moved the copy out of the lock (#312 PR 1, below).
- **Keys.** The server's own age identity must be among the recipients,
  since the drill decrypts with it.
- **Configuration.** Until the server serves `signet.db` (#283 PR 5), the
  backup's configuration is its own JSON file. It names the age identity's
  and the signing key's environment variables, never their values.

### Build decisions (#283 PR 7)

- **What an export leaves out besides derived tables:** the request keys
  and the adoption run log, which are one server's operational state; the
  archived 2.0 cutover receipt (`import_files` under `state_dir/`), which is
  server state; and a migration receipt's server fields (`slug`,
  `remote_check`, `server_state`). The migration row itself is exported,
  since the archived 2.x files refer to it.
- **The CLI** is `mandalore signet export DATABASE --out ARCHIVE`, naming
  the signet.db to export, and `mandalore signet import ARCHIVE --into DIR`.
- **Archive layout:** `manifest.json` first, then `tables/<table>.jsonl`
  and `blobs/<sha256>`, in a zstd-compressed tar
  (`github.com/klauspost/compress`). [The format](../../signet-export-format.md)
  records it, version 1.
- **Import queues no embeddings** in this build: embeddings arrive with
  issue 2's retrieval, which computes them from history, as it will for a
  migrated signet.
- **The manifest declares every entry** (name, size, SHA-256) and comes
  first, so an import refuses anything undeclared before writing it, and
  checks free space for the declared total.
- **A migration receipt's `error`** is left out too: on a failed migration
  it can name local paths.
- **Import builds the new file in one step:** the schema and every row in
  one transaction, with foreign keys checked at commit, derived tables
  rebuilt, and each table's count compared with the manifest, before the
  file is linked into place. A failed import leaves nothing behind.

### Build decisions (#312 PR 1)

- **A snapshot reads the file outside the write lock.** Under the lock it
  runs the complete checkpoint, records the WAL point and the newest
  write, and pins a read transaction there; then it releases the lock and
  reads, seals, signs, encrypts and spools the file while saves go on. The
  pin keeps every checkpoint, the server's or another process's, from
  copying a later frame into the file until it moves: a checkpoint can't
  write past an open reader's point, and a `TRUNCATE` checkpoint reports
  busy. So the file read is the database at the recorded point, and
  segments replay onto it as before. The generation and position change
  only once the spool holds the snapshot; a failed snapshot leaves the
  stream as it was. `TestSnapshotCopyIsSafeOutsideTheLock` commits writes
  and runs `PASSIVE` and `TRUNCATE` checkpoints from another connection
  while the file is read, then checks the snapshot against the file's hash
  taken under the lock and restores it.
- **Measured** (`TestMeasureSnapshotLock`, `MANDALORE_MEASURE_SNAPSHOT=1`,
  random blobs, median of five runs on a developer machine, before and
  after on the same machine). "Checkpointed" is the daily snapshot's case,
  with the blobs already in the main file; "in WAL" leaves them in the WAL,
  so the snapshot's own checkpoint copies them under the lock.

  | Blobs | Blobs were | Lock held, before | Lock held, after | Longest writer wait, before | Longest writer wait, after |
  | --- | --- | --- | --- | --- | --- |
  | 64 MiB | checkpointed | 194 ms | 0.3 ms | 194 ms | 70 ms |
  | 256 MiB | checkpointed | 726 ms | 0.3 ms | 727 ms | 103 ms |
  | 64 MiB | in WAL | 346 ms | 151 ms | 346 ms | 151 ms |
  | 256 MiB | in WAL | 1,220 ms | 502 ms | 1,220 ms | 503 ms |

  What stays under the lock is the checkpoint and reading the WAL to find
  its end, so it grows with the WAL, not the signet. The server
  checkpoints past 4 MiB of WAL or every minute, so the "in WAL" rows are
  an upper bound; at server start, or after a burst of writes, the hold
  is the checkpoint of whatever the WAL holds, at most about 4 MiB between
  the server's checkpoints. A writer's remaining wait in the checkpointed
  rows comes while the copy runs outside the lock, not from the lock; it
  is likely reading and encrypting the file competing for disk and CPU,
  which this test doesn't separate. #312 PR 1's review ruled out the
  spool object's sync and Go's garbage collector.

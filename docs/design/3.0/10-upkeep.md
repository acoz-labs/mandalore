# 10. Upkeep without the user

The server runs its own mechanical upkeep on a schedule: backup, restore
drills, adoption syncs, embedding, index and database tidying, blob and
token sweeps, and health checks. Upkeep that needs judgement goes to the
droid ([next area](11-droid.md)). Failures surface to agents: in
`signet_status`, and as one line in the next session's start context, so the
agent tells the user instead of the user having to look. (Issue 1 builds the
scheduler and health with `server status` and `/healthz`; the surfacing to
agents comes with those tools in issue 2. See build decisions.)

## Decision

### What runs on its own

| Task | When | What it does |
| --- | --- | --- |
| Backup segments | Within seconds of each commit | Encrypt and ship new WAL segments ([history](03-history-and-portability.md)) |
| Backup snapshot | Daily | Encrypted full snapshot; prune past retention |
| Restore drill | Weekly | Restore into a temporary directory, check integrity and counts (as built, content), delete |
| Adoption syncs | Each canon source's schedule | Pull and apply ([adopting foundlings](08-adopting-foundlings.md)) |
| Embedding | Continuously, yielding to prompts | Drain `embed_queue` ([retrieval](02-retrieval.md)) |
| Embedder supervision | Continuously | Health-check `llama-server`, restart with backoff |
| Index upkeep | Nightly | FTS5 `optimize`; check index and record-state caches against history on a sample |
| Database checks | Daily, and at every server start | `PRAGMA integrity_check` and `foreign_key_check`; the whole graph validated by the 2.x rules; full rebuild-and-compare of `record_state`. A save validates only its own record (#301), and withdraw, restore, move and foundling promotion only the records they touch (#320), so this is where a fault elsewhere is found |
| Blob sweep | Weekly | Delete blobs unreferenced for 30 days |
| Request keys | Daily | Delete idempotency keys older than 30 days |
| OAuth sweep | Hourly | Prune expired tokens and expired installations, as 2.x did on demand |
| Observations | Daily | Delete client observation rows older than 90 days |
| Upkeep jobs | Per job type | Queue droid jobs when their triggers fire |
| Disk space | Hourly | Warn below 10% free or 5 GiB, fail below 2% |

Tasks run inside the server with the schedule in `server.db` (as built,
`upkeep.db`). A task that overlaps itself is skipped, not doubled. Heavy
tasks (snapshot, drill, integrity check) run one at a time and pause while
prompts are waiting (as built, they wait before starting).

### Health

- Each check keeps a row in `health`: `ok`, `warn` or `fail`, since when,
  the last success, and a one-line message with no content from the signet.
- **Thresholds** (operator config): backup segments unshipped for 10
  minutes warn, for an hour fail; no successful snapshot in 36 hours fails;
  a failed restore drill fails; a canon source failing three runs in a row
  warns (*as built, a fixed threshold, for canon sources the server pulls;
  see #349 PR 7*); the embedder down for 5 minutes warns; queued droid jobs unclaimed
  for 3 days warn; any integrity error fails.
- **Surfacing to agents:**
  - `signet_status` returns every check with its state and message.
  - `memory_context` at session start adds one line per failing check and
    at most one summary line for warnings, for example `Mandalore: backup
    failing since 2026-12-02 (destination unreachable). Tell the user.` Each
    line appears once per session.
  - `/healthz` stays loopback-only and returns the overall state, for an
    operator's own monitoring.
- **Recovery is visible too:** a check that returns to `ok` after failing
  adds a one-time "recovered" line at the next session start.

### Build decisions (issue 1, #283 PR 6)

- **Where the schedule and health live.** `jobs_schedule` and `health` are
  in `upkeep.db`, with the backup's bookkeeping, not in `server.db`: a
  write to `server.db` is the next thing its backup stream ships, so
  upkeep's own bookkeeping would back itself up forever. `upkeep.db` isn't
  backed up; the schedule and health rebuild themselves after a restore. The
  record of each signet's last write (#502, below) doesn't.
- **Its WAL (#445).** Every database opens with SQLite's autocheckpoint off,
  because the backup shipper checkpoints. `upkeep.db` has no shipper, so its
  writer alone turns it back on (`SelfCheckpoint`), with a
  `journal_size_limit` that cuts a longer WAL when it next restarts. A server
  without a backup does the same for `server.db` and each `signet.db` (#446).
- **Reads and the WAL (#446).** A read in progress keeps a checkpoint from
  restarting the WAL, so it grows by what is saved meanwhile. The droid's link
  queue reads each unlinked record in its own read, back to back, which kept
  the WAL from ever restarting during a run; between records it now waits, with
  no read open, while the WAL holds more than 2,048 frames in use, until the
  database's own checkpoint restarts it (at most a second). It never
  checkpoints itself. The database check is one read and stays so: its extra
  is what is saved while it runs.
- **Yielding** happens before a heavy task starts: it waits for tool calls
  in flight to finish, at most 5 minutes. A task that has started runs to
  the end; none of this build's heavy tasks holds the write lock for long
  except the snapshot's file copy.
- **First runs.** Every task runs at the first start, except the restore
  drill, which waits an hour so something has shipped. The start snapshot
  counts as that day's snapshot.
- **Tasks not in this build:** embedding, embedder supervision, index
  upkeep, adoption syncs and droid jobs come with issues 2 and 5, which
  build what they tend.
- **A failed task retries within the hour** rather than at its next day or
  week, so one bad night doesn't leave a daily snapshot a day stale.
- **Backup thresholds** time unshipped data from when the server first sees
  a destination behind, in memory; a restart starts a new generation, so
  the timing starts over with it.
- **Not in this build:** the canon-source check (three failures in a row)
  waits for adoption syncs (issue 5). *Issue 5 built it late, in #349 PR
  7 (build decisions below).* The embedder and droid checks come with issues 2 and 5;
  surfacing in `signet_status` and
  `memory_context` comes with those tools' 3.0 versions (issue 2), so
  `memory_context` output stays 2.x's here.
- **`/healthz`** answers 200 with the worst state as its body (`ok`, `warn`
  or `fail`), so a container's health check, which only needs the server
  to answer, keeps working while a check fails.

### Build decisions (#502)

- **`last write`** is a check per signet: at start, does the `signet.db` still
  hold the last write this server recorded for it? If not, it warns for 7 days,
  or until a start finds the write back. A restore is a normal recovery, so it
  never refuses the start, and a session start never calls its end a recovery.
- **The record is a table in `upkeep.db`, `served_writes`, that isn't a schema
  step.** `upkeep.db` shares `server.db`'s schema, and a newer one would stop
  4.1.0 and 4.0.2 from starting after a rollback. They ignore a table they don't
  know. A later schema step that wants the name must allow for the table.
- **One loop records it, a second behind the saves,** by reading each signet's
  newest `writes` row, so no write path needs a hook and no save waits for
  `upkeep.db`. The start compares before anything is recorded.

### Build decisions (#349 PR 7)

- **The canon-source check** is `adoption sources`, a task per signet
  every minute, computed from `adoption_runs` by its `(source_id,
  started_at)` index: no schema step and no stored counter. It warns while
  any active canon source the server pulls has failed its last 3 counted
  runs, and a successful run clears it; the existing start lines carry it
  (in the warnings line) and its one-time recovered line.
- **What counts.** Only `done` and `failed` runs. A run failed as
  `interrupted` (a server stop) or `aborted` says nothing about the
  source and counts neither way. Push sources never warn: their runs end
  as their client decides. Paused and removed sources never warn, and a
  resumed one is judged on its runs as they stand. A failed run whose code
  is `aborted` (its source paused or removed under its commit) counts
  neither way either. A run still `running`, a commit left pending among
  them, isn't judged until it ends.
- **What raises no warning** (#363 review). A legacy source that keeps
  failing is retried every `canon_refresh_minutes` until a full replace
  is done, but isn't canon, so it never warns; and a commit left pending
  keeps its run `running`, so its source isn't judged while it stays
  stuck. Both show in `signet_status`'s `adoption_sources` and in
  `mandalore adopt list`, and the 3.0.0 release notes tell the owner to
  look there.
- **The message** counts the failing sources and names none; the log names
  each with its generic codes, once each time the set changes, and
  `signet_status`'s `adoption_sources` shows each source's last run.
- **The threshold is fixed** at 3, not an `upkeep` setting: nothing asked
  for another, and a test fails at 2 or 4.

### Build decisions (issue 2, #296 PR 3)

- **Embedding and its supervision** run in their own worker and
  supervisor, not as scheduled tasks: the worker drains the queue
  continuously, and the supervisor restarts `llama-server` with backoff
  (1 s doubling to a minute) after an exit or three failed health checks
  (every 15 s). A scheduled `embedder` task, every minute, records health:
  `ok` while up or with none configured (keyword-only by choice isn't a
  fault), `warn` after 5 minutes down or when the server refused to start
  the model (its file's hash differs).
- **Index upkeep** (`search index`, daily, heavy, per signet) checks the
  whole index against history rather than a sample, since it is cheap at
  this scale, and rebuilds it when it differs: the index is derived, so a
  rebuild repairs nothing that holds evidence. It also optimizes FTS5 and
  prunes vectors of removed items and, once the configured model covers
  every item, of older models.

## Reasons

- Every one of these tasks is mechanical and safe to run without asking;
  none changes what the user saved.
- Agents talk to the user daily, a person rarely opens a dashboard. Putting
  failures in the session-start context is the shortest path to someone who
  can act.
- One line per failing check keeps the cost to the context budget small and
  bounded.

## Alternatives rejected

- **Email or push notifications from the server.** Needs outbound
  messaging credentials and a channel per user; an agent already has the
  user's attention.
- **Failures in every prompt's context.** Too costly and noisy; session
  start is enough.
- **An external scheduler** (cron, launchd timers) for upkeep. More moving
  parts outside the server's own health reporting.
- **Self-repair of integrity errors.** Repairs that guess can destroy
  evidence; a failure is reported, and restore is the owner's decision.

## Open questions

- **Quiet hours** (partly settled in #283 PR 6). Heavy tasks yield to tool
  calls in flight before they start, for at most 5 minutes; no window was
  needed in this build. Whether a configured window helps waits for real
  use with issue 2's embedding work, the first heavy task that runs for
  long.
- **Repeated warnings.** If the user ignores a failing backup for days,
  should the line escalate (say so in every prompt's context after a week)?

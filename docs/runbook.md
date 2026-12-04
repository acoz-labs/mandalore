# Runbook

Mandalore 3.0 serves each signet's `signet.db` from the [server](server.md);
agents connect over MCP and fit themselves from the Creed. Move a 2.x server
with `mandalore migrate from-2x` ([3.0.0's owner steps](releases/3.0.0.md#owner-steps-at-rollout)),
and retire 1.x clients with the [cutover](migration-2.0.md) first. A release does not
authorize a live signet schema migration or establish that an operator has
upgraded.

[Mandalore 1.6.1](releases/1.6.1.md) fixes canon refresh timeouts for moderately
sized references. Read its rollback caveat before you select the retained 1.6.0
runtime.

## Project operations

- Run `bin/ci`; distinguish host, container and native evidence.
- If Actions cannot schedule, inspect `CI_RUNNER`; never route public code to
  a private runner.
- If Projects permission is unavailable, issues remain the backlog. Report board
  work as incomplete and do not expand account authorization silently.
- Scope lives in [product](product.md); current work is in [roadmap](roadmap.md).
- Public reports use synthetic fixtures, never private memory, machine names,
  workstation paths, credentials or raw session transcripts.

## Storage recovery and remaining integration work

For privacy incidents, start with [memory lifetime and scoped incident guidance](privacy.md#accidental-secret-or-sensitive-content-save).
Rotate/revoke an exposed credential first without printing it into a new report.
Corrections and foundling disconnection preserve historical evidence. A local
deletion does not erase Git, remote, backup or native-session copies; append-only
sync is not a redaction transport. Review exact cleanup targets, backup exposure
and recovery authority separately. Do not force-push, prune history or remove
evidence as a routine repair. Current-source export and withdrawal preserve source
history; neither is erasure. Normal authorized learning remains enabled.

### Implemented library behavior

- A busy writer fails without taking over another process's lock. Retry after
  the owner finishes; never remove the lock path while another writer is active.
- Invalid source/revision graphs and serialized size limits are checked before
  sourced publication. Rejected input is not a successful save.
- A genuine disk error after source publication can leave valid orphan evidence
  but no new revision. Inspect source and history before retrying; retries are
  not promised exactly-once. Do not delete orphan evidence automatically.
- Unknown/mixed formats, changed signet identity, noncanonical record paths and
  symlinks fail closed. Preserve data and use an explicit repair/migration path;
  do not rename legacy manifests to bypass validation.
- A fresh Git clone can be read without ignored machine-local state. The first
  write creates its local lock directory; reads do not repair or journal.

See the [format contract](signet-format.md) for data compatibility boundaries.

`mandalore signet check FILE` validates a `signet.db` read-only; it is not a
full installation doctor. The [interface contract](interface.md) describes
stable errors, retry ambiguity and receipts. It has no automatic repair.

From 3.0 the [server](server.md) backs every `signet.db` and `server.db` up,
encrypted, to its destinations. `mandalore server status` shows each stream's
state, `mandalore backup restore` restores one and `mandalore backup drill`
proves it can be restored ([Backup](server.md#backup)). A failing destination
never fails a save, and the backup retries until it ships. The server's own
upkeep takes a daily snapshot, drills a restore weekly and checks the databases
and free space; `server status` shows each check's health and `/healthz` the
worst state ([Upkeep and health](server.md#upkeep-and-health)). 3.0 removed
the local commands that synchronized a 2.x or 1.x clone; a 2.x binary still
runs them ([synchronization](synchronization.md)).

### Withdrawal and restoration

For an explicit withdrawal or restoration, inspect `memory_visibility_history`
and submit exact current content/visibility heads. `memory.stale_heads` requires
fresh inspection, not guessed retries. On a failed mutation, inspect
`visibility_result`, the event ID and history before doing anything again: a
cancelled call may already have published. A correction is not restoration;
concurrent visibility decisions remain withheld until explicitly reconciled.
Never use a new record or foundling promotion to bypass a withdrawal.

3.0 removed 2.x's format upgrade, retention review, scoped report export and
the 1.x conversion, with their recovery paths; a 2.x binary still runs them
on a 2.x checkout or 1.x data, as the 2.x runbook on the `2.x` branch
describes.

## Canon reference failure

On a 3.0 server, canon references are adoption sources. Read
`signet_status`'s `adoption_sources` or `mandalore adopt list`: a failed
run shows a generic code (`source.unavailable`, `source.changed`,
`limit.exceeded`, `deadline`), and the server log has the detail. Fix the
server's access or the source, and the next pull, within
`canon_refresh_minutes`, retries; agents keep reading the last synced
items meanwhile. An unavailable source is not proof that its knowledge is
absent.

On a 2.x server, inspect `foundling_status` or `mandalore server status`.
Keep network/authentication failure, stale verified snapshots, missing cache,
source identity/format failure and registration conflicts distinct. Fix actual
server access or explicit registration problems, then run
`mandalore server canon refresh`; do not
repeat semantic saves to retry transport or manually edit receipts/cache pins.
Do not fall back to source journals/history to recreate withdrawn records.

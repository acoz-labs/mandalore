# CLI and operation catalog

Mandalore serves agents only through the [server](server.md)
(`mandalore serve`) and its MCP tools. The CLI runs the operation catalog on a
configured `signet.db` with `mandalore call`, and holds the admin commands the
server guide describes. It does not supply a model, replace native agent
identity, discover memory from cwd, or discover permission from conversation
text. 3.0 removed the local commands that acted on 2.x checkouts or 1.x data
([3.0.0](releases/3.0.0.md#removed-and-renamed-commands)); a 2.x binary still
runs them. No live migration is implied.

## Withdrawal and restoration

The catalog has `memory_withheld`, `memory_visibility_history`,
`memory_withdraw` and
`memory_restore` (over MCP, visibility history is read with `get`).

For explicit historical inspection/restoration when the ID is unknown,
`memory_withheld` returns only record IDs, scopes, kinds and visibility states.
It includes withdrawn, visibility-conflicted and unreviewed-content records,
never visible records or ordinary content conflicts. Like recall, omitted scope
selects only bank-wide memory; discover stored scope IDs before selecting others.
An optional query (up to 2048 bytes) matches case-insensitive substrings for all
whitespace-separated terms within one current structural head's summary/record
ID, not bodies or superseded summaries. Empty query lists that scope's withheld
records. Results sort by record ID, with default limit 5, maximum 50 and a 32 KiB
page ceiling. Page offsets can shift after writes. This is intentional historical
routing, not a fallback for ordinary empty recall; use content/visibility history
to inspect candidates and fresh heads before deciding. From the CLI:

```sh
mandalore call memory_withheld --config FILE <<<'{"query":"TEXT","scope":{"kind":"project","id":"ID"}}'
mandalore call memory_visibility_history --config FILE <<<'{"record_id":"rec-example"}'
mandalore call memory_withdraw --config FILE < reviewed-heads.json
mandalore call memory_restore --config FILE < reviewed-heads.json
```

Mutation input contains `record_id`, explicit `expected_content_heads` and
`expected_visibility_heads` arrays, and a `reason`. Read visibility history first;
the supplied heads must still match under the writer lock. Each head list is
bounded to 256 IDs and the reason to 4096 bytes. An empty visibility list must be
supplied explicitly. Stale decisions fail with `memory.stale_heads`, not an
automatic retry or timestamp winner. Through the CLI these are
non-idempotent saves; over MCP (3.0) they also take a `request_id`, and a
retry returns the first receipt. CLI calls
save locally; through the server, the server backs them up. Read-only rejects
them before decoding. The receipt distinguishes event identity, resulting
visibility, confirmed local durability and whether publication may have occurred. Partial or
cancelled writes retain `error.visibility_result`; inspect the exact event before
retrying. Only these two MCP tools advertise the additional error receipt schema.

Withdrawal preserves content, provenance and history. It does not delete
journals or source references, revoke offline copies, or remove already-read
model context. Restore resolves the selected visibility heads, not conflicting
content revisions. History (`get` over MCP, `mandalore call memory_history` in
the CLI) still exposes historical content; visibility
history supplies the separate decisions and their provenance, paged under a
32 KiB result bound. Neither kind of history is automatically current guidance.

## MCP result presentation

The server returns each tool's complete envelope in `structuredContent` and as a
JSON text block for client compatibility. `isError` agrees with the envelope's
`ok` flag. Keep both wire representations. `memory_context` is the exception: it
returns only the hook output as text (see [the server](server.md#tools)). Do not
retry an operation merely to render its receipt differently.

The 1.x memory skill also told agents in raw code-mode wrappers how to print one
envelope; the 2.0 skill has no such guidance. The
[synthetic presentation checks](evidence/mcp-rendering/README.md) are 1.x
engineering history.

## Warnings

A CLI command that only reports can add a top-level `warnings` list of strings beside
`result` or `error`, and prints each to stderr as `warning: TEXT`. It is absent when
there is nothing to warn about, and doesn't change the exit code. It says what the result
may lack, such as saves in a leftover write-ahead log the command couldn't place, or
records missing from a stale search index
([Commands that only report](server.md#commands-that-only-report)). With `--format text`
the warning is on stderr only.

## Version

`mandalore version` is read-only and does not need a signet. It reports
the runtime version, source commit (empty for an unstamped development build),
actual Go version, OS/architecture, protocol, and the signet read/write
versions `[1, 2]`, which are the installer's compatibility claim, kept so 2.x
installers accept 3.0, not what 3.0 reads ([known limits](releases/3.0.0.md#known-limits)).
These declarations support verification; they are not publisher authentication or
proof that the binary has passed independent acceptance. See
[candidate builds](development.md#local-distribution-candidates).

## Read-only release inspection

```sh
mandalore release inspect --candidate /example/candidate --read-only
mandalore release inspect --read-only
```

The first command checks all files in an explicitly selected local candidate,
without executing them or contacting a provider. The second checks the official
latest stable release when one exists. Use `--version VERSION` for an explicit
published version, including a prerelease. `--candidate` and `--version` are
mutually exclusive. An absent selected release reports `release.unavailable`,
not a fabricated update. Public [v1.0.0](releases/1.0.0.md) is available.

Agents can use the equivalent typed `release_inspect` operation with
`{"candidate":"/example/candidate"}` or `{"version":"1.0.0"}` as structured
stdin. It is advertised as CLI-only, unbound, read-only and potentially networked;
it is not listed or callable through memory MCP and adds no memory-tool schema.
An invalid or absent memory binding does not affect release inspection.

The result distinguishes local byte/content verification from published-release
inspection. Published inspection checks the official immutable release ID, exact
tag commit, manifest/checksum bytes and GitHub asset IDs/sizes/digests. It does
not claim that every executable was downloaded or run. Standalone asset downloads recheck
the pinned release ID and exact inspection before accepting matching bytes;
`latest` is not reselected silently. None of these checks installs a runtime,
activates a native connection, writes memory or establishes independent acceptance.

Only public HTTPS GitHub API/release hosts are used, with bounded redirects,
headers, responses and timeouts. No GitHub CLI login, provider token or cookies
are borrowed. Unavailable, incompatible, mutable, corrupt or rate-limited releases
fail visibly; local candidate inspection remains available offline.

Current-source builds distinguish supported quota refusals as
`release.rate_limited`, with `error.release_retry` containing `http_status`,
`kind` (`primary` or `unspecified`), and optional `retry_after_seconds` and
`reset_at` (UTC RFC3339). This is post-v1.0.0 behavior, not a change to the
published immutable release. A 429 indicates rate limiting; a 403 requires
validated remaining-zero or Retry-After evidence. Reset alone is insufficient.
Ordinary refusal remains `release.failed`; unavailable/cancel codes are unchanged.

Advice uses only bounded, single-valued numeric response headers. Malformed,
duplicate, overflowing, stale or more-than-24-hour timing is omitted, not
clamped. Retry-After accepts seconds, not HTTP-date syntax. Timing is advisory:
wait until all reported limits have passed before an explicit retry, which may
still fail. No automatic retry, credential fallback or quota polling occurs.
Provider bodies and raw headers/URLs are never included. Installation effects
come from `release_result` and the existing write/inspect flags, not HTTP status.
These administration-only details do not inflate memory MCP tool schemas.

## Read-only CLI installation planning

```sh
mandalore release plan --candidate /example/candidate --prefix /example/tools --read-only
mandalore release plan --version 1.0.0 --prefix /example/tools --read-only
```

`release_plan` is the equivalent typed, CLI-only operation. Its input is
`{"candidate":"/example/candidate","prefix":"/example/tools"}`. Prefix is
required for this machine-readable preview; select at most one candidate directory,
published version or retained manifest SHA-256 (`--retained SHA256`). Omitting all
three selects the latest stable published release and pins its exact release ID,
version, manifest and asset identities in the plan. No binary is downloaded or run
by published planning. Local planning verifies the complete candidate bytes.
Neither interface needs a signet or adds a tool to memory MCP.

The plan names the current machine's exact target, executable and plugin digests,
launcher, retained runtime, observed directory identities and current receipt/target.
It describes CLI-only effects: memory connections, signets, credentials and shell
settings remain unchanged. Local byte verification is not publisher authentication;
choosing a local source for later execution requires trusting that source.

The selected prefix may resolve an explicit alias, such as macOS `/tmp`. Managed
descendants must be real directories owned by the current user, not writable by
other users. Only `PREFIX/bin/mandalore` and `PREFIX/lib/mandalore` are in scope;
the rest of the prefix is not owned by Mandalore. A pre-existing launcher must
match a valid ownership receipt and the verified retained target. Regular files,
foreign/dangling links, redirected managed directories, edited retained bytes,
unrecognized state and pending activation are refused without writing anything.

Retained selection verifies a compatible manifest and platform binary beneath
`PREFIX/lib/mandalore/releases/sha256-MANIFEST/OS_ARCH/`. A serialized plan is not
proof that its observations remain current or authorization to change connections.
Activation is a separate explicit operation described below. The interactive
equivalent is [the guided release journey](#guided-cli-installation).

## Apply a reviewed CLI installation

```sh
mandalore release plan --candidate /example/candidate --prefix /example/tools > reviewed-plan.json
mandalore release apply < reviewed-plan.json
```

Review the exact source, destinations and effects before applying. Human CLI apply
accepts its own successful plan envelope or a raw plan object; typed
`release_apply` accepts the raw object. `--read-only` refuses apply before reading
stdin. Plan input is bounded at 32 KiB (64 KiB for the human envelope); planning
refuses a result too large for the typed input budget. These administrative
operations and their error details stay out of the bound memory MCP.

Apply rechecks the source and destination, stages and hashes the selected bytes,
and verifies the actual executable's Go build settings and native `version`
response against the manifest. The version probe runs with a minimal environment,
no inherited home, memory binding or provider credentials, a 15-second deadline
and a 16 KiB output limit. This is execution of the explicitly trusted selected
source, not a sandbox or independent publisher approval. Staged bytes are checked
again after the probe. Current-source builds reuse original manifest bytes from
the same live apply preflight and hash the selected binary against its verified
asset identity. The original serialized preview cannot supply those bytes.
Apply still refreshes the entire source and destination after staging and the
probe, before destination changes. An unavailable/corrupt payload does not
activate anything. No verified data is cached across commands or callers.

Installation writers coordinate with a persistent file lock in their owned state.
An initial state tree is assembled privately and published without replacing an
existing directory. Updates retain content-keyed runtime directories and switch
only the verified launcher. Files and affected directories are synchronized around
atomic publication. Existing runtimes are not removed, and neither PATH nor native
memory connections are changed. These guards coordinate installers and reject
observed foreign paths; they are not a security boundary against a malicious
process running as the same user.

Results expose the phase, exact plan digest, launcher/runtime, previous runtime,
pending record if present, destination changes and unchanged connections. Errors
include `release_result`; successful cleanup is required for `installed: true`.
Do not infer success solely from a launcher that already points at the new binary.
CLI success also does not imply any native connection was updated.

An interrupted activation retains `PREFIX/lib/mandalore/pending.json`, with the
exact reviewed plan, previous receipt bytes and observed directory identities.
After inspecting that record and resolving the reported problem, the human CLI
can read it directly using the original Mandalore executable:

```sh
mandalore release apply < /example/tools/lib/mandalore/pending.json
```

The menu quotes its exact pending path and prints the command without hard line
breaks, indentation or color escapes. Select the whole logical line even when a
terminal visually wraps it; do not reconstruct a command from wrapped receipt
fields. Control-bearing or invalid display text is suppressed, not sanitized into
a different command. Typed receipts remain the automation source of truth.

This extracts only its exact digest-matching reviewed plan; apply independently
re-reads the current pending record and performs the existing ownership checks.
Do not use a partially activated launcher or edit the record to force a retry.
Pending input is bounded at 256 KiB; the extracted plan still obeys the 32 KiB
typed-operation limit. No extra memory MCP operation or parser dependency is added.

Reapplying that **same plan** can finish only if the retained bytes, directories,
launcher and receipt still match an expected old/new state. Recovery refuses
foreign or conflicting files, missing/corrupt runtime bytes and a different plan.
It does not guess ownership or roll back memory. A completed exact-plan replay
is recognized by the final receipt and verified runtime and performs no writes.
If staging stopped before a pending record was published, inspect a fresh plan;
new directories or a retained target can make the original preview stale.

To roll back the CLI, select the older retained **manifest SHA-256**, review the
new plan and apply it through the same interface:

```sh
mandalore release plan --retained MANIFEST_SHA256 --prefix /example/tools > rollback-plan.json
mandalore release apply < rollback-plan.json
```

Only compatible declared protocol/schema and the current platform are accepted.
The newer runtime stays retained. No signet data is rewritten, and a CLI rollback
does not by itself roll back a separately installed native connection.

## Guided CLI installation

```sh
mandalore release install --candidate /example/candidate --prefix /example/tools
mandalore release install --version 1.0.0 --prefix /example/tools --plain
```

This uses the same `release_plan` and `release_apply` contracts, with a readable
preview and default-No confirmation. The main menu also offers published versions,
explicit local candidates and retained runtimes. Without `--prefix`, it asks for a
user-owned destination, defaulting to the user's `.local` directory. It never edits
PATH or shell configuration. `--read-only` refuses the journey before reading input;
use inspect/plan instead. EOF, Back and cancellation stop subsequent steps without
undoing an installation already completed.

Agents do not need to drive menu keys: use the typed release operations. This adds
no memory MCP tools. An interrupted CLI activation is
still recovered by reapplying its saved exact plan as described above, not by
selecting a different release in the menu.

## Try a synthetic signet

Build with the pinned toolchain:

```sh
mise exec go@1.26.12 -- go build -o ./mandalore ./cmd/mandalore
./mandalore --help
./mandalore operations
```

Use new, explicit paths of your choosing; the following are placeholders, not
existing configuration. Create a signet, name it in a server configuration
([configuration](server.md#configuration)), then call operations on it:

```sh
./mandalore signet create --to /example/signets/primary/signet.db --name Example --device-label Server
# /example/server.json names it under "signets" with the printed signet_id.
./mandalore call memory_remember --config /example/server.json < confirmed-memory.json
./mandalore call memory_recall --config /example/server.json <<<'{"query":"project"}'
```

`call` writes as the configuration's owner on the signet's server device,
recorded as `via: cli`; with several signets, name one with `--signet SLUG`.
It refuses a signet whose schema is older than the binary: start the server
on the new binary first, which upgrades it. It may run beside the server.
`operations` prints the advice to run `search` before `memory_compile`, but
`search` is an MCP tool only, and `memory_recall` takes no `all_scopes`.

`confirmed-memory.json` can contain:

```json
{"kind":"fact","summary":"Fictional project","body":"The project is Copper Finch.","basis":"user-direction","reason":"The user confirmed this name."}
```

Record prose enters through structured stdin, not shell interpolation. Do not
store secrets or raw transcripts. A correction supplies the returned `record_id`
and the predecessor revision ID in `supersedes`, plus a new body and reason.
`memory_history` with the `record_id` preserves original and correction provenance.
Omitting scope means only this signet's global scope, not every project; use
`memory_scopes` to discover stored IDs before selecting a project/account/task
when the relevant ID has not already been discovered. Reusing a known ID routes
a fresh recall, not a cached answer. Recall defaults to five hits and an 8192-byte
result budget; increase these only when needed. See [retrieval](retrieval.md) for
lexical limits, completeness/conflict semantics and measured scale behavior.

Topics (bounties) are named project, account or task scopes; the
[server guide](server.md#topics-bounties) describes them. The CLI reaches the
same operations through `call`: `memory_scopes`, `memory_journal`,
`memory_prime` and `memory_name_scope`, for example:

```sh
./mandalore call memory_name_scope --config /example/server.json < topic.json
./mandalore call memory_prime --config /example/server.json <<<'{"scope":{"kind":"project","id":"copper-finch"}}'
```

where `topic.json` is
`{"scope":{"kind":"project","id":"copper-finch"},"name":"Copper Finch","description":"The fictional Copper Finch project.","reason":"The user named this topic."}`.
A journal entry joins a topic with `"scope"` in its `memory journal-append`
input (`memory_journal_append`). The CLI forms have no `request_id`; only the
server's tools do. From 3.1.0 a topic is named before anything is written
into it: `memory_remember`, `memory_journal_append` and `memory_move` into a
project, account or task scope with no name are refused with
`input.invalid`, naming the scope and the nearest named topics, as the
server's tools are ([server guide](server.md#topics-bounties)).

A misfiled record moves to another scope with `memory_move` (2.3.0), which
keeps its `record_id`, kind, content and history; the
[server guide](server.md#moving-a-record) describes the rules. Its input is
the `move` object of the server tool, for example:

```sh
./mandalore call memory_move --config /example/server.json < move.json
```

where `move.json` is
`{"record_id":"record-example","scope":{"kind":"project","id":"example-y"},"expected_content_heads":["revision-example"],"expected_move_heads":[],"reason":"Filed under the wrong project."}`.
The receipt adds `scope` and `moved` to `durable_locally` and
`synchronization`. `memory_history` output gains `scope`, `move_heads`,
`move_count` and `moves` on every record from 2.3.0, moved or not; a
revision's own `scope` is where the record was saved.

## SQLite signets

Mandalore 3.0 keeps each signet in one SQLite database, `signet.db`
([design](design/3.0/README.md)), and the [server](server.md) serves only
that. These commands create, check, export and import one; a 2.x checkout
reaches 3.0 through `mandalore migrate from-2x`.

- `mandalore signet create --to FILE --name NAME --device-label LABEL`
  creates an empty signet with a new server device and prints its signet ID,
  device ID and path. It refuses an existing file. Name it as a signet's
  `database` in the server configuration and the server serves it.
- A signet.db with an older schema upgrades in place, after a snapshot
  beside it, the first time this binary opens it for writing:
  `mandalore serve` does at start. Until then the read-only commands
  (`signet check`, `signet export`) refuse it and say so. Schemas 2 (#301)
  and 3 (#312) add indexes only. Schema 7 (#366) drops the
  tables of a feature pre-release builds had and 3.0.0 doesn't
  ([pre-release signets](releases/3.0.0.md#pre-release-signets)). Schema 13
  (4.0, #441) is one-way: [4.0.0's notes](releases/4.0.0.md#upgrading)
  say what it converts and drops.
- `mandalore signet check FILE` checks a signet without changing it:
  SQLite's integrity and foreign-key checks, the 2.x validation of every
  record, source, device, registration, label and journal entry, and the
  derived `record_state` and `item_ids` rebuilt from history and compared.
  A failed check exits nonzero with code `signet.check_failed` and lists
  what disagreed.
- `mandalore signet export FILE --out ARCHIVE` writes the signet at `FILE` to
  a new portable archive, from one consistent snapshot, so it can run beside
  the server. The archive gets its name only when it is complete, and never replaces
  a file that has the name by then. A filesystem with no rename that refuses a taken
  name (exFAT, some network ones) can't promise that: export claims the name with an
  empty file, then puts the archive in its place. A kill between the two leaves the
  empty file, and what another program writes into it in that instant is lost. An empty
  leftover holds nothing and the signet is unchanged: delete it and export again, as
  export refuses a taken name. The kill leaves its [working files](privacy.md#copies-a-killed-command-leaves) too.
  `mandalore signet import ARCHIVE --into DIR` loads one into a
  new `DIR/signet.db`, checking every hash and count, and never merges into an
  existing signet. Both print the signet ID and each table's row count; the
  format, and what it leaves out, is in [the export format](signet-export-format.md).
  Export first runs the whole-graph check and reports it as `validation`
  (`clean`, or `failed; run mandalore signet check on the signet`). It writes the
  archive either way, except when no server runs and it read a leftover `-wal` with
  content: a failed check then exits 1 with `signet.export_failed` and no archive.
  Import refuses an archive whose graph fails validation
  with `signet.import_failed`.

Migration from 2.x:

- `mandalore migrate from-2x --config FILE --slug SLUG --to DIR
  [--no-remote-check REASON]` migrates one signet of a stopped 2.x
  server into `DIR/signets/SLUG/signet.db`, and its server state into
  `DIR/server.db`. It writes nothing in 2.x: it reads the checkout's
  pinned `HEAD` commit through Git with optional locks off, and it probes
  the 2.x locks without creating them. Its preflight refuses a running
  2.x server (anything answering on its `listen` address), a write in
  progress, a dirty checkout or one not on `main`, format 1, pending write
  intents, an unpushed backup, and a remote `main` that differs from
  `HEAD`. `--no-remote-check REASON` skips only the last of these, and
  the reason is recorded in the receipt. Every file is kept verbatim in
  the signet, and the result is verified against the 2.x reader before
  the migration counts as done. A failed migration leaves its
  `signet.db` for inspection; remove it to rerun. Migrate every signet of
  a server within one stop of it, into the same `DIR`, and use `DIR` as the
  3.0 server's `state_dir` ([Moving from 2.x](server.md#moving-from-2x)).
  The server refuses a signet whose latest migration isn't verified.
- `mandalore migrate verify DIR` re-runs that verification for every
  migrated signet under `DIR`, from the archived files, without changing
  anything or needing the 2.x checkout.

Backup and restore read the `backup` section of the server configuration
([Backup](server.md#backup)); the server runs the backup itself:

- `mandalore backup restore --config FILE --stream NAME --to DIR [--at TIME]
  [--destination NAME] [--max-object BYTES]` restores a stream (a signet
  slug, or `server`) into `DIR/NAME.db`. It verifies every object's
  signature, place and chain, refuses a gap or a tampered object while naming
  the last verified point, and reports the point it reached. It refuses an
  object above the live bound (twice the live database plus 64 MiB, at most
  8 GiB; 8 GiB with no live database) before reading it; `--max-object`
  raises that bound to the given number of bytes and never lowers it. It
  needs the age identity from the environment variable the configuration
  names, but not the signing key.
- `mandalore backup drill --config FILE --stream NAME [--destination NAME]
  [--max-object BYTES]` restores the latest point into a private temporary
  directory, checks it, compares it with the live database the configuration
  names (`server.db` for `server`), records the result in `upkeep.db` (its
  health and `last_drill`), and deletes the copy. It refuses an object above
  the same live bound as restore; `--max-object` raises it the same way. The
  server's scheduled drill always uses the live bound.

A SQLite signet keeps machine-local state (foundling connections and canon
snapshots) in a directory beside it, `signet.db.local`, which a serving
process creates on first open.

## The 3.0 MCP tools

The server serves these tools over MCP
([the design](design/3.0/05-mcp-surface.md)); the catalog's operations stay
reachable from the CLI through `mandalore call`:

| Tool | Grant | Does |
| --- | --- | --- |
| `search` | read | Hybrid ranked search of one scope's records (signet-wide when omitted; from 3.2 `all_scopes: true` searches every scope, ranked together), with conflicts apart, each hit with its `links` count from 3.2; `in: ["journal"]` adds journal entries, newest first for an empty query; `"attachment"` and `"chaincode"` add those items' text; without `in`, records and adopted items |
| `get` | read | A record (revisions, moves, visibility decisions and current heads, and from 3.2 its `links`: outgoing links and backlinks with the other record's summary and the note, paged by `link_after`), a journal entry, an attachment, a chain code or an adopted item by ID; an ID two items share needs `type`. Each version shows its first 20 citations and their count; `citation_offset` pages the first revision's. |
| `bounty_list` | read | Bounties and other scopes, with names, descriptions and counts (2.x's `memory_scopes`) |
| `bounty_prime` | read | What a session needs to start on a bounty (2.x's `memory_prime`): its state records, recent journal and other current records, each record in full, with those left out for space in `omitted`; with its open upkeep `proposals` (from 3.4 only while any from before 3.4 remain open) and its `attachments`; from 3.2, `links` counts and a `linked` section of records its links reach, all within `budget_bytes` (default 16384) as a hard limit |
| `memory_compile` | read | From 3.2: the records connected to seeds, a query's hits or a bounty by typed links, up to 3 hops, as one Markdown text within `budget_bytes`: full records, then summaries, links inline, conflicts shown. Pass the scope when you know it; when you don't, run `search` with `all_scopes` first, then pass the `scope` it points to or the best record IDs as `seeds`, since a query alone finds fewer of the needed records than that `search` ([compiling records](server.md#compiling-records)) |
| `memory_context` | read | Context for `session-start` (or 2.x's `start`), `prompt` and `pre-compact`; `shape` `hook-json` (the default) or `text`; `bounty` and `creed_version` accepted. A session start begins with notices: one line per failing check, one for all warnings, a one-time line when a reported check recovers, the Creed-change line while `creed_version` is older than the server's, and once a day a pointer to the Creed for a harness that sends no version. A session's first prompt (with a `session` ID) also carries that session-start block when the session hasn't had a `session-start` answer. Within a `session` a record revision is given once and the scopes are listed once, until a `pre-compact` with the same `session` ID; without that event or its ID, nothing is given again after a compaction. A session start's text is at most 4,096 bytes, notices first |
| `creed_get` | read | The Creed: `creed_version`, `revision`, the Markdown text and the duties as JSON. The resource `mandalore://creed` holds the same text |
| `signet_status` | read | This signet's and the server's health checks with their worst state, backup, the embedder (`up`, `down`, `refused` or `off`), adoption sources, the vector queue and the droid's jobs and open proposals, and the calling installation's fit over 14 days: duties seen and missing, the Creed version it reported, calls and errors by tool; and when it last saw each duty, and whether a first prompt carried the session-start block; from 3.2, `links`: the current links and the visible records with none; from 3.3, the oldest unlinked record's age, links droid jobs applied in 7 days, open droid jobs by type and records held back from link jobs; from 4.1, `prompt_cut_offs`: the prompt lookups the 1-second deadline cut off since the server started, and `prompt_gate` while the meaning gate is on: the prompts asked and those that fell back, by reason |
| `memory_save` | read-write | Save or correct a record (2.x's `memory_remember`); new records and revisions get `rec-` and `rev-` IDs; `cites` cites chain codes, at most 20, by page, heading path, range or whole, with a quote checked against the text (omitted, a correction keeps its parents' citations; `[]` clears them; the receipt's `dropped_citations` names any removed since) |
| `memory_link` | read-write | From 3.2: add a typed link between two records (`depends-on`, `because`, `refines`, `contradicts` or `see-also`, with an optional one-line note), or withdraw one by its link ID; from 3.3, `withdraw_job` withdraws every link a droid `link` job applied, refusing a job not yet reported, and the records at either end rest 30 days unless they change; from 3.3.1, `withdraw_job` with `requeue: true` rests nothing and offers the job's records and both ends of its links to link jobs again at once, ignoring every earlier rest and failure for them ([link jobs](server.md#link-jobs)); `memory_save` also takes `links` (at most 16). A link to a missing, withdrawn or conflicted record, a self-link, an unknown type or a duplicate is `input.invalid` ([linking records](server.md#linking-records)) |
| `attachment_save` | read-write | Add a bounty's working file (`content` as standard base64), or change its name, note or content, or archive it, with its `base_version`; text is extracted from HTML, PDF and text types for search, and the receipt says whether it was; a stale one is `item.stale` |
| `chaincode_capture` | read-write | Keep a snapshot an answer relies on as a chain code: fetch a public URL, or store a supplied file (`content` as base64, `media_type`, and the `url` it came from, shown as claimed); an image takes an agent-written `description` as its text. The same bytes join the existing chain code. 30 an hour per installation; `capture.failed` (retryable) when a fetch or extraction fails |
| `journal_add` | read-write | Add a journal entry (2.x's `memory_journal_append`) |
| `bounty_save` | read-write | Name a bounty or revise its name (2.x's `memory_name_scope`); from 3.1.0 the only way a new bounty starts, since writes into an unnamed project, account or task scope are refused |
| `memory_move`, `memory_withdraw`, `memory_restore` | read-write | As in 2.x, with heads from `get`; `memory_withdraw` and `memory_restore` now take a `request_id`, and a retry returns the first receipt |
| `proposal_decide` | read-write, agents | Record the user's answer to an upkeep proposal: `accept` applies its action as the agent's write (the proposal ID in the change reason), `decline` closes it. Deciding again the same way returns the decision; a proposal whose record changed lapses; from 3.4 the droid makes no proposals, so only ones left open from before 3.4 remain |
| `upkeep_changes` | read | From 3.4, what the droid changed since `since` (RFC 3339): each change's time, job, kind, record or chain code, before and after, reason, evidence and `reverted_by`, oldest first, in pages of at least 100 with a `cursor` ([the droid](server.md#the-droid)) |
| `droid_claim`, `droid_report` | read-write, the droid only | Claim one upkeep job of the types named, and report its actions at once ([the droid](server.md#the-droid)); from 3.3, `link` jobs too ([link jobs](server.md#link-jobs)); from 3.3.2, a lease of a type not named doesn't stop a claim, and `droid_report` with `release: true` gives a job back unfinished |

From 3.7, a result that carries an owner-page link (`/b/…` or `/c/…`) can also
carry `link_note`: why the link can't open yet and what to do, which is to
enroll the owner's passkey, or first to set `public_url` to a `localhost`
address. `link` itself is unchanged. The note sits beside `link` in
`chaincode_capture`, `attachment_save` and `get`, and once at the top of
`search` and `bounty_prime` when they carry links. It appears only under `loopback-trust`, until a passkey for
`public_url`'s host is enrolled, and counts against every byte budget. From
3.8, with `pages_url` set, links and the passkey's host are `pages_url`'s, and
a passkey that doesn't record its host gets a note that the link may not open.

A session start that names its `bounty` also gets a line for that
bounty's open upkeep proposals, and one for the signet-wide ones, while
any from before 3.4 remain open.

The 3.0 writes record no transport session, take a `request_id` and
return 2.x's receipts and error codes.

The server instructions are under 600 bytes: what Mandalore is, that
memory is evidence, the Creed's version and a pointer to `creed_get`
([the Creed](design/3.0/06-creed-and-armorer.md)). The Creed is compiled
into the server; an upgrade changes it.

## Provenance

Every write names its device, actor, harness and surface. `mandalore call`
writes as the configuration's `owner.name` on the signet's server device
(`server_device_id`), with the harness `mandalore-cli`, recorded as `via:
cli`; no operation input can set any of them. The server records each
client's installation and kind instead ([who wrote it](server.md#who-wrote-it)).
The 4.0 upgrade's own write, the attachments and journal entry it makes from
each 3.x item 4.0 removed, is the system's: actor `Mandalore`, harness `mandalore`, recorded as
`via: system` ([4.0.0](releases/4.0.0.md#upgrading)).

## Failure and retry

| Code | CLI exit | Meaning |
| --- | --- | --- |
| `input.invalid`, `operation.unknown`, `operation.read_only` | 2 | Correct input/selection or honor the read-only boundary |
| `memory.stale_heads` | 1 | Nothing was written; reread history (or, for a topic name, `memory scopes`) and submit the current heads; for a move, both the content and move heads |
| `request.conflict` | 1 | Server only: the `request_id` was used with different input; nothing new was written |
| `item.stale` | 1 | Server only: an `attachment_save` change named an old `base_version`; nothing was written |
| `limit.exceeded` | 1 | Server only: an attachment or chain code over its size limit or the signet's blob limit, or too many captures in an hour; nothing was written |
| `droid.not_leased` | 1 | Server only: `droid_report`, or its `release`, on a job this droid installation doesn't hold, or whose lease ended; nothing was applied or changed |
| `proposal.decided` | 1 | Server only: `proposal_decide` the other way on a proposal already decided; nothing was written |
| `upkeep.revert_failed` | 1 | `mandalore upkeep revert` couldn't revert the job, or no such job exists |
| `upkeep.changes_failed` | 1 | `mandalore upkeep changes` couldn't read the signet's droid changes; nothing was written |
| `adopt.failed` | 1 | A `mandalore adopt` command failed: the input, the source's state or the configuration is wrong. It changed nothing, except where the message says what it did (`adopt remove` revokes a source's tokens before removing its items; run it again) |
| `chaincode.import_failed` | 1 | `mandalore chaincode import-bookmarks` wrote nothing: the file is over its limits, has no http or https bookmarks, or the bounty or signet is wrong |
| `save.incomplete` | 1 | Server only: a save may have been written; retry only identical input with the same `request_id` |
| `store.busy` | 3 | Another writer owns the lock; retry after it finishes. A server tool waits 1 s for it, the admin CLI 5 s; retry a tool with the same `request_id` |
| `store.unavailable` | 1 | Server only: the database couldn't be read or written, for example while recording a client's device; follow the message, and retry a save with the same `request_id` |
| `client.unenrolled` | 1 | Server only: the client's device record in `signet.db` is damaged; nothing was written, and a retry won't help. [Restore a copy from before the damage](server.md#a-damaged-device-record) |
| `operation.cancelled` | 130 | Cancelled before execution, or an interrupted read/server |
| `signet.unavailable`, `store.invalid` | 1 | Inspect the configuration and the signet; no automatic repair |
| `signet.schema_older` | 1 | `call` refused a signet on an older schema and changed nothing; start the server on this binary first, which upgrades it. A reading operation's message says when a leftover write-ahead log must be settled before that start |
| `backup.live_unreadable` | 1 | `backup drill` couldn't read the live signet safely, for example beside another file's write-ahead log. Nothing was drilled or recorded |
| `operation.io`, `output.invalid` | 1 | Inspect I/O/output failure and any possible partial write |

Errors include `retryable`, `write_may_have_occurred` and `inspect_before_retry`.
Sensitive input values and raw filesystem errors are not reflected into error
messages. Conservative write ambiguity is intentional: publication followed by
an I/O or response failure is not a proven rollback. A lost process/transport
response may provide no envelope at all; inspect history/journal before retrying.

Successful CLI mutation receipts identify immutable records and say
`durable_locally: true`, `synchronization: "not-requested"`; the server's save
receipts say `durable` and `backup` (see [the server](server.md#backup)). They do not promise
remote delivery or exactly-once writes. Cancellation is checked at operation
boundaries; synchronous filesystem work already underway is not transactionally
rolled back or instantaneously interruptible. A published write retains its
receipt when available. SIGINT/SIGTERM stop the process.

## Verification boundary

Tests cover strict schemas, every catalog operation through `call` on a
`signet.db`, its authorship and its refusal of an older schema, compiled
executable create/correction/history, a `call` write beside a running server,
no-write hashes, and the compiled server over Streamable HTTP with backup and a clean stop. Full race tests,
vet and four platform builds run in `bin/ci`. Cross-builds are not native runtime
acceptance. These tests use synthetic local data and an SDK client, not a model
conversation or installed native plugin. 1.x native Codex acceptance is recorded
in [v1.0.0](releases/1.0.0.md), and 1.x Pi engineering evidence in
[the Pi evidence](evidence/pi/README.md).

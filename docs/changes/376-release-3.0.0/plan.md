# Plan: 3.0.0 release preparation, and the plugin removal held for later

## Issue

Refs #376 (https://github.com/acoz-labs/mandalore/issues/376); PR B also
Refs #229.

`main` becomes releasable as 3.0.0 on the owner's go: the 2.x checkout
commands are gone, `mandalore call` works on a `signet.db`, the README and
release notes describe 3.0 as it ships, and the build makes every asset
2.5.1 had plus the server image. The Claude plugin's removal is a second
PR, approved and held unmerged until the live server runs 3.0.

Two PRs:

- **PR A** (this branch, merges to `main`): everything below except the
  plugin.
- **PR B** (`fix/229-remove-plugin`): removes `plugins/claude` and the
  marketplace entry. It branches from `main` after PR A merges, so it
  starts from PR A's README and notes and doesn't stack on an unmerged
  branch. If PR A's review runs long, PR B branches from `main` earlier and
  merges `main` in once PR A lands (never a rebase). Once approved, PR B
  waits; it isn't refreshed at every move of `main`. When the owner's go
  comes, it merges `main` in and is re-reviewed, with a fresh receipt, as
  the repository requires after any change to `main` since approval.

Nothing in this job tags, nominates, releases, publishes or deploys.

## Files that change

### PR A

**The command line** (`cmd/mandalore`).

- `signet create` and `signet bind` (the 2.x checkout and its binding) are
  removed, with their catalog operations `signet_create` and `signet_bind`
  (`internal/api/admin.go`).
- `signet create-db` becomes `signet create`. Its siblings `check`,
  `export` and `import` already have their final names; only the comment
  that called them temporary changes (`signetdb.go`).
- **What a removed command answers.** Every removed command and
  subcommand (`signet create-db`, `signet bind`, `memory …`, `foundling
  …`, `migration …`, `export preview`) answers `operation.unknown`, as
  `main` answers any unknown command today, with the message "removed in
  3.0; use a 2.x binary" (for `create-db`: "renamed to signet create").
  `call` with a removed operation answers `operation.unknown` too.
- The `memory` and `foundling` command groups are removed: both only ever
  opened a binding. `memory_git_init` and `memory_checkpoint` leave the
  catalog (`internal/api/sync.go`), and so do the `foundling_*` and canon
  reference operations, which read 2.x foundling connections (3.0's
  foundlings are adoption, through `mandalore adopt`).
- `mandalore call OPERATION --config FILE [--signet SLUG]` follows the
  existing CLI writers (`chaincode import-bookmarks`, `upkeep revert`):
  it reads the server configuration, picks the signet by slug (required
  when the configuration has more than one), opens its `database` with
  `memory.OpenServiceDB` as the configured owner (`owner.name`) on the
  signet's server device (`server_device_id`), with the server's write
  wait and the signet's real local-state directory, and writes as `via =
  'cli'`, which the store forces (`Authorship.Via` isn't in any input).
  There is no `--actor`: a CLI write can't appear under an agent's name.
  The harness is `mandalore-cli`. `--binding`, `--binding-sha256`,
  `--signet-id`, `--harness` and `MANDALORE_BINDING` go from `call`.
  Operations that need no signet (`release_*`) still run without
  `--config`. A signet whose migration isn't verified is refused, as the
  server refuses it, and so is one whose `signet_id` doesn't match the
  configuration.
- **`call` never upgrades a signet.** Opening a `signet.db` for writing
  upgrades an older schema and rebuilds indexes (`signetdb.Open`,
  `ensureIndex`). `call` first opens it read-only and reads its schema
  version; on an older schema it refuses, before any write, with "this
  signet's schema is older than this binary: start the server on this
  binary first, which upgrades it", and opens nothing for writing. So a
  binary update can't upgrade a schema under an older server still
  running. The store notices another process's write
  (`internal/memory/cache.go`), so `call` may run beside a server of the
  same version; a write waits for the server's write lock.
- The rule for what stays in the catalog: an operation stays only if
  `call` runs it on a `signet.db` or it needs no signet. A table test runs
  every catalog operation through `call` to prove that; anything that
  fails on SQLite is either removed (if checkout-only) or reported to the
  lead before code review (if it isn't).
- The guided menu (`menu.go`) loses Create, Connect, Inspect, Synchronize
  and Foundlings (`foundlings_menu.go` goes). It keeps the CLI release
  path, which `release install` shares.
- Help text (`main.go`) and the `mandalore operations` list follow.
- Code that loses its last caller goes too: `internal/sync`'s push code
  (the 283 plan's deferral), `testfixture.NewGitSignet`, and whatever
  `deadcode -test ./...` (`golang.org/x/tools/cmd/deadcode`, run with `go
  run`, not installed), run after the removed paths' tests are deleted,
  reports as newly unreachable in the packages this PR touches. `-test`
  matters: without it, fixtures look dead. Known keeps:
  `internal/formatupgrade` (`testfixture.NewLegacySignet` builds the 1.x
  clone for the kept retirement tests, `server_migrate_test.go` and
  `cutover/retire_test.go`), `internal/binding` (the same fixtures,
  `testfixture/retrieval.go`, and `internal/cutover`), `internal/sync`'s
  `CleanEnvironment` and clone checks (`migrate from-2x`, `cutover`), and
  `internal/foundlings`' ID and folder helpers (the server and adoption).
- **A kept message that names a removed command.** `server migrate
  preflight`'s format-1 block (`internal/cutover/cutover.go:90`) names
  `signet_upgrade_preview` and `signet_upgrade_apply` and "A new signet in
  docs/server.md", which this PR rewrites to the SQLite `signet create`.
  It is reworded to upgrade with a 2.x binary, following the 2.x docs. A
  `git grep -P` over non-test Go for every removed command and operation
  name goes in the PR to show no other kept string names one.

**The other 2.x and 1.x commands go too** (the requester's ruling at plan
review). Export preview (the `export preview` command and
`export_preview`), retention review (`retention_preview`), the format
upgrade (`signet_upgrade_*`) and the 1.x conversion (the `migration`
command and `migration_*`) act only on 2.x checkouts or 1.x data; 2.x
users keep a 2.x binary for them. Only the commands and their catalog
operations go. Code they leave without a caller goes only where the
`deadcode` sweep finds it unreachable from every kept command and test
fixture: `migrate from-2x` and `migrate verify` read 2.x checkouts, and
the 2.x fixtures they are tested on (`internal/migrate2x`,
`internal/testfixture`) may still need parts of `internal/sync`,
`internal/binding` or `internal/formatupgrade`. `server migrate preflight`
and `retire` (the 1.x retirement) aren't named and stay.

**As built.** `export apply` goes with `export preview`: it only applies a
reviewed preview, so the whole `export` command group and both operations
go. Three packages lost every importer outside their own tests and are
removed: `internal/exportreport`, `internal/retention` and
`internal/migration`. `deadcode -test` then found eight more functions
(three in `internal/foundlings`, four in `internal/sync`, `testfixture.
NewGitSignet`), and after the package removal three more
(`cutover.InspectMemoryPlugins`, `memory.CanonicalMovePath`,
`memory.CanonicalJournalPath`); all are removed. Code that only its own
package's tests reach (most of `internal/foundlings` and `internal/sync`)
stays: `deadcode -test` counts those tests as callers. The compiled
retrieval benchmark (`BenchmarkCompiledRetrieval`) timed 2.x recall
through a binding and is removed; the server's latency tests measure 3.0's.
A read-only open now tells an older schema from a newer one
(`sqlstore.ErrOlderSchema`, message unchanged), which `call`'s refusal
uses. After the fresh-context review, `call`'s writable open refuses an
older schema too (`NoUpgrade`, through `memory.DBOptions`,
`signetdb.Options` and `sqlstore.OpenWithoutUpgrade`), so a file swapped
in after the read-only probe isn't upgraded either, and the probe compares
the configured `signet_id` before anything opens the file for writing.
`call --binding`, `--binding-sha256`, `--signet-id` and `signet create
--repository` answer `operation.unknown` with the 2.x pointer. The
retirement preflight's format-1 message names the 1.x binary, not a 2.x
one: a format-1 clone is 1.x's, and the runbook it cites
(`docs/migration-2.0.md`) upgrades it with the 1.x binary. The docs check
also allows a region under the server guide's "Foundlings", for its table
mapping 2.x foundling tools to 3.0; it doesn't match "to do", which is
ordinary English ("what to do"): the feature's names (to-do, todo) are
matched.

**Tests** (`cmd/mandalore`, `internal/api`, `internal/testfixture`).
`main_test.go`, `process_test.go` (the compiled binary) and the evaluation
benchmark move from `signet create`/`bind` and `memory …` to `signet
create` plus `call --signet`. Tests of removed paths go:
`binding_guard_test.go`, `foundlings_process_test.go`,
`foundlings_menu_test.go`, the menu tests' checkout paths, `api/sync_test.go`,
the catalog's foundling, canon, export, retention, upgrade and migration
tests, and `cmd/mandalore`'s `export_test.go` and `migration_test.go`.
`migrate from-2x` and `migrate verify` keep every test unchanged on the
existing 2.x fixtures: `TestMigrateCommands` (`cmd/mandalore`) and the
`internal/migrate2x` tests (among them
`TestMigrationVerifiesAndLeavesTheSourceUntouched`,
`TestVerifyWithoutTheCheckoutAndAfterTampering`,
`TestVerifyFindsChangedObjectsOfEveryType` and
`TestVerifyValidatesTheMigratedGraph`); a diff of those files against
`main` in the PR shows them untouched. The catalog count
(`TestCatalogAndSharedCalls`) drops to the new total. New tests:

- `call` on a configured signet: a write and a read back; the write's
  `via` is `cli`, its actor the configured owner and its device the
  server's; an operation input that carries `via`, `device_id`, `actor` or
  `author` fields changes none of them; the refusal of an unverified
  migration, of a `signet_id` mismatch, of an unknown slug, of several
  signets without `--signet`, and of `--binding` and `--actor`; `call
  release_*` without `--config`.
- **The older-schema refusal:** a signet rolled back to an older schema
  (the upgrade tests' `rollBack`) is refused by `call`, for a read and a
  write, and afterwards its schema version, its file's bytes and its
  indexes are unchanged.
- A write through `call` while a started server serves the signet, read
  back through the server.
- Every catalog operation through `call` (the rule above).
- `signet create`: creates a signet the server serves (the compiled-binary
  test already does this under `create-db`); each removed command answers
  `operation.unknown` with its message.

**Packaging.** The image's smoke test (`packaging/server/smoke-test.sh`)
uses `signet create`, and its tools check is fixed: it still asserts
2.x's `memory_recall`, which 3.0 doesn't list (#296), so it fails on
`main` today. It asserts instead that a read-scoped `tools/list` has
`search`, `get` and `memory_context` and no write tool. `bin/ci` doesn't
run it: it needs a Docker daemon and an image build of several minutes,
and `bin/container bin/ci` runs inside a container that has neither. It
runs in this PR's proof and in the reviewer's candidate check, against
the image built from the candidate's linux binaries (Proof).

**The bootstrap's download timeout** (`packaging/install.sh`, the
requester's ruling). Its one `download` function fetches both
`SHA256SUMS` and the binary. It takes the time limit as an argument
beside its size cap: the binary gets `--max-time 600` in place of 120
(about 1 Mbit/s for a 74 MB binary, where 120 s needed about 5);
`SHA256SUMS` keeps 120 s. The size caps don't change. A bootstrap test
(`internal/distribution/bootstrap_test.go`) pins the binary's 600 s, the
checksum file's 120 s and both caps (134,217,728 bytes in `install.sh`,
`MaxBinaryBytes` 128 MiB), and fails on the old value. The Go `release
install` doesn't change.

**Signet format fields** (`cmd/mandalore/version.go`,
`internal/distribution/build.go`; the requester's ruling). The manifest
and `mandalore version` keep `signet_read_versions` and
`signet_write_versions` at `[1, 2]`, and `version`'s output keeps exactly
`main`'s fields: 2.5.1's installer checks them field by field, so a
changed or added field breaks the install. The manifest keeps exactly five
assets (four binaries and `install.sh`) and protocol 1.

**Version.** `VERSION` goes to `3.0.0`. A sweep finds every other
hardcoded `2.5.1` that means "this version" (not a record of 2.5.1, not
the evaluation baseline, which stays v2.5.1 by design) with `git grep -P`.

**The Creed** (`internal/creed/creed.md`, `creed.go`). Fitting says, with
Claude Code's `mcp_tool` hooks at startup as the example, that where a
harness can't call tools at session start, the fitter doesn't wire a
session-start hook: the first prompt covers it. Verifying a fit in a fresh
session through `signet_status`'s `duties_last_seen` is already there and
stays. No duty, call or rule changes (the paragraph already says to wire
only the prompt duty), so it is a wording change: **`Revision` 0 → 1,
`Version` stays 9**. `dutiesByVersion` needs no entry.

**Release notes** (`docs/releases/3.0.0.md`), finished from the draft. The
draft's "For the 3.0.0 release PR" section is the work list and goes; its
content lands as:

- what 3.0 is, in a few lines, then the owner steps in the order to take
  them (before cutover, cutover, after cutover), as drafted;
- **later, a separate step:** the plugin's removal, once the server runs
  3.0: connect each install without it (an HTTP MCP server in Claude Code
  or the claude.ai connector, at the server's MCP URL, approved with the
  owner's passkey; remove any `deniedMcpServers` entry that hid the
  connector; uninstall the plugin), then refit each harness from the Creed
  (version 9) and check the fit in `signet_status`'s `duties_last_seen`
  after a fresh session, never by calling a tool by hand. On Claude Code no
  session-start hook is needed; the session-start block's limits stay as
  drafted;
- **removed and renamed commands:** every command and operation this plan
  removes (including export preview, retention review, the format upgrade
  and the 1.x conversion), each with what to use instead: a 2.x binary for
  2.x checkouts and 1.x data;
- **retrieval:** the rules gate shipped (no figures); meaning search is off
  unless the configuration has an `embedder` section;
- **pre-release signets:** the to-do removal in the drafted words, and the
  board index with the figure users get, 10.6 ms to 0.02 ms (the 0.19 ms
  intermediate goes);
- the size and bounds section, plus one line on the binary: about 26–28
  MB per platform in 2.5.1 to about 70–74 MB in 3.0.0, each under the 128
  MiB cap every 2.x installer enforces, with `install.sh`'s binary
  download now allowed 600 s (about 1 Mbit/s);
- **known limits:** the signet versions `[1, 2]` in the manifest and in
  `mandalore version` are the installer's compatibility claim, kept so
  2.x installers accept 3.0.0, not what 3.0 reads: 3.0 serves only
  `signet.db`, the checkout commands are gone, and `migrate from-2x`
  refuses format 1.

The draft's claim that the release PR's acceptance includes the
requester's private evaluation and `migrate from-2x` on a real-size copy
leaves the notes: it is a release-acceptance step, not something a user
reads, and this job publishes nothing. It stays where it is recorded,
design note 13's "after issue 5" line, for whoever nominates 3.0.0. The
evidence section is written at release from posted evidence, as for
every release (`docs/repository.md`), so the notes have none yet.

**README** (`README.md`), rewritten for 3.0: what it is; the vocabulary
without to-dos (and without the plugin's skills as a product term);
install (`install.sh` or the server image); connect (the MCP URL, OAuth
approved by passkey, fit from the Creed); migrate from 2.x; no plugin. Its
Documentation list is the docs index (the repository has no other: no
`docs/README.md`), and is rewritten with it: no 2.x synchronization or
binding guide as current, 2.x pages marked as 2.x.

**The 2.x README content** (2.5.1's install steps, the 2.x branch links)
moves to the 2.5.1 release record (`docs/releases/2.5.1.md`), as an
"Installing 2.5.1" section. That keeps it on `main` beside the other 2.x
records, so the `2.x` branch doesn't change and needs no PR. It is the one
exception to dated records staying as written (below): a section is
added, nothing in the record changes. No release tool reads that file.

**Durable docs** that describe the removed commands as current:
`docs/interface.md` (the synthetic-signet walk-through becomes `signet
create` plus `call`; the binding and foundling sections go or point to the
2.x branch), `docs/setup.md` (the menu journeys), `docs/synchronization.md`
and `docs/foundlings.md` (marked as 2.x pages, their CLI sections go),
`docs/server.md` ("A new signet", the foundlings line), `docs/runbook.md`,
`docs/architecture.md`, `docs/deploy/local.md`, `docs/development.md`,
`docs/signet-export-format.md`. Dated records (`docs/releases/` before
3.0.0, `docs/evidence/`, `docs/changes/`, `*-engineering-evidence.md`,
`docs/history/`) stay as written.

**The check for acceptance item 2** (`bin/check-current-docs`, run by
`bin/ci`). It fails when a current page presents a to-do, a plugin
install or a 2.x checkout command as current behaviour.

- **What it reads:** the README, `docs/releases/3.0.0.md`, and every
  repository page the README's Documentation list links, except a page
  marked 2.x. A 2.x page's first paragraph after its title is a banner
  (`> This page describes 2.x …`) and its README entry says "(2.x)"; a
  "(2.x)" entry whose page has no banner fails. Headings and markers
  inside fenced code don't count.
- **How it matches:** per paragraph (blank-line separated, code blocks
  included), with whitespace collapsed and case ignored, so a command
  wrapped across lines or a capitalised word is still caught. A failure
  prints the file, the paragraph's first line and the pattern.
- **Patterns:** to-dos (`to-?dos?`, `memory_todo`, `todo_`); the plugin
  (`/plugin install`, `plugin install`, `--marketplace`, `plugins/claude`,
  `this-is-the-way`, `the-armorer`); 2.x checkout use (`signet bind`,
  `signet create-db`, `signet create --repository`, `--binding`,
  `MANDALORE_BINDING`, `git-init`, `mandalore memory`, `memory
  checkpoint`, `mandalore foundling`, the `foundling` subcommands,
  `export preview`, `mandalore migration`, `signet_upgrade`,
  `retention_preview`, `install.sh 2.5.1`, `v2.5.1/install.sh`,
  `blob/2.x/`, `tree/2.x/`).
- **The exemption, bounded.** A region between `<!-- removed-behaviour
  -->` and `<!-- /removed-behaviour -->` is skipped only directly under an
  allowed heading: in the release notes "Removed and renamed commands",
  "Removing the Claude plugin" and "Pre-release signets"; in
  `docs/server.md` "Moving from 2.x" and "Foundlings"; in the 3.0 design
  note "Settled before this note", for its decision that 3.0 has no
  to-dos. At most one region per allowed heading. A marker anywhere
  else, a second region under one heading, or
  a nested or unclosed one fails. The check prints every skipped region's
  file and line span, so a reviewer reads exactly what was exempted.
- **Controls.** It takes `--root DIR`. `bin/ci` runs it on the tree, then
  on temporary copies, each with one planted fault, and fails if any copy
  passes: a plugin-install line in the README; a checkout command wrapped
  across two lines (`signet` / `bind`); a capitalised "To-dos" as a
  feature; a checkout command in the notes outside a region; a marker in
  the README; an unclosed marker in the notes; a region under a heading
  not allowed; a second region under an allowed heading; a pattern in a
  linked current page; a "(2.x)" entry whose page lacks the banner.

**The open lows.**

- `docs/design/3.0/01-data-model.md:344`: the comment "'todos': only a
  retired block (schema step 7)" moves from `created_write`'s line to the
  `type` line it describes (#366).
- `docs/changes/357-board-merge-follow-ups/plan.md:20`: the 115-character
  line is wrapped (#357).

**Repository lessons** (`docs/repository.md`): the 3.0.0-release-PR
lines that become history (the SQLite command names, `mandalore call`) are
updated. Any lesson the lead passes on goes here too.

### PR B

- `plugins/` and `.claude-plugin/marketplace.json` go.
- `bin/ci` loses the skills grep, the plugin evidence script's call and
  `claude plugin validate`; the evidence script itself stays as a dated
  record under `docs/evidence/`.
- Docs that link the plugin as current (`docs/architecture.md`,
  `deployment.md`, `development.md`, `product.md`, `roadmap.md`,
  `runbook.md`, `server.md`, `setup.md`, `deploy/cloudflare-tunnel.md`)
  point at connecting by MCP URL instead.
- `docs/repository.md`: the conventions about plugin changes tracking the
  marketplace (#229) and the #250 exception become history, since there is
  no plugin left to track.
- `bin/check-current-docs` keeps its "Removing the Claude plugin"
  exemption, since the notes keep that step. As built, the rule that
  `plugins/` and `.claude-plugin/` must not come back is a guard in
  `bin/ci` instead (tracked files or a symlink at either path fail), since
  it is about the tree, not the docs.
- As built, also: `TestPluginHookInputInjectsOncePerSession` read the
  plugin's `hooks.json`; it now holds that hook input inline, since an
  install that hasn't uninstalled the plugin still sends it. The release
  notes' removal step also logs the plugin's MCP server out (which
  revokes its tokens) and revokes its client on the server, and says
  which `deniedMcpServers` entry to keep. Two repository lessons that
  named the plugin (#201's, and the isolation one) say it is gone.
- Code review round 1: the notes say the merge stops the plugin on every
  install that still has it (at its next marketplace refresh; agents
  fail open), so step 1, connecting by URL, comes before the merge. A
  revoke after a logout that couldn't reach the server names the
  plugin's installation, never `--client`: every Claude Code
  installation shares one client ID. The guard matches tracked paths in
  any letter case. After the round's fresh-context review: steps 1 and 2
  both come before the merge, while the plugin still loads; step 1
  labels the new installation, and step 2 checks that the plugin's shows
  `expired` before revoking it alone; the guard ignores an inherited
  `GIT_LITERAL_PATHSPECS`.
- No `plugin.json` bump: there is no plugin left. The PR body carries the
  per-install steps (as in the 3.0.0 notes' later step).

## Order of work

1. This plan alone, as a draft PR; no code until plan review passes.
2. The open lows (two doc lines).
3. The command-line removal and the `call` path, with their tests, in one
   commit that leaves `go test ./...` passing; then the `deadcode` sweep.
4. `VERSION`, the Creed revision, the smoke test.
5. Docs: the release notes, README and index, the 2.5.1 record's install
   section, the durable docs, `docs/repository.md`.
6. `bin/check-current-docs` and its `bin/ci` wiring and controls.
7. Build every asset (Proof), `bin/ci`, a fresh-context attacker pass and
   a REVIEW.md pass; then mark PR A ready and request review.
8. After PR A merges: PR B from `main`, same checks, opened ready; held
   unmerged once approved.

## Risks

- **A live 2.x install loses its plugin early.** Installed plugins follow
  the marketplace on `main`, so PR A must not touch `plugins/` or
  `.claude-plugin/`. A `git diff --stat origin/main` in PR A's validation
  shows neither path; PR B carries both and waits for the owner.
- **The server loses a catalog entry it uses.** The server builds
  `bounty_list` and `bounty_prime`'s schemas from `memory_scopes` and
  `memory_prime` and calls read operations through `api.Call`. Those stay;
  the server's tests (`go test -race ./internal/server`) catch a removal.
- **`call` writes beside a running server.** SQLite's write lock serialises
  them and the store's version tells the server's cache; the test writes
  through `call` while a started server holds the signet and reads it back
  through the server.
- **`migrate from-2x`, `migrate verify` or the 1.x retirement lose code
  they need.** Only commands and catalog operations are removed outright;
  shared code goes only when `deadcode` finds it unreachable. Their tests
  run unchanged in `bin/ci` on the existing 2.x fixtures.
- **The docs check is too broad or too narrow.** Too broad fails `bin/ci`
  at once and is visible; too narrow is what the positive controls catch.
- **Version sweep misses a pinned `2.5.1`.** Release tooling tests run in
  `bin/ci`; the sweep's grep goes in the PR.

No schema step: neither `signet.db` nor `server.db` changes, so the
backup drill's hand rollback doesn't change either.

## Proof

- `bin/ci` passes in this clone, with `CLAUDE_CONFIG_DIR` unset, and `bin/sdlc
  check` conforms.
- On the built binary: `signet create`, a configuration naming it, then
  `call memory_remember` and `call memory_recall --config FILE`; `signet
  create-db`, `signet bind`, `memory recall`, `foundling list`,
  `migration preflight` and `export preview` each return
  `operation.unknown` with its message; `menu` offers only the release
  path.
- `bin/check-current-docs` passes on the tree, prints each exempted span,
  and every control fails as planned (shown in the PR).
- `deadcode -test ./...` before and after, each new finding removed or
  named as a keep; the `git grep -P` for removed names over kept Go.
- `migrate from-2x`'s and `migrate verify`'s tests unchanged: `git diff
  origin/main -- internal/migrate2x cmd/mandalore/migrate_test.go
  internal/testfixture/twox.go` is empty.
- The bootstrap test pins the download limits; `bin/ci` runs it.
- **Platforms, probed not assumed.** `bin/build-artifacts --output DIR` from
  PR A's head builds the four binaries (darwin and linux, amd64 and arm64),
  `install.sh`, `manifest.json` and `SHA256SUMS`, the same seven files as
  2.5.1; `bin/promote-local-candidate --verify-only` verifies them. The
  native darwin/arm64 binary runs `version` and the commands above; the
  linux binaries run `version` in containers of their architecture. Each
  binary's size is recorded against the 128 MiB cap. The darwin/amd64
  binary is cross-built only where no amd64 Mac or Rosetta is at hand,
  and the PR says so.
- **The server image, built as the repository publishes it, not
  pushed.** The candidate's linux binaries are staged as the image
  publish script (`bin/publish-server-image`) stages them, then built
  with that script's `docker buildx build --platform
  linux/amd64,linux/arm64 --build-context build=… -f
  packaging/server/Dockerfile`, its labels and `--metadata-file`, with
  `--output type=oci,dest=…` in place of its tag and push. The index
  digest comes from the metadata file and is evidence only: the
  published image's digest will differ, since nothing pins the build
  time. That image, loaded per platform, runs the fixed smoke test
  (health check, `/healthz`, the 3.0 read tools and no write tool,
  non-root, read-only `/config`); the old smoke test fails on it, as the
  control. Every binary, the image's among them, holds the PDFium module
  and every vendored Excalidraw font byte for byte (a content search for
  each file). The PR records every file's size and the image's size.
- **The 2.5.1 installer takes a 3.0.0 candidate** (the requester's ask,
  with the format fields kept at `[1, 2]`). A recorded run, its output in
  the PR. The published 2.5.1 assets are downloaded once and verified
  against 2.5.1's published `SHA256SUMS`. With a fresh temporary `HOME`
  and prefix, the 2.5.1 binary first installs 2.5.1 into the prefix
  (`release install --candidate` on a local directory of those assets),
  then runs `release install --candidate DIR --prefix PREFIX` on PR A's
  local candidate, over that 2.5.1 install, answering its preview. The
  installed binary's `version` then reports 3.0.0 and the candidate's
  source commit. The candidate's manifest has exactly five assets,
  protocol 1, and every binary under 128 MiB. Nothing touches the real
  installation or publishes anything. A refusal at any step is a finding
  reported to the lead, not worked around.
- **After merge**, the reviewer builds the candidate from the merge commit
  with `bin/build-artifacts --output DIR`, then `bin/promote-local-candidate
  --verify-only --directory DIR --identity PRODUCT_IDENTITY`, builds the
  image from it as above (OCI output, not pushed), and reports each
  platform's sha256 and the image's index digest, marked evidence only.
  No nomination.
- PR B: `bin/ci` passes without `plugins/`; a grep shows no current-docs
  link to the plugin.

## Rollback

PR A: revert its merge commit before release; nothing persistent changes
(no schema step, no state file field). After 3.0.0 is published, rolling
back is the release notes' rollback to 2.x. A user who still needs the
removed checkout commands uses a 2.x binary.

PR B: until it merges, nothing has happened. After it merges, reverting it
restores the marketplace entry, and installs that kept the plugin update
back to it.

## Addendum: the README's not-yet-released note (PR A2)

The requester asked for this after PR A merged; it has no separate plan
review.

- **README:** a short note at the top, between `<!-- unreleased-note -->`
  markers, says 3.0.0 isn't released yet and links 2.5.1's README (at
  `ccf89e8`, which points the docs at 2.5.1; the `v2.5.1` tag's README
  still names 2.5.0) and the 2.5.1 record's install steps. The rest of
  the README is unchanged.
- **Release notes:** they gain a "Release checklist" section (they had
  none) with one step: remove the note in the release commit.
- **The check:** `bin/check-current-docs` fails while the note is there
  and a release candidate is being accepted: the acceptance receipt
  (`bin/sdlc-evidence`) runs `bin/ci` with `RELEASE_ARTIFACT` set to the
  candidate's identity; it is set whenever a receipt names an artifact,
  and the documented validation receipt names none, so it is empty there
  (code review of PR A2, round 1). A release that kept the note stops at
  acceptance, before publication, with no change to the SDLC-managed
  release tooling. As a backstop it also fails once `v<VERSION>` is a
  tag in the repository; a clone without tags fetched misses that one.
- **Controls, both ways:** the note while a candidate is accepted fails;
  the note with the version tagged fails; the note in a validation run,
  untagged, passes; the note removed passes, both while a candidate is
  accepted and with the version tagged. They
  run on copies made Git repositories with one tagged commit, and plant
  a note when the README has none, so they keep working after the
  release removes it.
- **Git isolation** (fresh-context review): every git call the script
  makes drops inherited `GIT_*` variables and system and global
  configuration, and the controls' calls stop at their temporary
  copy (`GIT_CEILING_DIRECTORIES`). A control runs them with a `GIT_DIR`
  pointing at a decoy repository and fails if anything lands there.
- **Effect on open branches:** once `v3.0.0` is fetched, `bin/ci` fails
  on any branch that still has the note, such as one based on `main`
  before the release commit; merging `main` in after the release clears
  it.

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
  merges `main` in once PR A lands (never a rebase).

Nothing in this job tags, nominates, releases, publishes or deploys.

## Files that change

### PR A

**The command line** (`cmd/mandalore`).

- `signet create` and `signet bind` (the 2.x checkout and its binding) are
  removed, with their catalog operations `signet_create` and `signet_bind`
  (`internal/api/admin.go`).
- `signet create-db` becomes `signet create`. Its siblings `check`,
  `export` and `import` already have their final names; only the comment
  that called them temporary changes (`signetdb.go`). The old name
  `create-db` gets the usual unknown-subcommand answer.
- The `memory` and `foundling` command groups are removed: both only ever
  opened a binding. `memory_git_init` and `memory_checkpoint` leave the
  catalog (`internal/api/sync.go`), and so do the `foundling_*` and canon
  reference operations, which read 2.x foundling connections (3.0's
  foundlings are adoption, through `mandalore adopt`).
- `mandalore call OPERATION --signet FILE --actor NAME [--harness NAME]`
  opens a `signet.db` with `memory.OpenServiceDB`, as the server's device
  (`server_device_id`), with writes recorded as `via = 'cli'`; `--harness`
  defaults to `mandalore-cli`. `--binding`, `--binding-sha256`,
  `--signet-id` and `MANDALORE_BINDING` go. Operations that need no signet
  (`release_*` and the others the catalog marks so) still run without
  `--signet`. A signet whose migration isn't verified is refused, as the
  server refuses it. The store already notices another process's write
  (`internal/memory/cache.go`), so `call` may run beside the server; a
  write waits for the server's write lock like any other process.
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
  `deadcode` (`golang.org/x/tools/cmd/deadcode`, run with `go run`, not
  installed) reports as newly unreachable in the packages this PR touches.
  `internal/binding`, `internal/sync`'s clone checks and
  `internal/foundlings`' ID and folder helpers stay: `server migrate
  preflight` and `retire` (the 1.x retirement), `migrate from-2x`, the
  server and adoption still call them.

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

- `call` on a `signet.db`: a write and a read back, the write's `via` and
  author, the refusal of an unverified migration, of a missing file and of
  `--binding`; `call release_*` without `--signet`.
- Every catalog operation through `call` (the rule above).
- `signet create`: creates a signet the server serves (the compiled-binary
  test already does this under `create-db`); `signet create-db` and
  `signet bind` answer `input.invalid`, as do `memory`, `foundling`,
  `migration` and `export preview`.

**Packaging.** The image's smoke test (`packaging/server/smoke-test.sh`)
uses `signet create`, and its tools check is fixed: it still asserts
2.x's `memory_recall`, which 3.0 doesn't list (#296), so it fails on
`main` today. It asserts instead that a read-scoped `tools/list` has
`search`, `get` and `memory_context` and no write tool. `bin/ci` doesn't
run it: it needs a Docker daemon and an image build of several minutes,
and `bin/container bin/ci` runs inside a container that has neither. It
runs in this PR's proof and in the reviewer's candidate check.

**Signet format fields** (`cmd/mandalore/version.go`,
`internal/distribution/build.go`). The manifest and `mandalore version`
keep `signet_read_versions` and `signet_write_versions` at `[1, 2]`, the
2.x Git formats, unless the requester rules otherwise: the installer
cross-checks them, and changing them changes its compatibility contract.
The release notes' known limits say what the fields describe.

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
- the size and bounds section as it is;
- **known limits:** the manifest's and `mandalore version`'s signet
  format fields name the 2.x Git formats (`[1, 2]`), which 3.0 reads only
  through `migrate from-2x`; a 3.0 signet's format is its `signet.db`
  schema.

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
records, so the `2.x` branch doesn't change and needs no PR.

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
`bin/ci`). It reads the README (including its Documentation list) and
`docs/releases/3.0.0.md`, and fails on any line that presents a to-do, a
plugin install or a 2.x checkout command as current: patterns such as
`to-?dos?`, `memory_todo`, `/plugin install`, `--marketplace`,
`plugins/claude`, `signet bind`, `signet create-db`, `--binding`,
`git-init`, `memory checkpoint`, `mandalore foundling`, `blob/2.x/docs`.
The release notes must mention two of these as removed (the to-do
paragraph and the plugin's removal), so a region between
`<!-- removed-behaviour -->` and `<!-- /removed-behaviour -->` is skipped,
only in the release notes; a marker in the README, or an unclosed one,
fails. It takes `--root DIR` so it can check a copy. `bin/ci` runs it on
the tree, then as its positive controls on a temporary copy: a planted
plugin-install line in the README fails it, a planted checkout command in
the notes outside a marker fails it, and a marker planted in the README
fails it; any control that passes fails `bin/ci`.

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
- `bin/check-current-docs` gains `plugins/` as a path that must not exist.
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
- On the built binary: `signet create`, then `call memory_remember` and
  `call memory_recall --signet FILE`; `signet create-db`, `signet bind`,
  `memory recall`, `foundling list`, `migration preflight` and `export
  preview` each return `input.invalid`; `menu`
  offers only the release path.
- `bin/check-current-docs` passes on the tree and its three controls fail
  as planned (shown in the PR).
- **Platforms, probed not assumed.** `bin/build-artifacts --output DIR` from
  PR A's head builds the four binaries (darwin and linux, amd64 and arm64),
  `install.sh`, `manifest.json` and `SHA256SUMS`, the same seven files as
  2.5.1; `bin/promote-local-candidate --verify-only` verifies them. The
  native darwin/arm64 binary runs `version` and the commands above; the
  linux binaries run `version` in containers of their architecture. The
  server image builds from `packaging/server/Dockerfile` and its fixed
  smoke test passes (health check, `/healthz`, the 3.0 read tools and no
  write tool, non-root, read-only `/config`); the same test fails on
  `main`'s image, as the control. Every binary, the image's among them,
  holds the PDFium module and every vendored Excalidraw font byte for
  byte (a content search for each file). The darwin/amd64 binary is
  cross-built only where no amd64 Mac or Rosetta is at hand, and the PR
  says so. The PR records every file's size and the image's size.
- **The 2.5.1 installer takes a 3.0.0 candidate** (the requester's ask,
  with the format fields kept at `[1, 2]`). A recorded run, its output in
  the PR: the v2.5.1 binary, built from the `v2.5.1` tag with
  `bin/build-artifacts` and matched against 2.5.1's published
  `SHA256SUMS` (so it is 2.5.1's bytes, not a download), runs `release
  inspect --candidate DIR` and `release plan --candidate DIR --prefix
  PREFIX` on PR A's local candidate directory, then `release apply` with
  that plan. `HOME`, `PREFIX` and every path are fresh temporary
  directories; nothing reads the network, the real installation or
  anything published. The installed binary's `version` then reports 3.0.0
  and the candidate's source commit. A refusal at any step is a finding
  reported to the lead, not worked around.
- **After merge**, the reviewer builds the candidate from the merge commit
  with `bin/build-artifacts --output DIR`, then `bin/promote-local-candidate
  --verify-only --directory DIR --identity PRODUCT_IDENTITY`, and reports
  each platform's sha256 and the image digest. No nomination.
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

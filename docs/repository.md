# Repository-specific instructions

Shared delivery rules are in `docs/operations/sdlc.md`. They supersede older
mandatory planning/owner gates and prospective self-review exceptions. Local verification and `docs/delivery.md` supersede Actions-only and mandatory staging instructions. Historical
records remain evidence. Product behavior, privacy boundaries and actual
validation/release requirements remain in force.

## Product boundary

Mandalore is a memory-only product. Follow docs/product.md and docs/migration.md.
Use synthetic examples; preserve privacy, licenses and upstream attribution.
Never import personal memory, credentials, workstation paths, machine inventory
or raw transcripts into this public repository. Assigned product delivery may
include release; unrelated live signet migration or installation is not implied.
Historical ADR0001–0003 exceptions do not authorize new self-reviewed deliveries.

## Commands

Run:

```sh
bin/container bin/ci
```

If container support is not ready yet, or there's no terminal (the container
needs a TTY), run:

```sh
bin/ci
```

Document any required deviation in `docs/development.md`.

- `bin/ci` (either form). Healthy: exits 0 and ends with `Engine/interface
  checks and target builds passed; cross-builds are not native acceptance.`
- `bin/check-old-reader` (2.1.2 and 2.2.1 run against signets this tree
  writes) runs on the `2.x` branch, where 2.x storage changes now happen; run
  it there for any change to the 2.x signet layout, intents or sync paths. On
  `main` it retired with the Git-backed server (#283 PR 5): 3.0 serves
  `signet.db`, and `mandalore migrate verify` carries the 2.x-reader
  comparison, reading every migrated object with the 2.x reader.
- `bin/sdlc check`. Healthy: exits 0 and prints
  `{"version": "<version>", "conforms": true}`.
- `go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...` needs no install and
  runs in every 2.x review. Run it inside `site/` too, which is a module of its own. Main has no reachable standard-library
  advisories, so any reachable finding on a PR is new and blocks.
  `x/crypto` is a direct dependency on main (SSH, for SFTP backup): take
  tagged releases, not pseudo-versions.
- `bin/eval-baseline` regenerates the v2.5.1 evaluation baseline after any
  change to `internal/server/testdata/context-eval.json`; `bin/ci` refuses
  a set file whose hash differs from the baseline's. Healthy: prints
  `wrote internal/evaluation/testdata/baseline-2.5.1.json from v2.5.1 (…)`
  and leaves no extra worktree. `mandalore eval` results go outside any Git
  repository (`docs/development.md`).
- Run receipt test commands with `GOFLAGS=-count=1` so Go doesn't serve
  results from its cache.
- `bin/droid-proposals-fixture` regenerates the 3.3.2 proposals fixture
  (`internal/droid/testdata/v3.3.2-proposals`) from v3.3.2's own code in
  a temporary worktree. `--many N DIR` instead writes a signet with N
  open proposals outside the repository, for
  `MANDALORE_DROID_TIMING=1 MANDALORE_PROPOSALS_SIGNET=DIR go test
  ./internal/droid -run TestOneTimeStepCost`.
- `bin/puck-migration-fixture` regenerates the 3.4.0 pucks fixture
  (`internal/memory/testdata/v3.4.0-pucks`: a schema 10 signet and its
  export, with pucks in every shape 3.4 allowed) from v3.4.0's own code in
  a temporary worktree, for the one-canvas migration's tests (#419). Its
  generator test lives in that testdata folder, which Go doesn't build.
- `bin/canvas-removal-fixture` regenerates the 3.8.0 canvas fixture
  (`internal/signetdb/testdata/v3.8.0-pucks`: a schema 12 signet and its
  export) from v3.8.0's own code in a temporary worktree, for 4.0's
  canvas removal (#441). It opens the 3.4.0 fixture with v3.8.0, adds
  3.8-era boards, references, citations and findability jobs, and keeps
  its two generator tests in that testdata folder.
- `bin/context-golden-4.0.2` regenerates the byte-identity goldens
  (`internal/server/testdata/context-from-4.0.2-*.golden`) from v4.0.2's own
  code in a temporary worktree, in-process and through a started server
  (#478). Run it only when the public sets change; healthy, it prints
  `wrote internal/server/testdata/context-from-4.0.2-{none,ranked,server-none,server-qwen}.golden from v4.0.2 (…)`.
- `bin/context-golden-4.1.0` regenerates `memory_context`'s answers to prompts
  with dotted names (`internal/server/testdata/context-dotted-from-4.1.0.golden`)
  from v4.1.0's own code in a temporary worktree, with the meaning gate off, on
  and fallen back (#473). Run it only when `context_dotted_golden_test.go`'s
  records or prompts change; healthy, it prints `wrote … from v4.1.0 (69 answers)`.
- `bin/context-golden-gate` regenerates the meaning gate's golden
  (`internal/server/testdata/context-gate-from-5973e129.golden`) from
  5973e129's code in a temporary worktree: the gate's answers, with a fixed
  stand-in for the model's scores, on every public prompt #264's pass
  doesn't reach (#478 code round 2). Run it only when the public set
  changes; healthy, it prints `wrote … from 5973e129 (2398 answers)`.
- `bin/context-golden-476` regenerates the speed change's golden
  (`internal/server/testdata/context-speed-from-ba2254d9.golden`) from
  ba2254d9's code in a temporary worktree: the ranking's answers on a
  generated synthetic signet, every way it serves (#476). Run it only when
  the generator in `context_speed_golden_test.go` changes; ba2254d9's
  ranking is slow on long prompts, so it takes many minutes. Healthy, it
  prints `wrote … from ba2254d9 (…)`.
- `TestPromptLatencyAtTheLimit` (`internal/server`) times 2,048-byte prompts
  on a synthetic 1,000-record signet, through a started server and
  in-process (`MANDALORE_CONTEXT_TIMING=1`); run it alone on an idle
  machine, never in `bin/ci`. It uses only code ba2254d9 has, so copying it
  and `context_speed_golden_test.go` into an older worktree times that tree
  the same way.
- `bin/rollback-check-4.0.2` serves a synthetic signet with the meaning gate
  on, then opens copies of it with v4.0.2's code (no embedder, Qwen3, and
  embeddinggemma's file left in). Its fixture holds queue rows tagged with
  embeddinggemma's version and untagged ones, and each case asserts what
  happens to both (#487). Healthy, it ends with
  `rollback-check-4.0.2: v4.0.2 reads the gate's signet in all three cases`
  and leaves no worktree.
- `TestMeaningGateLatency` (`internal/server`) is the meaning gate's opt-in
  latency check with the real model (`MANDALORE_GATE_TIMING=1` and
  `MANDALORE_EMBEDDER_BINARY`, `_MODEL`, `_SHA256`); run it alone on an idle
  machine, never in `bin/ci`.
- `bin/product-page` builds, publishes and checks the product page (`site/`), the
  last step of a release ([closeout](product-page-closeout.md)). `bin/ci` runs its
  tests in a step of their own; `./...` at the root doesn't reach them.
- Use `git grep -P` for word-boundary sweeps: `git grep -E` has no `\b` and
  silently misses matches.
- List ignored or untracked files with the pathspec `':!.mandalore'`, which
  leaves out the product-owned `.mandalore/`.
- The local release path: `bin/sdlc-release nominate`, the acceptance
  receipt, `bin/promote-local-candidate` (which runs the gate),
  `bin/release-publication verify`, then `bin/sdlc-release record` and
  finalize. `bin/finalize-release artifact` and `--preflight` are
  Actions-only and exit 64 locally by design.
- `2.x` (cut from v2.5.1) is a declared maintenance branch
  (`maintenance_branches` in `main`'s `.sdlc/config.json`). Release a 2.x fix
  with `main`'s tools, `nominate --branch 2.x` and `--root` at a clean `2.x`
  checkout (`docs/operations/local-verification.md`); the Actions release
  path refuses it. Not built yet: the publisher must tag the candidate commit
  itself in `v2.*` and never mark it latest (finalize refuses while latest is
  off `main`), and the 2.x install path is undecided (mandalore#229). `2.x`
  has no branch protection yet. Main releases no further `2.*` version.
  The next 2.x preparation PR adds `product-page-live` to `release_criteria` in
  `2.x`'s own `.sdlc/config.json`, as the release tool reads the candidate's (#527).
- The publisher needs `RELEASE_POLICY_READ_TOKEN` (`docs/deployment.md`).
  Without it, it refuses before any write: check that no draft or tag
  exists, then rerun with the token.
- Give the release secrets wrapper a longer `--timeout` for
  `bin/promote-local-candidate`: on 3.2.0 the wrapper reached its default
  limit mid-upload. The publisher finished on its own; inspect the
  release's live state before any other step, and don't retry blindly.
- `bin/promote-local-candidate`'s publisher has its own 10-minute limit per
  run (`internal/distribution/publish.go`), and each run first downloads
  again every file already on the draft to verify it, so under heavy load or
  on a slow link it can stop mid-upload: 4.1.0 took three runs at a load
  average above 290 (#484). A run stopped mid-upload leaves a draft and no
  tag; one stopped in its final checks may already have published, so read
  the release's live state first. Check that no `v<version>` tag exists and
  that only that draft claims it, then rerun with the same identity: the
  publisher refuses a second release claiming the tag, a draft of another
  identity and a tag on another commit, verifies the uploaded files and adds
  only the missing ones, replacing nothing. It refuses an asset left
  incomplete by an interrupted upload rather than resume past it.
- A release script run through the release secrets wrapper writes the
  publisher's receipt to a file, because the release secrets wrapper
  swallows the wrapped command's stdout. On 2.1.2 the receipt was lost that
  way and had to be regenerated with `bin/release-publication verify`.
- Set `GH_CONFIG_DIR` inside the release secrets wrapper, not only in the
  calling shell: the wrapped environment doesn't carry it, and the publisher
  then refuses before any write with "explicit maintainer credential
  required" (2.3.0's first attempt). Check that no tag or draft exists, fix
  the wrapper, then rerun.
- Pass the maintainer's process-scoped `GH_TOKEN` inside that wrapper too,
  not only `GH_CONFIG_DIR`. Without it `bin/promote-local-candidate` refuses
  the same way, before any write (2.5.0's first attempt).
- Give the release secrets wrapper an absolute command path (for example
  `/bin/bash`). It refuses a relative one before anything runs (2.5.1's first
  attempt). No tag or draft existed then; check, fix the path, then rerun.
- The release gate re-hashes the acceptance receipt's log comments. Redact
  local paths in receipt logs only after `bin/sdlc-release record` and
  finalize, and post a notice with each original body's sha256 (#232).

## Conventions

- Public receipts and evidence say "the owner", never a personal name, and
  cite only evidence posted on GitHub. Results relayed by an operator stay
  out of the repository.
- The reviewer publishes the `bin/sdlc-evidence` validation receipt on the PR
  for the exact head before merge. `sdlc-evidence publish` refuses a merged
  PR, and a merge without a receipt fails `bin/sdlc audit` for good (#167).
  Post-merge verification receipts are posted by hand.
- Evidence gathered after approval goes on the PR as a comment, not a commit,
  so the approved head doesn't move.
- Any merge to main after approval, even docs-only, means a rebase, a
  re-review and a fresh receipt. Fold pending low fixes into the same push.
  Before merging, check `git merge-base --is-ancestor origin/main <head>`:
  GitHub's clean or mergeable state doesn't mean the branch is on current
  main.
- Merged branches are not deleted automatically; delete the branch after
  merge.
- A `VERSION` bump means an artifact release (`docs/development.md`,
  `docs/operations/sdlc.md`).
- The Claude plugin and its marketplace entry were removed (#229) once the
  live server ran 3.0; harnesses connect by MCP URL and fit from the Creed.
  The rules for plugin changes (a `plugin.json` bump per change, merging
  only after the owner confirmed the live server, the #250 wording
  exception) ended with it. `bin/ci` fails if `plugins/` or
  `.claude-plugin/` comes back.
- `bin/sdlc-release` nominates only commits that contain the PR's merge
  commit, so a pre-merge candidate's binary always differs at release in its
  embedded `source_commit`. Builds are reproducible (`-trimpath`,
  `-buildvcs=false`, `-buildid=`): name a candidate by tree hash and expect
  the binary to differ only in `source_commit`.
- A retained `sdlc-release` nomination can't be overwritten. After a
  mid-release fix PR, the new nomination names only the final PR, and the
  acceptance evidence links the earlier PR's reviews.
- Write a release record's evidence section only from posted evidence, and
  check every claim it copies was actually exercised. Check the release
  notes' claims against the tests the same way when the release PR moves
  `unreleased.md` in: 4.0.2's said a WAL deleted or replaced at start kept
  the saves, and only a deletion was tested (#470). A narrowed claim that a
  current page repeats is corrected there too, or accepted by the reviewer
  with the issue that will correct it and named in the release record
  (`docs/server.md`'s startup refusal waited for #465).
  Plan the post-publication record (doc pointers) as its own contributor PR.
- Any new public OAuth or HTTP path joins the live Cloudflare WAF path
  allowlist at rollout. Put that step in the release notes for the owner.
  3.0.0 adds `GET /creed` (#296 PR 6a).
- Behind cloudflared every peer is `127.0.0.1`, so per-`RemoteAddr` limits
  are shared by everyone. A Cloudflare rate limit on Free or Pro can't
  prevent a lockout; use an `ip.src` allowlist.
- A bare-binary server upgrades by atomic swap plus `launchctl kickstart -k`.
  `release install` and `install.sh` refuse that prefix safely.
- Image publishing can't use GitHub-hosted Actions: `bin/ci` and the SDLC
  standard require trusted self-hosted runners, and `SDLC_ACTIONS_ENABLED`
  is unset (#188).
- Any field added to the state file needs a rollback note: older versions
  drop unknown fields on their first write.
- `docs/operations/local-verification.md` is SDLC-managed and hash-pinned.
  Point repository-specific procedure at `docs/repository.md` instead.
- In 2.x, unknown subcommands under `server`, `release`, `export` and
  `migration` return `input.invalid`, not `operation.unknown`.
- Relevance-threshold work gets a 4-round budget, not 3.
- `bin/check-current-docs` reads the README, the 3.0.0 release notes and
  every page the README's Documentation list links, and fails on to-do,
  plugin-install or 2.x checkout wording (#376). A page that describes 2.x
  gets a `> This page describes 2.x …` banner after its title and a
  "(2.x)" README entry; text about removed behaviour on a current page
  goes in a `removed-behaviour` region, only under the headings the script
  allows. Add a heading there rather than loosening a pattern.

## Known mistakes

- `internal/server` came near Go's 10-minute package timeout under
  `bin/ci`'s `go test -race` (500–590 s on #296 PR 1, 539 s on a review
  run with load beside it). Don't raise the timeout. A deterministic,
  single-goroutine test (no server, no goroutines: the latency
  measurements, the public evaluation, the calibration sets) starts with
  `plainBuildOnly(t)`, skips under the race detector, and joins the
  pattern of `bin/ci`'s plain-build step; `TestPlainBuildStepRunsEvery-
  SkippedTest` fails if the pattern misses one. Since #296 PR 3 the race
  run took about 160 s on a quiet machine (381 s before); by 3.2.0 it is
  back at 514–523 s of the 600 s (#393's receipts). #407 split the
  package's race step in two. Run `bin/ci` after every test added to a
  package under that 600 s limit and read each race step's time in its
  log, not only the exit status (#415: 265–267 s a half). On #429's final
  review run, with other work on the machine, the halves took 386.8 s and
  310.6 s and `internal/memory` 525.5 s (426.9 s at 3.7.0's acceptance). It
  reached 583 s on a busy machine on #433, which split that step in two as
  well: 253.6 s and 239.9 s, at load averages between 5 and 20 with other test
  suites running, against 495.0 s whole. On #437's receipt, at a load average
  under 4, they took 176.0 s and 239.7 s, and `internal/server`'s halves 323.3 s
  and 308.8 s; at 3.8.0's acceptance, 168.6 s and 231.1 s, and 346.5 s and
  311.0 s. On 4.0.0's last reviewed head (#443's receipt) they took 115.9 s
  and 230.1 s, and 315.9 s and 313.2 s. On 4.0.1's reviewed head (#455's
  receipt), with other work on the machine, they took 116.0 s and 231.7 s,
  and 447.9 s and 441.4 s; at 4.0.1's acceptance receipt,
  run with no other test run on the machine (#453's addendum), 114.7 s and
  228.5 s, and 399.1 s and 374.8 s. On #451, with its new tests, `internal/server`'s halves took
  443.6 s and 399.0 s on the implementer's run and 564.8 s and 388.8 s on the
  review receipt; a timing run at load averages of 22 to 58 took 583.5 s and
  596.8 s, so #451 split the step in three (`^Test[A-K]`, `^Test[L-P]`, the
  rest), about 323 s, 468 s and 387 s in that run. Choose split letters
  from per-test times (`go test -race -json` on each step), not from one
  step's total: the two halves' shares swapped between runs. On 4.0.2's
  reviewed head (#470's receipt), at load averages of 12 to 14 with other
  suites running, the three parts took 289.9 s, 325.9 s and 321.4 s, and
  `internal/memory`'s halves 119.7 s and 239.2 s; at 4.0.2's acceptance
  receipt, 433.4 s, 324.9 s and 323.8 s, and 166.7 s and 287.6 s. On
  4.1.0's reviewed head (#485's receipt) they took 403.2 s, 355.1 s and
  335.1 s, and `internal/memory`'s halves 119.7 s and 231.9 s; at 4.1.0's
  acceptance receipt, 400.5 s, 356.0 s and 334.4 s, and 118.0 s and
  230.8 s. #483's two review runs, on a loaded machine (load averages of 82
  and 42 just after them), hit the 600 s limit in `^Test[A-K]`, which had
  gained no test, and `internal/memory`'s second half took 390.7 s and
  574.7 s. A step can take about 1.8 times its usual time there, so leave
  each that much room under the limit. #483 split `internal/server`'s step
  in six (`^Test[A-C]`, `^Test[D-K]`, `^Test[LM]`, `^Test[N-P]`, `^TestS`,
  the rest) and `internal/memory`'s in three (`^Test[A-C]`, `^Test[D-P]`,
  the rest). Measure before choosing letters: tests added since the last
  per-test times made an estimate of 269 s come out at 440 s.
  #492 took `internal/droid` (`^Test[A-K]`, the rest) and `internal/backup`
  (`^Test[A-CR]`, the rest) out of the shared step, where #483's receipt had
  them at 530.3 s and 492.3 s. On #492's timing run the parts took 91.4 s and
  144.3 s at load averages of 26 to 36, and 209.7 s and 98.3 s while the load
  passed 240. The shared step's slowest package is now `internal/adoption`:
  281.8 s and 308.1 s on #492's runs, 379.9 s on #483's receipt.
  #501's start tests took `^TestS` to 396.8 s; named `TestRefusal…` and
  `TestRecovers…` they run in the last step instead, and the two took 212.0 s
  and 310.3 s at load averages of 2 to 11. With #505's start tests in the last step
  it took 361.3 s, over the 333 s that leaves 1.8 times the room, and `^TestS`
  217.8 s, so those are named `TestStart…`.
  #502's tests, 93 s of them, took `^Test[LM]` to 316 s at load averages of 3 to 13,
  beside `^Test[N-P]`'s 135 s, so it moved the letters: `^TestL` (203 s) and
  `^Test[M-P]` (248 s), added up from that run's per-test times.
  #511's tests, about 147 s of them, took `^Test[D-K]` to 368.4 s as `TestEnrol…`, so
  it split `^TestR` (222.7 s) from the last step, which that left at 111.2 s, and named
  them `TestUnenrolled…` to run there: 254.4 s, with `^Test[D-K]` at 222.6 s, at load
  averages of 2 to 4.
  #506 split `internal/server`'s step in eight. Its `TestWAL…` tests still took the last
  one to 512.3 s at a load average near 3: a race-built process sleeps 1 s as it exits,
  and `locktest` starts one for each copy of a live database. With that sleep off in the
  child (`GORACE=atexit_sleep_ms=0`) the step took 273.4 s, with the same tests. Look for
  such waits before splitting: a CPU profile with far fewer samples than seconds shows one.
  #508's tests took `cmd/mandalore` to 562.4 s in the shared step, at load averages up to
  10, with the exit sleep already off in its children: the time is in starting real
  servers. It has two steps now, `^Test[ST]` (228.5 s) and the rest (248.4 s), at load
  averages of 3 to 4. In that first run `internal/server`'s slowest steps, `^TestL` and
  `^Test[M-P]`, took 338.9 s and 337.0 s, with planted breaks running beside them.
  With #520's fix they took 229.8 s and 246.6 s at load averages of 2 to 4, against
  228.0 s and 250.7 s before it: the suite copies it stopped weren't what made them long.
  A package leaves the shared step only with steps of its own, a guard test
  calling `racesteps.Check`, and an entry in `internal/racesteps`, whose own
  test checks every split package from the shared step.
- A Unix socket path holds at most 103 bytes on macOS, and `t.TempDir()`
  there is already about 95, so tests that start the embedder use
  `embedtest.ShortDir` (under `/tmp`), not `t.TempDir()`. A test binary
  killed mid-run (a timeout, a stopped `bin/ci`) skips its cleanups and
  leaves fake `llama-server` children and `/tmp/me*` directories: check
  with `ps` and stop each by its PID (#296 PR 3).
- A server a test starts runs its own binary as `extract` for text, with only
  `GOMAXPROCS` in the environment: no mark a test sets arrives, and no `TMPDIR`, so what
  that child leaves is in `/tmp`, wherever `TMPDIR` points. A package whose tests start
  servers answers `extract` in its `TestMain`, or the child runs the suite again:
  `cmd/mandalore` left 126 folders a run that way (#520). A test that starts its own
  binary checks that it isn't inside such a copy, or a break in `TestMain` starts copies
  without end.
- On macOS a killed server's extractor child lives on (Linux kills it): under `-race` for
  up to 25 s, and one wrote PDFium's cache into a test folder already removed. A
  `cmd/mandalore` test kills a server with `killServer`, which stops the child too (#520).
- Latency asserts in `bin/ci` assert only the bound the spec sets (the warm
  path); everything else gets a loose tripwire. Post-write p95 runs near
  300 ms under load. `memory_compile`'s 200 ms p95 is the exception: load
  alone took it to 1.5 s, so `bin/ci` prints it and never fails on it, and
  `compileWatch` (`internal/memory/compile_work_test.go`) fails on the work a
  compile does (#495). It records the SQL that reaches the driver. Counts
  alone aren't enough. With `record_state`'s key lost on one join, a compile took seconds;
  the first big-bounty one looked at 155,228 pages against about 87,000, but
  the large-signet test stayed within its page limit, and there only the query
  plan showed it.
- Timing tests use fetch hooks, not wall-clock sleeps; sleeps caused a
  load-sensitive flake on #162.
- A started server's first upkeep runs (the start-time database check
  among them) can finish after a test plants a health row and overwrite
  it. A test about how rows are read plants them on a server that isn't
  started (#341).
- An upkeep run writes its health row, then its next time over whatever the schedule says
  by then, so a check a test makes due during a run isn't run for it, and a test that saw the
  health row can still read the old next time. To ask for a run, use `runAgain`
  (`internal/server`), which waits for the run to end; to read the next time, poll until
  the run has written it (#513, #522). Nothing in the product asks for a run while one
  server's upkeep is going; a feature that did would need the scheduler changed first.
- A guard on what an agent "read" asks what stood at its `base_seq`, not
  what is unchanged since: the blind-write refusal counted only unchanged
  kept elements, so an agent whose kept elements the owner had all edited
  meanwhile was refused (#341). Removing the convergence test's sleeps
  exposed it.
- Tests kill the servers they start by exact PID before reporting. Detached
  `mandalore serve` processes from #161 outlived their run.
- Point `HOME` and `CLAUDE_CONFIG_DIR` at a fresh temporary directory, with
  no keychain link and an environment token, before any command that
  inspects or changes Claude Code configuration, including any `claude mcp`
  command. A temporary `HOME` alone isn't enough: Claude Code still uses the
  real login when `CLAUDE_CONFIG_DIR` is unset. Native OAuth runs keep
  `mcpOAuth` state in the login keychain; run `claude mcp logout NAME` for
  the server under test (it was `plugin:mandalore:mandalore` while the
  plugin existed) before and after, only inside that isolation.
- Claude Code (2.1.310) revokes on `claude mcp logout`: refresh token first,
  then access token, with `client_id` in the form.
- Claude Code `mcp_tool` hooks inject only JSON
  `hookSpecificOutput.additionalContext`, not plain text. `mcp_tool` on
  `SessionStart` errors at every launch, whatever the matcher.
- While the 2.x plugin existed (removed in #229), Claude Code (2.1.310)
  dropped its `plugin:` MCP server when a claude.ai connector had the same
  normalized URL, and `mcp_tool`'s `server` is an exact name with no
  `user_config` substitution, so hooks can't follow a renamed or synced
  server; `deniedMcpServers` for the connector fixed it (#201). An install
  that adds the server itself as an HTTP MCP server and also has the
  connector still denies the synced connector, so writes stay on its own
  installation.
- The claude.ai connector syncs into `claude mcp list`, so guards ignore
  `claude.ai …` lines and match keychain `mcpOAuth` entries by `serverUrl`.
  Headless Macs need `claude mcp login --no-browser` under a pty.
- `GITHUB_TOKEN` isn't in a step's environment by default. Set
  `env: GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}` and grant only
  `permissions: packages: write`.
- A per-installation identity change must reach the MCP handler cache key.
  A cached handler holds its client and would give a second installation the
  first one's authorship.
- A write that two clones can make before they sync must leave both
  documents valid after the merge: allow several roots or heads and show them
  as a conflict, never require a single root across clones, or the second
  clone can never sync (#246 code review round 1). When two kinds of conflict
  can stand on one record, check that each can be settled while the other
  stands; on #250 a content conflict and a move conflict each sent the user
  to the other's tool (plan review round 1).
- A new portable path is refused by every caller of the sync path check, not
  just sync. For an old-reader table, sweep every caller of `allowedPath` and
  `validateWorktree` at the released commits: on #250 that found the
  post-write backup, the menu's status, the format upgrade, and `server
  migrate init` and `verify`. Then run each row on the old binary; `server
  status` doesn't validate the worktree and works.
- After a format break, check every hardcoded asset count or shape in the
  release wrappers against the new manifest, and sweep the whole repository:
  `bin/` shell and jq, `.github/workflows`, `internal/releaseworkflow` and
  every `cmd/*promote*`. Their tests fake the old count; on #193 the issue
  named 1 wrapper and there were 4.
- The publisher's release-history size caps grow with every release: on
  2.0.2 the `/releases?per_page=100` lookup outgrew a 128 KiB cap (#214).
  Check list-size limits before nominating.
- One `release-publication verify` uses about 16 anonymous GitHub API
  requests, and the anonymous quota is 60 an hour per IP, so a day of release
  checks runs out. Run `install.sh` and `--version` probes from a verified
  local release copy, after the reset, or with an authenticated read.
  The public install over the previous version runs `install.sh` against
  GitHub too: on 3.6.0 it hit the quota after the publication checks and
  stopped at preflight with nothing changed (#425), and on 3.8.0 it hit it
  again, with the old version left in place (#433). Run it last, or after
  the reset.
- A browser run on a reviewed head counts for the candidate only when the
  merge commit's tree equals that head's tree (`git rev-parse
  <merge>^{tree}` against `<head>^{tree}`); the acceptance evidence
  states the match and that the run wasn't repeated on the candidate's
  binary (#425).
- When a repository-wide grep should find no old version, dated evidence
  records (`docs/evidence/**`, `*-engineering-evidence.md`) are the expected
  exception. Exclude them by explicit path and put the grep in the PR.
- Claude Code (2.1.322) talks sessionless MCP `2026-07-28` to this server
  (`server/discover`, no `initialize`), so the server never sees an
  `Mcp-Session-Id` from it (#249). The Go SDK v1.7.0 client also always
  starts with `server/discover`. A test that needs the `initialize` path
  answers `server/discover` with JSON-RPC -32601 from a `RoundTripper`, or
  sends a raw `initialize` with `Mcp-Protocol-Version: 2025-11-25`.
- Authorship counts against `memory_prime`'s byte budget. A longer harness
  or a session ID can push the oldest item out of a topic that already fills
  it (#249), so measure prime's output bytes when authorship changes.
- A server test that outlives its server's background work fails in
  `TempDir` cleanup under load (#259, a Git push then; the backup loop on
  3.0). Start servers through `startServer`, `startServerUntil` or
  `startUntilCleanup`, which stop and wait for the loops, close the
  databases, and then remove the directories with a bounded retry.
- `signet.db`'s key guards (`<table>_no_replace`) refuse any insert whose
  key exists, so `INSERT OR IGNORE` and `ON CONFLICT DO NOTHING` on a
  history table, `blobs`, `chaincode_text` or `requests` fail instead of
  skipping. Skip an existing row with `INSERT … SELECT … WHERE NOT EXISTS`.
  A schema step that adds a history table must call
  `signetdb.AddKeyGuard` for it; `TestEveryGuardedTableRefusesReplace`
  reads the protected tables from the schema and fails until it does
  (#283 PR 1 review).

- A SQLite save validates only its own record's history (#301), and
  withdraw, restore, move and foundling promotion only the records they
  touch (#320); the whole graph is validated by `CheckDB` (the daily and
  start-time `database check`), import and `migrate verify`. A new rule that
  spans records goes there, or into the write's per-record check
  (`record_write.go`) if a single write can break it. A query a write runs
  must read by an indexed column: the `…WorkDoesNotGrowWithSignet` guards
  count the rows a write loads, but only the `…CostDoesNotGrowWithSignet`
  ratio guards, or an `EXPLAIN QUERY PLAN` test, catch an unindexed scan
  inside SQLite. A ratio misses a scan that is small beside the write (a
  lost promotion index costs about 2 ms at 5,000 records), so an index a
  write depends on gets a query-plan test. An expression index is used only
  when the query repeats its expression and any partial-index condition
  exactly. SQLite's JSON functions read key case and duplicate keys
  differently from Go, so a query on stored JSON needs that JSON in the one
  form the store writes, checked on read (#320).
- A work-count guard proves nothing for a row kind its seed lacks: the
  count is zero at both sizes. `seedRecords` holds every row kind the
  guarded writes read, and the guard requires each counter to count
  something (#320).
- A schema upgrade's snapshot is named for the schema it goes to
  (`signet.db.pre-v<latest>-…`), not the step that adds a given index.

- Never write a response while holding a signet's lock: a client that
  stops reading then holds every write to the signet. Build the response
  under the lock, release it, then write under a write deadline (#346).
  Moving a write out of a lock also removes the lock's serialising: bound
  what the writes hold at once (#346's edit places), and check every
  client that read the old order.
- A rasterizer's cost is the area it scans per draw call, not the shape's
  ink: draw each shape in its own box, and give every render a work
  budget (#327 attacker review: full-size shapes within the store's caps
  took minutes).
- Adoption's Git tests (`internal/adoption`, and the server's adoption
  tests) run the first `git` on `PATH`, which must be 2.44 or later; an
  older Git fails those tests as `source.unavailable` rather than
  skipping them. Debian bookworm's Git is 2.39: the development
  container and the server image use trixie (Git 2.47) for that (#349
  PR 4). The adapters keep a passing Git version check for the process
  (`gitVersionChecked`); a test that replaces `gitVersionText` calls
  `resetGitVersionCheck()` before it and in its cleanup.
- Git on macOS precomposes decomposed (NFD) names it takes from
  arguments or the filesystem, and quotes non-ASCII paths in plain
  output: a test that builds a tree with NFD names passes `-c
  core.precomposeUnicode=false`, and a check that reads names without
  `-z` passes `-c core.quotePath=false`. Production reads use `ls-tree
  -z` (#349 PR 4).
- `TestSaveCostDoesNotGrowWithSignet` (`internal/memory`) failed once at
  load average 6.8 (a 2.03 ratio against its 2.0 bound) and passed on
  rerun (#349). Check the load average before treating a ratio guard's
  failure as a finding, rerun it on a quieter machine, and note the load
  in the receipt; don't loosen the bound.
- A background loop that `Start` launches races any test that changes
  its inputs after start. Set test hooks (adapters, clocks, slice sizes)
  on the server `newServer` returns, before `startUntilCleanup`, and
  wrap rather than replace when the test must switch behaviour later
  (an `atomic.Bool`). Recovery that ends interrupted work runs in
  `Start` itself, before anything serves: run inside a goroutine, it
  ended a push or sync that arrived first as interrupted (#349 PR 5).
- The Go MCP SDK's client closes its session after calling an unknown
  tool, so a test that calls removed tools gives each its own
  connection, after the rest of the test (#349 PR 5).
- SQLite refuses `bm25()` inside an aggregate, even through a plain
  subquery the planner flattens; score in a `WITH … AS MATERIALIZED`
  step, then group (#349 PR 5's per-item adopted ranking). Filters that
  decide which rows count (a source, `in_context`) belong inside that
  query, before the limit, or a filter after it drops real hits.
- OpenSSH reads `~/.ssh/config`, `~/.ssh/known_hosts` and the default
  identities from the password database's home, not `$HOME`, so a test
  can't plant them in a temporary home. Adoption's SSH rows that need them
  run only in the development container (`MANDALORE_DISPOSABLE_HOME=1`,
  root, home `/root`, `/.dockerenv`; the non-TTY `docker run` is in
  `docs/development.md`); on any host, `ssh -vvv`'s trace of the built
  command checks the same guards against an allowlist. Every host-side
  control runs ssh with `-F /dev/null`, a temporary `UserKnownHostsFile`
  and `GlobalKnownHostsFile=/dev/null`, so it can't change the
  developer's files (#364).
- Give ssh a key as `-o IdentityFile=`, never `-i`: an `-i` file missing
  when ssh starts is dropped with a warning and ssh then tries the default
  identities, which `IdentitiesOnly` doesn't stop (#364 plan review).
  Debian's ssh also looks for `KEY-cert` beside the key; a trace
  allowlist expects it.
- A `GIT_SSH_VARIANT=simple` trap never runs: Git refuses a port with
  that variant before starting it. Use `tortoiseplink` for a positive
  control (#364).
- `git add -A` drops a gitlink staged with `update-index --cacheinfo` when
  the path is missing from the work tree; commit a submodule fixture
  without it (#364).
- `memory_context` works out its answer without side effects
  (`contextAnswer`), and its bookkeeping (what the session was given,
  one-time notices, duty sightings) runs only in the `deliver` step after
  the answer wins `settled`, with no I/O there, so the prompt deadline
  still bounds it. Anything one-time a new answer part spends goes into
  `deliver`, or a dropped or cut answer spends it unseen (#368 plan
  review).
- Every Creed duty change raises `creed.Version` and records the new
  duty list in `dutiesByVersion` (`internal/creed`), which fails
  otherwise (#361 review).
- A schema step that drops a table leaves the earlier steps as they ran:
  step 1 reads `historyTablesV1`, which stays as merged, while
  `HistoryTables()` lists the current schema's. Upgrade tests roll a
  signet back with `signettest.RollBack` (`internal/signetdb/signettest`),
  which makes its schema exactly the given step's, object by object, from a
  database created at that step, so a dropped table comes back and a later
  index goes without a list to keep (#366, #441). The first backup drill after
  any schema upgrade fails ("signet schema N; this binary reads N+1 only
  after upgrading it") until the server's first upload after start, which
  begins a generation at the new schema (`TestDrillAcrossTheTodoDrop`).
- A deadline set on a connection the code keeps between operations must
  be cleared when the operation ends. The SFTP store set one per operation
  and never cleared it, so each kept connection closed itself a minute
  later and every upload after an idle minute failed once (#391). A test
  of a kept connection idles past a shortened deadline and counts
  handshakes: a retry alone would make the operation succeed.
- An idle limit measured through Colima's port forwarding can be the
  client's own timeout: check sshd's log for who closed the connection and
  move the client's deadline to see whether the failure follows it (#391
  step 0 first blamed the forwarder).
- Backup failures reach logs, health messages and status only as a
  `backup.Failure` (destination, kind, class and a fixed-vocabulary
  detail), never as an error's text: Go's `*url.Error` carries the request
  URL, an S3 body or an SFTP status message is server-chosen text. A new
  store error gets a sentinel or type that `classify` maps; anything
  unmapped renders as `other` with no detail (#391).
- Import takes an archive from schema 8 on: it creates the signet at the
  archive's schema, loads and checks the rows against that schema, then
  runs the later steps over them, as an in-place upgrade does
  (`sqlstore.CreateAt`, #441). A step that reads a derived table, as step
  13 reads `record_state`, needs import's load to fill that table first
  (#392, #441). The restore drill opens the restored signet with the current
  schema before comparing tables, so a point from before an upgrade fails
  with the schema message, not "no such table".
- IDs are ULIDs: ordered by millisecond, random within one. A test that
  needs one item to sort after another (a cursor, a "newer" link) waits
  for the clock to pass the earlier ID's millisecond; items saved in one
  call have no order between them (#392).
- `indexed` (`internal/memory/query_plan_test.go`) reads any `SCAN` line
  as a table scan; a query with a `VALUES` list, a CTE or a `LIMIT`
  subquery shows `SCAN` lines for those, so its test strips them first
  (`TestLinkQueriesUseTheirIndexes`). A count may use another index's
  prefix (`record_links_by_pair` for `from_record`); a real scan of the
  table still shows as `SCAN <alias>` (#392).
- A compile's query path ranks like `search`'s keyword half
  (`Store.Recall`'s ranker), not by the full-text index's BM25 alone: the
  two orders agree on only about two pairs in three in a 70- or 300-record
  bounty, so a BM25-ordered compile fell below a plain in-scope `search`
  on single-bounty questions (#393's second evaluation fix). The keyword
  ranker costs about 0.8 ms a matching record, so the compile reranks
  only the bounty's best 100; the meaning half stays out, as it depends on
  the embedder.
- A scoped full-text read (`searchindex.Filter.Scopes`) never returns a
  move-conflicted record: the index holds its scope as NULL. Read by
  graph placement (`Placement.In`) and add `Filter.Unscoped`, as
  `memory_compile` does (#393).
- A tool's `budget_bytes` is measured on the text the tool returns, the
  whole envelope with every section a wrapper adds: 3.1's `bounty_prime`
  packed its packet, then appended proposals, its 3.x pucks and
  attachments, and returned 16,459 bytes for 16,384 (#393). Pass the server's own size
  function into the packing, and give the budget a property test through
  the server.
- `internal/memory` tests that skip under the race detector (`if
  raceEnabled`) join the pattern of `bin/ci`'s plain-build step for that
  package; `TestPlainStepRunsTheRaceSkippedTests` fails if one is missing
  (#393).
- Keyword recall ranks every record that matches before it cuts to the
  limit, so its cost grows with the matches, and a synthetic signet with a
  small vocabulary makes `search` and `memory_context` look slow (1.3 s
  where nearly all of 5,000 records matched). State
  how many records a timed query matched beside its figure (#393).
- The store refuses a second writer in the process (`ErrWriterBusy`,
  `store.busy`) rather than queueing it, and tool writes are serialised
  only by the server's signet lock (`s.mu`). Background work that reads
  outside `s.mu` takes it for its write, or an agent's write that lands
  meanwhile fails: the link queue's insert did, until it took `s.mu`
  (#407).
- A column after a large one is read by walking the large one's
  overflow pages: in `droid_jobs`, `state`, `finished_at` and `outcome`
  come after `inputs`, so every scan that filters on them read each
  link job's input (up to 48 KiB) until finished jobs dropped theirs
  (#407 review M1). Keep what a scan filters or reads out of a large
  earlier column: a finished row keeps its bulk at the end (a compacted
  link job's `outcome.served`) and a small `inputs`, so history queries
  stay on each row's first page. SQLite's JSON loses its subtype through
  a subquery: wrap it in `json()`.
- Rows seeded straight into a table understate what the real code
  leaves: 3.3.0's history test seeded finished link jobs in one batch and
  measured 16 ms and 46 ms, where a history built through the real
  queue, claim, report and lease expiry cost 2.5 to 4 times as much
  (#407 code review round 2). Measure a history's cost through the real
  claim, report and expire code, with failed jobs among them, and seed
  directly only for a guard that counts rows.
- An absolute-time assert in `bin/ci`'s plain step for a bound the spec
  doesn't set sits at the edge under load and on real data
  (`TestLinkHistoryKeepsTheLockShort`'s 40 ms and 100 ms, #407 round 2;
  load 31 took the first past it, #460). Prefer a ratio between history
  sizes or a count of the rows a read touches, and keep any time assert a
  loose tripwire. A ratio against no history fails when the history
  rightly costs something (2,000 link jobs: 10 ms of insert against
  0.7 ms): compare with a read that load slows alike, measured in turns,
  each side's best round (#460 compares with a `signet_status` call). To
  prove a lock is free mid-run, hold the run at a hook (`s.yielded` with
  `s.lookups` raised) and `TryLock` there.
- A test that compares a backup's restore with a dump of the live signet
  takes the dump at each poll, not once after its writes: upkeep goes on
  writing the signet (the link queue adds jobs for new records about 3 s
  later), and a restore that has shipped that write never equals the
  earlier dump. Under load the old one-minute wait failed that way, with
  the backup complete (#460). Wait on the restored point's progress, not a
  fixed limit, and fail once it stops moving while the restore differs.
- A started test server runs every upkeep task once at start, the droid
  queue among them, so a test that counts queued jobs or exercises a
  claim's own queueing uses a server that isn't started, serving
  `s.Handler()` from `httptest` (`servedUnstarted`); counts on a started
  server vary with when that run lands (#407).
- `install.sh VERSION` is interactive: the release journey asks for the
  installation prefix, then "Apply these changes?", whose default is No.
  A scripted public-install check pipes `"\n2\n"` into it (the default
  prefix, then 2, Yes) (#410's publication).
- A link job's rests and failures are dated by the droid code's `now`
  (a report's `finished_at`), a requeue by its write's wall clock. In
  production both read one clock; droid tests inject `now`, so a test
  comparing the two runs the droid's clock behind the wall clock before
  the requeue and after it once the requeue is written (`behind` and
  `ahead` in `internal/droid/requeue_test.go`), never a fixed `now`
  (#410).
- A link job history built through the real claim, report, expiry and
  withdraw code costs a disk sync per commit: about 90 s for 1,000 jobs
  on macOS (#410). Size a `bin/ci` guard's history for that, and keep the
  8,000-job figures in a `MANDALORE_LINK_TIMING=1` measurement.
- An upkeep trigger spent when its job was queued lost a failed job's
  work: a failed tidy waited for a new write (#413 plan review M1). A
  trigger is spent by a `done` job, read from `droid_jobs` on each pass,
  not by queueing. Trigger tests queue after the droid fixture's writes:
  `newFixture` sets `f.now` before it saves its records, so a job created
  at `f.now` is older than they are and never spends them.
- A refusal inside `Batch` rolls back everything the batch did before
  it, including a lapse sweep run first, so a refused `Release` leaves
  even a lapsed lease for the next sweep (#413).
- No 3.4 code path makes a proposal (#415). A test that needs an open
  one uses the 3.3.2 fixture (`openOldSignet` in `internal/droid`) or
  writes the row as 3.3.2's report did, every head of the target
  included (`proposeWithdrawal` in `internal/server`): without its move
  heads, a moved record's proposal lapses when decided.
- An upgrade test seeds the old release's data through that release's
  own code, run at its tag (`bin/droid-proposals-fixture`), not by rows
  written to look like it: hand-written proposals missed heads and
  states that 3.3.2's reports and decisions really leave (#415).
- A plan rule written for "the user's own" records names the action
  kinds it covers. #415's lapse for proposals that would need evidence
  was written that loosely and, as built and released in 3.4.0, also
  lapses moves and notes on those records, which need no evidence.
- A query-plan test reads through the writer connection after a schema
  step: a reader connection opened before the step keeps the old schema,
  so its plans ignore the new indexes and a dropped index goes unnoticed
  (`TestDroidQueriesUseTheirIndexes`, #415).
- Every droid report and revert reads each target's history with
  `HistoryPage`, which validates the whole record graph: about 0.35 s an
  action at 2,400 records, on 3.3.2 as on 3.4 (#415's measurements).
  A change that adds such a read per action multiplies it.
- A raw `INSERT` of a forked revision doesn't update `record_state`, so
  the link queue doesn't see the conflict. A droid test that needs a
  conflicted record sets `record_state.content_conflict` as memory's
  link tests do, and clears it before `CheckDB`, which reports the
  planted flag (#410).
- A test that compares answers with a base release's recording
  (`prime-from-base.golden`) can't re-record it, since the base is history.
  When a change removes what the base fixture holds (the canvas, #441),
  build the fixture within the rule and reduce the base answer by a named
  transform the test documents (`withoutPucks`, beside
  `withoutEmptyProposals`). The recordings a test can rewrite
  (`MANDALORE_UPDATE_GOLDEN=1`, the `unchanged-from-*.golden` files) are
  re-recorded instead, with every changed span read and named in the
  test's comment.
- Until 3.6 an upkeep task ran every `Every` to `Every` plus one tick:
  the scheduler (`internal/upkeep`) looks for due tasks once a minute
  and scheduled the next run `Every` after the last run started, so a
  run that started just after a tick waited for the tick after next
  (#419: 3.5.0's notes said a 3.5 feature's text was searchable within
  about 90 s, and acceptance measured 138 to 148 s). From 3.6 a task is due
  when its next run is within half a tick, and the next run is set from
  the check that found it due, so a one-minute task runs on every tick
  (#425). Setting it from a measured time alone still slips a tick about
  half the time, as a tick's check lands a little later or earlier in
  its phase. State a latency that waits on upkeep, and measure it
  natively before the release notes give a figure.
- To check that page script can't reach a path, try every window route in
  Chrome, not only the direct call. With `connect-src` narrowed, script on a
  3.x owner page still called `/mcp` from a window it opened on a 404, `/healthz`
  or the 431 that `net/http` sends before any handler runs, so a policy on
  every handler's response isn't enough; `Cross-Origin-Opener-Policy` closed
  them all. Give each route a control that reaches the path without the
  protection (3.x's browser test, removed with its pages in 4.0, #428).
- macOS `lsof` leaves out other accounts' programs without `sudo`, so a clean
  `lsof -iTCP:PORT` doesn't show that a port is free. Use `sudo lsof`, or
  `netstat -an`, which showed the ones it missed (#428 code review 1).
- A TCP forward (`tailscale serve --tcp`, `--tls-terminated-tcp`) adds no
  header and lets the remote peer choose `Host`, so `loopback-trust` can't tell
  it from a local process. What a proxy may reach gets a listener of its own
  with no other route, never a Host check on `listen` (#433 plan review 1).
- Tailscale in userspace mode (`"TUN": false` in `tailscale status --json`, the
  default in its container image) passes tailnet connections to the same port on
  `127.0.0.1` without Serve, so it opens a `loopback-trust` MCP. Advice that puts
  Tailscale beside Mandalore starts with that check (#433).
- `tailscale serve status` says "No serve config" while a foreground Serve
  runs, and `funnel status` lists a tailnet-only Serve. The proof that Serve is
  off is the address refusing connections while Mandalore still answers on
  loopback; 502 means Serve is up and Mandalore isn't (#433).
- A check that waits on a command (`spawnSync`) blocks its own process's timers
  and proxies: a Serve run stayed up past its time limit while `curl` waited for
  a relay in the same process. Run the command asynchronously with a timeout,
  and start a separate watchdog before any `--bg` Serve (#433).
- `https://HOST.TAILNET.ts.net` is the one `.net` name `bin/ci` lets the
  deployment docs use. Real tailnet names stay out of the repository (#433).
- When each guard is removed in turn to prove its test, run the removals one at
  a time in a worktree of their own: two runs in one worktree credited a test
  with a failure the other run's edit caused. A guard whose test still passes
  may be hidden by an earlier refusal: the pages port's body cap was, until its
  test used a route that reads the body (#433).
- An unrelated test failing once in a guard run can be a real race: closing an
  `http.Server` that hasn't begun `Serve` frees its port only once `Serve` runs,
  so wait for each `Serve` to return (#433).
- Chrome refuses passkeys on a page with a certificate error, so a browser test
  with its own certificate trusts that key with
  `--ignore-certificate-errors-spki-list` (#433).
- Code that lists staged adoption runs and then acts on one reads it again
  under its source's run lock: since the listing it may have ended, or left a
  commit pending that only its staging can finish (#434).
- Adoption's staging database has one connection. A query run while another's
  rows are open deadlocks, and two goroutines' queries take strict turns, so a
  race test can settle into an order that never shows the race: #434's first
  version of its listing test passed 30 of 30 runs without the fix. Run such a
  test many times with the fix removed, not once.
- Hosts of one tailnet are the same site to a browser, so another host's page
  sends the owner's `SameSite` cookie on a GET, with no `Origin`. A rule on
  `Sec-Fetch-Mode: navigate` alone lets frames through: check that
  `Sec-Fetch-Dest` is `document` too. Chrome's prefetch and prerender send
  `Sec-Fetch-Site: none`, like a typed address, and only `Sec-Purpose` tells them
  apart (#433).
- Put a warning where everyone it applies to will read it. The one about
  userspace Tailscale first sat in a section, and release steps, that owners
  without `pages_url` were told to skip, though they were exposed too (#433 code
  review 1).
- linux/amd64 can be accepted natively: the binary and the server image ran on
  a standard GitHub-hosted x86_64 machine for 3.8.0, after 3.7.0 shipped with
  both as gaps (#433).
- A schema step's tests in `internal/signetdb` can't run `memory.CheckDB`,
  so they miss what only memory's validation knows: #441's step 13 wrote
  journal entries under a system write with no harness, and every check of
  a converted signet failed ("authorship requires actor and harness").
  Run a step that writes authored items on a real fixture through
  `OpenServiceDB` and `CheckDB` (`TestCanvasFixtureThroughARealOpen`).
- Rows one write made share a millisecond, so their IDs sort at random
  (the ULID lesson above). Anything a migration writes in a fixed order,
  such as a list in a file, orders by content, not by those IDs: #441's
  import and in-place upgrade of one 3.4 signet listed step 11's copied
  citations apart until the list went by chain code, locator and quote.
- Check the licence of the exact font file a repository ships, not the
  family's: Liberation Sans 2.x is OFL, but 1.05, which 3.8.0's PDF test
  pages embedded, is GPL with a font exception, and 3.8.0's NOTICE called
  it OFL (#441). Test data ships only OFL fonts, each with its `OFL.txt`.
- An open error the server hides can hide a required message. The server
  replaces every signet open error with "cannot open its database", in
  case it names the configured path, and so hid which 3.x item stopped
  4.0's upgrade: the requester's ruling said the error must name it, and
  acceptance, not review, caught it (#441, fixed in #443). An upgrade now
  wraps a step's failure in `sqlstore.StepError`, whose text holds only
  IDs of a fixed shape (`signetdb`'s `stepID`), and the server and `adopt`
  print that text (`openError`). A release acceptance kit for a schema
  step plants a refused step and reads the binary's own output.
- Leftovers a 3.x server wrote to `server.db` outlive an upgrade that
  removes what they describe: 3.8.0's droid health line, its counts of
  calls to removed tools (14 days) and sightings of a removed duty (90
  days) all showed in `signet_status` (#441's acceptance and code review
  3). Filter such rows when they are read, matching only the old form
  (owner-chosen names, such as a backup destination's, appear in other
  rows), or drop the one row at start so its task rewrites it.
- A node container that runs the release acceptance kit needs `zstd`
  installed first (#441's acceptance).
- Every database `internal/sqlstore` opens has `wal_autocheckpoint(0)`, as the
  backup shipper checkpoints it. A database without a shipper needs
  `SelfCheckpoint`, or its WAL grows until the last connection closes:
  `upkeep.db`'s passed 1 GB in 4 days (#445), and since #446 a server without
  a `backup` section sets it on `server.db` and each `signet.db`
  (`Config.selfCheckpoint`; `NewShipper` refuses a self-checkpointing writer).
  A WAL's size on disk is its high-water mark, so read a checkpoint's own
  counts, or `sqlstore.FramesInUse`, to tell whether it ran or restarted.
- Short reads run back to back keep a reader one commit behind every
  checkpoint, so the WAL never restarts while they run: the droid link queue
  grew a signet's WAL past 3 GiB that way (#446). A loop of reads that may run
  while saves go on waits between reads for room (`walRoom`), and never
  checkpoints itself: with a backup the shipper is the only checkpointer.
  `sqlstore.FramesInUse` reads the live `-wal` file outside SQLite, which is
  safe only because SQLite takes no lock on that file (the #450 lesson below).
  Never read the database or `-shm` file that way, even for a WAL index field
  such as `mxFrame`.
- A test that saves through `memory.Service` directly skips the tool path's
  nudge to the backup loop (`g.wrote()`), so the shipper seals and
  checkpoints only on its timer: #446's first with-backup measurement showed a
  29.7 MB WAL that was the test's doing (4.5 MB with the nudge). And a server
  unsets the backup key variables once it has read them, so a test that
  restarts a backed-up server sets them again before each start.
- The server process never opens a live database file (`signet.db`,
  `server.db`, `upkeep.db`, adoption staging) except through SQLite. Closing
  any descriptor on a file drops every POSIX lock the process holds there,
  though its SQLite connections stay open, and an SQLite before 3.51.0 in
  another process then deletes the live WAL as it closes: the backup
  snapshot's `os.ReadFile` lost acknowledged saves that way (#450, an escape
  from #289). Read a database's bytes through SQLite (`sqlite_dbpage`), and
  check locks from another process (`internal/sqlstore/locktest`): a check
  that opens the file in the test process drops the lock itself.
- To find the files SQLite holds, list the descriptor folder by name
  (`/dev/fd` on macOS, `/proc/self/fd` on Linux) and name each descriptor with
  `fcntl F_GETPATH` or `readlink`, taking `fstat` before and after to skip a
  reused number; never open `/dev/fd/N`, which reopens the database file and
  drops its locks when closed (#450). `os.ReadDir("/dev/fd")` fails on macOS;
  use `Open` and `Readdirnames`. A connection that may close last must be able
  to write: a deleted WAL's saves reach the database only through a writable
  last close, and a `mode=ro` one drops them (#451).
- A database/sql pool keeps an idle connection only while the driver says it
  works: a statement its context's end interrupts leaves a modernc connection
  unusable (`IsValid`), database/sql drops it, and the next use opens a new
  one by path, though `SetMaxIdleConns` and an open at start looked like
  they kept it. After a WAL deletion that connection makes a new WAL; a
  writer reopened so fails every write and, closing last, checkpoints the
  new, empty WAL (0 of 11 saves in #451 code review round 2). `sqlstore`'s
  pools open through a connector that refuses once the files at the paths
  changed, and the detection connection, never reopened, closes last. A test
  interrupts a statement with `internal/sqlstore/interrupttest`, which cancels
  only once SQLite is running it. A fixed timeout can end before the
  statement starts on a loaded machine, and then drops nothing (#480).
- A guard against another program's file names the file it guards. #451's
  first version stopped the backup for any of a database's three files, and a
  deleted `signet.db` then lost every later save that main's backup kept (5 of
  25 restored, against 25 of 25): with the database file gone, the server's
  writes reach no file a restart can read, so the backup is their only copy.
  A file put at the path is the other way round: SQLite pairs whatever
  database file is at a path with the `-wal` and `-shm` there, so another
  program writing the new file writes into the server's WAL. SQLite skips its
  close checkpoint when the database file has moved or gone
  (`SQLITE_FCNTL_HAS_MOVED`), leaving the saves in the `-wal` file at the
  path, and a connection opened without `mode=rw` makes an empty database at
  a vacated path; `sqlstore`'s connections are `mode=rw` from #451.
- At arming, server.db's writer pool and both of upkeep.db's pools hold no
  connection, so a guard that refuses every new connection after a failed
  arming refuses all their writes from the start; and database/sql drops a
  connection whose statement a request's context interrupted, so one client
  disconnect then ends a signet's saves (#459 plan). Refuse only on evidence
  of a change.
- A WAL renamed away passes a read on a new connection (the read misses the
  WAL when its pages have no frame there) and an "is it held" descriptor
  check (the new connection holds the new WAL), so main armed onto an empty
  WAL and kept 0 of 11 saves (#459 plan review 1). A descriptor listing also
  races SQLite's first open and last close: a `-shm` is unlinked before its
  descriptor closes, and a database descriptor opens before its WAL. Evidence
  compares what each pool connection opened (`lstat` before and after its
  open) with the paths, under a lock its opens and closes take (#459).
- A connection whose statement was interrupted keeps SQLite's interrupt flag
  until its next statement, and its close's checkpoint stops early with it:
  closing it last copied 0 of 8 saves in. Run a statement (`SELECT 1`) on a
  connection kept after a drop before closing it (#459).
- SQLite tracks locks per database file within a process, so a connection
  opened on a file put at the path counts as the last at its close even with
  the server's connections open, and copies the server's WAL (which it opened
  by path) into that file, then deletes the WAL. Never close a connection
  that opened another database file than the server's; a process exit runs
  no checkpoint (#459's second code attacker review).
- A brand-new database has no WAL until its first write, so a check that a
  first open leaves all three files refuses `Create` (#459's first build).
- SQLite's own open can be what a file change breaks: with a WAL deleted
  while it held saves, the next open makes a new WAL and fails with a short
  read (522), all three files present, the WAL's identity changed. The
  guard looks at the files after a failed open too, and reports a change
  there with SQLite's error as the refusal's cause, counting a file gone
  only when `lstat` says it doesn't exist (#465). On an armed database
  `CheckFiles` words a WAL by the descriptor it holds, so the same change
  can read "replaced" there and "deleted" in the guard's latch: a test
  asserts the file, not the word. A cause an error exposes through `Unwrap`
  reaches every `errors.As` on the way up: the refusal's SQLite cause made
  `signetdb.IsBusy` read it as a busy writer, which opens anyway, until the
  classifiers checked for the refusal first.
- A change the guard records as a connection closes is lost unless the closer
  returns it: `server.db`'s was found as its upgrade's writer was replaced, and
  surfaced two calls later as another database's plain error (#501). After
  closing a pool, look at `changedFindings`. "The saves are kept" is true only
  while the database file is untouched, and a start's advice must hold for the
  next start too, since a service manager makes it within seconds. To change
  files during an upgrade, a test appends a schema step (`needsUpgrade`); to
  change them just before the pre-upgrade copy, it holds the write lock from
  another process (`locktest.HoldWriteLock`).
- A connection the start opens by path outside the guard can be the only one on a
  file put there, and its close then writes the old WAL into that file and deletes
  the WAL: the pre-upgrade copy did (#505). Open through `d.pool`. The guard doesn't
  cover a file replaced between its comparison and SQLite's open: an empty file opens
  without an error and SQLite deletes the WAL as it reads, so keeping the connection
  aside doesn't help, and an outside process hit it on the real binary. What saves the
  old log is the copy each start makes before any open (`Leftover`, #506).
- A copy of a WAL goes only with the database file it was made beside. Put beside a file
  with later saves, it hides them and the integrity check says ok: 20 of 220 on the
  real program. So nothing offers a copy that wasn't made or matched by the start that
  found the replacement (#506).
- To tell a replaced database file from a crash, compare inode and birth time with a
  record, never the device number, and call it replaced only while the recorded WAL is
  beside it: 0 false alarms in 959 crash-left WALs. SQLite can go on using the same WAL
  file for the new database, so the record changes before that database's open (#506).
- A test that kills a server in process keeps the WAL's identity with a second hard link
  (`walRig.kill`): written back as a new file, it reads as "can't tell", and a test of a
  replaced file passes or fails for the wrong reason (#506).
- `server.db` and `upkeep.db` share one kind, so `inUpgrade` can be true for
  `server.db`'s upgrade while a test means `upkeep.db`'s. Use
  `startChangedBeforeTheCopy`, which also waits for that database's own first
  connection, and give the test an older `server.db` too, or only one upgrade runs
  and the test can't show the wrong wait (#505).
- An lstat error is "gone" only when it is "not found". The WAL guard read
  every lstat error as a deleted file, and the armed check read it as moved
  away, and both latched until a restart (#469). The guard's comparisons, the
  descriptor check and the backup's `Verify` look at a database's paths
  through `lstatKnown` (`internal/sqlstore`), and any other error is a check
  that couldn't run: it latches nothing and names no file. Arming's own
  lstat and `foreignAtPath` call `lstatID`, as an error there fails arming
  or finds nothing; the `lstatFile` hook doesn't reach them. A test forces
  a real one by removing the folder's search permission (`searchOff`, which
  skips as root), and one on a chosen path with the `lstatFile` hook.
- `upkeep.db` shares `server.db`'s schema, and 4.1.0 and earlier refuse to start on
  a newer one, so a schema step there breaks a rollback. State that an older
  version can ignore goes in a table outside the steps, made with `CREATE TABLE IF
  NOT EXISTS` (`served_writes`, #502); a later step that uses that name must allow
  for the table.
- To find a signet's newest write, order `writes` by `rowid`, never by `at` or the
  write ID: a clock can move back. To ask whether a write is there, look its ID up;
  an older copy with a few new saves can have a later time and a higher row number
  than the write it lost (#502).
- State kept in both `server.db` and `signet.db` can fall out of step: either file
  can be put back from another time, and no transaction spans both. Write the name in
  `server.db` first, let the next permitted write complete the other side under the
  same ID, and never repair at start (#511). Tell "the row isn't there" from "the read
  failed" with a typed error (`memory.ErrUnknownDevice`), or a fault adds rows.
- A server closed without ending its context first leaves loops running and a `-wal`
  behind, so a copy of its `signet.db` alone lacks saves. A test that swaps the file
  stops as a real stop does: cancel, `wait`, then `Close` (`startStop`, #511).
- A clean stop leaves no `-wal`, so a test that deletes one after it loses nothing.
  Leave the files as a kill does (`leaveAsKilled`), and check first that the
  database file alone lacks the save (#502).
- A test that makes a signet unreadable after a read can be answered from the
  cached graph, and pass without testing the refusal: renaming `records`
  away did nothing to a `pre-compact` once a prompt had filled the cache.
  Rename `writes`, which the cache's freshness check reads on every call,
  and assert the refusal's code (#474).
- `bounty_prime`'s journal is sized by packing summaries first, as before
  #471 (`PrimeSized`), and that packing measures the notice, so a notice of
  another length, or a new field on a compact item, changes which entries a
  bounty shows at a few budgets only: sweep budgets, never test four. A sweep
  recorded from an earlier commit needs fixed record times, as a saved time
  drops trailing zeros and changes an answer's size from run to run
  (`TestPrimeTextKeepsWhatMainShows`).
- A command that only reports opens databases through `sqlstore`'s report open
  (`internal/sqlstore/report.go`), never `Open`, and joins `reportCommands` in
  `cmd/mandalore/report_test.go`; `TestEveryCommandIsPlaced` fails until a new command is
  placed. Only commands use that open, never the server: its lookup opens and closes the
  `-shm`, which would drop the server's locks (#450, #514).
- A new kind of write must leave a row it made, or join the exceptions of
  `signetdb.RowlessWrites`; otherwise reporting commands refuse a healthy signet beside its
  own `-wal`. The shared signet fixtures run `signettest.EveryWriteHasRows` as they close; a
  test that inserts such writes itself calls `signettest.PlantsWrites` (#514).
- A comparison of a file before and after a read leaves out its change time: on Linux,
  SQLite run as root sets the owner of the `-wal` on each open, which moves it (#514).
- SQLite ignores a whole `-wal` whose header is damaged, and every frame after one it can't
  use, without an error, and its integrity check says ok. Compare the header's checksum and
  read on to the end of the file to know (`readLog`, #514).
- `server status` says `ok` for the database files only from an answer the running server
  gave to that run, over `state_dir/live-check.sock`, and it reads between two answers that
  agree. A server test that expects that `ok` puts `state_dir` under `embedtest.ShortDir`:
  `t.TempDir()` on macOS is too long for a socket, and status then says "Not checked for
  this answer" (#508).
- Go's Unix listener removes its path as it closes, whoever's socket is there by then.
  Call `SetUnlinkOnClose(false)`, compare the file with the one you made, and remove it
  while the listener is still open, as its file number can be reused after (#508).
- A frozen server still accepts connections, as the kernel queues them. Only a limit on
  the read tells it from a slow one (#508).
- Any `server status` in a test makes the server's question goroutine run, and the question
  carries nothing, so the race detector sees no order between what the test set before it
  and what the goroutine reads. A field a test replaces on a started server, such as
  `s.clock`, isn't read there (#508: 1 run in 8 of a clock test failed under `-race`).
- SQLite moves its read marks in the `-shm` (bytes 100 to 119) on any read, so a test that
  compares that file before and after leaves them out (#508).
- launchd's default exit timeout is 5 s, not 20, and `KeepAlive` restarts a
  job at once after a SIGTERM, even after `launchctl disable`; check a job's
  limit with `launchctl print` (`exit timeout`). The agent sets `ExitTimeOut`
  60 from #451.
- A test helper that commits to a Git repository passes `-c
  maintenance.auto=false -c gc.auto=0`: a commit can start packing in the
  background, which removes the loose object folders while a test copies the
  repository. When it packs depends on the Git version. Apple Git 2.54.0
  packed once two objects were in `.git/objects/17`, so by the random IDs only
  some runs did; 2.56.1 didn't at the same size. Reproduce a Git flake with
  the Git version the failed receipt names (#480).

- For about a minute after a deployment Cloudflare still answers some requests with
  the Worker's version before it: 1 in 10, then 3 in 60, half a minute after a check
  of three rounds on one kept connection had passed. The page's check opens a new
  connection for each request, asks for the page 20 times a round, and needs 90 s of
  good rounds (#527).
- Cloudflare adds its analytics script to every HTML answer in this zone, the 404 page
  included, unless the request says `Accept: */*`, as `curl` does. Go's client sends no
  `Accept`, so it gets the script: the page's first check allowed it only on its
  browser-like request, and failed on the right page. Allow it on any HTML answer, there
  or not. The preview's address is outside the zone, so no preview shows this; a fake
  server must copy what the real address does. Cloudflare also adds its own text to
  `robots.txt` (#527).
- `html/template` drops HTML comments, so a marker for a trial deploy goes in an
  attribute. Check that it is in the built page first: a rollback rehearsal between two
  equal builds switches nothing and still passes (#527).
- A full-page Chromium screenshot goes blank past about 16,000 px, so two long pages
  compare as equal there. Compare in tiles, with a difference that must show (#527).

## Current delivery

Profile: `artifact`. Follow [the local delivery runbook](delivery.md)
and [portable evidence commands](operations/local-verification.md). All configured
application validation remains required. Persistent staging and Actions are
optional; independent acceptance and exact-artifact verification are mandatory.
`bin/finalize-release artifact` and `bin/promote-candidate` are Actions-only and
are not part of the local release; see [publication](delivery.md#publication-and-recovery).

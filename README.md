# Mandalore

<!-- unreleased-note -->
> **3.0.0 isn't released yet.** This README describes it. The current
> release is 2.5.1: see [its README](https://github.com/acoz-labs/mandalore/blob/ccf89e878759e61bb99eb73617a83404faf0fdd0/README.md)
> and [its install steps](docs/releases/2.5.1.md#installing-251).
<!-- /unreleased-note -->

Your lore, across time and space. This is the way.

Automatic, durable memory across agents and tools. Bring your own agent;
Mandalore supplies structured, backed-up memory through one self-hosted
server that every authorized agent reaches over MCP.

## What it is

The [Mandalore server](docs/server.md) (`mandalore serve`) keeps each signet
in one SQLite database, `signet.db`, is its only writer, and backs it up
continuously, encrypted, to the destinations its configuration names. Agents
read and write through it over MCP: in Claude Code as an HTTP MCP server, in
the Claude app as a connector, or in any harness that speaks MCP. Each agent
fits itself from the Creed, the server's own description of what it offers
and when to call it. If the server is unreachable, agents carry on without
memory (fail open).

The latest release is [3.0.0](docs/releases/3.0.0.md). It is the
memory-only successor to [My Friday](https://github.com/acoz-labs/my-friday);
the [release records](docs/releases/) keep the history of 1.x and 2.x.

## A small vocabulary

- **Mandalore**: the application and its CLI and server, `mandalore`.
- **Signet**: your private memory bank, one `signet.db`, which also holds
  its journal, bounties, pucks, attachments, chain codes and adopted items.
  `signet` is a suggested name, not a required one.
- **Record** and **journal**: a remembered fact, preference, decision or
  procedure, with its revisions; and short entries on what happened, the
  **mission log**.
- **Bounty**: a named topic an agent primes on in one call.
- **Puck**: a page in a bounty (HTML, boards and live views of records),
  shown to you live on the **holotable**.
- **Chain code**: a read-only snapshot of an outside source that a record
  or puck cites.
- **Foundling**: an outside knowledge source; adopting one brings its items
  into the signet, read-only.
- **The Creed**: Mandalore's description of itself and of what a harness
  should do when; **the Armorer** is a harness fitting itself to it.
- **The droid**: an agent you configure to do the upkeep jobs Mandalore
  publishes.

Learning should work without a cue. Memory is revisable evidence, not rules
that override current user direction. Journals are semantic summaries, not a
promise to preserve every word.

## Boundaries

Remember decisions, preferences, facts, lessons and procedures with scope,
source, time, device/harness provenance and explicit supersession. Keep native
tools, skills, model access, authentication and working directories intact.

This is not an assistant builder, credential vault, capability marketplace,
account-role framework, scheduler or computer-control system. Native thread
portability is not included.

## Install

1. **Get `mandalore`** with the release's bootstrap, which checks the
   binary against the release's checksums before running it:

   ```sh
   curl -fsSLO https://github.com/acoz-labs/mandalore/releases/download/v3.0.0/install.sh
   sh install.sh 3.0.0
   ```

   Or build the server image from `packaging/server`
   ([Docker](docs/server.md#docker)).
2. **Create a signet:** `mandalore signet create --to FILE --name NAME
   --device-label LABEL` ([a new signet](docs/server.md#a-new-signet)).
3. **Configure and run the server.** Write its
   [configuration](docs/server.md#configuration), including a
   [backup](docs/server.md#backup), then run it as a service:
   `mandalore server install-launchd --config FILE` on macOS, or the
   [Docker image](docs/server.md#docker).
4. **Choose where it listens.** A [work laptop](docs/deploy/local.md) keeps
   it on loopback; a [home server](docs/deploy/cloudflare-tunnel.md) puts
   it behind Cloudflare Tunnel for agents on every device.

## Connect

1. **Give the agent the server's MCP URL**, such as
   `http://127.0.0.1:8730/mcp` locally or `https://memory.example.com/mcp`
   through a tunnel: in Claude Code, `claude mcp add --transport http
   mandalore URL`; in the Claude app, a connector with that URL.
2. **Approve it with OAuth**, signing in with your owner passkey
   ([owner approval](docs/server.md#owner-approval)).
3. **Fit the harness from the Creed**: have the agent read it
   (`creed_get`, or your `/creed` page) and wire each duty to the
   harness's own hooks, rules or schedule
   ([the Creed](docs/server.md#the-creed-and-what-the-server-observes)).
   Check the fit in a fresh session with `signet_status`'s
   `duties_last_seen`.

Mandalore 3.0 needs no plugin. The 2.x Claude plugin is retired in a later
step after the release ([the release notes](docs/releases/3.0.0.md#removing-the-claude-plugin)).

## Migrate from 2.x

A 2.x server moves to 3.0 in one stop with `mandalore migrate from-2x`,
which writes nothing in 2.x ([moving from 2.x](docs/server.md#moving-from-2x)).
Take the [owner steps](docs/releases/3.0.0.md#owner-steps-at-rollout) in
order: what to set up before cutover, the cutover itself, and what to check
after. Rolling back is starting 2.x again. 2.x releases and their install
steps are in [the 2.5.1 record](docs/releases/2.5.1.md#installing-251).

## Documentation

- [Product contract](docs/product.md)
- [Architecture and implementation status](docs/architecture.md)
- [Mandalore server](docs/server.md) and its [3.0 design](docs/design/3.0/README.md)
- Deploying the server: [work laptop on loopback](docs/deploy/local.md) and [Cloudflare Tunnel](docs/deploy/cloudflare-tunnel.md)
- [CLI and operation catalog](docs/interface.md) and [the signet export format](docs/signet-export-format.md)
- [CLI installation](docs/setup.md)
- [Privacy, retention and the limits of forgetting](docs/privacy.md)
- [Roadmap](docs/roadmap.md) and [issues](https://github.com/acoz-labs/mandalore/issues)
- [Development](docs/development.md), [releases](docs/deployment.md), [runbook](docs/runbook.md)
- [Contributing](CONTRIBUTING.md) and [security/privacy](SECURITY.md)
- 2.x and earlier, kept as records: [the 2.x signet format](docs/signet-format.md) (2.x),
  [Git synchronization](docs/synchronization.md) (2.x),
  [foundlings in 2.x](docs/foundlings.md) (2.x),
  [the cutover from 1.x](docs/migration-2.0.md) (2.x),
  [My Friday's transition](docs/migration.md) (2.x)
  and the [release records](docs/releases/)

Run `mise exec go@1.26.11 -- bin/ci`, or `bin/container bin/ci` with Docker.
The managed workflow uses issues, design and implementation PRs, independent
review, exact-candidate acceptance and GitHub Releases. See
[SDLC](docs/operations/sdlc.md).

Independent community project; not affiliated with or endorsed by Lucasfilm or
Disney. The theme is naming and prose; no official artwork is bundled.

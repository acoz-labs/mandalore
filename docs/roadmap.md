# Roadmap

The issue tracker owns detailed acceptance and status. This document maps the
sequence and scope; issue creation is not implementation or acceptance.

## Memory MVP

- [#1: Establish Mandalore and preserve My Friday as the predecessor archive](https://github.com/acoz-labs/mandalore/issues/1)
- [#2: Extract the memory-only engine and its regression tests](https://github.com/acoz-labs/mandalore/issues/2)
- [#3: Define the versioned signet structure and compatibility contract](https://github.com/acoz-labs/mandalore/issues/3)
- [#4: Port the agent-ready CLI and shared stdio MCP interface](https://github.com/acoz-labs/mandalore/issues/4)
- [#5: Finalize local-first synchronization and honest lifecycle freshness](https://github.com/acoz-labs/mandalore/issues/5)
- [#6: Deliver the Mandalore Codex plugin and This Is the Way memory skill](https://github.com/acoz-labs/mandalore/issues/6)
- [#7: Finish setup, connection, update, doctor and repair UX](https://github.com/acoz-labs/mandalore/issues/7)
- [#8: Provide explicit migration and safe coexistence with prior memory installations](https://github.com/acoz-labs/mandalore/issues/8)
- [#12: Foundlings — linked historical references and provenance-preserving promotion](https://github.com/acoz-labs/mandalore/issues/12)
- [#9: Measure retrieval quality, context cost and growing-corpus performance](https://github.com/acoz-labs/mandalore/issues/9)
- [#11: Build reproducible artifacts and publish through GitHub Releases](https://github.com/acoz-labs/mandalore/issues/11)
- [#10: Prove the Codex memory MVP on an immutable release candidate](https://github.com/acoz-labs/mandalore/issues/10)

## Cross-harness continuity

- [#13: Add the Pi plugin after Codex MVP acceptance](https://github.com/acoz-labs/mandalore/issues/13)
- [#14: Add the Claude Code plugin after Pi acceptance](https://github.com/acoz-labs/mandalore/issues/14)

## Later improvements

- [#15: Assess memory integration readiness on a new machine](https://github.com/acoz-labs/mandalore/issues/15)
- [#16: Define signet privacy, export, retention and deletion semantics](https://github.com/acoz-labs/mandalore/issues/16)

## 2.0

[#168](https://github.com/acoz-labs/mandalore/issues/168) tracks 2.0, following
the [design](design/2.0.md): a single-writer [server](server.md) (#167), built-in
OAuth and owner passkeys (#161), foundlings on the server (#162), one
Claude plugin and its skills (#163, removed after 3.0.0 in #229), the
[1.x cutover](migration-2.0.md) (#164) and packaging (#165). Each is a reviewed
merge with no release; #166 accepts and publishes 2.0.0. Codex, Pi and Hermes
plugins are paused until they're ported to the server model.

## 1.x handoff (history)

This section records how 1.x was sequenced and delivered.

Repository foundations, engine/schema, shared interface, synchronization, Codex
integration, managed setup and explicit memory-only migration are implemented.
Foundlings (#12), retrieval (#9), distribution (#11) and The Armorer (#45) are
included in the owner-accepted [v1.0.0 release](releases/1.0.0.md). Publication
preserved the exact retained bytes. The release record and linked issues separate
the owner's verdict, public verification and completed delivery ledger.
Foundlings belongs before real-memory adoption, not merely an optional post-MVP
improvement. In 1.x Codex acceptance preceded Pi, and Pi acceptance preceded Claude Code.
Engineering merges alone are not release acceptance.

The [1.1.0 release](releases/1.1.0.md) delivered Pi and the post-1.0 improvements.
The [1.2.0 release](releases/1.2.0.md) delivered recovery, export, withdrawal,
retention preview and safer connection updates. Pi's acceptance prerequisite for
Claude Code is satisfied.

The [1.3.0 release](releases/1.3.0.md) delivered Claude Code #14 and 1.x
automatic session transport across Claude Code, Codex and Pi, which 2.0
removes. Acceptance exercised current recorded-value handoff, native
setup/recovery, correction and visibility, native-memory coexistence and honest
offline/cancelled delivery. Claude can still
question rapid external revisions; transport does not guarantee semantic agreement.
The 1.x integration guide is in Git history; 2.0 replaced it with a Claude plugin, and 3.0 with the Creed.
The [website update](https://github.com/acoz-labs/acoz/issues/151) is a separate
pending delivery.

Native handoff tests showed that model-requested synchronization could miss
updates. 1.3 answered with bounded transport in #14; 2.0 removes the need with
a single-writer server, so reads are current without syncing. Discovery #55 is
closed historical evidence.
The broader new-machine assessment #15 remains separate; the core assessment
delivered through #85 is already available.

The public [Mandalore project](https://github.com/orgs/acoz-labs/projects/35) contains
the original 16 successor issues. Template fields/views and item status were verified;
see the [project receipt](operations/project.md) and issue #1 for live follow-up.
My Friday is archived and its planning board is closed; historical work is
preserved rather than marked successfully implemented.

## Razor Crest — superseded by 2.0

The 2.0 [server](server.md) replaces Razor Crest, which left the build in
[#167](https://github.com/acoz-labs/mandalore/issues/167); the record below is
historical.

[#146](https://github.com/acoz-labs/mandalore/issues/146) tracks the optional,
provider-independent remote memory MVP. The selected initial target is a portable
self-hosted container with authenticated HTTPS ingress; Cloudflare is a reference
deployment integration, not a core requirement. See the
[MVP plan](plans/146-razor-crest-mvp/README.md) for product boundaries, delivery
sequence and acceptance. This is planned work, not released functionality.

## 3.0

[#281](https://github.com/acoz-labs/mandalore/issues/281) settles the
[3.0 design](design/3.0/README.md): a SQLite signet, the Creed, chain codes and adopted foundlings, and a
drawing surface that 4.0.0 removed again (#441). Its
[build plan](design/3.0/13-build-plan.md) lists the five follow-up issues; 3.0.0
released them together (#383).

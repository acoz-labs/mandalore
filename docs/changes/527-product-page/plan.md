# Plan: the Mandalore page lives here, at mandalore.acoz.dev

## Issue

Refs [#527](https://github.com/acoz-labs/mandalore/issues/527). The page now at
<https://acoz.dev/projects/mandalore/> moves into this repository and is served at
<https://mandalore.acoz.dev>, and publishing it becomes the last step of a release.

Nothing goes live from this PR. After merge the reviewer deploys it and attaches the
domain. There is no `VERSION` bump or product release. The redirect and the old page's
removal are [acoz#242](https://github.com/acoz-labs/acoz/issues/242), which waits until
the new page is live and verified.

The requester has accepted the release procedure change ([below](#the-release-procedure-before-and-after)).
Two things still need an answer before merge: the visible differences marked "needs a yes"
([below](#what-changes-for-a-reader)), and the preview itself.

### Choices

**Generator: a small Go program, no npm.** The page is one template filled with a version,
dates and a changelog.

- *Keeping Astro* gives the same markup for free, but brings `package.json`, a lock file, an npm
  dependency tree and its advisories into a repository that has none, for one static page.
- *Go* needs only the standard library: `html/template` escapes the text, and nothing new
  has to be updated. The cost is porting 750 lines of markup once, and proving the result
  matches (see [Proof](#proof)).

It is a separate Go module in `site/` with no dependencies. `go list ./...` then skips it, so it
stays out of the race steps, the product's `go.mod` and the release binaries.

**Deploy: Cloudflare's documented upload API, called from the same program, not Wrangler.**
Wrangler would put its npm tree in the one process that holds the token. The API covers a
Worker with only static files ([direct uploads](https://developers.cloudflare.com/workers/static-assets/direct-upload/)).
It uses Cloudflare's current calls, the same ones for preview and production:

1. Create the Worker, only when it doesn't exist, with its public settings given in that call:
   `POST /accounts/{account}/workers/workers`.
2. Send the file list and the missing files: `…/workers/scripts/{name}/assets-upload-session`, then `…/workers/assets/upload`.
3. Create a version, which doesn't serve anything yet: `…/workers/workers/{name}/versions`, without `deploy`.
4. Deploy that version: `…/workers/scripts/{name}/deployments`.

Steps 3 and 4 are apart so the check for someone else's deploy can sit between them. The older script upload call,
which deploys at once, isn't used. The first preview proves that a Worker with only static files can use
these calls. If it can't, I stop and bring back a plan change.

**Hosting.** Two Workers with static files and no script: `mandalore-page` for production, with its
`workers.dev` address and preview URLs off, and `mandalore-page-preview`, sent with
`X-Robots-Tag: noindex`. Requests for static files are free and unlimited on the free plan.
No AI, Vectorize or other paid feature. We add no analytics, but Cloudflare adds
its own to this zone's pages ([below](#cloudflares-analytics-script)).

### Where the version, dates and changelog come from

Each `docs/releases/X.Y.Z.md` gains one section at its end, and nothing above it changes:

```markdown
## On the product page

Published: 2026-12-27

- One changelog entry, on one line.
```

- **History.** All 38 releases on today's page have a file here. Their 83 entries and 38 dates
  move with the wording unchanged.
- **Version.** The file name gives it. The newest dated file is the current release, and the
  install command and tagged links follow from it. No version is written anywhere else,
  tests included.
- **How the build knows a release is published.** It has a `Published:` date. The build
  works offline and shows only dated files. The date is added after publication, never
  in the release-preparation PR.
- **How the publish step knows.** It doesn't trust the date. It reads this repository's public
  GitHub releases without a credential, and refuses unless every dated file is a published,
  non-draft, non-prerelease release with the same UTC date.
- **Main holds a release file that isn't published yet.** The file has entries but no date. The build
  leaves it out and says so, and the page can still be republished showing the previous release.
- **Published, but missing here.** Publishing refuses. This covers every published release, 2.x ones included, not
  only the newest. There are two messages:
  - *The file has no date:* names the file and the `Published:` line to add.
  - *There is no file:* names the file to create, where the release's notes are (its own tag, which for 2.x is on the
    `2.x` branch), and the section to add with its date.
- **`docs/releases/unreleased.md` has content.** Nothing reads it. Only files named
  `X.Y.Z.md` count, which also leaves out the old candidate guides.
- **Page copy** for a new feature merges with the date, not with the feature, because the
  page is published from main. `publish` prints a warning, and puts it in the receipt, when main holds a newer undated release
  file and the page's copy has changed since the commit that is live. It reads that commit from the live Worker
  version. If this clone doesn't have the commit, the warning says the copy couldn't be compared.

### What changes for a reader

Forced by the new address, or asked for in the issue:

- The canonical URL, `og:url`, share image URL, sitemap and `robots.txt` name the new address.
- A small "by Acoz Labs" link to <https://acoz.dev> in the footer, beside "Built by Anthony
  Costanzo". The top bar already links there and has no spare room on a phone.
  Each "·" there is bound to the text before it, so no line of the footer starts with one at any width.
- Links to `/`, `/whoami/`, `/open-source/`, the two blog links and `/rss.xml` get
  `https://acoz.dev` in front, so they reach the same places.

Differences that need a yes, with my recommendation:

- **Share card: change one line.** Its image prints "ACOZ.DEV / MANDALORE". Make it
  "MANDALORE.ACOZ.DEV", since the issue says the card names the new address.
- **404 page: a new, plain one** in the page's own colours: "404", "There's no page here." and
  a link to the page. Today's is acoz.dev's, prints the requested path from a
  server script, and can't move to static files.

Recommended unchanged, so nothing to approve unless someone prefers otherwise:

- the "acoz.dev" brand link at the top left, still going to acoz.dev;
- "| acoz.dev" at the end of the title;
- "← Back to open source";
- the RSS link in the page's head, which is acoz.dev's feed.

Not visible: the `generator` tag naming Astro goes, and the stylesheet gets a plain file name.

### The commands

`bin/product-page` compiles the program with the Cloudflare variables removed, then runs it.

- `build --output DIR` writes the site. No network, no credential.
- `preview --worker mandalore-page-preview` deploys to the preview Worker only.
- `publish --worker mandalore-page` deploys to production and verifies the live page.
- `verify` checks that the live page equals a build of the current checkout, and that it shows every published release
  ([below](#what-verify-proves)). No credential.
- `rollback --worker NAME --version ID` returns to an earlier version of either Worker and verifies it.
- `detach-domain --worker mandalore-page --domain mandalore.acoz.dev` takes the address down. It is the rollback
  for the first deploy.

**Only our two Workers and our one domain can be changed.** The account holds other Workers, acoz.dev's among
them, so the target is checked twice:

1. *When the command starts.* `--worker` is required, with no default. Each command accepts only the names shown above
   and refuses any other. `--attach-domain` and `--domain` accept only `mandalore.acoz.dev`.
2. *Right before each request is sent*, in the HTTP client itself, on the request as built. Anything but a read must
   match a short list of methods and paths. The Worker in the path must be the one the command named, and one of our two.
   An attach is refused unless its body names our domain and `mandalore-page`, and doesn't ask to take the
   domain from another Worker. Cloudflare detaches by ID, so the client first reads that ID's
   record, and refuses unless it holds our domain on `mandalore-page`. File uploads name no Worker: they carry only the
   short-lived upload token issued for ours, never the API token. Redirects aren't followed.

`publish` refuses, before it uploads anything, when:

- the work tree has any changed or untracked file;
- `--commit` isn't the full SHA of HEAD, or HEAD isn't the tip of this repository's `main` on GitHub;
- a dated release isn't published, a date differs, or any published release has no file or no date here;
- GitHub can't be read, including when its hourly limit is used up (it prints the reset time);
- `CLOUDFLARE_API_TOKEN` or `CLOUDFLARE_ACCOUNT_ID` is missing (it names which);
- `--worker` is missing or isn't `mandalore-page`;
- the domain isn't attached and `--attach-domain mandalore.acoz.dev` wasn't given.

#### What `verify` proves

`publish` ends with the same checks. All must hold:

1. **The live files are ours.** It fetches the page and every file and compares them byte for byte with the build. For
   `robots.txt` it checks that ours is included, because Cloudflare adds its own text on this zone.
2. **A browser gets the same page.** It requests the page again with a browser's headers. The only difference allowed, here
   and in every other HTML answer, is Cloudflare's analytics script.
3. **The live page is up to date.** It reads the published releases from GitHub, drafts and prereleases left out. The page
   must name the highest version as the current release, and hold an entry with the right date for
   every published release. "Highest" is by version number, not GitHub's "latest" flag, so a 2.x release
   published after a newer 4.x one doesn't become current, but its entry must be live.
4. **The rest.** The canonical URL, 404, `http` redirect and headers.

It prints the live current version, the most recently published release, and the commit it built from. If GitHub can't be
read, it fails: it never passes on the first two checks alone. So an old checkout beside an old live page fails, since the
new release's entry is missing, and the message says that release isn't finished.

It retries for 5 minutes and needs ten good rounds in a row, which span 90 seconds. Each round asks for the page 20 more
times, on new connections: the preview showed that Cloudflare gives some requests the version before for about a minute after a
deploy. Otherwise it exits non-zero, and `publish` also prints
the previous version ID with the rollback command. It doesn't roll back by itself.

**After a rollback to an older release,** the first two checks can pass while the third can't. `rollback` then says the older page is
live and names each release that is unfinished again. It exits with a status of its own, neither success nor
failure to roll back. If GitHub can't be read, it says it couldn't check, and fails.

**The preview** gets checks 1, 2 and 4 only, as it can show a branch that isn't published. Neither `preview` nor a
rollback of the preview Worker reads GitHub.

#### Cloudflare's analytics script

Cloudflare rewrites this zone's pages today. It adds its Web Analytics script just before `</body>` of every HTML
answer, the 404 page included, unless the request says `Accept: */*`, as `curl` does. The new address gets it too.

**Changed after go-live.** This plan first said only browsers get the script, so the check allowed it only on its
browser-like request. Our other requests send no `Accept` header and get it too, so `verify` failed on the right page, and a
rerun of `publish` would have uploaded it again. The check now allows the script on every HTML answer from the
production address, whatever the request looks like. The preview's address is outside the zone, so nothing is allowed there.

**We keep it,** since today's page has it, and it is the one difference allowed. It may be present or absent. The check
allows one `<script>` in exactly that place, with no content of its own, whose source is
`https://static.cloudflareinsights.com/beacon.min.js/` and one path part, with a `sha512` integrity value and only the
attributes it has today. With that tag removed, every other byte must equal the build. The path part, the integrity value
and the settings aren't fixed, because Cloudflare changes them when it updates the script, and a fixed value would fail a good release. The
receipt records the tag as found.

#### Reruns and the credential

**A rerun with nothing new** finds the live page already equal to the build, uploads nothing,
verifies, and exits 0. A run interrupted after the deploy ends the same way. One interrupted before
it uploads again, which is harmless. If the first go-live was cut off while the address had no certificate, a rerun
uploads nothing and waits up to 30 minutes again. Just before switching, it checks that the active version is
still the one it started from, and refuses if someone else deployed.

**A run that is stopped**, or that loses Cloudflare's answer, reads the active version again. Its receipt says whether the new
version took over: yes, no or unknown. Stopping `bin/product-page` stops the program too.

**The credential** is read from the environment only. The program talks to `api.cloudflare.com`,
`api.github.com` and the page's own address, and sends the token to the first alone. Errors carry
Cloudflare's code and message, never a header, the token, the account ID or an upload token.
The receipt holds the commit, version, file hashes and Worker version IDs.

### First go-live

The reviewer does this once, after merge:

1. `publish --worker mandalore-page --commit SHA --attach-domain mandalore.acoz.dev`. It creates the production Worker with
   its `workers.dev` address off from the start, so nobody can reach it yet, and deploys the page to it.
2. The same command attaches `mandalore.acoz.dev`. Cloudflare then creates the DNS record and the
   certificate. It refuses if another Worker or DNS record already has the name.
3. It waits up to 30 minutes for the certificate, then verifies as above. A timeout changes nothing: rerun
   `verify`.
4. The reviewer runs the browser checks against the live address, then posts the receipt.
5. Only then can acoz#242 start.

**What the credential must allow.** `CLOUDFLARE_API_TOKEN` needs Workers Scripts: Edit on the one account that
`CLOUDFLARE_ACCOUNT_ID` names. Cloudflare documents that as enough to deploy, and to attach and detach a domain.
Attaching also needs the zone's ID, which the program reads from the account's existing Worker domains, not the
zone API. Attaching is untested, because I don't touch production. If Cloudflare refuses any step, the command stops
there and prints Cloudflare's error code, and the credential isn't widened to get past it. For an attach, nothing is public at that
point. The permission most likely missing is Workers Routes: Edit on the acoz.dev zone. The other way is to attach
the domain once by hand in the dashboard.

### The release procedure, before and after

**Before.** Publish the release and verify it. Record and finalize it, with a record PR. Open an issue and
PR in the acoz repository, copy the version, date and changelog there, and deploy that site. A release
could finish with "website update pending".

**After.**

1. The release-preparation PR writes the page's changelog entries in the release's own notes, undated.
2. Publish the release and verify it, as today.
3. The record PR, which already follows each release, adds `Published: DATE` and any page copy the audit
   below calls for. It merges before the release is finalized, so it says `Refs`, never `Closes`: the release tool
   refuses a closed issue. With page copy under `site/` it counts as code, and needs an approval and a
   validation receipt before it merges.
4. Run `bin/product-page publish`. It deploys the page and checks that the live page shows the new version, or the changelog
   entry for a 2.x release.
5. Record and finalize the release. This now requires a `product-page-live` result, so **a release isn't
   finished until the live page shows it**.

**What it costs:** the record PR has to merge before finalizing, so the notes link the issue rather than
the final receipt. If step 4 fails, the published release stands but stays open.

**The whole-page audit stays, and comes before the record PR merges**, because publishing deploys whatever copy
is on main. The rewritten checklist keeps every item of today's:

- supported harnesses, in the introduction, support labels, walkthrough and description together;
- setup-prompt evidence: the test scope stays in the release documentation, the removed Hyperdrive caveat isn't put
  back, and no universal testing or guarantee claim replaces it;
- prerequisites and setup routes for each supported harness;
- upgrade caveats: updater compatibility, active sessions, runtime against data migration, older readers, recovery;
- capabilities and evidence, with platform test limits and deferred features, keeping dated history as history.

The record PR states the evidence, or the reason for no change, for each item. Its reviewer checks that before merging.

**Until the first go-live is verified**, `product-page-live` is met the current way: update the acoz.dev page
through its own repository, and verify the release there. So a release can be finalized before or after go-live.

- **How to tell which case applies:** look at [#527](https://github.com/acoz-labs/mandalore/issues/527). It closes only
  when the new page is live and verified. Open means acoz.dev; closed means the new page, with step 4 above. Nothing has to be
  switched on, so no second PR.
- If the first deploy is rolled back, #527 is reopened, and the acoz.dev way applies again. acoz#242 starts only once
  #527 is closed.
- The release's entries and date go into its notes here in both cases. Otherwise the go-live itself would be refused.
- The checklist and `docs/delivery.md` both say this. The release report links the evidence for whichever page it used.

**2.x maintenance releases.** The result applies to them too. It passes when that release's changelog entry is live
on the page, though it never becomes the current version. Its notes, with entries and date, therefore also land
on main, and publishing refuses while they're missing.

The release tool can't require this through main's config alone. It reads `release_criteria` from the candidate's own
commit, and the `2.x` branch has its own `.sdlc/config.json` without the new result. So the next 2.x release's
preparation PR, which goes into `2.x` anyway, adds `product-page-live` there. The checklist and the 2.x entry in
`docs/repository.md` say so. The tool accepts results the config doesn't list, so the report can carry it regardless.
For the same reason, a main candidate cut before this PR merges isn't asked for the result.

## Files that change

New:

- `site/`: `go.mod`, the program and its tests, the page and 404 templates, stylesheet, font
  with its licence, share card (SVG and PNG), favicon and touch icon.
- `site/browser/`: the browser checks and the share-card generator, ported from the acoz repository.
  They need Playwright, pinned in a `package.json` of their own. `bin/ci` doesn't run them, and they never
  see a credential.
- `bin/product-page`.

Changed:

- `docs/releases/X.Y.Z.md`, all 38: the section above, added at the end.
- `bin/ci`: one step of its own for `site/` (format, vet, tests, a build).
- `.sdlc/config.json`: `product-page-live` joins `release_criteria`. The `2.x` branch's own copy changes with its next release.
- `docs/product-page-closeout.md`: rewritten for the new procedure under the same name, since published notes link to it.
  It has the audit, the two cases before and after go-live, and the 2.x rule.
  It keeps the still-valid rules from acoz's `docs/mandalore-releases.md`.
- `docs/delivery.md`, `docs/deployment.md`, `docs/repository.md`: the last step, the commands, the two
  variable names, rollback, and lessons. The documented `govulncheck` command gains a second run inside `site/`, which
  is a module of its own.

Not changed:

- `AGENTS.md` and `docs/operations/local-verification.md` belong to the shared template and are hash-checked,
  so the procedure goes in the repository's own files.
- The README has no link to the old page, so there is nothing to repoint.
- The old address stays in the 1.1.0, 1.2.0, 1.3.0 and 1.4.0 notes, which are dated evidence. That is an exception to
  the issue's criterion 7, which the requester has agreed to. The only other link, in the closeout checklist, is updated.
- acoz's decision record 007 stays there. It records dated permissions for that repository.

## Order of work

1. This plan, alone. Code waits for its review.
2. Move the history into the release files, with a script that compares every entry and date with the source.
3. The build, templates and files, with their tests and the `bin/ci` step.
4. The browser checks, and the comparison with the live page from a local server.
5. The GitHub check and the deploy, verify, rollback and detach commands, tested against fake servers.
6. Deploy the preview. Run the comparison and browser checks on it. Rehearse a second deploy, a rerun with
   nothing new, and a rollback there.
7. Docs, simplify, self-review with the security pass, full `bin/ci`.
8. The lead takes the preview to the requester. Merge waits for the answer.

## Risks

- **The page shows an unreleased version.** It takes a date added early *and* a wrong GitHub check. Tests
  plant each on its own.
- **The port loses or alters something.** The comparison covers every element, attribute and text node, and
  fails on any difference that isn't listed.
- **The token leaks.** Tests put known fake values in the variables and make each call fail, then search all
  output and the receipt for them.
- **A command changes another Worker, such as acoz.dev's.** Both checks above must fail for that. Tests break
  each on its own.
- **GitHub's anonymous limit** is 60 requests an hour, and release checks use many. Publishing reads the release list
  twice, before and after the deploy, in about four requests. If the limit is reached it stops, prints the reset time, and can be
  rerun after it.
- **A release with no dated notes on main stops every page publish**, a 2.x one included. That is the rule asked
  for. The refusal names the release, and the fix is a small PR.
- **A release ships while this is under way.** If it is published before this PR merges, its entries and date join
  this PR. If acoz.dev's page copy changes before go-live, the same change is made here by PR, and
  the comparison is run again before the reviewer deploys.
- **The certificate makes the hostname public** in transparency logs. That is intended.
- **Cloudflare changes what readers get.** It already adds its analytics script. Any other change fails the check.
  If Cloudflare reshapes that tag, the check fails until we allow the new form.

## Proof

**Same page.** A script used once for this move, and kept out of the repository, compares the preview with
<https://acoz.dev/projects/mandalore/> and fails on any difference not in the list above:

- every element, attribute and text node, in order, with Cloudflare's analytics script on today's page as the one
  extra element allowed. The preview's address is outside the zone, so it won't have it;
- every pixel at 320, 390, 768 and 1440 pixels wide, with any difference allowed only in the footer;
- the share card's pixels, with differences allowed only in the changed line;
- response headers. One expected difference: the new page's HTML has an `ETag`.

A copy of the old page is kept with the results, since acoz#242 removes it.

**Browser checks**, at the same five widths as today: the six anchors, each landing at its section's top;
the setup prompt byte for byte, on the page and once copied; every copy button; a refused clipboard; keyboard
order, skip link and focus outline; no JavaScript; 200% text; no sideways scrolling; no console error. Also
the canonical URL, sitemap, share card tags and 404. Only Chromium runs. Safari, Firefox and screen
readers aren't covered, as today.

**In `bin/ci`** there is no new tool: Go is already required, and the step uses no network. Tests cover:

- undated, unpublished, missing (a 2.x one too), wrongly dated, malformed and duplicate releases, and text planted in `unreleased.md`;
- the setup prompt's hash, the anchors, that no link starts with `/` except to the site's own files, and that
  removed features appear only in the changelog;
- the target checks, for `preview`, `publish`, `rollback` and `detach-domain`: `acoz-dev`, an unknown name and no name as
  the Worker, and `acoz.dev` or any other hostname as the domain. Each must send no request that changes anything. The
  same targets are also given straight to the HTTP client, past the first check, and a detach is tried on an ID whose
  record holds another domain or Worker;
- `verify` with an old checkout and an old live page, which must fail; a 2.x release published after a newer 4.x one, with
  and without its entry; GitHub unreadable; and the exit after a rollback to an older release;
- the analytics script present, absent, twice, elsewhere in the page, from another host, with content, and beside any other
  change; on the page, the 404 page, either or neither, for `verify`, a rerun of `publish` and `rollback`; and on a file that
  isn't HTML, which must fail;
- the copy warning, and both messages for a release missing here;
- each other refusal of `publish`, its rerun, a failed verification, a concurrent deploy, and rollback.

No test names the current version, so a release edits none of them.

**The reviewer exercises on the real thing:** the preview, a refused publish for each reason above, then the
go-live, a rerun that uploads nothing, and the live checks.

The lead compared all 38 dates on the page with GitHub's published, non-draft, non-prerelease releases. Every one
matches in UTC, from 1.0.0 to 4.1.0. I don't read GitHub's releases while building: the publish step's check is
tested against a fake server, and the reviewer runs it for real.

## Rollback

- **A bad page after a later deploy.** Check out the commit the earlier version was built from (it is in
  the receipt and on the Worker version), then run
  `rollback --worker mandalore-page --version ID`. Cloudflare keeps the 100 newest versions. If this
  takes the page back to an older release, the command names the newer release as unfinished again.
- **The first deploy, with no earlier version.** `detach-domain` removes the address. The old page is
  still up at acoz.dev, so readers lose nothing. The certificate stays until removed by hand, and does no harm.
- **After acoz#242 redirects the old address**, taking this one down would leave readers with nothing.
  Undo that redirect first, or fix the page forward.
- **The code and docs.** Revert the PR. No product data, schema or binary is involved. Before go-live
  this removes everything except the preview Worker, which can be deleted.

# Product-page release closeout

The release maintainer puts each stable Mandalore release on the product page,
<https://mandalore.acoz.dev>, as the last step before finalizing it. **A release
isn't finished until the live page shows it**: `product-page-live` is a release
criterion in `.sdlc/config.json`.

The page is built from this repository by `bin/product-page` (`site/`). Its
version, dates and changelog come from the last section of each
`docs/releases/X.Y.Z.md`, and nowhere else.

## Which page applies

Always this one. The old address, <https://acoz.dev/projects/mandalore/>, redirects
here. Look at [#527](https://github.com/acoz-labs/mandalore/issues/527) to see
whether the page is up:

- **Closed:** it is. Follow the steps below.
- **Reopened** after [the first publish was undone](#undo-the-first-publish): it is
  down. The page acoz.dev then shows is an old copy that stops at 4.1.0, and it
  doesn't meet `product-page-live`. Fix the cause and do steps 1 to 3. For step 4,
  run [the first publish](#the-first-publish) again, which attaches the address
  again. Until it passes, report **product published; product page pending** and
  don't finalize the release. Then close #527, and put acoz's redirect back if it
  was undone.

## Steps

1. **In the release-preparation PR,** end the release's notes with its changelog
   entries, undated:

   ```markdown
   ## On the product page

   - One line an entry, in plain text.
   ```

   Nothing may follow them. An undated release is never shown.
2. **Publish the release and verify it**, as [delivery](delivery.md) describes.
3. **In the record PR,** add the publication day in UTC under that heading, a
   blank line on each side: `Published: YYYY-MM-DD`. Make any change to the page's
   copy that the [audit](#audit-the-whole-page) calls for, and state the audit's
   result in the PR. The PR says `Refs`, never `Closes`, as the release tool
   refuses a closed issue. If it changes anything under `site/` it counts as code:
   it needs an approval and a validation receipt.
4. **After that PR merges,** publish from a clean checkout of main's tip:

   ```sh
   bin/product-page publish --worker mandalore-page --commit FULL_SHA --receipt NEW_FILE
   ```

5. **Finalize the release.** Record `product-page-live` with the receipt, then
   finalize.

If the page's copy changed, also run the [browser checks](#check-in-a-browser).

**A 2.x release** follows the same steps, with its notes on main too. The criterion
passes when its changelog entry is live, though it never becomes the current
version. The release tool reads the criteria from the candidate's own commit, so
the next 2.x preparation PR adds `product-page-live` to `.sdlc/config.json` on
the `2.x` branch.

## Audit the whole page

Publishing deploys whatever copy is on main, so this comes before the record PR
merges. State the evidence, or why nothing changes, for each item. The
reviewer checks that.

- **Every current support statement**, not only the changelog: the hero, How it
  works, What it holds, It looks after itself, What it isn't, Fair warning, the
  platform line, the five Get started steps, the setup prompt and its
  tested-harness sentence, Already on 2.x?, and the page's description. Name only
  harnesses the release's evidence shows were tested; elsewhere say "any MCP
  client".
- **Setup-prompt evidence:** its test scope stays in the release documentation.
  Don't bring back the removed Hyperdrive caveat, or replace it with a universal
  testing or guarantee claim. Native support for a harness isn't acceptance of
  the setup prompt.
- **Prerequisites and setup routes** for each supported harness: runtime,
  connection choice, guide link and fresh-session instructions. Shared steps must
  not imply that one harness is the only option.
- **Upgrade caveats:** updater compatibility, active sessions, runtime against
  data migration, older readers, withdrawal against erasure, and recovery limits.
- **Capabilities and evidence,** with platform test limits and deferred features.
  Keep dated history as history, and every past entry.
- **What a release removed** is named only in the changelog. Keep the `#story`,
  `#install`, `#hyperdrive`, `#step-by-step`, `#changelog` and `#from-2x` anchors:
  other pages link to them. `bin/ci` checks both.

## Commands

`bin/product-page` with no arguments prints them all. Each command that changes
Cloudflare names its Worker, accepts only this page's two Workers and one domain,
and writes a receipt to a new file outside the checkout.

| Command | What it does | Needs the credential |
|---|---|---|
| `build` | Writes the page to a new folder | no |
| `verify` | Checks that the live page is this checkout's and shows every published release | no |
| `preview` | Deploys to the preview Worker, which search engines are told to skip | yes |
| `publish` | Deploys to production, then verifies | yes |
| `rollback` | Puts an earlier version back on either Worker | yes |
| `detach-domain` | Takes the address down | yes |

[Deployment](deployment.md#product-page) says what the credential must allow. Bind
it to the one command, never in a file or an argument.

`publish` and `verify` compare the live files with the build byte for byte, ten
rounds in a row over 90 seconds, then compare the page's releases with GitHub's.
They fail if GitHub can't be read. `publish` can be run again at any time: it
uploads nothing when the live page is already this build.

Cloudflare adds its Web Analytics script to the page and the 404 page, for most
requests but not all. The check allows that one tag, in its known form, on any HTML
answer. If Cloudflare changes the form, the check fails until `site/live.go` allows
the new one. `robots.txt` only has to contain ours, as Cloudflare adds its own text
there. No other difference is allowed.

## The first publish

The first one also attaches the address, and waits up to 30 minutes for its
certificate:

```sh
bin/product-page publish --worker mandalore-page --commit FULL_SHA \
  --attach-domain mandalore.acoz.dev --receipt NEW_FILE
```

If it stops while waiting, run the same command again. If Cloudflare refuses a
step, it stops there and prints Cloudflare's error code: report the missing
permission, and don't widen the credential to get past it. Then run the browser
checks on the live address, post the receipt and close #527.

## Check in a browser

`site/browser` holds the checks at five widths in Chromium. `bin/ci` doesn't run
them, and they need no credential:

```sh
cd site/browser && npm ci && npx playwright install chromium
node checks.mjs https://mandalore.acoz.dev SCREENSHOT_FOLDER
node footer.mjs https://mandalore.acoz.dev
```

Each also takes a folder that `build` wrote. `node card.mjs` draws the share card
again after an edit to its SVG. Safari, Firefox and screen readers aren't covered.

## When it fails

A published release stays published: don't rebuild, retag or delete it. Report
**product published; product page pending**, and leave the release open until
`publish` passes.

- **Refused before uploading:** the message names what to fix. For a release with
  no notes or no date here, that is a small PR.
- **Deployed but not confirmed:** run `verify` again. If the page is wrong, roll
  back or fix it forward. The message gives the rollback command and the commit to
  check out.
- **Stopped, or Cloudflare's answer was lost:** the receipt's `deployed` says `yes`,
  `no` or `unknown`. Run the same command again to settle it, and keep the first
  receipt: only that one names the version before.
- **Roll back** from a checkout of the commit the earlier version was built from.
  `rollback` names that commit if another is checked out:
  `bin/product-page rollback --worker mandalore-page --version ID --receipt NEW_FILE`.
  Cloudflare keeps the 100 newest versions. Exit status 3 means the older page is
  live and lacks a published release, which is then unfinished again. The older
  checkout also checks with its own older rules. If it reports only Cloudflare's
  analytics script and main allows that form, the page is right: say so in the record.
  A checkout of `8b427bc1`, the first published commit, always ends that way: it says `/`
  and `/no-such-page` aren't its build's, each longer by the script's 367 bytes, and
  exits 1. It stops before it reads GitHub's releases, so list the published
  releases the older page lacks yourself: each is unfinished again.

### Undo the first publish

This takes the address down, so it is the last resort: prefer a rollback or a fix.
Browsers keep the old address's 301 to this one, so even in the right order some
readers will find nothing. For the same reason, **never redirect mandalore.acoz.dev to
the old address**: the two would send those browsers round in a loop.

The old address redirects here, so undo that first. Nobody has run these steps yet.

1. **Restore acoz.dev's version from before the redirect,**
   `06487a4d-6f19-47d7-8c44-16957f6958eb`. acoz's
   [runbook](https://github.com/acoz-labs/acoz/blob/main/docs/runbook.md#undoing-the-redirect-or-taking-mandaloreacozdev-down)
   has the procedure, and its
   [release evidence](https://github.com/acoz-labs/acoz/issues/242#issuecomment-8261247006)
   the command. This covers all of acoz.dev, so check first which later releases it
   would undo.
2. **Check that the old page is back,** without following redirects, and not in a
   browser, which may have kept the 301:

   ```sh
   curl -si https://acoz.dev/projects/mandalore/ | grep -Eo '^HTTP.*|<link rel="canonical"[^>]*>'
   ```

   It must show 200 and the canonical link `https://acoz.dev/projects/mandalore/`.
3. **Only then take this address down,** and reopen #527:

   ```sh
   bin/product-page detach-domain --worker mandalore-page \
     --domain mandalore.acoz.dev --receipt NEW_FILE
   ```

Step 1 is temporary: acoz's next deploy from main brings the redirect back. To make it
last, revert [acoz#244](https://github.com/acoz-labs/acoz/pull/244) there before
anything else is deployed.

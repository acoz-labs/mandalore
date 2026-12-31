// Checks the page in Chromium at five widths. Usage:
//   node checks.mjs FOLDER_OR_ADDRESS [SCREENSHOT_FOLDER]
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdirSync } from 'node:fs';
import { join } from 'node:path';
import { launch, open, releases } from './page.mjs';

const [where, shots] = process.argv.slice(2);
if (!where) throw new Error('name a built folder or an address');
if (shots) mkdirSync(shots, { recursive: true });
const { base, close } = await open(where);
const all = releases();
const current = all[0].version;
const promptSha256 = 'c676889046e35ba6df899cf4903e765371af1a49b3a6edaa7461e7b9ed43e365';
const migrate =
  'mandalore migrate from-2x --config <your config> --slug <store name> --to <new folder>\n' +
  'mandalore migrate verify <new folder>';
const anchors = ['story', 'install', 'hyperdrive', 'step-by-step', 'changelog', 'from-2x'];
const sha256 = (text) => createHash('sha256').update(text).digest('hex');
const overflows = (page) => page.evaluate(() => document.documentElement.scrollWidth > innerWidth);
const settled = (page) => page.evaluate(() => document.fonts.ready.then(() => {}));
const focused = (locator) => locator.evaluate((element) => element === document.activeElement);

async function atWidth([width, height]) {
  // Its own browser: pages of one browser share a clipboard.
  const browser = await launch();
  try {
    const context = await browser.newContext({
      viewport: { width, height },
      reducedMotion: 'reduce',
      permissions: ['clipboard-read', 'clipboard-write'],
    });
    const page = await context.newPage();
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    page.on('console', (message) => message.type() === 'error' && errors.push(message.text()));
    page.on('response', (response) => response.status() >= 400 && errors.push(`${response.status()} ${response.url()}`));
    await page.goto(base);
    await settled(page);
    for (const one of ['h1', 'main', '.hero']) assert.equal(await page.locator(one).count(), 1, one);
    assert.equal(await page.locator('#step-by-step > .step').count(), 5);
    assert.equal(await overflows(page), false, 'sideways scrolling');
    const small = await page.evaluate(() =>
      [...document.querySelectorAll('body *')]
        .filter((e) => e instanceof HTMLElement && e.checkVisibility() && !e.closest('[aria-hidden="true"], .live-announcement') &&
          [...e.childNodes].some((n) => n.nodeType === Node.TEXT_NODE && n.textContent.trim()) && parseFloat(getComputedStyle(e).fontSize) < 14)
        .map((e) => e.textContent.trim().slice(0, 60)));
    assert.deepEqual(small, [], 'text under 14px');
    const art = await page.locator('.hold-item').evaluateAll((items) => items.map((item) => {
      const svg = item.querySelector('svg.hold-art'), box = svg.getBoundingClientRect(), column = item.getBoundingClientRect();
      return svg.getAttribute('role') === 'img' && svg.getAttribute('aria-label').length > 20 && box.width > 0 && box.left >= column.left - 1 && box.right <= column.right + 1;
    }));
    assert.deepEqual(art, [true, true, true, true, true], 'the five illustrations');

    await page.keyboard.press('Tab');
    assert.ok(await focused(page.locator('.skip')), 'the skip link comes first');
    await page.keyboard.press('Enter');
    assert.equal(new URL(page.url()).hash, '#main');
    await page.locator('.release-entry h3 a').first().focus();
    await page.keyboard.press('Tab');
    await page.keyboard.press('Shift+Tab');
    assert.equal(await page.locator('.release-entry h3 a').first().evaluate((e) => getComputedStyle(e).outlineStyle), 'solid', 'focus outline');
    await Promise.all(anchors.map(async (id) => {
      const fresh = await context.newPage();
      await fresh.goto(`${base}#${id}`);
      await settled(fresh);
      await fresh.waitForTimeout(1000);
      const top = await fresh.locator(`#${id}`).evaluate((e) => e.getBoundingClientRect().top);
      assert.ok(top >= 20 && top <= 60, `#${id} lands ${Math.round(top)}px from the top`);
      await fresh.close();
    }));

    await page.bringToFront();
    const clipboard = () => page.evaluate(() => navigator.clipboard.readText());
    assert.equal(sha256(await page.locator('#setup-prompt').innerText()), promptSha256, 'the setup prompt shown');
    for (const [id, right] of [
      ['setup-prompt', (text) => sha256(text) === promptSha256],
      ['install-code', (text) => text === `sh install.sh ${current}`],
      ['download-code', (text) => text.includes(`/download/v${current}/install.sh`)],
      ['migrate-code', (text) => text === migrate],
    ]) {
      const button = page.locator(`[data-copy="${id}"]`);
      if (id === 'download-code' && !(await button.count())) {
        assert.ok(right(await page.locator(`#${id}`).innerText()), id);
        continue;
      }
      await button.click();
      assert.ok(right(await clipboard()), `copied ${id}`);
      assert.equal(await button.textContent(), 'Copied');
    }
    await page.evaluate(() => Object.defineProperty(navigator.clipboard, 'writeText', { value: async () => { throw new Error('refused'); } }));
    await page.locator('[data-copy="setup-prompt"]').click();
    await page.waitForFunction(() => /Automatic copy is unavailable/.test(document.querySelector('#copy-status').textContent));
    assert.equal(sha256(await page.evaluate(() => String(getSelection()))), promptSha256, 'a refused copy selects the text');

    assert.deepEqual((await page.locator('.release-entry h3').allTextContents()).map((t) => t.trim()), all.map((r) => `Mandalore ${r.version}`));
    assert.deepEqual(await page.locator('.release-entry time').evaluateAll((t) => t.map((e) => e.dateTime)), all.map((r) => r.date));
    assert.match(await page.locator('.release-date').first().innerText(), /Current release/);
    assert.deepEqual(errors, []);

    if (shots) {
      const name = (what) => join(shots, `${width}-${what}.png`);
      await page.goto(base);
      await settled(page);
      await page.screenshot({ path: name('top') });
      await page.locator('#install').evaluate((e) => e.scrollIntoView());
      await page.screenshot({ path: name('get-started') });
      await page.locator('footer').scrollIntoViewIfNeeded();
      await page.evaluate(() => scrollTo(0, document.documentElement.scrollHeight));
      await page.screenshot({ path: name('footer') });
    }
    const lost = await context.newPage();
    assert.equal((await lost.goto(`${base}some/deep/path`)).status(), 404);
    assert.equal(await lost.locator('h1').innerText(), '404');
    assert.equal(await overflows(lost), false);
    await settled(lost);
    if (shots) await lost.screenshot({ path: join(shots, `${width}-404.png`) });
    await lost.getByRole('link', { name: 'Go to the Mandalore page' }).click();
    assert.equal(lost.url(), base);
  } finally {
    await browser.close();
  }
}

async function plainAndLarge() {
  const browser = await launch();
  try {
    const plain = await (await browser.newContext({ javaScriptEnabled: false, viewport: { width: 320, height: 800 } })).newPage();
    await plain.goto(base);
    for (const id of anchors) assert.ok(await plain.locator(`#${id}`).isVisible(), id);
    assert.equal(await plain.locator('.copy:visible').count(), 0, 'copy buttons without JavaScript');
    assert.equal(await overflows(plain), false);
    const large = await (await browser.newContext({ viewport: { width: 1280, height: 900 } })).newPage();
    await large.goto(base);
    await large.addStyleTag({ content: 'html { font-size: 200%; }' });
    assert.equal(await overflows(large), false, '200% text');
  } finally {
    await browser.close();
  }
}

try {
  await Promise.all([...[[320, 800], [390, 844], [640, 900], [768, 1024], [1440, 1000]].map(atWidth), plainAndLarge()]);
  console.log(`The page showing ${current} passed at 320, 390, 640, 768 and 1440 px, without JavaScript and at 200% text.`);
} finally {
  close();
}

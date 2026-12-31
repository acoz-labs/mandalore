// Compares the page with the one it replaces, once for the move (#527), and
// fails on any difference the plan doesn't list. Usage:
//   node compare.mjs FOLDER_OR_ADDRESS
// Remove it, with pixelmatch and pngjs, once acoz-labs/acoz#242 redirects the old page.
import { PNG } from 'pngjs';
import pixelmatch from 'pixelmatch';
import { launch, open } from './page.mjs';

const old = 'https://acoz.dev/projects/mandalore/';
const address = 'https://mandalore.acoz.dev/';
const { base, close } = await open(process.argv[2]);

// Every element but scripts, with its attributes, text and computed styles.
const read = () => [...document.querySelectorAll('*')].filter((e) => e.tagName !== 'SCRIPT').map((e) => {
  const attributes = {};
  for (const { name, value } of e.attributes) attributes[name] = name === 'href' && typeof e.href === 'string' ? e.href : value.replace(/\s+/g, ' ');
  const styles = {};
  for (const name of e.closest('body') ? getComputedStyle(e) : []) if (!name.startsWith('--')) styles[name] = getComputedStyle(e).getPropertyValue(name);
  const text = [...e.childNodes].filter((n) => n.nodeType === Node.TEXT_NODE).map((n) => (e.closest('pre') ? n.data : n.data.replace(/\s+/g, ' ').trim())).filter(Boolean).join('|');
  return { tag: e.tagName.toLowerCase(), inHead: !!e.closest('head'), inFooter: !!e.closest('footer'), attributes, text, styles };
});

// The planned differences, applied to the old page.
const moved = (value) => value
  .replace(/^https:\/\/acoz\.dev\/projects\/mandalore\/(?=#|$)/, address)
  .replace(/^https:\/\/acoz\.dev\/(mandalore\/social\.png|favicon\.svg|apple-touch-icon\.png)$/, `${address}$1`)
  .replace(/^https:\/\/acoz\.dev\/_astro\/mandalore\.[^/]+\.css$/, `${address}mandalore.css`);
const describe = (e) => JSON.stringify([e.tag, Object.entries(e.attributes).sort(), e.text]);
const layout = /^(width|height|inline-size|block-size|perspective-origin|transform-origin|top|bottom|inset-block-.*)$/;

const browser = await launch();
const problems = [];
try {
  await Promise.all([320, 390, 768, 1440].map(async (width) => {
    const tall = 1500;
    const [was, now] = await Promise.all([old, base].map(async (url) => {
      const page = await (await browser.newContext({ viewport: { width, height: tall }, reducedMotion: 'reduce' })).newPage();
      await page.route('**/static.cloudflareinsights.com/**', (route) => route.abort());
      await page.goto(url);
      await page.evaluate(() => document.fonts.ready.then(() => {}));
      return page;
    }));
    const before = (await was.evaluate(read)).filter((e) => e.attributes.name !== 'generator');
    for (const e of before) for (const name of ['href', 'content']) if (e.attributes[name]) e.attributes[name] = moved(e.attributes[name]);
    const after = await now.evaluate(read);
    for (const e of after) if (e.attributes.href?.startsWith(base)) e.attributes.href = address + e.attributes.href.slice(base.length);
    const link = after.findIndex((e) => e.inFooter && e.text === 'by Acoz Labs' && e.attributes.href === 'https://acoz.dev/');
    if (link < 0) problems.push(`${width}px: no "by Acoz Labs" link`);
    else after.splice(link, 1);
    const credit = after.find((e) => e.inFooter && e.text.startsWith('Built by'));
    credit.text = credit.text.replace('|·|·', '|·');
    // The order of tags in the head means nothing; in the body it does.
    for (const [part, pick, order] of [['head', (e) => e.inHead, true], ['body', (e) => !e.inHead, false]]) {
      const [a, b] = [before, after].map((list) => list.filter(pick).map(describe));
      if (order) { a.sort(); b.sort(); }
      for (let i = 0; i < Math.max(a.length, b.length); i++) if (a[i] !== b[i]) { problems.push(`${width}px ${part}: ${a[i]} became ${b[i]}`); break; }
    }
    const [a, b] = [before, after].map((list) => list.filter((e) => !e.inHead));
    a.forEach((e, i) => {
      for (const name in e.styles) {
        const [x, y] = [e.styles[name], b[i]?.styles[name]];
        // The minified and plain forms of one value.
        if (x === y || layout.test(name) || (name === 'background-position' && x === '0px 0px' && y === '0% 0%')) continue;
        problems.push(`${width}px ${e.tag} ${name}: ${x} became ${y}`);
      }
    });
    // In tiles: one tall screenshot goes blank past about 16,000 pixels.
    const top = (page) => page.evaluate(() => Math.floor(document.querySelector('footer').getBoundingClientRect().top + scrollY));
    const [end, newEnd] = [await top(was), await top(now)];
    if (end !== newEnd) problems.push(`${width}px: the footer moved from ${end} to ${newEnd}`);
    let changedInFooter = 0;
    for (let y = 0; y < end + 60; y += tall) {
      const height = Math.min(tall, end + 60 - y);
      const [p, q] = await Promise.all([was, now].map(async (page) => {
        const at = await page.evaluate((y) => { scrollTo(0, y); return scrollY; }, y);
        const tile = new PNG({ width, height });
        PNG.bitblt(PNG.sync.read(await page.screenshot()), tile, 0, y - at, width, height, 0, 0);
        return tile;
      }));
      const rows = Math.min(height, Math.max(0, end - y));
      const above = pixelmatch(p.data.subarray(0, rows * width * 4), q.data.subarray(0, rows * width * 4), undefined, width, rows, { threshold: 0.05, includeAA: true });
      if (above) problems.push(`${width}px: ${above} pixels differ between ${y} and ${y + rows}`);
      changedInFooter += pixelmatch(p.data, q.data, undefined, width, height, { threshold: 0.05, includeAA: true }) - above;
    }
    // The control: the footer did change, so an equal one means nothing was compared.
    if (!changedInFooter) problems.push(`${width}px: the changed footer looked equal, so the pixels weren't compared`);
  }));
} finally {
  await browser.close();
  close();
}
if (problems.length) {
  console.error(problems.slice(0, 40).join('\n'));
  process.exit(1);
}
console.log('Same page at 320, 390, 768 and 1440 px, apart from the listed changes.');

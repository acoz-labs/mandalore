// Fails if a line of the footer starts with "·" at any width from 320 to
// 1440 px, at normal or 200% text, or if the page scrolls sideways there.
//   node footer.mjs FOLDER_OR_ADDRESS
import { launch, open } from './page.mjs';

const { base, close } = await open(process.argv[2]);
const browser = await launch();
const bad = [];
try {
  await Promise.all([100, 200].flatMap((text) => [320, 600, 880, 1160].map(async (from) => {
    const page = await browser.newPage({ viewport: { width: from, height: 900 } });
    await page.goto(base);
    if (text !== 100) await page.addStyleTag({ content: `html { font-size: ${text}%; }` });
    await page.evaluate(() => document.fonts.ready.then(() => {}));
    for (let width = from; width <= from + 280; width++) {
      await page.setViewportSize({ width, height: 900 });
      const found = await page.evaluate(() => {
        const line = document.querySelector('.site-footer p');
        const walk = document.createTreeWalker(line, NodeFilter.SHOW_TEXT);
        const marks = [];
        const range = document.createRange();
        for (let node; (node = walk.nextNode()); ) for (let i = 0; i < node.length; i++) {
          if (!node.data[i].trim()) continue;
          range.setStart(node, i);
          range.setEnd(node, i + 1);
          const { top, bottom } = range.getBoundingClientRect();
          marks.push({ dot: node.data[i] === '·', middle: (top + bottom) / 2 });
        }
        return {
          width: innerWidth,
          dots: marks.filter((m) => m.dot).length,
          starting: marks.filter((m, i) => m.dot && Math.abs(m.middle - marks[i - 1].middle) > 5).length,
          sideways: document.documentElement.scrollWidth > innerWidth,
        };
      });
      if (found.width !== width || found.dots !== 2 || found.starting || found.sideways) bad.push({ text, ...found });
    }
    await page.close();
  })));
} finally {
  await browser.close();
  close();
}
if (bad.length) {
  const say = (list) => [...new Set(list.map((b) => `${b.width}px at ${b.text}%`))].slice(0, 8).join(', ');
  console.error(`A line starts with "·" in ${bad.filter((b) => b.starting).length} cases (${say(bad.filter((b) => b.starting))}); the page scrolls sideways in ${bad.filter((b) => b.sideways).length} (${say(bad.filter((b) => b.sideways))}); ${bad.length} bad in all.`);
  process.exit(1);
}
console.log('No footer line starts with "·" and nothing scrolls sideways, at every width from 320 to 1440 px, at 100% and 200% text.');

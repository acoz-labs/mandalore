// Opens the page for the checks: a built folder, served here, or an address.
import { createServer } from 'node:http';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { extname, join, normalize } from 'node:path';
import { chromium } from 'playwright';

const types = {
  '.html': 'text/html', '.css': 'text/css', '.svg': 'image/svg+xml', '.png': 'image/png',
  '.ttf': 'font/ttf', '.txt': 'text/plain', '.xml': 'application/xml',
};

/** The page's address with a final slash, and how to stop serving it. */
export async function open(where) {
  if (/^https?:\/\//.test(where)) return { base: where.replace(/\/*$/, '/'), close() {} };
  if (!existsSync(join(where, 'index.html'))) throw new Error(`${where} isn't a built page or an address`);
  const server = createServer((request, response) => {
    const path = normalize(new URL(request.url, 'http://x').pathname);
    let file = join(where, path === '/' ? 'index.html' : path);
    const found = existsSync(file) && extname(file) in types;
    if (!found) file = join(where, '404.html');
    response.writeHead(found ? 200 : 404, { 'Content-Type': types[extname(file)] });
    response.end(readFileSync(file));
  });
  await new Promise((ready) => server.listen(0, '127.0.0.1', ready));
  return { base: `http://127.0.0.1:${server.address().port}/`, close: () => server.close() };
}

// CHROMIUM names another browser than the one Playwright installs.
export const launch = () => chromium.launch({ executablePath: process.env.CHROMIUM || undefined });

/** The dated releases, newest first, read from the notes as the page's own build does. */
export function releases() {
  const dir = new URL('../../docs/releases/', import.meta.url);
  const number = (v) => v.split('.').map(Number);
  return readdirSync(dir)
    .filter((name) => /^\d+\.\d+\.\d+\.md$/.test(name))
    .map((name) => ({ version: name.slice(0, -3), date: /\n## On the product page\n\nPublished: (\S+)\n/.exec(readFileSync(new URL(name, dir), 'utf8'))?.[1] }))
    .filter(({ date }) => date)
    .sort((a, b) => { const [x, y] = [number(a.version), number(b.version)]; return y[0] - x[0] || y[1] - x[1] || y[2] - x[2]; });
}

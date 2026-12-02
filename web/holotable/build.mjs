// Bundles the page's board module (board.jsx) with Excalidraw, React and
// React DOM into one script with no code splitting, and copies
// Excalidraw's stylesheet and fonts beside it (bin/vendor-holotable runs
// this; docs/development.md). Three changes to Excalidraw's own code, each
// checked to apply exactly once, so a new version that moves them fails
// the build instead of shipping without them:
//   - fonts: Excalidraw appends a public CDN after EXCALIDRAW_ASSET_PATH
//     as a font fallback; the bundle drops it, so fonts load only from
//     the server.
//   - the font-subsetting worker (used on export) is never started: its
//     module reports no worker URL, and Excalidraw subsets on the page's
//     own thread instead, so the page policy needs no worker-src.
//   - Mermaid import (its own large dependency) and every language but
//     English are left out; the board runs in English.
import * as esbuild from "esbuild";
import { cpSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const out = process.argv[2];
if (!out) throw new Error("usage: build.mjs <output directory>");
const prod = join(here, "node_modules/@excalidraw/excalidraw/dist/prod");

const patches = [
  { file: /chunk-K2UTITRG\.js$/, from: "return r.push(new URL(n,jn.ASSETS_FALLBACK_URL)),r", to: "return r" },
  { file: /subset-worker\.chunk\.js$/, from: "var s=import.meta.url?new URL(import.meta.url):void 0;", to: "var s=void 0;" },
];
const applied = new Map();

const excalidraw = {
  name: "mandalore-excalidraw",
  setup(build) {
    build.onResolve({ filter: /^@excalidraw\/mermaid-to-excalidraw$/ }, () => ({ path: "mermaid", namespace: "stub" }));
    build.onResolve({ filter: /^\.\/locales\// }, (a) =>
      /\/locales\/(en|percentages)-[A-Z0-9]+\.js$/.test(a.path) ? undefined : { path: a.path, namespace: "stub" });
    build.onLoad({ filter: /.*/, namespace: "stub" }, (a) => ({
      contents: a.path === "mermaid"
        ? "export const parseMermaidToExcalidraw = () => Promise.reject(new Error('Mermaid import is not part of this build'));"
        : "export default {};",
      loader: "js",
    }));
    build.onLoad({ filter: /@excalidraw[\\/]excalidraw[\\/]dist[\\/]prod[\\/].*\.js$/ }, (a) => {
      let text = readFileSync(a.path, "utf8");
      for (const p of patches) {
        if (!p.file.test(a.path)) continue;
        const n = text.split(p.from).length - 1;
        if (n !== 1) throw new Error(`${a.path}: expected one "${p.from}", found ${n}`);
        text = text.replace(p.from, p.to);
        applied.set(p.from, true);
      }
      return { contents: text, loader: "js" };
    });
  },
};

rmSync(out, { recursive: true, force: true });
mkdirSync(out, { recursive: true });
await esbuild.build({
  entryPoints: [join(here, "board.jsx")],
  outfile: join(out, "board.js"),
  bundle: true,
  format: "iife",
  splitting: false,
  minify: true,
  legalComments: "none",
  target: "es2020",
  conditions: ["production"],
  define: { "process.env.NODE_ENV": '"production"', "process.env.IS_PREACT": '"false"', "import.meta.env": "{}" },
  jsx: "automatic",
  charset: "utf8",
  logLevel: "warning",
  plugins: [excalidraw],
});
for (const p of patches) if (!applied.get(p.from)) throw new Error(`patch not applied: ${p.from}`);
cpSync(join(prod, "index.css"), join(out, "excalidraw.css"));
cpSync(join(prod, "fonts"), join(out, "fonts"), { recursive: true });
writeFileSync(join(out, "VERSION.json"), JSON.stringify({ excalidraw: JSON.parse(readFileSync(join(prod, "../../package.json"))).version,
  react: JSON.parse(readFileSync(join(here, "node_modules/react/package.json"))).version }) + "\n");

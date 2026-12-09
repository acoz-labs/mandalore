// Bundles the page's board module (board.jsx) with Excalidraw, React and
// React DOM into one script with no code splitting, and copies
// Excalidraw's stylesheet and fonts beside it (bin/vendor-holotable runs
// this; docs/development.md). Changes to Excalidraw's own code, each
// checked to apply exactly once, so a new version that moves them fails
// the build instead of shipping without them:
//   - fonts: Excalidraw appends a public CDN after EXCALIDRAW_ASSET_PATH
//     as a font fallback; the bundle drops it, so fonts load only from
//     the server.
//   - the font-subsetting worker (used on export) is never started: its
//     module reports no worker URL, and Excalidraw subsets on the page's
//     own thread instead, so the page policy needs no worker-src.
//   - the image resizer (pica, when the owner inserts an image) runs as
//     plain script on the page's thread: never WebAssembly and never a
//     worker, in Excalidraw's call and in pica's own defaults (both copies
//     of pica the bundle holds), so the policy needs neither
//     'wasm-unsafe-eval' nor worker-src.
//   - the library keeps only the browser's own items (#419): "Browse
//     libraries" (a link to Excalidraw's public library site carrying the
//     page's origin and path) renders nothing, and "Publish library" (which
//     posts items to Excalidraw's library backend) is never offered.
//     Excalidraw 0.18.1 has no option for either.
//   - Mermaid import (its own large dependency) and every language but
//     English are left out; the board runs in English.
//   - the toolbar's "more tools" menu has no "Web Embed" (embeds are
//     refused) and no "Mermaid to Excalidraw" (its import is left out),
//     nor the "Generate" heading that only Mermaid stood under (#425).
//     Both entries carry data-testid "toolbar-embeddable" in 0.18.1; the
//     command palette's Mermaid entry is already off with aiEnabled.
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
  { file: /chunk-K2UTITRG\.js$/, from: 'n({features:["js","wasm"]})', to: 'n({features:["js"]})' },
  { file: /pica[\\/]dist[\\/]pica\.js$/, from: "features: ['js', 'wasm', 'ww'],", to: "features: ['js']," },
  { file: /image-blob-reduce[\\/]dist[\\/]image-blob-reduce\.esm\.mjs$/, from: "features: ['js', 'wasm', 'ww'],", to: "features: ['js']," },
  { file: /prod[\\/]index\.js$/, from: 'return eS("a",{className:"library-menu-browse-button"', to: 'return null;eS("a",{className:"library-menu-browse-button"' },
  { file: /prod[\\/]index\.js$/, from: "h&&Mt(Ce.Item,{icon:Cb,onSelect:()=>T(!0)", to: "!1&&Mt(Ce.Item,{icon:Cb,onSelect:()=>T(!0)" },
  { file: /prod[\\/]index\.js$/, from: 'Me(Ce.Item,{onSelect:()=>t.setActiveTool({type:"embeddable"})', to: '!1&&Me(Ce.Item,{onSelect:()=>t.setActiveTool({type:"embeddable"})' },
  { file: /prod[\\/]index\.js$/, from: 'Me(Ce.Item,{onSelect:()=>t.setOpenDialog({name:"ttd",tab:"mermaid"})', to: '!1&&Me(Ce.Item,{onSelect:()=>t.setOpenDialog({name:"ttd",tab:"mermaid"})' },
  { file: /prod[\\/]index\.js$/, from: 'Me("div",{style:{margin:"6px 0",fontSize:14,fontWeight:600},children:"Generate"})', to: '!1&&Me("div",{style:{margin:"6px 0",fontSize:14,fontWeight:600},children:"Generate"})' },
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
    build.onLoad({ filter: /(@excalidraw[\\/]excalidraw[\\/]dist[\\/]prod[\\/].*\.js|pica[\\/]dist[\\/]pica\.js|image-blob-reduce[\\/]dist[\\/]image-blob-reduce\.esm\.mjs)$/ }, (a) => {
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
const result = await esbuild.build({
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
  metafile: true,
});
// The packages bundled, with their licences, for NOTICE (bin/vendor-holotable
// prints them; a licence outside this list stops the build for review).
const licences = new Set(["MIT", "ISC", "Apache-2.0", "BSD-2-Clause", "BSD-3-Clause", "(MIT AND Zlib)", "0BSD", "CC0-1.0"]);
const bundled = new Map();
const review = [];
for (const input of Object.keys(result.metafile.inputs)) {
  const m = input.match(/node_modules\/((?:@[^/]+\/)?[^/]+)\//g);
  if (!m) continue;
  const name = m[m.length - 1].slice("node_modules/".length, -1);
  const dir = join(process.cwd(), input.slice(0, input.lastIndexOf(m[m.length - 1]) + m[m.length - 1].length));
  const pkg = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"));
  // An old package names its licence in a "licenses" list.
  const licence = pkg.license || (pkg.licenses || []).map((l) => l.type).join(" AND ");
  bundled.set(name, `${name} ${pkg.version} ${licence}`);
  if (!licences.has(licence)) review.push(`${name}: ${licence}`);
}
if (review.length) throw new Error("licences to review: " + review.join(", "));
console.log("bundled:\n" + [...bundled.values()].sort().join("\n"));
for (const p of patches) if (!applied.get(p.from)) throw new Error(`patch not applied: ${p.from}`);
cpSync(join(prod, "index.css"), join(out, "excalidraw.css"));
cpSync(join(prod, "fonts"), join(out, "fonts"), { recursive: true });
writeFileSync(join(out, "VERSION.json"), JSON.stringify({ excalidraw: JSON.parse(readFileSync(join(prod, "../../package.json"))).version,
  react: JSON.parse(readFileSync(join(here, "node_modules/react/package.json"))).version }) + "\n");

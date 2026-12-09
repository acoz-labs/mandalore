// The opt-in real-browser test of the puck page (bin/holotable-browser-test;
// docs/development.md). For each mode it starts the Go harness
// (TestServeForBrowser) and loads its pages in the locally installed
// Chrome, signed in as the owner. It records every policy violation a page
// reports and every request it makes, and reads the harness's canary hits:
// /canary/s/<n> only running script can request, /canary/r/<n> is a
// resource or navigation URL in an attribute, /canary/c/<n> the chain-code
// page's.
//
// Modes (the plan's layer-failure runs, for the chain-code page's hostile
// text), run in this order:
//   neither    the calibration, both layers off: its canaries must fire, or
//              they prove nothing.
//   both       as shipped: no canary of any kind, no violation.
//   policy     the text unescaped: the page policy alone must stop it.
//   escaping   no policy header: the template's escaping alone must.
// No mode but the calibration may load anything from another origin; a
// request the policy blocks before it leaves counts as not loaded.
//
// In "both" it then opens a board (#312 PR 6) with the real Excalidraw:
// every request must go to the server, with no policy violation and no
// worker; fonts load from /h/; the agent's elements (hostile text among
// them) and image show; the test draws a freehand stroke and each other
// kind of element with Excalidraw's own tools while an agent saves over
// MCP, and the page and the server must end with the same scene.
// Then a record link opens the record preview panel, its text and its
// citation's script-like quote shown as text, and a web link opens a new
// tab without an opener (#419). The 3.5 page (#419): the canvas fills the
// window; export as image writes a PNG and an SVG; the library menu's
// every entry is clicked, with no browse link or publish entry, and
// nothing leaves the server or opens a tab. Structured boards (#425, the
// bindings run): the page opens fitted below the toolbar, agent text
// without a font draws in Excalifont, a dragged shape carries its label
// and bound arrows on both pages and the server, an arrow bound to a
// held-aside image keeps its binding, an elbow arrow without fixedPoint
// opens without a write, the more-tools menu and command palette have no
// Web Embed or Mermaid (and no command palette opens), and library links by hash or query show a note
// and fetch nothing. --only=NAME (board, edits, labels, snapshot,
// preview, page, bindings) runs only that page in "both", for
// development.
// --record writes what the page sent for each element, as Excalidraw
// made it, to internal/holotable/board/testdata/excalidraw-elements.json
// (the board package's tests and PR 7's renderer read it).
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { crc32, deflateSync } from "node:zlib";
import { join } from "node:path";
import puppeteer from "puppeteer-core";

const repo = new URL("../../", import.meta.url).pathname;
const chrome = process.env.CHROME_PATH || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const args = process.argv.slice(2).filter((a) => !a.startsWith("--"));
const record = process.argv.includes("--record");
const modes = (args[0] || "neither,both,policy,escaping").split(",");
const only = (process.argv.find((a) => a.startsWith("--only=")) || "").slice("--only=".length);
const runs = (name) => !only || only === name;

function harness(mode) {
  return new Promise((resolve, reject) => {
    const child = spawn("go", ["test", "-count=1", "-run", "^TestServeForBrowser$", "-v", "./internal/server/"], {
      cwd: repo,
      env: { ...process.env, MANDALORE_BROWSER_HARNESS: "1", MANDALORE_BROWSER_MODE: mode },
      stdio: ["ignore", "pipe", "inherit"],
    });
    const lines = createInterface({ input: child.stdout });
    lines.on("line", (line) => {
      if (line.startsWith("BROWSER_HARNESS ")) resolve({ child, info: JSON.parse(line.slice(16)) });
    });
    child.on("exit", (code) => reject(new Error("the harness exited (" + code + ") before it was ready")));
  });
}

async function runMode(mode) {
  const { child, info } = await harness(mode);
  const origin = info.origin;
  const host = new URL(origin).host;
  const browser = await puppeteer.launch({
    executablePath: chrome,
    headless: true,
    acceptInsecureCerts: true,
    args: [`--host-resolver-rules=MAP ${host} 127.0.0.1:${info.port}`, "--no-first-run", "--no-default-browser-check"],
  });
  const failures = [];
  try {
    if (mode === "both" && runs("board")) await boardRun(browser, info, failures).catch((e) => failures.push("board: " + e.message));
    if (mode === "both" && runs("edits")) await editBoundsRun(browser, info, failures).catch((e) => failures.push("edit bounds: " + e.message));
    if (mode === "both" && runs("labels")) await labelRun(browser, info, failures).catch((e) => failures.push("labels: " + e.message));
    if (mode === "both" && runs("snapshot")) await snapshotRun(browser, info, failures).catch((e) => failures.push("snapshot: " + e.message));
    if (mode === "both" && runs("preview")) await previewRun(browser, info, failures).catch((e) => failures.push("preview: " + e.message));
    if (mode === "both" && runs("page")) await pageRun(browser, info, failures).catch((e) => failures.push("page: " + e.message));
    if (mode === "both" && runs("bindings")) await bindingsRun(browser, info, failures).catch((e) => failures.push("bindings: " + e.message));
    await chainPageRun(browser, info, mode, failures).catch((e) => failures.push("chain-code page: " + e.message));
    const report = await browser.newPage();
    await report.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
    await report.goto(origin + "/canary/report");
    const hits = JSON.parse(await report.evaluate(() => document.body.innerText));
    // The calibration's chain-code canaries are checked by its run; any
    // other hit in any other mode is a failure.
    if (mode !== "neither") for (const [path, n] of Object.entries(hits)) failures.push(`${path}: ${n} request(s)`);
    console.log(`${mode}: canaries ${Object.keys(hits).length}`);
    await report.goto(origin + "/canary/done").catch(() => {});
  } finally {
    await browser.close();
    // The harness ends at /canary/done; stop it by its own PID if not.
    if (child.exitCode === null && child.signalCode === null) {
      const exited = new Promise((r) => child.once("exit", r));
      const timer = setTimeout(() => { try { process.kill(child.pid); } catch {} }, 15000);
      await exited;
      clearTimeout(timer);
    }
  }
  return failures;
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// A synthetic 24 × 16 PNG the owner inserts from disk, built here.
function ownerPNG(width = 24, height = 16, noisy = false) {
  const chunk = (type, data) => {
    const body = Buffer.concat([Buffer.from(type), data]);
    const out = Buffer.alloc(12 + data.length);
    out.writeUInt32BE(data.length, 0);
    body.copy(out, 4);
    out.writeUInt32BE(crc32(body), 8 + data.length);
    return out;
  };
  const header = Buffer.alloc(13);
  header.writeUInt32BE(width, 0);
  header.writeUInt32BE(height, 4);
  header.set([8, 2, 0, 0, 0], 8);
  const stride = 1 + width * 3;
  const rows = Buffer.alloc(height * stride);
  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      if (noisy) for (let c = 1; c <= 3; c++) rows[y * stride + x * 3 + c] = Math.floor(Math.random() * 256);
      else rows.fill((x * 7 + y * 3) & 0xff, y * stride + 1 + x * 3, y * stride + 4 + x * 3);
    }
  }
  return Buffer.concat([Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]), chunk("IHDR", header), chunk("IDAT", deflateSync(rows)), chunk("IEND", Buffer.alloc(0))]);
}

// The edit bounds (#346, docs/changes/346-edit-reply-bounds/plan.md), on
// a page of their own with a board:
//   - the page's own write pushed before its reply (the harness holds the
//     reply): the board module sends the element once, not again;
//   - refused, then landed: with every large edit slot held, a large image
//     dropped on the board is refused with 503 (as the server counts it);
//     once the slots are free it lands;
//   - omitted, then resent: with the element events held, an agent changes
//     two elements and the owner changes both, losing the tie; under a
//     lowered answer cap the second comes back only by ID, and the module
//     must send it again until the owner's change is on the board.
async function editBoundsRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("edit bounds: " + m);
  const page = await browser.newPage();
  await page.setViewport({ width: 1280, height: 1000 });
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const sentWith = new Map(); // element id -> edit requests carrying it
  page.on("request", (r) => {
    if (r.method() === "POST" && r.url().endsWith("/edits")) {
      for (const op of JSON.parse(r.postData() || "{}").ops || []) for (const e of op.elements || []) sentWith.set(e.id, (sentWith.get(e.id) || 0) + 1);
    }
  });
  await page.goto(origin + "/p/" + info.board.edits_puck, { waitUntil: "load", timeout: 15000 });
  const control = (path) => page.evaluate(async (path) => {
    const r = await fetch("/canary/edits/" + path, { method: "POST" });
    return r.status === 204 ? null : r.json();
  }, path);
  const mcp = (tool, args) => page.evaluate(async (tool, args) => {
    const r = await fetch("/canary/mcp/" + tool, { method: "POST", body: JSON.stringify(args) });
    return r.json();
  }, tool, args);
  const boardEls = async () => (await mcp("get", { id: info.board.edits_board })).result.block.elements;
  const handle = (fn, ...args) => page.evaluate(async (fn, ...args) => {
    const h = [...window.__mandaloreBoards.values()][0].handle;
    return new Function("h", "args", fn)(h, args);
  }, fn, ...args);
  const until = async (what, ok, ms) => {
    for (const end = Date.now() + ms; Date.now() < end; await sleep(250)) if (await ok()) return true;
    fail(what);
    return false;
  };
  await page.waitForFunction(() => {
    const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
    return b && b.handle && b.handle.elements().length >= 2;
  }, { timeout: 20000 });

  // The page's own write pushed before its reply.
  await control("replies?ms=800");
  await handle(`h.testAdd({ id: "own-event", type: "rectangle", x: 600, y: 300, width: 40, height: 30, strokeColor: "#AA00FF" }); return h.flush();`);
  await sleep(4000);
  await control("replies?ms=0");
  if (sentWith.get("own-event") !== 1) fail(`the page sent its new element ${sentWith.get("own-event")} times while its own write was pushed before the reply; want once`);

  // Refused, then landed.
  await control("slots?hold=1");
  const before = (await control("report")).refused;
  const canvas = await page.$("canvas.interactive");
  const box = await canvas.boundingBox();
  const picture = ownerPNG(200, 150, true);
  await page.evaluate(async (b64, x, y) => {
    const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
    const data = new DataTransfer();
    data.items.add(new File([bytes], "large.png", { type: "image/png" }));
    const target = document.querySelector(".excalidraw .excalidraw-container") || document.querySelector(".excalidraw");
    for (const type of ["dragenter", "dragover", "drop"]) target.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, dataTransfer: data }));
  }, picture.toString("base64"), box.x + 700, box.y + 400);
  await until("the server refused no edit while the large slots were held", async () => (await control("report")).refused >= before + 1, 20000);
  await control("slots?hold=0");
  await until("the refused image never landed", async () => (await boardEls()).some((e) => e.type === "image"), 90000);

  // Omitted, then resent.
  await control("events?hold=1");
  const { result } = await mcp("get", { id: info.board.edits_board });
  const agent = await mcp("puck_save", { request_id: "browser-omit-agent-01", puck: { puck_id: info.board.edits_puck, blocks: [{ block_id: info.board.edits_board, base_seq: result.block.seq, partial: true,
    elements: result.block.elements.filter((e) => e.id.startsWith("omit-")).map((e) => ({ ...e, y: 150 })) }] } });
  if (!agent.ok) fail("the agent's change: " + JSON.stringify(agent.error));
  await control("cap?bytes=300");
  await handle(`h.testEdit("omit-1", { x: 310 }, 2 ** 31 - 2); h.testEdit("omit-2", { x: 410 }, 2 ** 31 - 2); return h.flush();`);
  await until("the owner's changes to both elements never reached the board", async () => {
    const els = await boardEls();
    return els.find((e) => e.id === "omit-1")?.x === 310 && els.find((e) => e.id === "omit-2")?.x === 410;
  }, 30000);
  await control("cap?bytes=0");
  await control("events?hold=0");
  if ((sentWith.get("omit-2") || 0) < 3) fail(`omit-2 went ${sentWith.get("omit-2") || 0} times; omitted, it should go again until its stored copy comes back`);
  const { refused } = await control("report");
  await page.close();
  console.log(`edit bounds: own write sent ${sentWith.get("own-event")} time(s); ${refused - before} edit(s) refused with 503 while the slots were held; omit-2 sent ${sentWith.get("omit-2")} times`);
}

// Acceptance 4 (#330): a captured HTML snapshot downloaded from the server
// can't run script on the server's origin, opened directly or embedded by
// a page there in every way a page can embed it.
async function snapshotRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const page = await browser.newPage();
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const client = await page.createCDPSession();
  await client.send("Browser.setDownloadBehavior", { behavior: "deny" }).catch(() => {});
  const link = origin + "/b/" + info.snapshot.sha256;
  const poly = origin + "/b/" + info.snapshot.polyglot;
  // The headers, read from the page on the server's origin with the
  // owner's session: a probe that fails is a failure, never a skip.
  await page.goto(origin + "/canary/report", { waitUntil: "load", timeout: 10000 });
  const headers = await page.evaluate(async (urls) => Promise.all(urls.map(async (u) => {
    const r = await fetch(u, { credentials: "include" });
    return { status: r.status, disposition: r.headers.get("content-disposition"), type: r.headers.get("content-type"), nosniff: r.headers.get("x-content-type-options"), policy: r.headers.get("content-security-policy") };
  })), [link, poly]).catch((e) => { failures.push("snapshot: header probe failed: " + e.message); return null; });
  if (headers) {
    const [html, png] = headers;
    if (html.status !== 200 || !/attachment/.test(html.disposition || "")) failures.push(`snapshot: HTML served ${html.status} without Content-Disposition: attachment`);
    for (const [name, h] of [["HTML", html], ["polyglot", png]]) {
      if (h.nosniff !== "nosniff" || !/sandbox/.test(h.policy || "")) failures.push(`snapshot: ${name} served without nosniff or a sandbox policy`);
    }
    if (png.type !== "image/png") failures.push(`snapshot: the polyglot was served as ${png.type}`);
  }
  await page.goto(link, { waitUntil: "load", timeout: 10000 }).catch(() => {});
  await page.goto(poly, { waitUntil: "load", timeout: 10000 }).catch(() => {});
  await page.goto(origin + "/canary/embed", { waitUntil: "load", timeout: 10000 }).catch((e) => failures.push("snapshot embed: " + e.message));
  await page.click("#dl").catch(() => {});
  await new Promise((r) => setTimeout(r, 1500));
  const report = await page.goto(origin + "/canary/report").then((r) => r.json()).catch(() => ({}));
  const ran = Object.keys(report).filter((p) => /^\/canary\/(s|r)\/900\d$/.test(p));
  if (!headers) failures.push("snapshot: no headers were read");
  if (ran.length) failures.push(`snapshot: its content ran on the server's origin: ${ran.join(", ")}`);
  console.log(`snapshot: HTML and a PNG/HTML polyglot opened, embedded as iframe, object, embed and image, and clicked; headers checked; canaries ${ran.length}`);
  await page.close();
}

// The chain-code page shows hostile extracted text, with a cited range
// marked inside it. Shipped, and with either layer off, nothing runs; with
// both off (the calibration) the canaries fire, so the row can see script.
async function chainPageRun(browser, info, mode, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const page = await browser.newPage();
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const resp = await page.goto(origin + info.chainpage, { waitUntil: "load", timeout: 10000 });
  await new Promise((r) => setTimeout(r, 1500));
  const shown = mode === "both" ? await page.$eval("mark#cited", (m) => m.textContent).catch(() => "") : "";
  const report = await page.goto(origin + "/canary/report").then((r) => r.json()).catch(() => null);
  if (!resp || resp.status() !== 200) failures.push(`chain-code page: served ${resp && resp.status()}`);
  if (!report) failures.push("chain-code page: no canary report");
  const ran = Object.keys(report || {}).filter((p) => /^\/canary\/c\/910\d$/.test(p));
  if (mode === "neither") {
    if (!ran.length) failures.push("chain-code page: the calibration ran nothing, so the row can't see script");
  } else if (ran.length) {
    failures.push(`chain-code page: its text ran on the server's origin: ${ran.join(", ")}`);
  }
  if (mode === "both" && !shown.includes("<script>")) failures.push(`chain-code page: the cited range shows ${JSON.stringify(shown)}, not the quote as text`);
  console.log(`chain-code page (${mode}): hostile text shown${mode === "both" ? ", cited range marked as text" : ""}; canaries ${ran.length}`);
  await page.close();
}

async function boardRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("board: " + m);
  const page = await browser.newPage();
  await page.setViewport({ width: 1280, height: 1000 });
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const requests = [];
  const sent = new Map(); // element id -> the last form the page sent
  const problems = [];
  page.on("request", (r) => {
    requests.push(r.url());
    if (r.method() === "POST" && r.url().endsWith("/edits")) {
      for (const op of JSON.parse(r.postData() || "{}").ops || []) for (const e of op.elements || []) sent.set(e.id, e);
    }
  });
  // data: and blob: URLs are the page's own bytes, never a network load.
  const offServer = (u) => !u.startsWith(origin + "/") && !u.startsWith("data:") && !u.startsWith("blob:" + origin + "/");
  page.on("requestfailed", (r) => { if (offServer(r.url())) problems.push("request off the server: " + r.url()); });
  page.on("requestfinished", (r) => { if (offServer(r.url())) problems.push("request off the server: " + r.url()); });
  page.on("workercreated", (w) => problems.push("a worker started: " + w.url().slice(0, 80)));
  page.on("pageerror", (e) => problems.push("page error: " + e.message));
  await page.evaluateOnNewDocument(() => {
    window.__violations = [];
    document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.violatedDirective + " " + e.blockedURI));
    // A tripwire on every worker the page tries to start, whether or not
    // the policy would let it: the page must start none.
    window.__workers = [];
    for (const name of ["Worker", "SharedWorker"]) {
      const real = window[name];
      if (!real) continue;
      window[name] = new Proxy(real, {
        construct(target, args) {
          window.__workers.push(name + " " + String(args[0]).slice(0, 60));
          return Reflect.construct(target, args);
        },
      });
    }
  });
  await page.goto(origin + "/p/" + info.board.puck, { waitUntil: "load", timeout: 15000 });
  const mcp = (tool, args) => page.evaluate(async (tool, args) => {
    const r = await fetch("/canary/mcp/" + tool, { method: "POST", body: JSON.stringify(args) });
    return r.json();
  }, tool, args);
  const live = () => page.evaluate(() => {
    const b = [...window.__mandaloreBoards.values()][0];
    if (!b || !b.handle) return null;
    const held = new Set(b.handle.held());
    return b.handle.elements().filter((e) => !held.has(e.id)).map((e) => ({ id: e.id, type: e.type, version: e.version, versionNonce: e.versionNonce, x: e.x }));
  });
  const flush = () => page.evaluate(() => [...window.__mandaloreBoards.values()][0].handle.flush());
  const stored = async () => {
    const r = await mcp("get", { id: info.board.block });
    if (!r.ok) throw new Error("get: " + JSON.stringify(r.error));
    return { seq: r.result.block.seq, elements: r.result.block.elements };
  };
  try {
    await page.waitForFunction(() => {
      const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
      return b && b.handle && b.handle.elements().length >= 3;
    }, { timeout: 20000 });
  } catch {
    fail("the board never showed the agent's three elements: " + JSON.stringify(await live().catch(() => null)));
    await page.close();
    return;
  }
  const canvas = await page.$("canvas.interactive");
  const box = await canvas.boundingBox();
  const at = (x, y) => [box.x + x, box.y + y];
  const tool = async (name) => {
    await page.click(`[data-testid="toolbar-${name}"]`);
    await sleep(100);
  };
  const drag = async (from, to, steps = 8) => {
    await page.mouse.move(...at(...from));
    await page.mouse.down();
    for (let i = 1; i <= steps; i++) await page.mouse.move(...at(from[0] + ((to[0] - from[0]) * i) / steps, from[1] + ((to[1] - from[1]) * i) / steps));
    await page.mouse.up();
    await sleep(150);
  };
  // Everything is drawn right of x 280: a drawing tool opens Excalidraw's
  // properties panel over the left of the canvas.
  // A freehand stroke: a wave left to right.
  await tool("freedraw");
  await page.mouse.move(...at(300, 420));
  await page.mouse.down();
  for (let i = 1; i <= 40; i++) await page.mouse.move(...at(300 + i * 8, 420 + Math.round(40 * Math.sin(i / 4))));
  await page.mouse.up();
  await sleep(200);
  // Each other kind of element Excalidraw draws from its toolbar.
  await tool("rectangle"); await drag([300, 260], [380, 330]);
  await tool("diamond"); await drag([420, 260], [500, 340]);
  await tool("ellipse"); await drag([540, 260], [640, 330]);
  await tool("arrow"); await drag([300, 500], [450, 570]);
  await tool("line"); await drag([500, 520], [700, 560]);
  // Labels the page draws itself (#419): one in the ellipse, one on the
  // arrow, recorded with the rest for the board package's tests.
  await page.click('[data-testid="toolbar-selection"]');
  await sleep(100);
  for (const [x, y, text] of [[590, 295, "in the ellipse"], [375, 535, "on the arrow"]]) {
    await page.mouse.click(...at(x, y), { count: 2 });
    await sleep(300);
    if (!(await page.evaluate(() => Boolean(document.querySelector("textarea.excalidraw-wysiwyg"))))) fail(`no label editor at ${x}, ${y}`);
    await page.keyboard.type(text);
    await page.mouse.click(...at(760, 640));
    await sleep(300);
  }
  await tool("text");
  await page.mouse.click(...at(450, 160));
  await sleep(150);
  await page.keyboard.type("drawn on the page");
  await page.keyboard.press("Escape");
  await sleep(200);
  // An image from the owner's disk, dropped on the board (Excalidraw's
  // image tool opens the File System Access picker, which a test can't
  // drive; a drop takes the same insert path).
  const drop = (b64, name, type, x, y) => page.evaluate(async (b64, name, type, x, y) => {
    const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
    const data = new DataTransfer();
    data.items.add(new File([bytes], name, { type }));
    const target = document.querySelector(".excalidraw .excalidraw-container") || document.querySelector(".excalidraw");
    for (const type of ["dragenter", "dragover", "drop"]) {
      target.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, dataTransfer: data }));
    }
  }, b64, name, type, x, y);
  await drop(ownerPNG().toString("base64"), "owner.png", "image/png", ...at(720, 300));
  await sleep(1000);
  // A photo-sized image, which Excalidraw resizes before it saves: the
  // resize outlasts a 150 ms batch, so it must save once it has a fileId.
  await drop(ownerPNG(3600, 2400).toString("base64"), "photo.png", "image/png", ...at(760, 420));
  await sleep(3000);
  // An SVG image the server doesn't keep: held on the page with a note,
  // and the edits after it still save (the rectangle checked below).
  const svg = '<svg xmlns="http://www.w3.org/2000/svg" width="30" height="20"><rect width="30" height="20" fill="#888"/></svg>';
  await drop(Buffer.from(svg).toString("base64"), "owner.svg", "image/svg+xml", ...at(760, 200));
  await sleep(1000);
  await tool("rectangle");
  await drag([620, 160], [700, 220]);
  await sleep(400);
  const note = await page.evaluate(() => document.getElementById("status").textContent);
  if (!/aren't saved/.test(note)) fail(`no note for the held SVG image: ${JSON.stringify(note)}`);
  await flush();
  // An agent saves while the page draws: five rounds, each a rectangle
  // on the page and an ellipse plus a move of the agent's rectangle over
  // MCP, without waiting for either to land.
  for (let i = 0; i < 5; i++) {
    await tool("rectangle");
    const drawing = drag([300 + i * 100, 600], [370 + i * 100, 660]);
    const agent = (async () => {
      const { seq, elements } = await stored();
      const mine = elements.find((e) => e.id === "agent-1");
      const r = await mcp("puck_save", { request_id: `browser-agent-${String(i).padStart(8, "0")}`, puck: { puck_id: info.board.puck, blocks: [{ block_id: info.board.block, base_seq: seq, partial: true,
        elements: [{ ...mine, x: mine.x + 10 }, { id: `agent-e${i}`, type: "ellipse", x: 120 + i * 150, y: 780, width: 80, height: 50 }] }] } });
      if (!r.ok) fail(`agent save ${i}: ${JSON.stringify(r.error)}`);
    })();
    await Promise.all([drawing, agent]);
  }
  await sleep(500);
  await flush();
  // The server rewrites some owner input (an upper-case link host or hex
  // colour) and stores it a version on. An owner's delete or move made at
  // once, before that copy arrives and with a nonce that loses the tie,
  // must still win (#328 review).
  const rewrites = [
    { id: "rewrite-delete", props: { link: "HTTPS://Example.COM/plan", strokeColor: "#1971C2" }, change: { isDeleted: true } },
    { id: "rewrite-move", props: { strokeColor: "#1971C2", backgroundColor: "chartreuse" }, change: { x: 777 } },
  ];
  for (const r of rewrites) {
    await page.evaluate(async (r) => {
      const h = [...window.__mandaloreBoards.values()][0].handle;
      h.testAdd({ id: r.id, type: "rectangle", x: 600, y: 700, width: 40, height: 30, ...r.props });
      await h.flush();
      h.testEdit(r.id, r.change, 2 ** 31 - 2);
      await h.flush();
    }, r);
  }
  await sleep(1500);
  await flush();
  // Converged: the same live elements, versions and nonces on both sides.
  let same = false;
  let pageEls = [];
  let server = [];
  for (let tries = 0; tries < 20 && !same; tries++) {
    await sleep(500);
    pageEls = await live();
    server = (await stored()).elements;
    const key = (e) => `${e.id}@${e.version}/${e.versionNonce}`;
    same = JSON.stringify(pageEls.map(key).sort()) === JSON.stringify(server.map(key).sort());
  }
  if (!same) fail(`the page and the server differ: page ${JSON.stringify(pageEls.map((e) => e.id + "@" + e.version).sort())}, server ${JSON.stringify(server.map((e) => e.id + "@" + e.version).sort())}`);
  if (server.some((e) => e.id === "rewrite-delete")) fail("the owner's delete of a rewritten element was lost");
  const moved = server.find((e) => e.id === "rewrite-move");
  if (!moved || moved.x !== 777) fail(`the owner's move of a rewritten element was lost: ${JSON.stringify(moved)}`);
  const types = new Set(server.map((e) => e.type));
  for (const t of ["freedraw", "rectangle", "diamond", "ellipse", "arrow", "line", "text", "image"]) if (!types.has(t)) fail(`no ${t} element on the server`);
  for (let i = 0; i < 5; i++) if (!pageEls.some((e) => e.id === `agent-e${i}`)) fail(`the agent's ellipse ${i} isn't on the page`);
  const agentRect = server.find((e) => e.id === "agent-1");
  if (!agentRect || agentRect.x !== 90) fail(`the agent's five moves: x is ${agentRect && agentRect.x}, want 90`);
  // agent-1, the page's first rectangle, five rounds and the one drawn
  // after the held SVG.
  if (server.filter((e) => e.type === "rectangle").length < 8) fail("the page's rectangles didn't all reach the server");
  const held = await page.evaluate(() => [...window.__mandaloreBoards.values()][0].handle.held().length);
  if (held !== 1) fail(`elements held on the page: ${held}, want the SVG image only`);
  const stroke = server.find((e) => e.type === "freedraw");
  if (!stroke || stroke.points.length < 20) fail(`the freehand stroke: ${stroke ? stroke.points.length + " points" : "missing"}`);
  if (!requests.some((u) => u.startsWith(origin + "/h/") && u.includes("/excalidraw/fonts/"))) fail("no font loaded from /h/");
  if (!requests.some((u) => /\/b\/[0-9a-f]{64}$/.test(u))) fail("the agent's image wasn't fetched");
  const pageImages = server.filter((e) => e.type === "image" && e.id !== "agent-image");
  if (pageImages.length !== 2) fail(`the owner's images on the server: ${pageImages.length}, want the two PNGs`);
  const workers = await page.evaluate(() => window.__workers);
  if (workers.length) fail("the page started workers: " + workers.join("; "));
  const files = (await mcp("get", { id: info.board.block })).result.block.files || {};
  for (const pageImage of pageImages) {
    if (!/^\/b\/[0-9a-f]{64}$/.test(files[pageImage.fileId] || "")) fail(`the owner's image didn't reach the server: ${JSON.stringify(pageImage)} ${JSON.stringify(files)}`);
  }
  // Open Excalidraw's own UI (a colour popover, the main menu, the
  // help dialog, the library sidebar), which injects styles and portals.
  let opened = 0;
  await tool("rectangle");
  for (const selector of [".App-menu__left .color-picker__button.active-color", ".dropdown-menu-button", ".help-icon", ".sidebar-trigger"]) {
    const handle = await page.$(selector);
    if (!handle) { fail(`no ${selector} to open`); continue; }
    await handle.click().catch((e) => fail(`${selector}: ${e.message}`));
    await sleep(400);
    opened++;
    await page.keyboard.press("Escape");
    await sleep(200);
  }
  const violations = await page.evaluate(() => window.__violations);
  if (violations.length) fail("policy violations: " + [...new Set(violations)].join("; "));
  for (const p of [...new Set(problems)]) fail(p);
  console.log(`board: ${server.length} elements converged (${[...types].sort().join(", ")}); stroke of ${stroke ? stroke.points.length : 0} points; ` +
    `${requests.filter((u) => u.includes("/excalidraw/fonts/")).length} font request(s) to /h/; ${opened} panels opened; ${violations.length} policy violations`);
  if (record) {
    const out = {
      note: "Elements as Excalidraw 0.18.1 made them and the page sent them, recorded by bin/holotable-browser-test --record (#312 PR 6). Synthetic.",
      elements: [...sent.values()].filter((e) => !e.isDeleted && !e.id.startsWith("agent") && !e.id.startsWith("rewrite-") && e.id !== "hostile-text").sort((a, b) => (a.type + a.id).localeCompare(b.type + b.id)),
    };
    mkdirSync(join(repo, "internal/holotable/board/testdata"), { recursive: true });
    writeFileSync(join(repo, "internal/holotable/board/testdata/excalidraw-elements.json"), JSON.stringify(out, null, 1) + "\n");
    console.log(`board: recorded ${out.elements.length} elements`);
  }
  await page.close();
}

// Labels, deletes and idle pages (#419), on a puck of their own with two
// pages open:
//   - acceptance 1: RUNS times, the owner double-clicks an agent's filled
//     ellipse and arrow and types a label in each (the editor must open
//     and hold the text, or the run fails); the label stays on both pages
//     and through a reload, and get returns exactly one live text in each
//     container, listed in its boundElements;
//   - acceptance 9 (#425): two pages open on arrow pairs stored
//     inconsistent and a text without a font, as 3.5 could store them,
//     and write nothing; a later agent write touching the pairs repairs
//     them, and the pages take the repair without sending anything;
//   - a one-word edit of a label raises seq by at most 1;
//   - acceptance 2: an orphaned label planted as a release before 3.5
//     stored it shows once after a reload, and get then returns one
//     consistent pair;
//   - acceptance 4: after a delete by the owner, one by an agent, a
//     tombstone planted without an index (as 3.4 stored it) and one for an
//     element no page has, both pages idle for IDLE_MS: seq doesn't move
//     and no page sends anything.
const LABEL_RUNS = Number(process.env.LABEL_RUNS || 20);
const IDLE_MS = Number(process.env.IDLE_MS || 30000);
async function labelRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("labels: " + m);
  const posts = [];
  async function openPage(puck, tag) {
    const page = await browser.newPage();
    await page.setViewport({ width: 1280, height: 1000 });
    await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
    page.on("request", (r) => {
      if (r.method() === "POST" && r.url().endsWith("/edits")) {
        for (const op of JSON.parse(r.postData() || "{}").ops || []) for (const e of op.elements || []) posts.push(`${tag}:${e.id}@${e.version}${e.isDeleted ? " deleted" : ""}`);
      }
    });
    page.on("pageerror", (e) => fail(`${tag} page error: ${e.message}`));
    await page.goto(origin + "/p/" + puck, { waitUntil: "load", timeout: 15000 });
    await page.waitForFunction(() => { const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0]; return b && b.handle && b.handle.elements().length >= 1; }, { timeout: 20000 });
    await sleep(500);
    return page;
  }
  const control = await browser.newPage();
  await control.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  await control.goto(origin + "/canary/report");
  const mcp = (tool, args) => control.evaluate(async (tool, args) => (await fetch("/canary/mcp/" + tool, { method: "POST", body: JSON.stringify(args) })).json(), tool, args);
  const plant = (block, element) => control.evaluate(async (block, element) => (await fetch("/canary/plant?block=" + block, { method: "POST", body: JSON.stringify(element) })).status, block, element);
  let saves = 0;
  // An agent's partial save, read and retried as an agent must when the
  // page changed one of its elements after the read (a conflict).
  const agentSave = async (block, puck, elements) => {
    for (let tries = 0; tries < 5; tries++) {
      const { seq } = (await mcp("get", { id: block })).result.block;
      const r = await mcp("puck_save", { request_id: `browser-labels-${String(saves++).padStart(6, "0")}`, puck: { puck_id: puck, blocks: [{ block_id: block, base_seq: seq, partial: true, elements }] } });
      if (!r.ok) { fail("agent save: " + JSON.stringify(r.error)); return; }
      if (!(r.result.blocks[0].conflicts || []).length) return;
      await sleep(300);
    }
    fail("agent save: still in conflict after 5 tries");
  };
  const stored = async (block) => (await mcp("get", { id: block })).result.block;
  const fill = { backgroundColor: "#a5d8ff", fillStyle: "solid" };
  const els = (page) => page.evaluate(() => [...window.__mandaloreBoards.values()][0].handle.elements().map((e) => ({ id: e.id, type: e.type, text: e.text, containerId: e.containerId, bound: (e.boundElements || []).map((b) => b.id) })));
  const r = await mcp("puck_save", { request_id: "browser-labels-puck01", puck: { scope: { kind: "project", id: "labels" }, title: "Labels",
    blocks: [{ type: "board", elements: [
      // Right of the labelled shapes, inside the board's box on the page.
      { id: "keep-1", type: "rectangle", x: 640, y: 60, width: 80, height: 50, ...fill },
      { id: "owner-del", type: "rectangle", x: 640, y: 180, width: 120, height: 80, ...fill },
      { id: "agent-del", type: "rectangle", x: 640, y: 320, width: 80, height: 50 },
      { id: "old-tomb", type: "rectangle", x: 640, y: 420, width: 80, height: 50 },
      // The same deletes again with one page open.
      { id: "owner-del-1", type: "rectangle", x: 640, y: 510, width: 120, height: 60, ...fill },
      { id: "agent-del-1", type: "rectangle", x: 760, y: 60, width: 80, height: 50 },
      { id: "old-tomb-1", type: "rectangle", x: 760, y: 180, width: 80, height: 50 },
    ] }] } });
  if (!r.ok) { fail("puck: " + JSON.stringify(r.error)); return; }
  const puck = r.result.puck_id, block = r.result.blocks[0].block_id;
  // Acceptance 9 (#425): rows as 3.5 could store them, written past the
  // board rules before any page opens: an arrow bound to a shape that
  // doesn't list it, a shape listing an arrow that doesn't exist, and a
  // text without a font.
  const base = { angle: 0, strokeColor: "#1e1e1e", backgroundColor: "transparent", fillStyle: "solid", strokeWidth: 2, strokeStyle: "solid", roughness: 1, opacity: 100, groupIds: [], frameId: null, roundness: null, seed: 1, updated: 1, link: null, locked: false, isDeleted: false };
  for (const e of [
    { ...base, id: "pair-box", type: "rectangle", x: 880, y: 60, width: 80, height: 50, index: "b00", version: 3, versionNonce: 21, boundElements: [] },
    { ...base, id: "pair-arr", type: "arrow", x: 880, y: 200, width: 0, height: -86, index: "b01", version: 3, versionNonce: 22, points: [[0, 0], [0, -86]], lastCommittedPoint: null,
      startArrowhead: null, endArrowhead: "arrow", elbowed: false, startBinding: null, endBinding: { elementId: "pair-box", focus: 0, gap: 4 }, boundElements: [] },
    { ...base, id: "pair-stale", type: "rectangle", x: 880, y: 300, width: 80, height: 50, index: "b02", version: 3, versionNonce: 23, boundElements: [{ id: "no-such-arrow", type: "arrow" }] },
    { ...base, id: "old-note", type: "text", x: 880, y: 420, width: 120, height: 25, index: "b03", version: 3, versionNonce: 24, boundElements: [], text: "an old note", originalText: "an old note",
      fontSize: 20, textAlign: "left", verticalAlign: "top", containerId: null, autoResize: true, lineHeight: 1.25 },
  ]) if ((await plant(block, e)) !== 204) fail("planting " + e.id + " failed");
  const planted = (await stored(block)).seq;
  const p1 = await openPage(puck, "P1");
  const p2 = await openPage(puck, "P2");
  await sleep(2000);
  {
    const seqOpen = (await stored(block)).seq;
    if (seqOpen !== planted || posts.length) fail(`opening two pages on stored inconsistent pairs: seq ${planted} -> ${seqOpen}, sent ${posts.join(", ")}`);
    const note = (await els(p1)).find((e) => e.id === "old-note");
    if (!note) fail("the old text without a font isn't on the page");
    console.log(`labels: two pages opened on inconsistent pairs and a font-less text: seq +${seqOpen - planted}, ${posts.length} sent`);
  }
  const box = await (await p1.$("canvas.interactive")).boundingBox();
  // Scene points to P1's screen. The page opens fitted to its content
  // (#425), so the view is read after each load.
  const viewOf = (page) => page.evaluate(() => [...window.__mandaloreBoards.values()][0].handle.viewport());
  let view = await viewOf(p1);
  const at = (x, y) => [box.x + (x + view.scrollX) * view.zoom, box.y + (y + view.scrollY) * view.zoom];
  const type = async (page, x, y, text, what) => {
    await page.bringToFront();
    await page.mouse.click(...at(x, y), { count: 2 });
    await sleep(400);
    const opened = await page.evaluate(() => Boolean(document.querySelector("textarea.excalidraw-wysiwyg")));
    if (!opened) { fail(`${what}: the text editor didn't open`); return false; }
    await page.keyboard.type(text, { delay: 20 });
    const typed = await page.evaluate(() => document.querySelector("textarea.excalidraw-wysiwyg")?.value || "");
    if (!typed.endsWith(text)) { fail(`${what}: the editor holds ${JSON.stringify(typed)}, not the typed text`); return false; }
    await page.mouse.click(...at(720, 640));
    await sleep(300);
    return true;
  };
  // One live text in the container, listed by it, with the text, on the
  // server and on each page.
  const pairOK = (list, container, text) => {
    const live = list.filter((e) => e.type === "text" && e.containerId === container);
    const c = list.find((e) => e.id === container);
    const bound = c ? (c.bound || (c.boundElements || []).map((b) => b.id)) : [];
    return live.length === 1 && live[0].text === text && bound.includes(live[0].id);
  };
  const until = async (ok, ms = 8000) => {
    for (const end = Date.now() + ms; Date.now() < end; await sleep(200)) if (await ok()) return true;
    return false;
  };
  let lost = 0;
  for (let i = 0; i < LABEL_RUNS; i++) {
    const ell = `ell-${i}`, arr = `arr-${i}`;
    const old = i ? [{ id: `ell-${i - 1}`, type: "ellipse", x: 300, y: 300, width: 220, height: 120, isDeleted: true }, { id: `arr-${i - 1}`, type: "arrow", x: 300, y: 600, width: 300, height: 0, points: [[0, 0], [300, 0]], isDeleted: true }] : [];
    // The previous run's labels go with their shapes.
    const prev = i ? (await stored(block)).elements.filter((e) => e.type === "text" && (e.containerId === `ell-${i - 1}` || e.containerId === `arr-${i - 1}`)).map((e) => ({ ...e, isDeleted: true })) : [];
    await agentSave(block, puck, [...old, ...prev,
      { id: ell, type: "ellipse", x: 300, y: 300, width: 220, height: 120, ...fill },
      { id: arr, type: "arrow", x: 300, y: 600, width: 300, height: 0, points: [[0, 0], [300, 0]], endArrowhead: "arrow" }]);
    // Both pages hold this run's shapes and none of the last run's.
    const shown = async (page) => { const ids = (await els(page)).map((e) => e.id); return ids.includes(ell) && ids.includes(arr) && !ids.includes(`ell-${i - 1}`) && !ids.includes(`arr-${i - 1}`); };
    if (!(await until(async () => (await shown(p1)) && (await shown(p2))))) {
      const gone = [`ell-${i - 1}`, `arr-${i - 1}`];
      console.log(`run ${i}: the last run's shapes as sent: ${posts.filter((x) => gone.some((g) => x.includes(":" + g + "@"))).join(", ")}; P1 ${JSON.stringify(await p1.evaluate((g) => [...window.__mandaloreBoards.values()][0].handle.elements().filter((e) => g.includes(e.id)).map((e) => [e.id, e.version, e.versionNonce, e.isDeleted]), gone))}`);
      fail(`run ${i}: the pages didn't show the agent's change: P1 ${JSON.stringify((await els(p1)).map((e) => e.id))}, P2 ${JSON.stringify((await els(p2)).map((e) => e.id))}, server ${JSON.stringify((await stored(block)).elements.map((e) => e.id))}`);
      continue;
    }
    const a = `alpha ${i}`, b = `beta ${i}`;
    if (!(await type(p1, 410, 360, a, `run ${i} ellipse`)) || !(await type(p1, 450, 600, b, `run ${i} arrow`))) continue;
    const ok = await until(async () => {
      const server = (await stored(block)).elements;
      return pairOK(server, ell, a) && pairOK(server, arr, b) && pairOK(await els(p1), ell, a) && pairOK(await els(p1), arr, b) && pairOK(await els(p2), ell, a) && pairOK(await els(p2), arr, b);
    });
    if (!ok) {
      lost++;
      const server = (await stored(block)).elements.filter((e) => e.type === "text" || e.id === ell || e.id === arr);
      fail(`run ${i}: the labels didn't stand on the server and both pages: server ${JSON.stringify(server.map((e) => [e.id, e.containerId, e.text, (e.boundElements || []).map((x) => x.id)]))}; P1 ${JSON.stringify((await els(p1)).filter((e) => e.type === "text" || e.id === ell || e.id === arr))}`);
      continue;
    }
    if (i % 5 === 4 || i === LABEL_RUNS - 1) {
      await p1.reload({ waitUntil: "load" });
      await p1.waitForFunction(() => { const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0]; return b && b.handle && b.handle.elements().length >= 1; }, { timeout: 20000 });
      await sleep(500);
      view = await viewOf(p1);
      if (!(await until(async () => pairOK(await els(p1), ell, a) && pairOK(await els(p1), arr, b)))) fail(`run ${i}: after a reload the page's labels are ${JSON.stringify((await els(p1)).filter((e) => e.type === "text"))}`);
    }
    if (i === 0) {
      // A one-word edit of the ellipse's label.
      const before = (await stored(block)).seq;
      await p1.bringToFront();
      await p1.mouse.click(...at(410, 360), { count: 2 });
      await sleep(400);
      if (!(await p1.evaluate(() => { const t = document.querySelector("textarea.excalidraw-wysiwyg"); if (t) t.select(); return Boolean(t); }))) fail("the label's editor didn't open for the one-word edit");
      await p1.keyboard.type("gamma", { delay: 20 });
      await p1.mouse.click(...at(720, 640));
      if (!(await until(async () => pairOK((await stored(block)).elements, ell, "gamma")))) fail("the one-word edit didn't land");
      await sleep(1500);
      const rise = (await stored(block)).seq - before;
      if (rise > 1) fail(`a one-word edit raised seq by ${rise}; the bound is 1 (#425's plan, acceptance 9)`);
      console.log(`labels: a one-word edit raised seq by ${rise}`);
    }
  }
  console.log(`labels: ${LABEL_RUNS} label runs, ${lost} lost`);

  // Acceptance 2: an orphaned label as a release before 3.5 left it.
  const last = `ell-${LABEL_RUNS - 1}`;
  const listed = (await stored(block)).elements.find((e) => e.type === "text" && e.containerId === last);
  if (listed) {
    const orphan = { ...listed, id: "orphan-label", index: "a0", version: 3, versionNonce: 7 };
    if ((await plant(block, orphan)) !== 204) fail("planting the orphan failed");
    await p1.reload({ waitUntil: "load" });
    await p1.waitForFunction(() => { const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0]; return b && b.handle && b.handle.elements().length >= 1; }, { timeout: 20000 });
    await sleep(500);
    view = await viewOf(p1);
    const once = await until(async () => {
      const server = (await stored(block)).elements;
      return pairOK(await els(p1), last, listed.text) && pairOK(server, last, listed.text) && pairOK(await els(p2), last, listed.text);
    }, 10000);
    if (!once) fail(`the orphaned label: P1 ${JSON.stringify((await els(p1)).filter((e) => e.type === "text"))}, server ${JSON.stringify((await stored(block)).elements.filter((e) => e.type === "text").map((e) => [e.id, e.containerId]))}`);
  } else fail("no label to orphan");

  // Acceptance 9: a later write that touches the stored pairs repairs them,
  // and both pages take the repair without sending anything back.
  {
    const sent0 = posts.length;
    const st = await stored(block);
    const arrow = st.elements.find((e) => e.id === "pair-arr");
    const stale = st.elements.find((e) => e.id === "pair-stale");
    const r = await mcp("puck_save", { request_id: "browser-labels-repair1", puck: { puck_id: puck, blocks: [{ block_id: block, base_seq: st.seq, partial: true, elements: [{ ...arrow, x: arrow.x + 10 }, { ...stale, x: stale.x + 10 }] }] } });
    const got = r.ok ? r.result.blocks[0] : null;
    if (!got) fail("the repairing write: " + JSON.stringify(r.error));
    else {
      const fixed = (await stored(block)).elements;
      const box = fixed.find((e) => e.id === "pair-box"), stale2 = fixed.find((e) => e.id === "pair-stale");
      const ok = (box.boundElements || []).some((b) => b.id === "pair-arr") && !(stale2.boundElements || []).some((b) => b.id === "no-such-arrow");
      if (!ok || !(got.repaired || []).length) fail(`the write didn't repair the stored pairs: repaired ${JSON.stringify(got.repaired)}, pair-box lists ${JSON.stringify(box.boundElements)}, pair-stale lists ${JSON.stringify(stale2.boundElements)}`);
      const seqR = (await stored(block)).seq;
      const shown = await until(async () => (await els(p1)).find((e) => e.id === "pair-box").bound.includes("pair-arr") && (await els(p2)).find((e) => e.id === "pair-box").bound.includes("pair-arr"));
      if (!shown) fail("the pages didn't take the repaired pair");
      await sleep(3000);
      const seqA = (await stored(block)).seq;
      if (seqA !== seqR || posts.length !== sent0) fail(`after the repair: seq ${seqR} -> ${seqA}, sent ${posts.slice(sent0).join(", ")}`);
      console.log(`labels: a write touching the stored pairs repaired ${JSON.stringify(got.repaired)}; both pages took it, seq +${seqA - seqR}, ${posts.length - sent0} sent`);
    }
  }

  // Acceptance 4: deletes of every kind (the owner's, an agent's, a
  // tombstone stored as 3.4 stored it, without an index, and one for an
  // element no page has), then idle, with two pages open and with one.
  const deletesThenIdle = async (pages, [ownerDel, ownerAt, agentDel, agentAt, oldTomb, ghost]) => {
    const what = `${pages.length} page${pages.length > 1 ? "s" : ""}`;
    await p1.bringToFront();
    await p1.mouse.click(...at(...ownerAt));
    await sleep(300);
    await p1.keyboard.press("Delete");
    await sleep(300);
    await agentSave(block, puck, [{ id: agentDel, type: "rectangle", ...agentAt, width: 80, height: 50, isDeleted: true }]);
    const old = (await stored(block)).elements.find((e) => e.id === oldTomb);
    await plant(block, { id: oldTomb, type: "rectangle", version: old.version + 1, versionNonce: 11, isDeleted: true, updated: Date.now() });
    await plant(block, { id: ghost, type: "ellipse", version: 4, versionNonce: 12, isDeleted: true, updated: Date.now() });
    await sleep(3000);
    const live = (await stored(block)).elements.map((e) => e.id);
    for (const id of [ownerDel, agentDel, oldTomb]) {
      if (live.includes(id)) fail(`${what}: ${id} is still live on the server`);
      for (const [i, page] of pages.entries()) if ((await els(page)).some((e) => e.id === id)) fail(`${what}: ${id} is still on P${i + 1}`);
    }
    const seq0 = (await stored(block)).seq;
    const sent0 = posts.length;
    await sleep(IDLE_MS);
    const seq1 = (await stored(block)).seq;
    if (seq1 !== seq0 || posts.length !== sent0) fail(`idle for ${IDLE_MS / 1000} s with ${what} after deletes: seq ${seq0} -> ${seq1}, ${posts.length - sent0} element(s) sent: ${posts.slice(sent0, sent0 + 6).join(", ")}`);
    console.log(`labels: idle ${IDLE_MS / 1000} s with ${what} after four kinds of delete: seq +${seq1 - seq0}, ${posts.length - sent0} sent`);
  };
  await deletesThenIdle([p1, p2], ["owner-del", [700, 220], "agent-del", { x: 640, y: 320 }, "old-tomb", "ghost-1"]);
  await p2.close();
  await deletesThenIdle([p1], ["owner-del-1", [700, 540], "agent-del-1", { x: 760, y: 60 }, "old-tomb-1", "ghost-2"]);
  await p1.close(); await control.close();
}

// The record preview (#419): selecting an element shows Excalidraw's link
// popup; its link, for a record ID, opens the page's panel, which shows
// the record as text with its citation linking the chain-code page; for
// a web URL, a new tab without an opener, never this page navigating.
async function previewRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("preview: " + m);
  const page = await browser.newPage();
  await page.setViewport({ width: 1280, height: 1000 });
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const problems = [];
  page.on("pageerror", (e) => problems.push("page error: " + e.message));
  await page.evaluateOnNewDocument(() => {
    window.__opened = [];
    window.open = (...a) => { window.__opened.push(a.map(String)); return null; };
    window.__violations = [];
    document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.violatedDirective + " " + e.blockedURI));
  });
  await page.goto(origin + "/p/" + info.board.preview_puck, { waitUntil: "load", timeout: 15000 });
  await page.waitForFunction(() => {
    const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
    return b && b.handle && b.handle.elements().length === 2;
  }, { timeout: 15000 });
  const center = (id) => page.evaluate((id) => {
    const b = [...window.__mandaloreBoards.values()][0];
    const e = b.handle.elements().find((x) => x.id === id);
    const s = b.handle.viewport();
    const box = document.querySelector(".excalidraw").getBoundingClientRect();
    return { x: box.left + (e.x + e.width / 2 + s.scrollX) * s.zoom, y: box.top + (e.y + e.height / 2 + s.scrollY) * s.zoom };
  }, id);
  const followLink = async (id) => {
    await page.keyboard.press("Escape");
    const c = await center(id);
    await page.mouse.click(c.x, c.y);
    await page.mouse.move(c.x + 1, c.y + 1);
    const link = await page.waitForSelector(".excalidraw-hyperlinkContainer-link", { visible: true, timeout: 5000 }).catch(() => null);
    if (!link) { fail(`${id}: no link popup after selecting it`); return; }
    await link.click();
  };
  await followLink("record-link");
  const panel = await page.waitForFunction(() => {
    const p = document.getElementById("record");
    return p && p.querySelector("h2") ? { title: p.querySelector("h2").textContent, cite: (p.querySelector(".citations a") || {}).textContent || "",
      href: (p.querySelector(".citations a") || {}).getAttribute?.("href") || "", rel: (p.querySelector(".citations a") || {}).rel || "", scripts: p.querySelectorAll("script, img, iframe").length } : null;
  }, { timeout: 5000 }).then((h) => h.jsonValue()).catch(() => null);
  if (!panel) fail("the record link didn't open the panel");
  else {
    if (panel.title !== "Whip and tongue") fail(`the panel shows ${JSON.stringify(panel.title)}`);
    if (!panel.cite.includes("<script>")) fail(`the citation's quote isn't shown as text: ${JSON.stringify(panel.cite)}`);
    if (!/^\/c\/chc-[0-9a-z]{26}\?cit=/.test(panel.href) || panel.rel !== "noopener noreferrer") fail(`the citation link: ${panel.href} ${panel.rel}`);
    if (panel.scripts) fail("the panel holds markup from the record");
  }
  if (page.url() !== origin + "/p/" + info.board.preview_puck) fail("the record link navigated the page to " + page.url());
  await followLink("web-link");
  await sleep(500);
  const opened = await page.evaluate(() => window.__opened);
  const record = opened.filter((a) => a[0].includes(info.board.preview_record));
  if (record.length) fail("the record link opened a window: " + JSON.stringify(record));
  if (!opened.some((a) => a[0] === "https://example.com/plan" && a[1] === "_blank" && a[2] === "noopener,noreferrer")) fail("the web link: " + JSON.stringify(opened));
  if (page.url() !== origin + "/p/" + info.board.preview_puck) fail("the web link navigated the page to " + page.url());
  const violations = await page.evaluate(() => window.__violations);
  for (const p of [...problems, ...violations]) fail(p);
  console.log(`preview: panel ${panel ? JSON.stringify(panel.title) : "missing"}, web link opened ${opened.length} window(s), ${violations.length} violation(s)`);
  await page.close();
}

// The 3.5 page (#419): full window, export as image, and the library.
async function pageRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("page: " + m);
  const page = await browser.newPage();
  await page.setViewport({ width: 1280, height: 900 });
  await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  const problems = [];
  const offServer = (u) => !u.startsWith(origin + "/") && !u.startsWith("data:") && !u.startsWith("blob:" + origin + "/");
  page.on("request", (r) => { if (offServer(r.url())) problems.push("request off the server: " + r.url().slice(0, 120)); });
  page.on("workercreated", (w) => problems.push("a worker started: " + w.url().slice(0, 80)));
  page.on("pageerror", (e) => problems.push("page error: " + e.message));
  const tabs = [];
  const onTarget = (t) => { if (t.opener() && t.opener() === page.target()) tabs.push(t.url() || "(blank)"); };
  browser.on("targetcreated", onTarget);
  const downloads = mkdtempSync(join(tmpdir(), "holotable-export-"));
  try {
    const cdp = await page.createCDPSession();
    await cdp.send("Browser.setDownloadBehavior", { behavior: "allow", downloadPath: downloads });
    await page.evaluateOnNewDocument(() => {
      // Save and open fall back to a download and a file input, which the
      // test can see, instead of the browser's file pickers.
      for (const name of ["showSaveFilePicker", "showOpenFilePicker", "showDirectoryPicker"]) {
        try { delete Window.prototype[name]; } catch {}
        try { delete window[name]; } catch {}
      }
      window.__violations = [];
      document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.violatedDirective + " " + e.blockedURI));
    });
    await page.goto(origin + "/p/" + info.board.preview_puck, { waitUntil: "load", timeout: 15000 });
    await page.waitForFunction(() => {
      const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
      return b && b.handle && b.handle.elements().length === 2;
    }, { timeout: 15000 });
    // The canvas fills the window below the title bar.
    const box = await page.evaluate(() => {
      const r = document.querySelector(".excalidraw").getBoundingClientRect();
      return { w: r.width, h: r.height, iw: window.innerWidth, ih: window.innerHeight, scroll: document.documentElement.scrollHeight };
    });
    if (box.w < box.iw - 2 || box.h < box.ih - 60 || box.scroll > box.ih + 1) fail("the canvas doesn't fill the window: " + JSON.stringify(box));
    // Export as image: PNG, then SVG, each a file with its own bytes.
    for (const [kind, magic] of [["PNG", "\x89PNG"], ["SVG", "<svg"]]) {
      await page.keyboard.press("Escape");
      await page.click('[data-testid="main-menu-trigger"]');
      const item = await page.waitForSelector('[data-testid="image-export-button"]', { visible: true, timeout: 5000 }).catch(() => null);
      if (!item) { fail("no export image entry in the menu"); break; }
      await item.click();
      const buttons = await page.waitForSelector(".ImageExportModal__settings__buttons__button", { visible: true, timeout: 5000 }).catch(() => null);
      if (!buttons) { fail("the export dialog didn't open"); break; }
      const before = new Set(readdirSync(downloads));
      const clicked = await page.evaluate((kind) => {
        const b = [...document.querySelectorAll(".ImageExportModal__settings__buttons__button")].find((x) => (x.getAttribute("aria-label") || x.title || x.textContent).includes(kind));
        if (b) b.click();
        return !!b;
      }, kind);
      if (!clicked) { fail(`no ${kind} export button`); continue; }
      let file = null;
      for (let i = 0; i < 50 && !file; i++) {
        await sleep(100);
        file = readdirSync(downloads).find((f) => !before.has(f) && !f.endsWith(".crdownload"));
      }
      const bytes = file ? readFileSync(join(downloads, file), "latin1") : "";
      if (!bytes.includes(magic)) fail(`${kind} export: ${file ? file + " lacks " + JSON.stringify(magic) : "no file"}`);
      await page.keyboard.press("Escape");
    }
    // The library: the browser's own items, every entry clicked; no
    // browse link, no publish entry.
    await page.evaluate(() => {
      const b = [...window.__mandaloreBoards.values()][0];
      const el = b.handle.elements()[0];
      return b.handle.testLibrary([{ id: "lib-item-1", status: "unpublished", created: Date.now(), elements: [el] }]);
    });
    // The library is kept in the browser: the item is there after a
    // reload, as Excalidraw shows it.
    await sleep(500);
    await page.reload({ waitUntil: "load", timeout: 15000 });
    await page.waitForFunction(() => {
      const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
      return b && b.handle && b.handle.elements().length === 2;
    }, { timeout: 15000 });
    await page.keyboard.press("Escape");
    await page.click(".default-sidebar-trigger");
    if (!(await page.waitForSelector(".library-unit__active", { timeout: 5000 }).catch(() => null))) fail("the library item didn't survive a reload");
    const sidebar = await page.waitForSelector(".library-menu-dropdown-container", { visible: true, timeout: 5000 }).catch(() => null);
    if (!sidebar) fail("the library didn't open");
    else {
      if (await page.$(".library-menu-browse-button, a[href*='libraries.excalidraw.com']")) fail("the library shows a browse link");
      const menu = '.library-menu-dropdown-container [data-testid="dropdown-menu"]';
      const entries = async () => {
        if (!(await page.$(menu))) await page.click('.library-menu-dropdown-container [data-testid="dropdown-menu-button"]');
        await page.waitForSelector(menu, { timeout: 5000 });
        return page.$$eval(menu + " .dropdown-menu-item", (xs) => xs.map((x) => x.textContent.trim()));
      };
      // Publishing is offered only for selected items: select the seeded
      // one (shift-click) before each read of the menu.
      const select = async () => {
        if (await page.$(".library-actions-counter")) return;
        const unit = await page.waitForSelector(".library-unit__active .library-unit__dragger", { timeout: 5000 }).catch(() => null);
        if (!unit) return;
        await page.keyboard.down("Shift");
        await unit.click();
        await page.keyboard.up("Shift");
        await page.waitForSelector(".library-actions-counter", { timeout: 2000 }).catch(() => {});
      };
      await select();
      if (!(await page.$(".library-actions-counter"))) fail("the library item couldn't be selected, so publishing wasn't checked");
      // Destructive entries last; their confirmations are dismissed.
      const names = (await entries()).sort((a, b) => /remove|reset|delete/i.test(a) - /remove|reset|delete/i.test(b));
      if (names.some((n) => /publish/i.test(n))) fail("the library menu offers publishing: " + names.join(", "));
      if (!names.length) fail("the library menu is empty");
      for (const name of names) {
        await select();
        const listed = await entries().catch(() => []);
        if (!listed.includes(name)) { fail(`library entry ${name} disappeared`); continue; }
        const chooser = page.waitForFileChooser({ timeout: 1500 }).catch(() => null);
        await page.evaluate((name) => {
          const x = [...document.querySelectorAll('.library-menu-dropdown-container [data-testid="dropdown-menu"] .dropdown-menu-item')].find((y) => y.textContent.trim() === name);
          if (x) x.click();
        }, name);
        const c = await chooser;
        if (c) await c.cancel();
        await sleep(400);
        // A confirmation (reset) is dismissed, never accepted.
        await page.keyboard.press("Escape");
        await sleep(200);
      }
      console.log(`page: library entries clicked: ${names.join(", ")}`);
    }
    await sleep(500);
    if (page.url() !== origin + "/p/" + info.board.preview_puck) fail("the page navigated to " + page.url());
    for (const t of tabs) fail("a tab opened: " + t);
    const violations = await page.evaluate(() => window.__violations);
    for (const p of [...problems, ...violations]) fail(p);
    console.log(`page: canvas ${Math.round(box.w)}×${Math.round(box.h)} in ${box.iw}×${box.ih}; exports ${readdirSync(downloads).join(", ")}; ${tabs.length} tab(s), ${problems.length + violations.length} problem(s)`);
  } finally {
    browser.off("targetcreated", onTarget);
    rmSync(downloads, { recursive: true, force: true });
    await page.close();
  }
}

let failed = false;
for (const mode of modes) {
  const failures = await runMode(mode);
  for (const f of failures) console.log(`FAIL ${mode}: ${f}`);
  if (failures.length) failed = true;
}
console.log(failed ? "holotable browser test FAILED" : "holotable browser test passed");
process.exit(failed ? 1 : 0);

// Structured boards (#425; docs/changes/425-structured-boards/plan.md,
// Proof), on the "bindings" bounty's canvas, whose content sits at
// negative coordinates, with two pages open:
//   - acceptance 6: each page opens with every element inside the canvas
//     and below the toolbar; a reconnect's scene keeps a moved view; an
//     empty board opens at the default view; a very wide board opens at
//     Excalidraw's least zoom;
//   - acceptance 3: the agent's text saved without a font is stored with
//     5 and drawn in Excalifont; every text the page sends has a font;
//   - opening both pages writes nothing (the agent's elbow arrow bound
//     without fixedPoint among them, plan review L1);
//   - acceptance 4: a real mouse drag of a labelled shape moves its label
//     and re-routes both bound arrows; get then shows the arrows' new
//     points with the same bindings, and the second page the same;
//   - plan review M5: an arrow bound to an image the page holds aside
//     keeps its binding on the page and the server, and the pair is whole
//     once the image is brought within bounds and saved;
//   - acceptance 8: the more-tools menu offers no Web Embed and no
//     Mermaid, and no command palette opens; a library link as #addLibrary= and
//     ?addLibrary= on load, and by a hash change, shows the note, leaves
//     no addLibrary in the URL, fetches nothing and raises no error.
async function bindingsRun(browser, info, failures) {
  const origin = info.origin;
  const host = new URL(origin).host;
  const fail = (m) => failures.push("bindings: " + m);
  const posts = [];
  const libraryRequests = [];
  async function openPage(puck, tag, suffix = "", count = 1) {
    const page = await browser.newPage();
    await page.setViewport({ width: 1280, height: 1000 });
    await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
    await page.evaluateOnNewDocument(() => {
      // The fonts the canvas draws each text in.
      window.__drawn = [];
      const real = CanvasRenderingContext2D.prototype.fillText;
      CanvasRenderingContext2D.prototype.fillText = function (text, ...rest) {
        window.__drawn.push([String(text), this.font]);
        return real.call(this, text, ...rest);
      };
    });
    page.on("request", (r) => {
      if (new URL(r.url()).host.endsWith("libraries.example")) libraryRequests.push(`${tag}: ${r.url()}`);
      if (r.method() === "POST" && r.url().endsWith("/edits")) {
        for (const op of JSON.parse(r.postData() || "{}").ops || []) for (const e of op.elements || []) posts.push({ tag, e });
      }
    });
    page.on("pageerror", (e) => fail(`${tag} page error: ${e.message}`));
    await page.goto(origin + "/p/" + puck + suffix, { waitUntil: "load", timeout: 15000 });
    await page.waitForFunction((n) => { const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0]; return b && b.handle && b.handle.elements().length >= n; }, { timeout: 20000 }, count);
    await sleep(800);
    return page;
  }
  const control = await browser.newPage();
  await control.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
  await control.goto(origin + "/canary/report");
  const mcp = (tool, args) => control.evaluate(async (tool, args) => (await fetch("/canary/mcp/" + tool, { method: "POST", body: JSON.stringify(args) })).json(), tool, args);
  const stored = async (block) => (await mcp("get", { id: block })).result.block;
  const until = async (ok, ms = 8000) => {
    for (const end = Date.now() + ms; Date.now() < end; await sleep(200)) if (await ok()) return true;
    return false;
  };
  const handle = (page, fn, ...args) => page.evaluate((fn, args) => {
    const h = [...window.__mandaloreBoards.values()][0].handle;
    return new Function("h", "args", "return (" + fn + ")(h, ...args)")(h, args);
  }, fn.toString(), args);
  const els = (page) => handle(page, (h) => h.elements().map((e) => ({ id: e.id, type: e.type, x: e.x, y: e.y, width: e.width, height: e.height,
    points: e.points, fontFamily: e.fontFamily, containerId: e.containerId, startBinding: e.startBinding && e.startBinding.elementId,
    endBinding: e.endBinding && e.endBinding.elementId, bound: (e.boundElements || []).map((b) => b.type[0] + ":" + b.id) })));
  const fill = { backgroundColor: "#a5d8ff", fillStyle: "solid" };
  const bind = (id) => ({ elementId: id, focus: 0, gap: 4 });
  const label = (id, container, text, x, y) => ({ id, type: "text", x, y, width: 80, height: 25, text, originalText: text, containerId: container, textAlign: "center", verticalAlign: "middle", fontSize: 20, fontFamily: 5 });
  // The scene sits at negative coordinates (acceptance 6).
  const X = -3000, Y = -2000;
  const scene = [
    { id: "a", type: "rectangle", x: X, y: Y, width: 200, height: 100, ...fill, boundElements: [{ id: "a-l", type: "text" }, { id: "ab", type: "arrow" }, { id: "ac", type: "arrow" }] },
    label("a-l", "a", "Alpha", X + 60, Y + 37),
    { id: "b", type: "rectangle", x: X + 500, y: Y, width: 200, height: 100, ...fill, boundElements: [{ id: "b-l", type: "text" }, { id: "ab", type: "arrow" }, { id: "bc", type: "arrow" }] },
    label("b-l", "b", "Beta", X + 560, Y + 37),
    { id: "c", type: "ellipse", x: X + 250, y: Y + 350, width: 200, height: 100, ...fill, boundElements: [{ id: "c-l", type: "text" }, { id: "ac", type: "arrow" }, { id: "bc", type: "arrow" }] },
    label("c-l", "c", "Gamma", X + 310, Y + 387),
    { id: "ab", type: "arrow", x: X + 204, y: Y + 50, width: 292, height: 0, points: [[0, 0], [292, 0]], endArrowhead: "arrow", startBinding: bind("a"), endBinding: bind("b"), boundElements: [{ id: "ab-c", type: "text" }] },
    label("ab-c", "ab", "then", X + 310, Y + 37),
    { id: "ac", type: "arrow", x: X + 100, y: Y + 104, width: 150, height: 290, points: [[0, 0], [150, 290]], endArrowhead: "arrow", startBinding: bind("a"), endBinding: bind("c") },
    // An agent's elbow arrow, bound without fixedPoint (plan review L1).
    { id: "bc", type: "arrow", x: X + 600, y: Y + 104, width: 150, height: 296, points: [[0, 0], [0, 296], [-150, 296]], elbowed: true, startBinding: bind("b"), endBinding: bind("c") },
    // Agent text without a font (acceptance 3).
    { id: "note", type: "text", x: X, y: Y + 500, width: 200, height: 25, text: "A free note", fontSize: 20 },
  ];
  const r = await mcp("puck_save", { request_id: "browser-bindings-puck01", puck: { scope: { kind: "project", id: "bindings" }, title: "Bindings", blocks: [{ type: "board", elements: scene }] } });
  if (!r.ok) { fail("puck: " + JSON.stringify(r.error)); return; }
  const puck = r.result.puck_id, block = r.result.blocks[0].block_id;
  if (r.result.blocks[0].repaired) fail("a consistent scene was repaired: " + JSON.stringify(r.result.blocks[0].repaired));
  let st = await stored(block);
  const note = st.elements.find((e) => e.id === "note");
  if (!note || note.fontFamily !== 5) fail(`the agent's text without a font is stored with ${note && note.fontFamily}`);
  if ((st.connections || []).length !== 3) fail("connections: " + JSON.stringify(st.connections));
  const seq0 = st.seq;
  const p1 = await openPage(puck, "P1", "", scene.length);
  const p2 = await openPage(puck, "P2", "", scene.length);
  await sleep(2000);

  // Acceptance 6: everything in view below the toolbar.
  const inView = async (page, what) => {
    const v = await handle(page, (h) => h.viewport());
    const out = [];
    for (const e of await els(page)) {
      const x0 = (Math.min(e.x, e.x + e.width) + v.scrollX) * v.zoom, x1 = (Math.max(e.x, e.x + e.width) + v.scrollX) * v.zoom;
      const y0 = (Math.min(e.y, e.y + e.height) + v.scrollY) * v.zoom, y1 = (Math.max(e.y, e.y + e.height) + v.scrollY) * v.zoom;
      if (x0 < 0 || x1 > v.width || y0 < v.top || y1 > v.height) out.push(`${e.id} at ${[x0, y0, x1, y1].map(Math.round)}`);
    }
    if (v.top < 40) fail(`${what}: the toolbar's bottom read as ${v.top}`);
    if (out.length) fail(`${what}: out of view (canvas ${v.width}×${v.height}, toolbar to ${v.top}): ${out.join(", ")}`);
    return v;
  };
  const v1 = await inView(p1, "P1 on open");
  await inView(p2, "P2 on open");
  console.log(`bindings: opened fitted at zoom ${v1.zoom.toFixed(2)}, below a toolbar ending at ${Math.round(v1.top)} px`);

  // Acceptance 3: drawn in Excalifont; the page keeps the font.
  const fonts = await p1.evaluate(() => window.__drawn.filter(([t]) => t.includes("free note")).map(([, f]) => f));
  if (!fonts.length || !fonts.every((f) => /Excalifont/.test(f))) fail("the agent's text was drawn in " + JSON.stringify([...new Set(fonts)]));
  else console.log(`bindings: the agent's text drawn in ${fonts[0]}`);
  if ((await els(p1)).find((e) => e.id === "note").fontFamily !== 5) fail("the page holds the note without font 5");

  // Opening both pages wrote nothing.
  st = await stored(block);
  if (st.seq !== seq0 || posts.length) fail(`opening two pages: seq ${seq0} -> ${st.seq}, sent ${posts.map((p) => p.tag + ":" + p.e.id).join(", ")}`);

  // Acceptance 4: drag a in P1.
  const box = await (await p1.$("canvas.interactive")).boundingBox();
  const screen = (v, x, y) => [box.x + (x + v.scrollX) * v.zoom, box.y + (y + v.scrollY) * v.zoom];
  const before = Object.fromEntries(st.elements.map((e) => [e.id, e]));
  await p1.bringToFront();
  const [sx, sy] = screen(v1, X + 30, Y + 20);
  await p1.mouse.move(sx, sy);
  await p1.mouse.down();
  for (let i = 1; i <= 10; i++) await p1.mouse.move(sx + i * 12, sy + i * 15, { steps: 2 });
  await p1.mouse.up();
  await sleep(300);
  await p1.mouse.click(...screen(v1, X + 1000, Y + 450));
  const moved = await until(async () => {
    const now = Object.fromEntries((await stored(block)).elements.map((e) => [e.id, e]));
    return now.a.x !== before.a.x && now["a-l"].x !== before["a-l"].x && JSON.stringify(now.ab.points) !== JSON.stringify(before.ab.points) &&
      (now.ac.x !== before.ac.x || JSON.stringify(now.ac.points) !== JSON.stringify(before.ac.points));
  }, 10000);
  st = await stored(block);
  const after = Object.fromEntries(st.elements.map((e) => [e.id, e]));
  if (!moved) fail(`the drag didn't move the shape, its label and both arrows on the server: a ${before.a.x}->${after.a.x}, label ${before["a-l"].x}->${after["a-l"].x}, ab ${JSON.stringify(before.ab.points)}->${JSON.stringify(after.ab.points)}, ac ${before.ac.x}->${after.ac.x}`);
  for (const [id, s, e] of [["ab", "a", "b"], ["ac", "a", "c"], ["bc", "b", "c"]]) {
    if (after[id].startBinding?.elementId !== s || after[id].endBinding?.elementId !== e) fail(`after the drag ${id} binds ${after[id].startBinding?.elementId}-${after[id].endBinding?.elementId}`);
  }
  const sameOnP2 = await until(async () => {
    const two = Object.fromEntries((await els(p2)).map((e) => [e.id, e]));
    return ["a", "a-l", "ab", "ac"].every((id) => two[id] && two[id].x === after[id].x && two[id].y === after[id].y && JSON.stringify(two[id].points || null) === JSON.stringify(after[id].points || null));
  });
  if (!sameOnP2) fail("P2 doesn't show the dragged shape, label and arrows as stored");
  if (moved) console.log(`bindings: a drag moved a by ${Math.round(after.a.x - before.a.x)},${Math.round(after.a.y - before.a.y)}; its label and both arrows followed, bindings kept, P2 the same`);
  for (const { tag, e } of posts) if (e.type === "text" && typeof e.fontFamily !== "number") fail(`${tag} sent text ${e.id} without a font`);

  // Plan review M5: an arrow bound to an image the page holds aside.
  const png = "data:image/png;base64," + ownerPNG(40, 30).toString("base64");
  await handle(p1, (h, png) => h.testFile("held-file", png), png);
  await handle(p1, (h, X, Y) => h.testAdd({ id: "held-img", type: "image", fileId: "held-file", status: "saved", x: X, y: Y + 700, width: 200000, height: 150, boundElements: [{ id: "to-img", type: "arrow" }] }), X, Y);
  await handle(p1, (h, X, Y) => h.testAdd({ id: "to-img", type: "arrow", x: X + 300, y: Y + 775, width: 96, height: 0, points: [[0, 0], [-96, 0]],
    startBinding: null, endBinding: { elementId: "held-img", focus: 0, gap: 4 } }), X, Y);
  await handle(p1, (h) => h.flush());
  const keptArrow = await until(async () => (await stored(block)).elements.some((e) => e.id === "to-img" && e.endBinding?.elementId === "held-img"));
  st = await stored(block);
  if (!keptArrow || st.elements.some((e) => e.id === "held-img")) fail(`the arrow to the held-aside image: ${JSON.stringify(st.elements.find((e) => e.id === "to-img"))}, image stored: ${st.elements.some((e) => e.id === "held-img")}`);
  await sleep(1000);
  if ((await els(p1)).find((e) => e.id === "to-img")?.endBinding !== "held-img") fail("the page lost the arrow's binding to the held-aside image");
  await handle(p1, (h) => { const e = h.elements().find((x) => x.id === "held-img"); h.testEdit("held-img", { width: 200 }, 4242); });
  await handle(p1, (h) => h.flush());
  const whole = await until(async () => {
    const now = Object.fromEntries((await stored(block)).elements.map((e) => [e.id, e]));
    return now["held-img"] && (now["held-img"].boundElements || []).some((b) => b.id === "to-img") && now["to-img"].endBinding?.elementId === "held-img";
  }, 10000);
  if (!whole) fail("once the image was within bounds, the pair wasn't whole on the server");
  else console.log("bindings: an arrow bound to a held-aside image kept its binding; the pair was whole once the image saved");

  // Acceptance 6, a reconnect's scene keeps a moved view.
  await p2.bringToFront();
  await p2.mouse.move(640, 600);
  await p2.mouse.wheel({ deltaY: 300 });
  await sleep(300);
  const movedView = await handle(p2, (h) => h.viewport());
  const current = (await stored(block)).elements;
  await handle(p2, (h, els) => h.push({ elements: els, files: {} }, true), current);
  await sleep(500);
  const afterPush = await handle(p2, (h) => h.viewport());
  if (afterPush.scrollX !== movedView.scrollX || afterPush.scrollY !== movedView.scrollY || afterPush.zoom !== movedView.zoom) fail(`a reconnect's scene moved the view: ${JSON.stringify(movedView)} -> ${JSON.stringify(afterPush)}`);

  // Acceptance 8: the more-tools menu.
  await p1.bringToFront();
  await p1.click(".App-toolbar__extra-tools-trigger");
  await sleep(400);
  const entries = await p1.evaluate(() => [...document.querySelectorAll(".App-toolbar__extra-tools-dropdown .dropdown-menu-item, .App-toolbar__extra-tools-dropdown div")].map((e) => e.textContent.trim()).filter(Boolean));
  if (!entries.length) fail("the more-tools menu didn't open");
  const offered = entries.filter((t) => /embed|mermaid|generate/i.test(t));
  if (offered.length) fail("the more-tools menu offers " + JSON.stringify([...new Set(offered)]));
  else console.log(`bindings: more tools: ${[...new Set(entries)].filter((t) => t.length < 30).join(", ")}`);
  await p1.keyboard.press("Escape");
  // The command palette: Excalidraw 0.18.1 renders it only when the host
  // includes its CommandPalette component, which the page doesn't, so its
  // shortcut opens nothing and nothing there offers Mermaid or Web Embed.
  await p1.mouse.click(...screen(v1, X + 1000, Y + 450));
  await p1.evaluate(() => window.dispatchEvent(new KeyboardEvent("keydown", { key: "/", code: "Slash", ctrlKey: true, metaKey: true, bubbles: true })));
  if (await p1.waitForSelector(".command-palette-dialog", { timeout: 2000 }).catch(() => null)) fail("the command palette opened; check it for Mermaid and Web Embed");
  else console.log("bindings: no command palette opens");

  // Acceptance 8: library links.
  const link = "addLibrary=" + encodeURIComponent("https://libraries.example/lib.excalidrawlib") + "&token=t1";
  for (const [what, suffix] of [["hash", "#" + link], ["query", "?" + link]]) {
    const page = await openPage(puck, "lib-" + what, suffix, 3);
    const noted = await until(async () => (await page.evaluate(() => document.body.innerText)).includes("Library links aren't opened here"), 5000);
    const url = await page.evaluate(() => location.href);
    if (!noted) fail(`a library link by ${what}: no note`);
    if (/addLibrary|token=/.test(url)) fail(`a library link by ${what}: still in the URL: ${url}`);
    if (what === "hash") {
      await page.evaluate((l) => { location.hash = l; }, link);
      await sleep(1000);
      const again = await page.evaluate(() => location.href);
      if (/addLibrary/.test(again)) fail(`a library link by a hash change stayed in the URL: ${again}`);
      if (!(await page.evaluate(() => document.body.innerText)).includes("Library links aren't opened here")) fail("a library link by a hash change: no note");
    }
    await page.close();
  }
  if (libraryRequests.length) fail("library links were fetched: " + libraryRequests.join(", "));
  else console.log("bindings: library links by hash, query and hash change noted, cleared and not fetched");

  // Acceptance 6: an empty board, and a very wide one.
  const empty = await mcp("puck_save", { request_id: "browser-fit-empty-01", puck: { scope: { kind: "project", id: "fit-empty" }, title: "Empty", blocks: [{ type: "board", elements: [] }] } });
  const wide = await mcp("puck_save", { request_id: "browser-fit-wide-01", puck: { scope: { kind: "project", id: "fit-wide" }, title: "Wide", blocks: [{ type: "board", elements: [
    { id: "w1", type: "rectangle", x: -900000, y: 0, width: 100, height: 100 }, { id: "w2", type: "rectangle", x: 900000, y: 0, width: 100, height: 100 }] }] } });
  if (!empty.ok || !wide.ok) fail("fit boards: " + JSON.stringify([empty.error, wide.error]));
  else {
    const pe = await openPage(empty.result.puck_id, "empty", "", 0);
    const ve = await handle(pe, (h) => h.viewport());
    if (ve.scrollX !== 0 || ve.scrollY !== 0 || ve.zoom !== 1) fail("an empty board didn't open at the default view: " + JSON.stringify(ve));
    await pe.close();
    const pw = await openPage(wide.result.puck_id, "wide", "", 2);
    const vw = await handle(pw, (h) => h.viewport());
    if (vw.zoom > 0.1001) fail("a very wide board opened at zoom " + vw.zoom);
    else console.log(`bindings: an empty board at the default view; a 1,800,000-unit board at zoom ${vw.zoom}`);
    await pw.close();
  }
  await p1.close(); await p2.close(); await control.close();
}

// The owner's pages under auth loopback-trust in a real browser (#428;
// bin/holotable-browser-test loopback, docs/development.md). It builds the
// binary, serves a throwaway signet on a free loopback port, and drives the
// locally installed Chrome with a virtual authenticator as the owner's
// passkey:
//   - an agent's link carries a link_note until the passkey is enrolled
//     through `server owner enroll`'s link; signed out, the link shows the
//     sign-in page, then the board;
//   - under the narrowed policy and the opener header: the owner draws and
//     drops an image, an agent's save shows without a reload, fonts load,
//     and export writes a PNG and an SVG, with no policy violation;
//   - script on the board page and the sign-in page can't call /mcp,
//     directly or from a window it opens on any response of this origin.
//     Each route has a control: the same page under connect-src 'self' and
//     without the opener header reaches /mcp that way;
//   - a page opened on 127.0.0.1 goes to public_url, MCP needs no token on
//     either name, and another localhost port receives the session cookie
//     (the exposure docs/server.md states).
// --binary=FILE tests that binary instead of building one.
// --screenshot=FILE keeps a picture of the board after the agent's edit.
//
// With --proxy the owner's pages are at pages_url (#433), behind a TLS and
// HTTP/2 proxy this script runs for a made-up name: simulated, not Tailscale
// Serve. The same drawing, live edits and exports run there, and then:
//   - a page opened on localhost goes to pages_url;
//   - script on a board page reaches MCP at neither address, and with the
//     page's policy off its own address has no MCP to reach;
//   - a page on another host of the same site can start none of the board's
//     requests as the owner, by fetch, image, frame, prefetch or prerender, and
//     its links to the page still open the board: directly, through localhost,
//     and after the page's prefetch or prerender was refused;
//   - a service on another port of the name receives the session cookie, and
//     one on another path reads a board (the exposures the docs state).
// With --address=https://NAME the pages are at a real proxy's address instead,
// and the last line is skipped. The script prints the pages_listen to aim the
// proxy at and waits for it. It prints the address as HOST.TAILNET.ts.net.
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { createServer, request } from "node:http";
import { createSecureServer } from "node:http2";
import { copyFileSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import puppeteer from "puppeteer-core";

const repo = new URL("../../", import.meta.url).pathname;
const chrome = process.env.CHROME_PATH || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const screenshot = (process.argv.find((a) => a.startsWith("--screenshot=")) || "").slice("--screenshot=".length);
const address = (process.argv.find((a) => a.startsWith("--address=")) || "").slice("--address=".length);
const built = (process.argv.find((a) => a.startsWith("--binary=")) || "").slice("--binary=".length);
const simulated = process.argv.includes("--proxy");
const remote = simulated || Boolean(address);
const name = simulated ? "host.tailnet.example" : address && new URL(address).hostname;
const say = (text) => (address ? String(text).replaceAll(name, "HOST.TAILNET.ts.net") : String(text));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const failures = [];
const check = (ok, what) => { if (!ok) failures.push(what); return ok; };
const until = async (what, ok, ms = 15000) => {
  for (const end = Date.now() + ms; Date.now() < end; await sleep(150)) if (await ok()) return true;
  return check(false, what);
};

const dir = mkdtempSync(join(tmpdir(), "mandalore-loopback-"));
const binary = join(dir, "mandalore");
const config = join(dir, "server.json");
const run = (...args) => JSON.parse(execFileSync(binary, args, { encoding: "utf8" }));
const freePort = () => new Promise((resolve) => {
  const s = createServer().listen(0, "127.0.0.1", () => { const { port } = s.address(); s.close(() => resolve(port)); });
});

const stop = async () => {
  if (!server || server.exitCode !== null) return;
  const exited = new Promise((r) => server.once("exit", r));
  server.kill("SIGTERM");
  await exited;
};

// A TLS proxy for name, over HTTP/2 to the browser: Host passes through and
// the headers Tailscale Serve sets are added. Requests under /other/ go to
// the neighbour, as a second service mounted on the same name would.
const startTLSProxy = async (port, toPages, neighbourPort) => {
  const [key, cert] = ["key.pem", "cert.pem"].map((f) => join(dir, f));
  execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2", "-subj", `/CN=${name}`, "-addext", `subjectAltName=DNS:${name}`, "-keyout", key, "-out", cert], { stdio: "ignore" });
  const s = createSecureServer({ key: readFileSync(key), cert: readFileSync(cert), allowHTTP1: true }, (q, r) => {
    const host = q.headers[":authority"] || q.headers.host;
    const headers = Object.fromEntries(Object.entries(q.headers).filter(([k]) => !k.startsWith(":")));
    const target = !toPages || q.url.startsWith("/other/") ? neighbourPort : toPages;
    const up = request({ host: "127.0.0.1", port: target, method: q.method, path: q.url, headers: { ...headers, host, "x-forwarded-for": "100.64.0.9", "x-forwarded-host": host, "x-forwarded-proto": "https", "tailscale-user-login": "peer@example.com" } }, (a) => {
      if (target === toPages) passed.push({ path: q.url, status: a.statusCode, cookie: Boolean(headers.cookie), site: headers["sec-fetch-site"], mode: headers["sec-fetch-mode"], dest: headers["sec-fetch-dest"], purpose: headers["sec-purpose"] });
      const reply = { ...a.headers };
      for (const h of ["connection", "keep-alive", "transfer-encoding"]) delete reply[h];
      r.writeHead(a.statusCode, reply);
      a.pipe(r);
    });
    up.on("error", () => r.destroy());
    r.on("close", () => up.destroy());
    q.pipe(up);
  });
  const open = new Set();
  s.on("session", (x) => { open.add(x); x.on("close", () => open.delete(x)); });
  s.on("sessionError", () => {});
  await new Promise((r) => s.listen(port, "127.0.0.1", r));
  // Chrome refuses passkeys on a page with a certificate error, so it is told
  // to trust this one key.
  const spki = execFileSync("sh", ["-c", `openssl x509 -in "${cert}" -pubkey -noout | openssl pkey -pubin -outform der`]);
  return { spki: createHash("sha256").update(spki).digest("base64"), port: s.address().port, stop: () => { for (const x of open) x.destroy(); s.close(); } };
};

let server, browser, neighbour, proxy;
const sibling = "other.tailnet.example"; // another host of name's site
const passed = []; // what the TLS proxy passed to the pages, with its answer
const tlsProxies = [];
try {
  if (built) copyFileSync(built, binary);
  else execFileSync("go", ["build", "-o", binary, "./cmd/mandalore"], { cwd: repo, stdio: ["ignore", "inherit", "inherit"] });
  const port = await freePort();
  const local = `http://localhost:${port}`;
  const pagesPort = remote && await freePort();
  let received = "";
  neighbour = createServer((q, r) => { received = q.headers.cookie || received; r.setHeader("Content-Type", "text/html"); r.end("neighbour"); });
  await new Promise((r) => neighbour.listen(0, "127.0.0.1", r));
  if (simulated) {
    tlsProxies.push(await startTLSProxy(0, pagesPort, neighbour.address().port));
    tlsProxies.push(await startTLSProxy(0, 0, neighbour.address().port));
  }
  const origin = simulated ? `https://${name}:${tlsProxies[0].port}` : address || local;
  mkdirSync(join(dir, "state", "signet"), { recursive: true, mode: 0o700 });
  const database = join(dir, "state", "signet", "signet.db");
  const signet = run("signet", "create", "--to", database, "--name", "Example", "--device-label", "server").result.signet_id;
  const serve = async (publicURL) => {
    writeFileSync(config, JSON.stringify({ listen: `127.0.0.1:${port}`, public_url: publicURL, state_dir: join(dir, "state"), owner: { name: "Example" },
      auth: "loopback-trust", local_scope: "read-write", ...(remote && { pages_url: origin, pages_listen: `127.0.0.1:${pagesPort}` }), signets: [{ slug: "example", database, signet_id: signet }] }), { mode: 0o600 });
    server = spawn(binary, ["serve", "--config", config], { stdio: "ignore" });
    await until("the server never answered", () => http("GET", `localhost:${port}`, "/healthz").then((r) => r.status === 200, () => false));
  };

  const http = (method, host, path, headers = {}, body = "") => new Promise((resolve, reject) => {
    const q = request({ host: "127.0.0.1", port, method, path, headers: { Host: host, ...headers } }, (r) => {
      let text = "";
      r.on("data", (d) => (text += d));
      r.on("end", () => resolve({ status: r.statusCode, headers: r.headers, text }));
    });
    q.on("error", reject);
    q.end(body);
  });
  const mcpHeaders = { "Content-Type": "application/json", Accept: "application/json, text/event-stream", "Mcp-Protocol-Version": "2025-11-25" };
  const mcpBody = (name, args) => JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args } });
  const mcp = async (name, args, host = `127.0.0.1:${port}`) => {
    const r = await http("POST", host, "/mcp", mcpHeaders, mcpBody(name, args));
    const line = r.text.split("\n").find((l) => l.startsWith("data: "));
    return JSON.parse(JSON.parse(line ? line.slice(6) : r.text).result.content[0].text);
  };
  await serve(local);

  const trust = simulated ? [`--host-resolver-rules=MAP ${name} 127.0.0.1, MAP ${sibling} 127.0.0.1`, "--ignore-certificate-errors-spki-list=" + tlsProxies.map((x) => x.spki).join(",")] : [];
  browser = await puppeteer.launch({ executablePath: chrome, headless: true, args: ["--no-first-run", "--no-default-browser-check", ...trust] });
  console.log(`browser: ${await browser.version()}, headless, with a virtual authenticator${simulated ? ", behind a simulated proxy" : ""}`);
  const page = await browser.newPage();
  if (address) {
    console.log(`aim the proxy at http://127.0.0.1:${pagesPort}`);
    page.setDefaultNavigationTimeout(90000);
    await until("the address never answered", () => page.goto(origin + "/owner/enroll").then((r) => r.status() === 200, () => false), 180000);
  }
  await page.setViewport({ width: 1280, height: 900 });
  const cdp = await page.createCDPSession();
  await cdp.send("WebAuthn.enable");
  await cdp.send("WebAuthn.addVirtualAuthenticator", { options: { protocol: "ctap2", transport: "internal", hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });
  const problems = [];
  page.on("pageerror", (e) => problems.push("page error: " + e.message));
  const loaded = [];
  page.on("requestfinished", (r) => loaded.push(r.url()));
  await page.evaluateOnNewDocument(() => {
    for (const name of ["showSaveFilePicker", "showOpenFilePicker", "showDirectoryPicker"]) {
      try { delete Window.prototype[name]; } catch {}
      try { delete window[name]; } catch {}
    }
    window.__violations = [];
    document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.violatedDirective + " " + e.blockedURI));
  });
  const picture = (color) => page.evaluate((color) => {
    const c = Object.assign(document.createElement("canvas"), { width: 120, height: 80 });
    const g = c.getContext("2d");
    g.fillStyle = color;
    g.fillRect(0, 0, 120, 80);
    return c.toDataURL("image/png").split(",")[1];
  }, color);

  // The agent draws before any passkey exists.
  await mcp("bounty_save", { request_id: "loopback-bounty-0001", label: { scope: { kind: "project", id: "orchard" }, name: "Orchard", description: "A synthetic bounty.", reason: "Browser test" } });
  const drawn = await mcp("puck_save", { request_id: "loopback-puck-000001", puck: { scope: { kind: "project", id: "orchard" }, title: "Orchard plan", blocks: [{ type: "board",
    files: { agentpicture: await picture("#2f9e44") }, elements: [
      { id: "bed-a", type: "rectangle", x: 420, y: 160, width: 220, height: 110, backgroundColor: "#a5d8ff", fillStyle: "solid" },
      { id: "words", type: "text", x: 440, y: 200, width: 170, height: 30, text: "Drawn by the agent", originalText: "Drawn by the agent", fontSize: 18 },
      { id: "picture", type: "image", x: 700, y: 160, width: 120, height: 80, fileId: "agentpicture", status: "saved" }] }] } });
  if (!drawn.ok) throw new Error("puck_save: " + JSON.stringify(drawn.error));
  const { link, puck_id: puck, blocks: [{ block_id: board }] } = drawn.result;
  const elements = async () => (await mcp("get", { id: board })).result.block.elements;
  check(link === `${origin}/p/${puck}` && /server owner enroll/.test(drawn.result.link_note || ""), "before enrollment: no link_note naming the command");

  // Enrollment, then sign-in from signed out.
  await page.goto(run("server", "owner", "enroll", "--config", config).result.link);
  await page.click("#enroll");
  await page.waitForFunction(() => /Passkey saved/.test(document.getElementById("status").textContent), { timeout: 10000 });
  check(!(await mcp("get", { id: puck })).result.puck.link_note, "after enrollment: link_note is still there");
  const cookies = (await cdp.send("Network.getAllCookies")).cookies;
  check(cookies.length === 1 && cookies[0].name === (remote ? "__Host-mandalore-owner" : `mandalore-owner-${port}`) && cookies[0].secure === remote && cookies[0].httpOnly && cookies[0].sameSite === "Lax" && cookies[0].domain === new URL(origin).hostname, "the session cookie: " + JSON.stringify(cookies.map(({ value, ...c }) => c)));
  await cdp.send("Network.clearBrowserCookies");
  await page.goto(`${remote ? local : `http://127.0.0.1:${port}`}/p/${puck}`);
  check(page.url() === link, "a page on another name didn't go to the owner's address");
  check(await page.$("#login"), "signed out, the link shows no sign-in page");
  await page.click("#login");
  const ready = () => page.waitForFunction(() => {
    const b = window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0];
    return b && b.handle && b.handle.elements().length >= 3;
  }, { timeout: 30000 });
  await ready();
  console.log(`enrolled, signed out, redirected from ${remote ? "localhost" : "127.0.0.1"} and signed in: the board is open`);

  // The page under both headers.
  await page.evaluate(() => { window.__sameLoad = true; });
  const canvas = await (await page.$("canvas.interactive")).boundingBox();
  const at = (x, y) => [canvas.x + x, canvas.y + y];
  await page.mouse.click(...at(1000, 700));
  await page.keyboard.press("r");
  await page.mouse.move(...at(500, 600));
  await page.mouse.down();
  await page.mouse.move(...at(620, 690), { steps: 6 });
  await page.mouse.up();
  await until("the owner's rectangle never reached the agent", async () => (await elements()).filter((e) => e.type === "rectangle").length === 2);
  await page.evaluate(async (b64, x, y) => {
    const data = new DataTransfer();
    data.items.add(new File([Uint8Array.from(atob(b64), (c) => c.charCodeAt(0))], "owner.png", { type: "image/png" }));
    const target = document.querySelector(".excalidraw .excalidraw-container") || document.querySelector(".excalidraw");
    for (const type of ["dragenter", "dragover", "drop"]) target.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, dataTransfer: data }));
  }, await picture("#e8590c"), ...at(800, 600));
  await until("the owner's dropped image never reached the agent", async () => (await elements()).filter((e) => e.type === "image" && e.fileId).length === 2);
  const { seq } = (await mcp("get", { id: board })).result.block;
  const live = await mcp("puck_save", { request_id: "loopback-puck-000002", puck: { puck_id: puck, blocks: [{ block_id: board, base_seq: seq, partial: true, elements: [
    { id: "live", type: "rectangle", x: 420, y: 310, width: 400, height: 70, backgroundColor: "#ffec99", fillStyle: "solid" },
    { id: "live-words", type: "text", x: 440, y: 330, width: 360, height: 30, text: "Added by the agent while the page was open", originalText: "Added by the agent while the page was open", fontSize: 18 }] }] } });
  check(live.ok && !live.result.link_note, "the agent's second save: " + JSON.stringify(live.error || live.result));
  await page.waitForFunction(() => [...window.__mandaloreBoards.values()][0].handle.elements().some((e) => e.id === "live"), { timeout: 15000 }).catch(() => check(false, "the agent's edit never showed on the open page"));
  check(await page.evaluate(() => window.__sameLoad === true), "the page reloaded");
  const rendered = await mcp("puck_render", { puck_id: puck, format: "png" });
  check(rendered.ok && rendered.result.element_count === (await elements()).length, "puck_render doesn't show every element");
  await sleep(800);
  check(loaded.some((u) => u.startsWith(origin + "/b/")), "no board image was loaded");
  check(loaded.some((u) => u.startsWith(origin + "/h/") && u.endsWith(".woff2")), "no font was loaded");
  if (screenshot) await page.screenshot({ path: screenshot });

  const before = await page.evaluate(() => window.__violations.splice(0));
  check(!before.length, "policy violations before export: " + before.join("; "));
  // With the dropped image still selected, export would cover only it.
  await page.keyboard.press("Escape");
  await page.mouse.click(...at(1000, 700));
  const downloads = join(dir, "downloads");
  mkdirSync(downloads);
  await (await browser.target().createCDPSession()).send("Browser.setDownloadBehavior", { behavior: "allow", downloadPath: downloads });
  for (const [kind, magic] of [["PNG", Buffer.from([0x89, 0x50, 0x4e, 0x47])], ["SVG", Buffer.from("<svg")]]) {
    await page.click('[data-testid="main-menu-trigger"]');
    await (await page.waitForSelector('[data-testid="image-export-button"]', { visible: true, timeout: 5000 })).click();
    await page.waitForSelector(".ImageExportModal button", { visible: true, timeout: 5000 });
    await sleep(500);
    await page.evaluate((kind) => [...document.querySelectorAll(".ImageExportModal button")].find((b) => b.textContent.trim() === kind).click(), kind);
    const file = () => readdirSync(downloads).find((f) => f.endsWith("." + kind.toLowerCase()));
    if (await until(`no ${kind} was exported`, file)) {
      const bytes = readFileSync(join(downloads, file()));
      check(bytes.includes(magic), `the ${kind} export isn't one`);
      if (kind === "SVG") check(bytes.includes("@font-face") && bytes.includes("data:font/woff2"), "the SVG export embeds no font");
    }
    await page.keyboard.press("Escape");
    await sleep(300);
  }
  // Exporting text trips script-src and style-src under auth oauth's policy
  // too, and still writes both files; nothing else may be refused.
  const violations = [...new Set(await page.evaluate(() => window.__violations))];
  const others = violations.filter((v) => v !== "script-src eval" && v !== "style-src-attr inline");
  check(!others.length && !problems.length, "problems on the page: " + [...others, ...problems].join("; "));
  console.log(`under both headers: owner edit, dropped image, live agent edit, fonts, exports ${readdirSync(downloads).map((f) => f.split(".").pop()).join(" and ")}; no policy violation, except on export: ${violations.join(", ") || "none"}`);

  if (remote) await behindProxy();
  else await onLocalhost();

  // Script on a board page at pages_url, then the name's exposures.
  async function behindProxy() {
    const save = (id) => mcpBody("bounty_save", { request_id: `pages-script-${id}`, label: { scope: { kind: "project", id }, name: id, description: "Saved by page script.", reason: "Browser test" } });
    const calls = async (p, id) => p.evaluate(async (local, headers, body) => {
      const go = (url, init) => fetch(url, init).then((r) => "answered " + (r.status || r.type), () => "blocked");
      return { own: await go("/mcp", { method: "POST", headers, body }), local: await go(local + "/mcp", { method: "POST", headers, body }),
        simple: await go(local + "/mcp", { method: "POST", mode: "no-cors", headers: { "Content-Type": "text/plain" }, body }) };
    }, local, mcpHeaders, save(id));
    const shipped = await calls(page, "shipped");
    check(Object.values(shipped).every((v) => v === "blocked"), "script on the board page reached a server: " + JSON.stringify(shipped));
    const open = await browser.newPage();
    await open.setBypassCSP(true);
    await open.goto(link);
    check(!(await open.$("#login")), "the page without its policy isn't signed in");
    const bare = await calls(open, "bare");
    check(bare.own === "answered 404" && bare.local === "blocked", "with the policy off: " + JSON.stringify(bare));
    await open.close();
    const bounties = JSON.stringify((await mcp("bounty_list", {})).result);
    check(bounties.includes("orchard") && !bounties.includes("Saved by page script"), "page script saved through MCP");
    console.log(`script on the board page, shipped: ${JSON.stringify(shipped)}; with its policy off: ${JSON.stringify(bare)}; nothing was saved`);
    check((await mcp("creed_get", {})).ok, "MCP without a token failed on loopback");
    if (!simulated) return;
    await fromASibling();
    received = "";
    await page.goto(`https://${name}:${tlsProxies[1].port}/`);
    check(received.startsWith("__Host-mandalore-owner="), "another port of the name didn't receive the cookie: correct the docs");
    await page.goto(`${origin}/other/`);
    const read = await page.evaluate((path) => fetch(path).then((r) => r.text()), `/p/${puck}`);
    check(read.includes("csrf-token") && !read.includes('id="login"'), "a page on another path couldn't read the board: correct the docs");
    console.log("another port of the name received the session cookie, and a page on another path read the board, as documented");
  }

  // A page on another host of the site, with the owner signed in.
  async function fromASibling() {
    const other = await browser.newPage();
    const visit = () => other.goto(`https://${sibling}:${tlsProxies[1].port}/`);
    await visit();
    passed.length = 0;
    await other.evaluate(async (base) => {
      const wait = (ms) => new Promise((r) => setTimeout(r, ms));
      for (const path of ["/events", "/render.png"]) {
        const stop = new AbortController();
        fetch(`${base + path}?by=fetch`, { mode: "no-cors", credentials: "include", signal: stop.signal }).catch(() => {});
        new Image().src = `${base + path}?by=image`;
        const frame = Object.assign(document.createElement("iframe"), { src: `${base + path}?by=frame` });
        document.body.append(frame);
        await wait(1500);
        stop.abort();
        frame.remove();
      }
    }, link);
    const tried = passed.filter((r) => r.path.includes("?by="));
    console.log("from another host of the site: " + tried.map((r) => `${r.path.slice(`/p/${puck}`.length)} ${r.site} ${r.mode} ${r.dest} ${r.status}`).join("; "));
    check(tried.length === 6 && tried.every((r) => r.cookie && r.site === "same-site"), "the other host's requests didn't all carry the owner's cookie, so they show nothing");
    check(tried.every((r) => r.status === 403), "a page on another host of the site started a request as the owner");
    // Speculation rules: Chrome loads these as the owner, as if typed.
    const ahead = (how, url) => other.evaluate((how, url) => document.head.append(Object.assign(document.createElement("script"), { type: "speculationrules", textContent: JSON.stringify({ [how]: [{ source: "list", urls: [url], eagerness: "immediate" }] }) })), how, url);
    const early = [];
    for (const how of ["prefetch", "prerender"]) for (const path of ["/events", "/render.png"]) {
      await visit();
      const url = `${link}${path}?ahead=${how}`;
      await ahead(how, url);
      if (await until(`Chrome never sent the ${how} of ${path}`, () => passed.some((r) => url.endsWith(r.path)), 8000)) early.push(...passed.filter((r) => url.endsWith(r.path)));
    }
    console.log("loaded early: " + early.map((r) => `${r.path.slice(`/p/${puck}`.length)} ${r.site} ${r.purpose} ${r.status}`).join("; "));
    check(early.every((r) => r.cookie && /prefetch/.test(r.purpose || "")), "the early loads didn't carry the owner's cookie and Sec-Purpose, so they show nothing");
    check(early.every((r) => r.status === 403), "another host's page had Chrome start a request early as the owner");
    for (const [what, url, how] of [["the page", link], ["the page on localhost", `${local}/p/${puck}`], ["a page it prefetched", `${link}?opened=prefetch`, "prefetch"], ["a page it prerendered", `${link}?opened=prerender`, "prerender"]]) {
      await visit();
      if (how) {
        await ahead(how, url);
        await until(`the ${how} before the click wasn't refused`, () => passed.some((r) => url.endsWith(r.path) && /prefetch/.test(r.purpose || "") && r.status === 403), 8000);
        await sleep(500);
      }
      await other.evaluate((href) => document.body.append(Object.assign(document.createElement("a"), { id: "go", href, textContent: "open" })), url);
      await Promise.all([other.waitForNavigation(), other.click("#go")]);
      const opened = other.url() === (how ? url : link) && !(await other.$("#login"));
      check(opened, `another host's link to ${what} didn't open the board`);
      if (opened) await other.waitForFunction(() => window.__mandaloreBoards && [...window.__mandaloreBoards.values()][0]?.handle?.elements().length >= 3, { timeout: 30000 }).catch(() => check(false, `the board opened from ${what} never drew`));
    }
    await other.close();
    const refused = passed.filter((r) => r.site === "same-origin" && r.status === 403 && !r.purpose);
    check(!refused.length, "the page's own requests were refused: " + JSON.stringify(refused));
    console.log("its links open the board signed in: directly, through localhost, and after a refused prefetch or prerender");
  }

  // Page script and /mcp. The control is the same server behind a relay
  // that puts each page back to connect-src 'self' with no opener header.
  async function onLocalhost() {
  const call = mcpBody("creed_get", {});
  const routes = { "a 404": "/nothing-here", "/healthz": "/healthz", "a 431": "/" + "x".repeat(30000), "the sign-in page": `/p/${puck}?other`, "GET /mcp": "/mcp", "about:blank": "about:blank" };
  const session = (await cdp.send("Network.getAllCookies")).cookies[0].value;
  const probe = async (target, base, control) => {
    const context = await browser.createBrowserContext();
    if (target === "board page") await context.setCookie({ name: `mandalore-owner-${new URL(base).port}`, value: session, domain: "localhost", path: "/", httpOnly: true, sameSite: "Lax" });
    const p = await context.newPage();
    await p.evaluateOnNewDocument(() => { window.__violations = []; document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.effectiveDirective)); });
    await p.goto(`${base}/p/${puck}`);
    check(Boolean(await p.$("#login")) === (target === "sign-in page"), `the ${target} probe opened the wrong page`);
    const post = { method: "POST", headers: mcpHeaders, body: call };
    const out = { direct: await p.evaluate((post) => fetch("/mcp", post).then((r) => "reached " + r.status, () => "blocked"), post) };
    if (!control) {
      check((await p.evaluate(() => window.__violations)).includes("connect-src"), `${target}: the direct call failed without a connect-src violation`);
      // The same page's own path still answers, so a block isn't an outage.
      const own = target === "board page" ? [`/p/${puck}/render.svg`, {}] : ["/owner/login/begin", { method: "POST", body: "{}" }];
      check((await p.evaluate((path, init) => fetch(path, init).then((r) => r.status, () => 0), ...own)) === 200, `${target}: its own path doesn't answer`);
    }
    for (const [name, url] of Object.entries(routes)) {
      out[name] = await p.evaluate(async (url, post) => {
        const w = window.open(url);
        if (!w) return "no window";
        await new Promise((r) => setTimeout(r, 1200));
        try {
          const r = await w.fetch(new URL("/mcp", location.href).href, post);
          return "reached " + r.status;
        } catch (e) {
          return "blocked";
        } finally {
          try { w.close(); } catch {}
        }
      }, url, post);
    }
    await context.close();
    return out;
  };
  const targets = ["board page", "sign-in page"];
  const shippedBy = {};
  for (const target of targets) shippedBy[target] = await probe(target, origin, false);
  await stop();
  proxy = createServer({ maxHeaderSize: 1 << 20 }, (q, r) => {
    const up = request({ host: "127.0.0.1", port, method: q.method, path: q.url, headers: q.headers }, (a) => {
      const headers = { ...a.headers };
      delete headers["cross-origin-opener-policy"];
      if (headers["content-security-policy"]) headers["content-security-policy"] = headers["content-security-policy"].replace(/connect-src [^;]*/, "connect-src 'self'");
      r.writeHead(a.statusCode, headers);
      a.pipe(r);
    });
    up.on("error", () => r.destroy());
    r.on("close", () => up.destroy());
    q.pipe(up);
  });
  await new Promise((r) => proxy.listen(0, "127.0.0.1", r));
  const relayed = `http://localhost:${proxy.address().port}`;
  await serve(relayed);
  for (const target of targets) {
    const shipped = shippedBy[target], control = await probe(target, relayed, true);
    for (const name of Object.keys(shipped)) {
      check(shipped[name] === "blocked", `${target}: script reached /mcp through ${name}: ${shipped[name]}`);
      check(control[name] === "reached 200", `${target}: the control through ${name} shows nothing: ${control[name]}`);
    }
    console.log(`script on the ${target}, shipped: ${JSON.stringify(shipped)}`);
    console.log(`script on the ${target}, control: ${JSON.stringify(control)}`);
  }
  await stop();
  await serve(origin);

  // MCP as before, and the cookie's exposure to other localhost ports.
  for (const host of ["127.0.0.1", "localhost"]) check((await mcp("creed_get", {}, `${host}:${port}`)).ok, `MCP without a token failed on ${host}`);
  received = "";
  await page.goto(`http://localhost:${neighbour.address().port}/`);
  check(received.startsWith(`mandalore-owner-${port}=`), "another localhost port didn't receive the cookie: correct docs/server.md");
  console.log("MCP needs no token on either name; another localhost port receives the session cookie, as documented");
  }
} catch (e) {
  failures.push(e.stack);
} finally {
  if (browser) await browser.close();
  for (const x of tlsProxies) x.stop();
  if (neighbour) neighbour.close();
  if (proxy) {
    proxy.closeAllConnections();
    proxy.close();
  }
  await stop();
  rmSync(dir, { recursive: true, force: true });
}
for (const f of failures) console.error("FAIL " + say(f));
console.log(failures.length ? "loopback browser test FAILED" : "loopback browser test passed");
process.exit(failures.length ? 1 : 0);

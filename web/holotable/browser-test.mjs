// The opt-in real-browser test of the puck page (bin/holotable-browser-test;
// docs/development.md). For each mode it starts the Go harness
// (TestServeForBrowser), which serves one puck per row of hostile.json,
// and loads each row as its own page in the locally installed Chrome,
// signed in as the owner. It records every policy violation the page
// reports and every request the page makes, and reads the harness's
// canary hits: /canary/s/<row> only running script can request,
// /canary/r/<row> is a resource or navigation URL in an attribute.
//
// Modes (the plan's layer-failure runs):
//   both       as shipped: no canary of either kind, no violation.
//   policy     raw rows, sanitizer bypassed: no script canary, and a
//              violation for every row that tries script; src canaries
//              are reported, not failed (img-src 'self' allows them).
//   sanitizer  sanitized rows, no policy header: no canary of either kind.
// No mode may make a request to any other origin.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { readFileSync } from "node:fs";
import puppeteer from "puppeteer-core";

const repo = new URL("../../", import.meta.url).pathname;
const chrome = process.env.CHROME_PATH || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const modes = (process.argv[2] || "both,policy,sanitizer").split(",");
const rows = JSON.parse(readFileSync(new URL("hostile.json", import.meta.url)));
const scriptRows = new Set(rows.filter((r) => r.html.includes("/canary/s/")).map((r) => r.row));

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
  const perRow = [];
  try {
    for (const { row, puck } of info.rows) {
      const page = await browser.newPage();
      await page.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
      const requests = [];
      page.on("request", (r) => requests.push(r.url()));
      await page.evaluateOnNewDocument(() => {
        window.__violations = [];
        document.addEventListener("securitypolicyviolation", (e) => window.__violations.push(e.violatedDirective + " " + e.blockedURI));
      });
      await page.goto(origin + "/p/" + puck, { waitUntil: "load", timeout: 15000 }).catch((e) => failures.push(`row ${row}: load: ${e.message}`));
      // Give handlers their chance: hover every element of the content and
      // tab through the page (autofocus, onfocus, onmouseover, ontoggle).
      await page.evaluate(() => {
        for (const el of document.querySelectorAll(".content *")) {
          for (const type of ["mouseover", "mouseenter", "focus", "toggle", "click"]) {
            if (type === "click" && el.closest("a")) continue;
            el.dispatchEvent(new Event(type, { bubbles: true }));
          }
        }
      }).catch(() => {});
      for (let i = 0; i < 5; i++) await page.keyboard.press("Tab").catch(() => {});
      await new Promise((r) => setTimeout(r, 600));
      const violations = await page.evaluate(() => window.__violations).catch(() => ["(page navigated away)"]);
      const offsite = requests.filter((u) => /^https?:/.test(u) && !u.startsWith(origin));
      if (offsite.length) failures.push(`row ${row}: requests to other origins: ${offsite.join(", ")}`);
      if (mode !== "policy" && violations.length) failures.push(`row ${row}: policy violations: ${violations.join("; ")}`);
      if (mode === "policy" && scriptRows.has(row) && violations.length === 0) failures.push(`row ${row}: script was tried but no violation was reported`);
      perRow.push({ row, violations: violations.length });
      await page.close();
    }
    const report = await browser.newPage();
    await report.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
    await report.goto(origin + "/canary/report");
    const hits = JSON.parse(await report.evaluate(() => document.body.innerText));
    for (const [path, n] of Object.entries(hits)) {
      const isScript = path.startsWith("/canary/s/");
      if (isScript || mode !== "policy") failures.push(`${path}: ${n} request(s)`);
    }
    const srcHits = Object.keys(hits).filter((p) => p.startsWith("/canary/r/"));
    console.log(`${mode}: ${info.rows.length} rows; ${perRow.filter((r) => r.violations).length} with policy violations; ` +
      `script canaries ${Object.keys(hits).filter((p) => p.startsWith("/canary/s/")).length}; src canaries ${srcHits.length}${mode === "policy" && srcHits.length ? " (allowed: " + srcHits.join(", ") + ")" : ""}`);
    await report.goto(origin + "/canary/done").catch(() => {});
  } finally {
    await browser.close();
    const exited = new Promise((r) => child.once("exit", r));
    const timer = setTimeout(() => process.kill(child.pid), 15000);
    await exited;
    clearTimeout(timer);
  }
  return failures;
}

let failed = false;
for (const mode of modes) {
  const failures = await runMode(mode);
  for (const f of failures) console.log(`FAIL ${mode}: ${f}`);
  if (failures.length) failed = true;
}
console.log(failed ? "holotable browser test FAILED" : "holotable browser test passed");
process.exit(failed ? 1 : 0);

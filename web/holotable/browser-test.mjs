// The opt-in real-browser test of the puck page (bin/holotable-browser-test;
// docs/development.md). For each mode it starts the Go harness
// (TestServeForBrowser), which serves one puck per row of hostile.json,
// and loads each row as its own page in the locally installed Chrome,
// signed in as the owner. It records every policy violation the page
// reports and every request the page makes, and reads the harness's
// canary hits: /canary/s/<row> only running script can request,
// /canary/r/<row> is a resource or navigation URL in an attribute.
//
// Modes (the plan's layer-failure runs), run in this order:
//   neither    the calibration, both layers off: shows which rows run
//              script in this browser, and must fire some script canaries,
//              or the canaries prove nothing.
//   both       as shipped: no canary of either kind, no violation.
//   policy     raw rows, sanitizer bypassed: no script canary, and a
//              violation for every row whose script ran in the calibration;
//              src canaries are reported, not failed (img-src 'self'
//              allows them).
//   sanitizer  sanitized rows, no policy header: no canary of either kind.
// No mode but the calibration may load anything from another origin; a
// request the policy blocks before it leaves counts as not loaded.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { readFileSync } from "node:fs";
import puppeteer from "puppeteer-core";

const repo = new URL("../../", import.meta.url).pathname;
const chrome = process.env.CHROME_PATH || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const modes = (process.argv[2] || "neither,both,policy,sanitizer").split(",");
// Rows whose script ran with both layers off (filled by the calibration).
let ranScript = null;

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
      const offsite = [];
      const blocked = (r) => /^csp$|BLOCKED_BY_(CSP|CLIENT)/.test((r.failure() || {}).errorText || "");
      page.on("requestfinished", (r) => { if (/^https?:/.test(r.url()) && !r.url().startsWith(origin)) offsite.push(r.url()); });
      page.on("requestfailed", (r) => { if (/^https?:/.test(r.url()) && !r.url().startsWith(origin) && !blocked(r)) offsite.push(r.url() + " (" + r.failure().errorText + ")"); });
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
      if (offsite.length && mode !== "neither") failures.push(`row ${row}: loads from other origins: ${offsite.join(", ")}`);
      if ((mode === "both" || mode === "sanitizer") && violations.length) failures.push(`row ${row}: policy violations: ${violations.join("; ")}`);
      if (mode === "both") {
        // The editor reads the block back without the page's link labels,
        // so a save never writes them into the stored HTML.
        const clean = await page.evaluate(() => {
          const open = document.querySelector("button.edit-html");
          if (!open) return true;
          open.click();
          const area = document.querySelector("textarea.html-editor");
          return Boolean(area) && !area.value.includes("host-label");
        }).catch(() => false);
        if (!clean) failures.push(`row ${row}: the editor read the page's link labels back`);
        if (row === info.rows[0].row) {
          // An owner's edit: save, and the page shows the sanitized result
          // with the editor closed, not a change from elsewhere.
          await page.evaluate(() => {
            const area = document.querySelector("textarea.html-editor");
            area.value = '<p>edited by the owner <b>bold</b></p><script>fetch("/canary/s/edit")</script>';
            document.querySelector("button.save-html").click();
          }).catch((e) => failures.push(`edit: ${e.message}`));
          await new Promise((r) => setTimeout(r, 1500));
          const shown = await page.evaluate(() => ({
            html: document.querySelector("section.block-html .content")?.innerHTML || "",
            editor: Boolean(document.querySelector("textarea.html-editor")),
            status: document.getElementById("status").textContent,
          })).catch(() => ({ html: "", editor: true, status: "?" }));
          if (!shown.html.includes("edited by the owner <b>bold</b>") || shown.html.includes("script") || shown.editor || /elsewhere/.test(shown.status)) {
            failures.push(`edit: the page showed ${JSON.stringify(shown)}`);
          }
        }
      }
      if (mode === "policy" && ranScript && ranScript.has(row) && violations.length === 0) failures.push(`row ${row}: its script ran without the policy, but the policy reported no violation`);
      perRow.push({ row, violations: violations.length });
      await page.close();
    }
    const report = await browser.newPage();
    await report.setCookie({ name: info.cookie.name, value: info.cookie.value, domain: host, path: "/", secure: true, httpOnly: true, sameSite: "Lax" });
    await report.goto(origin + "/canary/report");
    const hits = JSON.parse(await report.evaluate(() => document.body.innerText));
    if (mode === "neither") {
      ranScript = new Set(Object.keys(hits).filter((p) => p.startsWith("/canary/s/")).map((p) => Number(p.split("/").pop())));
      if (ranScript.size === 0) failures.push("no row's script ran with both layers off: the canaries prove nothing");
      console.log(`neither: script ran in rows ${[...ranScript].sort((a, b) => a - b).join(", ")}`);
    } else {
      for (const [path, n] of Object.entries(hits)) {
        const isScript = path.startsWith("/canary/s/");
        if (isScript || mode !== "policy") failures.push(`${path}: ${n} request(s)`);
      }
    }
    const srcHits = Object.keys(hits).filter((p) => p.startsWith("/canary/r/"));
    console.log(`${mode}: ${info.rows.length} rows; ${perRow.filter((r) => r.violations).length} with policy violations; ` +
      `script canaries ${Object.keys(hits).filter((p) => p.startsWith("/canary/s/")).length}; src canaries ${srcHits.length}${mode === "policy" && srcHits.length ? " (allowed: " + srcHits.join(", ") + ")" : ""}`);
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

let failed = false;
for (const mode of modes) {
  const failures = await runMode(mode);
  for (const f of failures) console.log(`FAIL ${mode}: ${f}`);
  if (failures.length) failed = true;
}
console.log(failed ? "holotable browser test FAILED" : "holotable browser test passed");
process.exit(failed ? 1 : 0);

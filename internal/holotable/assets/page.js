// Mandalore's puck page script: the page's only script, loaded by nonce.
// It never reads a block's content as code, never builds a selector or a
// URL from block content, and puts signet text in with textContent. A
// puck is one Excalidraw board (#419), drawn by the board module.
"use strict";
(() => {
  const main = document.getElementById("puck");
  const blocks = document.getElementById("blocks");
  const status = document.getElementById("status");
  const puck = main.dataset.puck;
  const csrf = document.querySelector('meta[name="csrf-token"]').content;
  // This script's nonce and directory: the board module loads beside it.
  const self = document.currentScript;
  if (!(self instanceof HTMLScriptElement)) throw new Error("the page script must load as a script file");
  const nonce = self.nonce;
  const assetBase = new URL(".", self.src).href;
  let seq = Number(main.dataset.seq) || 0;

  const say = (text) => { status.textContent = text; };

  // A block's section, found by comparing data attributes, not by a
  // selector built from content.
  const sectionOf = (id) => Array.from(blocks.children).find((s) => s.dataset.block === id);

  const el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  };

  // The record preview (#419): a board element linking a record ID opens
  // this panel, which reads /p/<puck>/records/<id> and shows the record as
  // text. Each answer is checked against the newest request, so a slow one
  // never replaces a later record.
  let previewing = 0;
  function openRecord(recordId) {
    const ticket = ++previewing;
    let panel = document.getElementById("record");
    if (!panel) {
      panel = el("aside");
      panel.id = "record";
      panel.setAttribute("aria-live", "polite");
      document.body.append(panel);
    }
    const close = el("button", "close", "Close");
    close.type = "button";
    close.addEventListener("click", () => { previewing++; panel.remove(); });
    panel.replaceChildren(close, el("p", "note", "Loading the record…"));
    fetch("/p/" + encodeURIComponent(puck) + "/records/" + encodeURIComponent(recordId), { credentials: "same-origin" })
      .then(async (r) => {
        if (ticket !== previewing) return;
        if (r.status === 401) { panel.replaceChildren(close, el("p", "note", "Signed out; reload the page to sign in again.")); return; }
        const v = await r.json().catch(() => null);
        if (ticket !== previewing) return;
        if (!v || typeof v !== "object") { panel.replaceChildren(close, el("p", "note", "The record couldn't be read (" + r.status + ").")); return; }
        showRecord(panel, close, v);
      }, () => {
        if (ticket === previewing) panel.replaceChildren(close, el("p", "note", "The record couldn't be read; try again."));
      });
  }
  function showRecord(panel, close, v) {
    const parts = [close];
    const notes = Array.isArray(v.notes) ? v.notes : [];
    for (const n of notes) parts.push(el("p", "note", String(n)));
    const heads = Array.isArray(v.heads) ? v.heads : [];
    const links = v.citation_links && typeof v.citation_links === "object" ? v.citation_links : {};
    for (const head of heads) {
      const card = el("article", "head");
      card.append(el("h2", null, String(head.summary || "")));
      const meta = [v.kind, head.actor, head.at].filter((x) => typeof x === "string" && x).join(" · ");
      if (meta) card.append(el("p", "meta", meta));
      card.append(el("p", "body", String(head.body || "")));
      const cites = head.citations && Array.isArray(head.citations.citations) ? head.citations.citations : [];
      if (cites.length) {
        const list = el("ul", "citations");
        for (const c of cites) {
          const item = el("li");
          const href = links[c.citation_id];
          // Only the server's own chain-code page path, never a URL from
          // record text.
          if (typeof href === "string" && /^\/c\/chc-[0-9a-hjkmnp-tv-z]{26}\?cit=[A-Za-z0-9_-]+$/.test(href)) {
            const a = el("a", null, typeof c.quote === "string" && c.quote ? "“" + c.quote + "”" : "Cited source");
            a.href = href;
            a.target = "_blank";
            a.rel = "noopener noreferrer";
            item.append(a);
          } else {
            item.textContent = "Cited source";
          }
          list.append(item);
        }
        card.append(list);
        const more = head.citations.count - cites.length;
        if (more > 0) card.append(el("p", "meta", more + " more citations; get the record for all of them"));
      }
      parts.push(card);
    }
    panel.replaceChildren(...parts);
  }

  // place puts a section in position order.
  function place(section) {
    const pos = section.dataset.position;
    const after = Array.from(blocks.children).find((s) => s !== section &&
      (s.dataset.position > pos || (s.dataset.position === pos && s.dataset.block > section.dataset.block)));
    blocks.insertBefore(section, after || null);
  }

  // applyBlock applies a block change from the event stream.
  function applyBlock(b) {
    let section = sectionOf(b.block_id);
    if (b.removed) { if (section) section.remove(); return; }
    if (!section) {
      section = el("section", "block block-" + b.type);
      section.dataset.block = b.block_id;
      section.dataset.type = b.type;
    }
    section.dataset.version = b.version_id;
    section.dataset.position = b.position;
    if (b.type === "board" && !section.firstChild) section.replaceChildren(el("div", "board"));
    place(section);
  }

  const source = new EventSource("/p/" + encodeURIComponent(puck) + "/events?since=" + seq);
  source.addEventListener("block", (ev) => {
    const b = JSON.parse(ev.data);
    if (ev.lastEventId) seq = Number(ev.lastEventId);
    applyBlock(b);
  });
  source.addEventListener("puck", (ev) => {
    const p = JSON.parse(ev.data);
    document.getElementById("title").textContent = p.title;
    document.title = p.title;
    if (ev.lastEventId) seq = Number(ev.lastEventId);
  });
  // Boards: Excalidraw (the board module, bundled with it) on each board
  // block. The module loads by this script's nonce when the first board
  // event arrives; pushes for a board wait in its queue until it mounts.
  const boards = new Map();
  let moduleLoading = null;
  function loadBoardModule() {
    if (!moduleLoading) {
      moduleLoading = new Promise((resolve, reject) => {
        const css = el("link");
        css.rel = "stylesheet";
        css.href = assetBase + "excalidraw/excalidraw.css";
        const script = el("script");
        script.nonce = nonce;
        script.src = assetBase + "excalidraw/board.js";
        script.onload = () => (window.MandaloreBoard && typeof window.MandaloreBoard.mount === "function"
          ? resolve(window.MandaloreBoard) : reject(new Error("The board didn't start; reload the page.")));
        script.onerror = () => reject(new Error("The board didn't load; reload the page."));
        document.head.append(css, script);
      });
    }
    return moduleLoading;
  }
  function boardOf(blockId, section) {
    let b = boards.get(blockId);
    if (b) return b;
    b = { pending: [], handle: null };
    boards.set(blockId, b);
    loadBoardModule().then((mod) => {
      const box = section.querySelector(".board") || section.appendChild(el("div", "board"));
      box.replaceChildren();
      b.handle = mod.mount(box, { send: (elements, files) => sendBoard(blockId, elements, files), say, nonce, openRecord });
      for (const [data, whole] of b.pending.splice(0)) b.handle.push(data, whole);
    }, (err) => say(err.message));
    return b;
  }
  // sendBoard posts one board batch and says what became of it (the board
  // module's send): ok, with the stored form of elements that lost;
  // retry; refused, naming the element or that an image was; pause;
  // stop, when the session has ended.
  async function sendBoard(blockId, elements, files) {
    let r;
    try {
      r = await fetch("/p/" + encodeURIComponent(puck) + "/edits", {
        method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify({ edit_id: crypto.randomUUID(), ops: [{ op: "elements", block_id: blockId, elements, files }] }),
      });
    } catch {
      say("Board not saved yet; retrying.");
      return { result: "retry" };
    }
    if (r.status === 200) {
      const body = await r.json().catch(() => ({}));
      return { result: "ok", current: (body.stale && body.stale[blockId]) || [], omitted: (body.omitted && body.omitted[blockId]) || [] };
    }
    if (r.ok) return { result: "ok" };
    if (r.status === 401 || r.status === 403) { say("Signed out; reload the page to sign in again. Board changes since aren't saved."); return { result: "stop" }; }
    if (r.status >= 500) { say("Board not saved yet; retrying."); return { result: "retry", after: Number(r.headers.get("Retry-After")) || 0 }; }
    const text = (await r.text()).slice(0, 300);
    const named = text.match(/elements\[\d+\] \(([A-Za-z0-9_-]+)\)/);
    if ((r.status === 400 || r.status === 413) && (named || /^ops\[\d+\]: files/.test(text))) {
      say("A board element wasn't saved: " + text.replace(/^ops\[\d+\]: /, ""));
      return named ? { result: "refused", id: named[1] } : { result: "refused", files: true };
    }
    say("Board change not saved (" + r.status + "); trying again shortly.");
    return { result: "pause" };
  }
  function applyElements(data, whole) {
    const section = sectionOf(data.block_id);
    if (!section) return;
    const b = boardOf(data.block_id, section);
    if (b.handle) b.handle.push(data, whole);
    else b.pending.push([data, whole]);
  }
  // The browser test reads and flushes boards through this.
  window.__mandaloreBoards = boards;
  source.addEventListener("scene", (ev) => applyElements(JSON.parse(ev.data), true));
  source.addEventListener("elements", (ev) => applyElements(JSON.parse(ev.data), false));
  source.addEventListener("open", () => say(""));
  source.addEventListener("error", () => {
    // A stream the server refused (a session ended) doesn't come back.
    say(source.readyState === EventSource.CLOSED ? "Disconnected; reload the page to sign in again." : "Reconnecting…");
  });
})();

// Mandalore's puck page script: the page's only script, loaded by nonce.
// It never reads a block's content as code, never builds a selector or a
// URL from block content, and puts signet text in with textContent. An
// html block's HTML arrives sanitized by the server and goes in through a
// <template>, which runs nothing on insertion.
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

  function renderRecord(view) {
    const box = el("div", "record");
    if (view.state === "withdrawn") { box.append(el("p", "withdrawn", "This record was withdrawn.")); return box; }
    if (view.state === "missing") { box.append(el("p", "withdrawn", "This record isn't in this signet.")); return box; }
    if (view.state === "conflict") box.append(el("p", "conflict", "This record is in conflict: its current versions differ."));
    for (const h of view.heads || []) {
      const a = el("article", "head");
      a.append(el("h2", "", h.summary), el("p", "body", h.body));
      a.append(el("p", "provenance", (h.actor || "") + (h.harness ? " via " + h.harness : "") + ", " + h.at));
      box.append(a);
    }
    return box;
  }

  function renderTodos(todos) {
    const list = el("ul", "todos");
    if (!todos || todos.length === 0) { list.append(el("li", "empty", "No open to-dos.")); return list; }
    for (const t of todos) {
      const li = el("li");
      li.dataset.todo = t.todo_id;
      li.dataset.version = t.version_id;
      const b = el("button", "tick", "Done");
      b.type = "button";
      li.append(b, document.createTextNode(" "), el("span", "todo-title", t.title));
      if (t.notes) li.append(el("span", "todo-notes", t.notes));
      list.append(li);
    }
    return list;
  }

  function renderHTML(html) {
    const box = el("div", "content");
    const t = document.createElement("template");
    t.innerHTML = html; // sanitized on the server; a template runs nothing
    box.append(t.content);
    return box;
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
    if (b.type === "html") {
      if (section.querySelector("textarea.html-editor")) {
        // Keep the owner's unsaved text; saving it now is refused as stale.
        say("This block changed elsewhere; copy your text, then reload.");
      } else {
        const button = el("button", "edit-html", "Edit");
        button.type = "button";
        section.replaceChildren(renderHTML(b.html || ""), button);
      }
    }
    else if (b.type === "board" && !section.firstChild) section.replaceChildren(el("div", "board")); else if (!section.firstChild) section.replaceChildren(el("div", b.type === "record" ? "record" : "todos"));
    place(section);
  }

  function applyLive(kind, data) {
    const section = sectionOf(data.block_id);
    if (!section) return;
    if (kind === "record") section.replaceChildren(renderRecord(data.view));
    if (kind === "todos") section.replaceChildren(renderTodos(data.todos));
  }

  // edit sends a tick or an html edit. One the server couldn't take (a
  // 5xx, often 503 while its edit slots are busy, or no answer) is sent
  // again, the same body under the same edit_id, after 2 s, doubling to
  // 30 s, never sooner than Retry-After, until it gets an answer.
  async function edit(ops) {
    const body = JSON.stringify({ edit_id: crypto.randomUUID(), ops });
    let r;
    for (let tries = 0; ; tries++) {
      try {
        r = await fetch("/p/" + encodeURIComponent(puck) + "/edits", {
          method: "POST", credentials: "same-origin",
          headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
          body,
        });
        if (r.status < 500) break;
      } catch { r = null; }
      say("Not saved yet; retrying.");
      const after = r ? Number(r.headers.get("Retry-After")) || 0 : 0;
      await new Promise((done) => setTimeout(done, Math.min(30000, Math.max(2000 * 2 ** tries, after * 1000))));
    }
    if (r.status === 409) say("Changed elsewhere; showing the current version.");
    else if (!r.ok) say("Not saved (" + r.status + ").");
    else say("Saved.");
    return r.ok;
  }

  blocks.addEventListener("click", (ev) => {
    const tick = ev.target.closest("button.tick");
    if (tick) {
      const li = tick.closest("li");
      const section = tick.closest("section");
      edit([{ op: "tick", block_id: section.dataset.block, todo_id: li.dataset.todo, base_version: li.dataset.version }]);
      return;
    }
    const open = ev.target.closest("button.edit-html");
    if (open) {
      const section = open.closest("section");
      const existing = section.querySelector("textarea.html-editor");
      if (existing) { existing.focus(); return; }
      const box = section.querySelector(".content");
      // The block's HTML without the page's own link labels.
      const copy = box ? box.cloneNode(true) : el("div");
      for (const label of copy.querySelectorAll("span.host-label")) label.remove();
      for (const link of copy.querySelectorAll("a.cite-link")) link.replaceWith(...link.childNodes);
      openEditor(section, copy.innerHTML);
    }
  });

  // openEditor opens a block's editor with text. Saving closes it first, so
  // the save's own change renders when it streams back instead of looking
  // like a change from elsewhere; a save that fails reopens it with the
  // owner's text.
  function openEditor(section, text) {
    const area = el("textarea", "html-editor");
    area.value = text;
    const save = el("button", "save-html", "Save");
    save.type = "button";
    save.addEventListener("click", async () => {
      const value = area.value;
      area.remove();
      save.remove();
      const ok = await edit([{ op: "html", block_id: section.dataset.block, base_version: section.dataset.version, html: value }]);
      if (!ok) openEditor(section, value);
    });
    section.append(area, save);
  }

  // An Edit button on each html block.
  for (const s of blocks.children) {
    if (s.dataset.type === "html") {
      const b = el("button", "edit-html", "Edit");
      b.type = "button";
      s.append(b);
    }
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
      b.handle = mod.mount(box, { send: (elements, files) => sendBoard(blockId, elements, files), say, nonce });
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
  source.addEventListener("record", (ev) => applyLive("record", JSON.parse(ev.data)));
  source.addEventListener("todos", (ev) => applyLive("todos", JSON.parse(ev.data)));
  source.addEventListener("open", () => say(""));
  source.addEventListener("error", () => {
    // A stream the server refused (a session ended) doesn't come back.
    say(source.readyState === EventSource.CLOSED ? "Disconnected; reload the page to sign in again." : "Reconnecting…");
  });
})();

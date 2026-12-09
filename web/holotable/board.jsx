// The puck page's board module: Excalidraw on a board block, kept in step
// with the server (docs/design/3.0/07-pucks-and-holotable.md, "Boards").
// Bundled with Excalidraw by bin/vendor-holotable; the page script loads it
// by nonce when a board is on the page and calls window.MandaloreBoard.
//
//   - Pushes (a board's scene on connect, then changed elements) go
//     through restoreElements, which fills defaults, then
//     reconcileElements: a higher version wins, on a tie the lower nonce,
//     and an element the owner is editing stays as it is. Nothing is
//     changed in place at the server's version (#419): restore runs
//     without binding repair, which on a partial push dropped a label from
//     its shape, and a tombstone isn't restored at all. Restoring one
//     gave it a fractional index at a new version, which the page sent,
//     which the server stripped again: every open page saved forever. A
//     tombstone marks the page's own copy deleted at the server's version,
//     and one for an element the page doesn't have is ignored.
//   - Labels (a text inside a shape or on an arrow) follow the server's
//     pair rule (internal/memory, boardPairs): on a connect's scene, a
//     label whose shape lists another label is deleted, one whose shape
//     lists none is listed, and one whose shape is gone is freed, each as
//     the owner's change, so a pair stored inconsistent converges once.
//   - Pushes wait while a text or a line is being edited and apply when
//     it ends.
//   - A push that arrives before Excalidraw has mounted and loaded its
//     (empty) initial scene waits in a queue and is applied after, so the
//     initial load can't overwrite it.
//   - Local edits are batched about every 150 ms and sent with
//     Excalidraw's own versions. Before a push is applied, any edits
//     waiting for their batch are sent first.
//   - Only the element types the server keeps are sent, and only elements
//     within its bounds; anything else stays on this page with a note. An
//     element or image the server still refuses is held aside the same
//     way (until it changes), so it never stops the rest saving; any
//     other refusal pauses sending, and a signed-out session stops it.
//   - An owner's change never loses to the server's copy: when a newer
//     server copy of an element the owner has changed but not yet saved
//     arrives (in a push, or in an edit's response because the page's
//     save lost the tie), the page reapplies the owner's change on top of
//     it, one version higher, and saves that. The change is the keys the
//     owner changed since the server copy the element derives from, so
//     another party's change to other keys is kept too. (The server
//     rewrites some input, an upper-case colour or link host, and stores
//     it a version on: an owner's delete or move made before that copy
//     arrived used to tie it and lose half the time.)
//   - While a batch is in flight, pushes wait for its answer: the
//     server writes the answer after the batch's own change is pushed
//     (#346), and that push is the owner's change as stored, not a newer
//     copy to reapply it on.
//   - A batch the server couldn't take (a 5xx, often 503 while its edit
//     slots are busy, or no answer) is sent again after 2 s, doubling to
//     30 s while it keeps failing, and never sooner than the server's
//     Retry-After. An element the answer lists under omitted (it lost,
//     but its stored copy didn't fit the answer) stays unsaved and goes
//     again, until an answer carries its stored copy.
//   - Links on elements open in a new tab, never in the page's own.
//   - The first connect's scene opens fitted to the window below the
//     toolbar (#425); a reconnect leaves the owner's view as it is.
//   - Arrow pairs (a binding and the bound element's list entry) are
//     repaired by the server on the next write that touches them, never
//     here on open (#425): pairs() keeps the label rule only.
//   - A library link (#addLibrary= or ?addLibrary=) is taken from the URL
//     before Excalidraw sees it, with a fixed note; nothing is fetched
//     (#425).
import "./asset-path.js";
import { createElement as h, useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import { setNonce } from "get-nonce";
import { CaptureUpdateAction, Excalidraw, reconcileElements, restoreElements, useHandleLibrary } from "@excalidraw/excalidraw";

const BATCH_MS = 150;
const RETRY_MS = 2000;
const RETRY_MAX_MS = 30000;
const PAUSE_MS = 10000;
// The server's allowlist and bounds (internal/holotable/board).
const KEPT = new Set(["rectangle", "diamond", "ellipse", "line", "arrow", "freedraw", "text", "image", "frame"]);
const MAX_ELEMENT_BYTES = 48 << 10;
const MAX_POINTS = 2000;
const MAX_COORDINATE = 1e6;
const MAX_SIZE = 1e5;
const MAX_FONT_SIZE = 1000;
const MAX_LIST_ITEMS = 256;
const IMAGE_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"]);
const BLOB_PATH = /^\/b\/[0-9a-f]{64}$/;

// rebase is the owner's change (the keys of mine that differ from base,
// the server copy it was made from; every key when there was none) on top
// of the server's newer copy, one version higher with a new nonce.
const BOOKKEEPING = new Set(["version", "versionNonce", "updated"]);
function rebase(mine, base, server) {
  const out = { ...server };
  for (const k of Object.keys(mine)) {
    if (BOOKKEEPING.has(k)) continue;
    if (!base || JSON.stringify(mine[k]) !== JSON.stringify(base[k])) out[k] = mine[k];
  }
  out.version = server.version + 1;
  out.versionNonce = crypto.getRandomValues(new Uint32Array(1))[0] >>> 1;
  out.updated = Date.now();
  return out;
}

const wins = (a, b) => !b || a.version > b.version || (a.version === b.version && a.versionNonce < b.versionNonce);

const within = (n, bound) => typeof n !== "number" || Math.abs(n) <= bound;

function sendable(e) {
  if (!KEPT.has(e.type)) return false;
  if (!within(e.x, MAX_COORDINATE) || !within(e.y, MAX_COORDINATE) || !within(e.width, MAX_SIZE) || !within(e.height, MAX_SIZE)) return false;
  if (!within(e.fontSize, MAX_FONT_SIZE)) return false;
  if (e.points && (e.points.length > MAX_POINTS || e.points.some(([x, y]) => !within(x, MAX_COORDINATE) || !within(y, MAX_COORDINATE)))) return false;
  return new TextEncoder().encode(JSON.stringify(e)).length <= MAX_ELEMENT_BYTES;
}

// An image's data URL, if it's a type the server keeps.
function imageData(f) {
  if (!f || typeof f.dataURL !== "string") return null;
  const type = f.dataURL.slice(5, f.dataURL.indexOf(";"));
  return f.dataURL.startsWith("data:") && IMAGE_TYPES.has(type) ? f.dataURL : null;
}

// RECORD_ID is a record ID a link names (the server's board link rule,
// internal/holotable/board/link.go): the page previews it (#419).
const RECORD_ID = /^(rec-[0-9a-hjkmnp-tv-z]{26}|record-[a-z0-9-]{1,121})$/;

// The library is the browser's own (#419): kept in this origin's local
// storage, shared by every board this browser opens, never sent to the
// server. Excalidraw's install-from-URL (#addLibrary=…) is refused for
// every URL, so nothing is fetched from its library site.
const LIBRARY_KEY = "mandalore-library";
const LIBRARY_NOTE = "Library links aren't opened here; this board's library stays in your browser.";

// takeLibraryLink removes a library link (addLibrary, with its token) from
// the URL's hash and query, keeping anything else there, and reports
// whether there was one. Excalidraw reads either form and its own refusal
// quotes the URL, so the page takes it first (#425).
function takeLibraryLink() {
  const url = new URL(window.location.href);
  const hash = new URLSearchParams(url.hash.slice(1));
  let found = false;
  for (const params of [hash, url.searchParams]) {
    if (params.has("addLibrary")) {
      found = true;
      params.delete("addLibrary");
      params.delete("token");
    }
  }
  if (found) {
    const h = hash.toString();
    url.hash = h ? "#" + h : "";
    window.history.replaceState(window.history.state, "", url.pathname + url.search + url.hash);
  }
  return found;
}
const libraryAdapter = {
  load: async () => {
    try {
      const raw = window.localStorage.getItem(LIBRARY_KEY);
      return raw ? { libraryItems: JSON.parse(raw) } : null;
    } catch {
      return null;
    }
  },
  save: async ({ libraryItems }) => {
    try { window.localStorage.setItem(LIBRARY_KEY, JSON.stringify(libraryItems)); } catch { /* full or blocked: the items stay for this visit */ }
  },
};

// openLink opens an element's link: a record ID in the page's preview
// (openRecord), anything else in a new tab, without this page as its
// opener; Excalidraw would open a link it takes for local in this tab.
function openLink(element, event, openRecord) {
  event.preventDefault();
  if (typeof element.link === "string" && RECORD_ID.test(element.link)) {
    if (openRecord) openRecord(element.link);
    return;
  }
  let url;
  try { url = new URL(element.link, window.location.href); } catch { return; }
  if (url.protocol === "https:" || url.protocol === "http:") window.open(url.href, "_blank", "noopener,noreferrer");
}

function readDataURL(blob) {
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(r.result);
    r.onerror = () => reject(r.error);
    r.readAsDataURL(blob);
  });
}

// pairs applies the server's pair rule for labels (internal/memory,
// boardPairs), not its arrow rule (#425: stored arrow pairs are repaired
// on the next write, never on open), to a scene, each repair as the owner's change one version
// on: a live label whose container is deleted or missing is freed; one
// whose live container lists another live label naming it is deleted; one
// whose container lists none is added to the container's list.
const bump = (e, props) => ({ ...e, ...props, version: e.version + 1, versionNonce: crypto.getRandomValues(new Uint32Array(1))[0] >>> 1, updated: Date.now() });
// byIndex puts elements in fractional-index order, as Excalidraw keeps a
// scene. The server sends them in ID order, and restoreElements gives
// every element out of index order a new index at a new version, which the
// page then sent: two pages re-indexed each agent's shape (#419). Elements
// without an index go last, in the order given.
function byIndex(elements) {
  const at = (e) => (typeof e.index === "string" ? e.index : null);
  return elements.map((e, i) => [e, i]).sort(([a, i], [b, j]) => {
    const x = at(a), y = at(b);
    if (x === null || y === null) return x === y ? i - j : x === null ? 1 : -1;
    return x < y ? -1 : x > y ? 1 : i - j;
  }).map(([e]) => e);
}

// The view's top edge: below Excalidraw's top bar (its toolbar), in the
// board's own pixels.
function toolbarBottom(container) {
  const bar = container.querySelector(".App-menu_top, .App-top-bar"); // desktop, mobile
  if (!bar) return 0;
  return Math.max(0, bar.getBoundingClientRect().bottom - container.getBoundingClientRect().top) + 8;
}

function pairs(elements) {
  const byId = new Map(elements.map((e) => [e.id, e]));
  let changed = false;
  const set = (e) => { byId.set(e.id, e); changed = true; };
  const labels = elements.filter((e) => e.type === "text" && !e.isDeleted && e.containerId);
  for (const t of labels) {
    const c = byId.get(t.containerId);
    if (!c || c.isDeleted) { set(bump(t, { containerId: null })); continue; }
    // The list without stale text entries: Excalidraw takes the first
    // text entry as the label, so a stale one ahead hides a live label.
    const live = (b) => { const x = byId.get(b.id); return x && x.type === "text" && !x.isDeleted && x.containerId === c.id; };
    const list = c.boundElements || [];
    const keep = list.filter((b) => b.type !== "text" || live(b));
    const stale = keep.length !== list.length;
    if (keep.some((b) => b.id === t.id)) { if (stale) set(bump(c, { boundElements: keep })); continue; }
    if (keep.some((b) => b.type === "text") || keep.length >= MAX_LIST_ITEMS) {
      set(bump(t, { isDeleted: true }));
      if (stale) set(bump(c, { boundElements: keep }));
    } else set(bump(c, { boundElements: [...keep, { type: "text", id: t.id }] }));
  }
  return { changed, elements: changed ? elements.map((e) => byId.get(e.id)) : elements };
}

// mount puts Excalidraw in container. send(elements, files) posts one
// batch and resolves to { result, ... }: "ok" (with current, the stored
// form of elements that lost), "retry", "refused" (with id, an element
// the server refused, or files, if an image was), "pause" or "stop";
// say(text) shows a status line; nonce is the page's, for the styles
// Excalidraw's popovers add; openRecord(id) shows a record a link names.
function mount(container, { send, say, nonce, openRecord }) {
  if (nonce) setNonce(nonce);
  // A library link is taken before Excalidraw mounts (on load), and ahead
  // of its own hashchange listener, registered later, after. On load the
  // note waits for the first scene: the page clears its status line when
  // the stream opens.
  let libraryNote = takeLibraryLink();
  window.addEventListener("hashchange", (event) => {
    if (takeLibraryLink()) {
      event.stopImmediatePropagation();
      say(LIBRARY_NOTE);
    }
  });
  let api = null;
  // fitted: the first connect's scene has been fitted to the window.
  let fitted = false;
  let ready = false;
  const queue = [];
  // What the server holds, as far as this page knows: each element's
  // version and nonce, and the fileIds it has.
  const known = new Map();
  const knownFiles = new Set();
  const fetching = new Set();
  let timer = null;
  let sending = false;
  let again = false;
  // Pushes that came while a batch was in flight, and the retries in a row.
  const heldPushes = [];
  let retries = 0;
  let refusedNote = "";
  // Elements the server refused, by id, at the version it refused; and
  // images it refused.
  const refused = new Map();
  const badFiles = new Set();
  let pausedUntil = 0;
  // The elements the last batch held aside, for the browser test.
  const heldIds = new Set();
  let stopped = false;

  // base: the server's copy each element's local state derives from (the
  // last one received or saved), what an unsaved change is measured
  // against.
  const base = new Map();

  const learn = (e) => {
    if (wins(e, known.get(e.id))) known.set(e.id, { version: e.version, versionNonce: e.versionNonce });
  };
  const synced = (e) => {
    const k = known.get(e.id);
    return k && k.version === e.version && k.versionNonce === e.versionNonce;
  };

  function pending() {
    const files = api.getFiles();
    const out = { elements: [], files: {} };
    let held = 0;
    heldIds.clear();
    for (const e of api.getSceneElementsIncludingDeleted()) {
      if (synced(e) || (e.isDeleted && !known.has(e.id))) continue;
      // Excalidraw sets an inserted image's fileId once it has resized the
      // file, without a new version, so an image goes only once it has one.
      if (e.type === "image" && !e.fileId && !e.isDeleted) continue;
      if (!sendable(e) || refused.get(e.id) === e.version) { held++; heldIds.add(e.id); continue; }
      if (e.type === "image" && e.fileId && !e.isDeleted && !knownFiles.has(e.fileId)) {
        const data = !badFiles.has(e.fileId) && imageData(files[e.fileId]);
        if (!data) {
          // Not loaded yet (sent when it is), or not a kind the server keeps.
          if (files[e.fileId] || badFiles.has(e.fileId)) { held++; heldIds.add(e.id); }
          continue;
        }
        out.files[e.fileId] = data;
      }
      out.elements.push(e);
    }
    const note = held ? `${held} element(s) here aren't saved: a kind the board doesn't keep (images are PNG, JPEG, WebP or GIF), or too large (draw long strokes in parts).` : "";
    if (note !== refusedNote) { refusedNote = note; if (note) say(note); }
    return out;
  }

  async function flush() {
    clearTimeout(timer);
    timer = null;
    if (!ready || stopped) return;
    if (sending) { again = true; return; }
    if (busy()) { schedule(); return; }
    if (Date.now() < pausedUntil) { timer = setTimeout(flush, pausedUntil - Date.now()); return; }
    const batch = pending();
    if (batch.elements.length === 0 && Object.keys(batch.files).length === 0) return;
    sending = true;
    const sent = batch.elements.map((e) => ({ ...e }));
    let r;
    try { r = await send(sent, batch.files); } catch { r = { result: "retry" }; }
    sending = false;
    if (r.result !== "retry") retries = 0;
    switch (r.result) {
      case "ok": {
        const lost = new Set((r.current || []).map((e) => e.id));
        const omitted = new Set(r.omitted || []);
        if (omitted.size) again = true;
        for (const e of sent) {
          if (!lost.has(e.id) && !omitted.has(e.id)) {
            learn(e);
            base.set(e.id, e);
          }
        }
        for (const id of Object.keys(batch.files)) knownFiles.add(id);
        if (lost.size) apply({ elements: r.current }, false);
        break;
      }
      case "refused": {
        // Hold the refused element or images aside; send the rest now.
        const e = r.id && sent.find((x) => x.id === r.id);
        if (e) refused.set(e.id, e.version);
        else if (r.files) for (const id of Object.keys(batch.files)) badFiles.add(id);
        else pausedUntil = Date.now() + PAUSE_MS;
        again = true;
        break;
      }
      case "pause":
        pausedUntil = Date.now() + PAUSE_MS;
        again = true;
        break;
      case "stop":
        stopped = true;
        drain();
        return;
      default: {
        // Not before then, even if a push asks for a flush meanwhile.
        const wait = Math.min(RETRY_MAX_MS, Math.max(RETRY_MS * 2 ** retries, (r.after || 0) * 1000));
        pausedUntil = Date.now() + wait;
        retries++;
        if (!timer) timer = setTimeout(flush, wait);
      }
    }
    drain();
    if (again) { again = false; schedule(); }
  }

  // drain applies the pushes held while a batch was in flight or the
  // owner was editing a text or a line.
  function drain() {
    if (sending || editing() || !heldPushes.length) return;
    for (const [data, whole] of heldPushes.splice(0)) apply(data, whole);
  }

  function editing() {
    const s = api.getAppState();
    return Boolean(s.editingTextElement || s.editingLinearElement);
  }

  // busy: the owner is mid-gesture (drawing, dragging, typing). Sends
  // wait until it ends, so half-made elements aren't saved.
  function busy() {
    const s = api.getAppState();
    return s.cursorButton === "down" || Boolean(s.newElement || s.editingTextElement || s.editingLinearElement);
  }

  function schedule() {
    if (!timer) timer = setTimeout(flush, BATCH_MS);
  }

  async function loadFiles(files) {
    for (const [id, path] of Object.entries(files || {})) {
      if (knownFiles.has(id) || fetching.has(id) || !BLOB_PATH.test(path)) continue;
      fetching.add(id);
      try {
        const r = await fetch(path, { credentials: "same-origin" });
        const blob = r.ok ? await r.blob() : null;
        if (blob && IMAGE_TYPES.has(blob.type)) {
          api.addFiles([{ id, mimeType: blob.type, dataURL: await readDataURL(blob), created: Date.now() }]);
          knownFiles.add(id);
        }
      } catch {
        // Left out; the next push that names it tries again.
      } finally {
        fetching.delete(id);
      }
    }
  }

  function apply(data, whole) {
    if (timer) flush();
    const local = api.getSceneElementsIncludingDeleted();
    const localById = new Map(local.map((e) => [e.id, e]));
    // The owner's unsaved changes: elements changed since the copy the
    // server holds, as far as the page knows.
    const unsaved = new Map();
    for (const e of local) if (!synced(e)) unsaved.set(e.id, e);
    // Live elements are restored (defaults filled, no binding repair); a
    // tombstone becomes this page's copy, deleted at the server's version.
    const incoming = restoreElements(byIndex(data.elements.filter((e) => !e.isDeleted)), null);
    for (const t of data.elements) {
      const mine = t.isDeleted && localById.get(t.id);
      if (mine) incoming.push({ ...mine, isDeleted: true, version: t.version, versionNonce: t.versionNonce, updated: t.updated || Date.now() });
    }
    const fromServer = new Map(incoming.map((e) => [e.id, e]));
    let rebased = false;
    for (const e of data.elements) learn(e);
    let next = reconcileElements(local, incoming, api.getAppState()).map((e) => {
      const server = fromServer.get(e.id);
      if (!server) return e;
      const mine = unsaved.get(e.id);
      if (!mine) {
        base.set(e.id, server);
        return e;
      }
      if (e.version === mine.version && e.versionNonce === mine.versionNonce) return e; // the owner's change stands
      // The server's copy won over the owner's unsaved change: reapply it.
      const merged = rebase(mine, base.get(e.id), e);
      base.set(e.id, server);
      rebased = true;
      return merged;
    });
    if (whole) {
      // A connect's scene holds every live element: one this page had
      // synced that isn't in it was deleted while the page was away.
      const live = new Set(data.elements.map((e) => e.id));
      next = next.filter((e) => live.has(e.id) || !known.has(e.id) || !synced(e));
    }
    if (whole) {
      const repaired = pairs(next);
      if (repaired.changed) { next = repaired.elements; rebased = true; }
    }
    api.updateScene({ elements: next, captureUpdate: CaptureUpdateAction.NEVER });
    if (libraryNote) {
      libraryNote = false;
      say(LIBRARY_NOTE);
    }
    if (whole && !fitted) {
      // Only the first connect: a reconnect keeps the owner's view.
      fitted = true;
      const live = next.filter((e) => !e.isDeleted);
      if (live.length) {
        api.scrollToContent(live, { fitToViewport: true, viewportZoomFactor: 0.9, maxZoom: 1, animate: false,
          canvasOffsets: { top: toolbarBottom(container), right: 0, bottom: 0, left: 0 } });
      }
    }
    if (rebased) schedule(); // the reapplied changes go out in the next batch
    loadFiles(data.files);
  }

  function Board() {
    useEffect(() => () => clearTimeout(timer), []);
    const [libraryAPI, setLibraryAPI] = useState(null);
    useHandleLibrary({ excalidrawAPI: libraryAPI, adapter: libraryAdapter, validateLibraryUrl: () => false });
    return h(Excalidraw, {
      excalidrawAPI: (a) => {
        if (!api && a) {
          api = a;
          setLibraryAPI(a);
        }
      },
      onChange: (_elements, appState) => {
        if (!api) return;
        if (!ready) {
          if (appState.isLoading) return;
          // Mounted and loaded: apply what arrived meanwhile, in order.
          ready = true;
          for (const [data, whole] of queue.splice(0)) apply(data, whole);
          return;
        }
        drain();
        schedule();
      },
      langCode: "en",
      aiEnabled: false,
      handleKeyboardGlobally: false,
      validateEmbeddable: () => false,
      onLinkOpen: (element, event) => openLink(element, event, openRecord),
      UIOptions: {
        // 3.5's full UI (#419): export as image on; the scene-file menu
        // (open and save an .excalidraw file) and its export dialog stay
        // off, and with no onExportToBackend nothing goes to Excalidraw's
        // backend. The library's browse and publish entries are patched
        // out in build.mjs.
        canvasActions: { loadScene: false, saveToActiveFile: false, export: false, saveAsImage: true },
        tools: { image: true },
      },
    });
  }
  createRoot(container).render(h(Board));

  return {
    push(data, whole) {
      if (!ready) queue.push([data, whole]);
      else if (sending || editing()) heldPushes.push([data, whole]);
      else apply(data, whole);
    },
    // flush sends what's waiting now; the browser test uses it.
    flush,
    elements: () => (ready ? api.getSceneElements() : []),
    // For the browser test: where the scene sits in the board's box.
    viewport: () => {
      const s = api.getAppState();
      return { scrollX: s.scrollX, scrollY: s.scrollY, zoom: s.zoom.value, width: s.width, height: s.height, top: toolbarBottom(container) };
    },
    held: () => [...heldIds],
    // For the browser test: put items in the browser's own library, so
    // every library menu entry shows.
    testLibrary: (items) => api.updateLibrary({ libraryItems: items, merge: true }),
    // For the browser test: add an element as if drawn, and change one as
    // an owner's edit would (a new version, here with a chosen nonce).
    testAdd: (raw) => {
      const [e] = restoreElements([raw], null);
      api.updateScene({ elements: [...api.getSceneElementsIncludingDeleted(), e], captureUpdate: CaptureUpdateAction.IMMEDIATELY });
    },
    // For the browser test: give the page an image file, as an insert does.
    testFile: (id, dataURL) => api.addFiles([{ id, mimeType: dataURL.slice(5, dataURL.indexOf(";")), dataURL, created: Date.now() }]),
    testEdit: (id, props, nonce) => {
      const next = api.getSceneElementsIncludingDeleted().map((e) =>
        e.id === id ? { ...e, ...props, version: e.version + 1, versionNonce: nonce, updated: Date.now() } : e);
      api.updateScene({ elements: next, captureUpdate: CaptureUpdateAction.IMMEDIATELY });
    },
  };
}

window.MandaloreBoard = { mount };

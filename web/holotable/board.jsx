// The puck page's board module: Excalidraw on a board block, kept in step
// with the server (docs/design/3.0/07-pucks-and-holotable.md, "Boards").
// Bundled with Excalidraw by bin/vendor-holotable; the page script loads it
// by nonce when a board is on the page and calls window.MandaloreBoard.
//
//   - Pushes (a board's scene on connect, then changed elements) go
//     through restoreElements, which fills defaults and repairs bindings,
//     then reconcileElements: a higher version wins, on a tie the lower
//     nonce, and an element the owner is editing stays as it is.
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
//   - An element the page sent that lost to the stored one comes back in
//     the response, and the page adopts it.
//   - Links on elements open in a new tab, never in the page's own.
import "./asset-path.js";
import { createElement as h, useEffect } from "react";
import { createRoot } from "react-dom/client";
import { setNonce } from "get-nonce";
import { CaptureUpdateAction, Excalidraw, reconcileElements, restoreElements } from "@excalidraw/excalidraw";

const BATCH_MS = 150;
const RETRY_MS = 2000;
const PAUSE_MS = 10000;
// The server's allowlist and bounds (internal/holotable/board).
const KEPT = new Set(["rectangle", "diamond", "ellipse", "line", "arrow", "freedraw", "text", "image", "frame"]);
const MAX_ELEMENT_BYTES = 48 << 10;
const MAX_POINTS = 2000;
const MAX_COORDINATE = 1e6;
const MAX_SIZE = 1e5;
const MAX_FONT_SIZE = 1000;
const IMAGE_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"]);
const BLOB_PATH = /^\/b\/[0-9a-f]{64}$/;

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

// openLink opens an element's link in a new tab, without this page as
// its opener; Excalidraw would open a link it takes for local in this tab.
function openLink(element, event) {
  event.preventDefault();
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

// mount puts Excalidraw in container. send(elements, files) posts one
// batch and resolves to { result, ... }: "ok" (with current, the stored
// form of elements that lost), "retry", "refused" (with id, an element
// the server refused, or files, if an image was), "pause" or "stop";
// say(text) shows a status line; nonce is the page's, for the styles
// Excalidraw's popovers add.
function mount(container, { send, say, nonce }) {
  if (nonce) setNonce(nonce);
  let api = null;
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
  let refusedNote = "";
  // Elements the server refused, by id, at the version it refused; and
  // images it refused.
  const refused = new Map();
  const badFiles = new Set();
  let pausedUntil = 0;
  // The elements the last batch held aside, for the browser test.
  const heldIds = new Set();
  let stopped = false;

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
    switch (r.result) {
      case "ok": {
        const lost = new Set((r.current || []).map((e) => e.id));
        for (const e of sent) if (!lost.has(e.id)) learn(e);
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
        return;
      default:
        if (!timer) timer = setTimeout(flush, RETRY_MS);
    }
    if (again) { again = false; schedule(); }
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
    const incoming = restoreElements(data.elements, null, { repairBindings: true });
    for (const e of data.elements) learn(e);
    let next = reconcileElements(api.getSceneElementsIncludingDeleted(), incoming, api.getAppState());
    if (whole) {
      // A connect's scene holds every live element: one this page had
      // synced that isn't in it was deleted while the page was away.
      const live = new Set(data.elements.map((e) => e.id));
      next = next.filter((e) => live.has(e.id) || !known.has(e.id) || !synced(e));
    }
    api.updateScene({ elements: next, captureUpdate: CaptureUpdateAction.NEVER });
    loadFiles(data.files);
  }

  function Board() {
    useEffect(() => () => clearTimeout(timer), []);
    return h(Excalidraw, {
      excalidrawAPI: (a) => {
        if (!api && a) api = a;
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
        schedule();
      },
      langCode: "en",
      aiEnabled: false,
      handleKeyboardGlobally: false,
      validateEmbeddable: () => false,
      onLinkOpen: openLink,
      UIOptions: {
        canvasActions: { loadScene: false, saveToActiveFile: false, export: false, saveAsImage: false },
        tools: { image: true },
      },
    });
  }
  createRoot(container).render(h(Board));

  return {
    push(data, whole) {
      if (!ready) queue.push([data, whole]);
      else apply(data, whole);
    },
    // flush sends what's waiting now; the browser test uses it.
    flush,
    elements: () => (ready ? api.getSceneElements() : []),
    held: () => [...heldIds],
  };
}

window.MandaloreBoard = { mount };

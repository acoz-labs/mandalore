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
//     within its bounds; anything else stays on this page with a note.
import "./asset-path.js";
import { createElement as h, useEffect } from "react";
import { createRoot } from "react-dom/client";
import { CaptureUpdateAction, Excalidraw, reconcileElements, restoreElements } from "@excalidraw/excalidraw";

const BATCH_MS = 150;
const RETRY_MS = 2000;
// The server's allowlist and bounds (internal/holotable/board).
const KEPT = new Set(["rectangle", "diamond", "ellipse", "line", "arrow", "freedraw", "text", "image", "frame"]);
const MAX_ELEMENT_BYTES = 48 << 10;
const MAX_POINTS = 2000;
const IMAGE_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"]);
const BLOB_PATH = /^\/b\/[0-9a-f]{64}$/;

const wins = (a, b) => !b || a.version > b.version || (a.version === b.version && a.versionNonce < b.versionNonce);

function sendable(e) {
  if (!KEPT.has(e.type)) return false;
  if (e.points && e.points.length > MAX_POINTS) return false;
  return new TextEncoder().encode(JSON.stringify(e)).length <= MAX_ELEMENT_BYTES;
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
// batch and resolves to "ok", "retry" (try again later) or "refused";
// say(text) shows a status line.
function mount(container, { send, say }) {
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
    for (const e of api.getSceneElementsIncludingDeleted()) {
      if (synced(e) || (e.isDeleted && !known.has(e.id))) continue;
      if (!sendable(e)) { held++; continue; }
      out.elements.push(e);
      const f = e.type === "image" && e.fileId && files[e.fileId];
      if (f && !knownFiles.has(f.id) && typeof f.dataURL === "string" && f.dataURL.startsWith("data:image/")) out.files[f.id] = f.dataURL;
    }
    const note = held ? `${held} element(s) here aren't saved: a kind the board doesn't keep, or too large (draw long strokes in parts).` : "";
    if (note !== refusedNote) { refusedNote = note; if (note) say(note); }
    return out;
  }

  async function flush() {
    clearTimeout(timer);
    timer = null;
    if (!ready) return;
    if (sending) { again = true; return; }
    if (busy()) { schedule(); return; }
    const batch = pending();
    if (batch.elements.length === 0 && Object.keys(batch.files).length === 0) return;
    sending = true;
    const sent = batch.elements.map((e) => ({ ...e }));
    let result;
    try { result = await send(sent, batch.files); } catch { result = "retry"; }
    sending = false;
    if (result === "ok") {
      for (const e of sent) learn(e);
      for (const id of Object.keys(batch.files)) knownFiles.add(id);
    }
    if (result === "retry" && !timer) timer = setTimeout(flush, RETRY_MS);
    if (again) { again = false; schedule(); }
  }

  // busy: the owner is mid-gesture (drawing, dragging, typing). Sends
  // wait until it ends, so half-made elements aren't saved.
  function busy() {
    const s = api.getAppState();
    return s.cursorButton === "down" || Boolean(s.newElement || s.editingTextElement || s.selectedLinearElement?.isEditing);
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
  };
}

window.MandaloreBoard = { mount };

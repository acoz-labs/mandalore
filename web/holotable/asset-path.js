// Runs first in the bundle, before Excalidraw's own modules: Excalidraw
// loads its fonts from EXCALIDRAW_ASSET_PATH, which is the directory this
// script was served from (/h/<digest>/excalidraw/). Without it Excalidraw
// would fetch fonts from a public CDN.
const self = document.currentScript;
if (!(self instanceof HTMLScriptElement) || !self.src) throw new Error("the board module must load as a script file");
window.EXCALIDRAW_ASSET_PATH = new URL(".", self.src).href;

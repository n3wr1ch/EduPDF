const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { compileFunction } = require("node:vm");
const ts = require("typescript");

function compileTS(relPath, extraGlobals = []) {
  const source = readFileSync(join(__dirname, relPath), "utf8").replace(
    /import\.meta/g,
    '({ url: "https://example.test/app/assets/module.js" })',
  );
  const { outputText } = ts.transpileModule(source, {
    fileName: relPath,
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      jsx: ts.JsxEmit.ReactJSX,
      target: ts.ScriptTarget.ES2022,
    },
  });
  return compileFunction(outputText, ["require", "exports", ...extraGlobals]);
}

// The pure SHA-256 helper (src/lib/web/sha256.ts) is shared by the asset
// loaders; every stubbed require resolves it to the real module.
let sha256Module;
function realSha256Module() {
  if (!sha256Module) {
    sha256Module = {};
    compileTS("../src/lib/web/sha256.ts")(() => ({}), sha256Module);
  }
  return sha256Module;
}

function transpileTS(relPath, extraGlobals = []) {
  const load = compileTS(relPath, extraGlobals);
  return (req, ...rest) => load(id => /(^|\/)sha256$/.test(id) ? realSha256Module() : (req ? req(id) : {}), ...rest);
}

function createMemoryOPFS() {
  const files = new Map();
  const root = {
    async getFileHandle(name, opts) {
      if (!files.has(name)) {
        if (!opts?.create) {
          throw new DOMException("NotFound", "NotFoundError");
        }
        files.set(name, { bytes: new Uint8Array(0), lastModified: Date.now() });
      }
      const rec = files.get(name);
      return {
        async getFile() {
          return {
            size: rec.bytes.byteLength,
            lastModified: rec.lastModified,
            async arrayBuffer() {
              return rec.bytes.slice().buffer;
            },
          };
        },
        async createSyncAccessHandle() {
          let closed = false;
          let buf = rec.bytes.slice();
          return {
            truncate(sz) {
              buf = new Uint8Array(sz);
            },
            write(chunk, opts) {
              const at = opts?.at ?? 0;
              const next = new Uint8Array(Math.max(buf.byteLength, at + chunk.byteLength));
              next.set(buf);
              next.set(chunk, at);
              buf = next;
              return chunk.byteLength;
            },
            getSize() {
              return buf.byteLength;
            },
            read(dst, opts) {
              const at = opts?.at ?? 0;
              const slice = buf.subarray(at, at + dst.byteLength);
              dst.set(slice);
              return slice.byteLength;
            },
            flush() {
              rec.bytes = buf.slice();
              rec.lastModified = Date.now();
            },
            close() {
              closed = true;
            },
            get closed() {
              return closed;
            },
          };
        },
      };
    },
    async removeEntry(name) {
      files.delete(name);
    },
    async *keys() {
      for (const k of Array.from(files.keys())) {
        yield k;
      }
    },
  };
  return { root, files };
}

function createLockEnv() {
  const held = new Map();
  return {
    held,
    locks: {
      async request(name, options, cb) {
        if (!cb) cb = options;
        if (held.has(name)) return cb(null);
        held.set(name, { name });
        try { return await cb({name}); } finally { held.delete(name); }
      },
      async query() {
        return { held: Array.from(held.values()), pending: [] };
      },
    },
  };
}

// Minimal valid PDF.js offline assets: a WASM module exporting only a memory
// (an export-less module is rejected), a script and an asset map holding only
// the required entries (14 standard fonts, Korean CMap).
// memory section: one memory, no maximum, 0 pages; export section: "m" → memory 0.
const WASM_MEMORY_EXPORT = [0x05, 0x03, 0x01, 0x00, 0x00, 0x07, 0x05, 0x01, 0x01, 0x6d, 0x02, 0x00];
const WASM_STUB = Uint8Array.of(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, ...WASM_MEMORY_EXPORT);
const OFFLINE_DATA_URL = "data:application/octet-stream;base64,dGVzdA==";
const STUB_STANDARD_FONTS = [
  "FoxitSymbol.pfb", "FoxitDingbats.pfb", "FoxitFixed.pfb", "FoxitFixedBold.pfb", "FoxitFixedBoldItalic.pfb",
  "FoxitFixedItalic.pfb", "FoxitSerif.pfb", "FoxitSerifBold.pfb", "FoxitSerifBoldItalic.pfb", "FoxitSerifItalic.pfb",
  "LiberationSans-Regular.ttf", "LiberationSans-Bold.ttf", "LiberationSans-BoldItalic.ttf", "LiberationSans-Italic.ttf",
];
function offlineAssetsJson(extraCMaps = {}) {
  return JSON.stringify({
    cMapUrls: { "Adobe-Korea1-UCS2.bcmap": OFFLINE_DATA_URL, ...extraCMaps },
    standardFontUrls: Object.fromEntries(STUB_STANDARD_FONTS.map(name => [name, OFFLINE_DATA_URL])),
  });
}
// A valid minimal WASM module (one exported memory) whose custom section "t"
// carries tag, so tests can tell which download a Blob came from.
function taggedWasm(tag) {
  const payload = [1, 0x74, ...new TextEncoder().encode(tag)];
  const size = [];
  for (let n = payload.length; ; n >>>= 7) {
    if (n < 0x80) { size.push(n); break; }
    size.push((n & 0x7f) | 0x80);
  }
  const bytes = Uint8Array.of(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x00, ...size, ...payload, ...WASM_MEMORY_EXPORT);
  assert.ok(WebAssembly.validate(bytes));
  return bytes;
}
function pdfJsStub(url) {
  if (url.endsWith(".wasm")) return new Response(WASM_STUB, {headers: {"content-type": "application/wasm"}});
  if (url.endsWith(".json")) return new Response(offlineAssetsJson(), {headers: {"content-type": "application/json"}});
  return new Response("// ok", {headers: {"content-type": "text/javascript"}});
}

// The deployed PDF.js offline assets (docs/app/pdfjs-wasm), served by name.
const deployedPdfJsDir = join(__dirname, "../../docs/app/pdfjs-wasm");
const deployedPdfJsAsset = url => new Response(readFileSync(join(deployedPdfJsDir, String(url).split("/").at(-1))));

let sharedLockCounter = 0;

function loadWebBackendWithStubs({ opfs, locks, clientOverride, onDownload, quotaBytes = 100 * 1024 * 1024, rasterFallback, objectUrls, storage, win }) {
  const loadOpfs = transpileTS("../src/lib/web/opfsStorage.ts", ["navigator", "crypto", "window"]);
  const loadBackendWeb = transpileTS("../src/lib/backendWeb.ts", ["navigator", "crypto", "window", "URL", "Blob"]);

  const mockNav = {
    storage: storage ?? {
      getDirectory: async () => opfs.root,
      estimate: async () => ({ quota: quotaBytes, usage: 0 }),
    },
    locks,
  };
  const mockCrypto = {
    randomUUID: () => `${String(++sharedLockCounter).padStart(8, "0")}-2222-4333-8444-000000000000`,
  };
  const mockWin = win ?? { addEventListener() {}, removeEventListener() {} };
  const opfsMod = {};
  loadOpfs(() => ({}), opfsMod, mockNav, mockCrypto, mockWin);

  const client = clientOverride ?? {
    preload: async () => {},
    inspectFile: async (name, bytes, opfsKey) => {
      if (opfsKey) await opfsMod.writeOPFSBytesInWorker(opfsKey, bytes);
      return { info: { name, kind: "pdf", pageCount: 1, size: bytes.byteLength }, storedOpfs: Boolean(opfsKey) };
    },
    deleteOpfsFile: (key) => opfsMod.removeOPFSFile(key),
    recycleIfNeeded: () => {},
    cancelActive: () => {},
  };

  const backendMod = {};
  const req = (id) => {
    if (id === "./web/opfsStorage") return onDownload ? { ...opfsMod, saveOutputBlob: onDownload } : opfsMod;
    if (id === "./rasterFallback") return rasterFallback ?? { preloadPdfJsAssets: async () => {}, abortPdfJsAssetPreload: () => {} };
    if (id === "./web/wasmClient") return { getSharedWasmClient: () => client };
    if (id === "./web/jpegliPool") return { getSharedJpegliPool: () => ({ isAvailable: () => false }), disposeSharedJpegliPool: () => {} };
    return {};
  };
  const mockURL = {
    createObjectURL: (obj) => {
      objectUrls?.push(obj);
      return "blob:mock";
    },
    revokeObjectURL: () => {},
  };
  loadBackendWeb(req, backendMod, mockNav, mockCrypto, mockWin, mockURL, Blob);
  return { backendMod, opfsMod, client };
}

test("WebBackendOpfsKeysAreUniquePerInstanceAndSweepPreservesActiveSessions", async () => {
  const opfs = createMemoryOPFS();
  const lockEnv = createLockEnv();
  opfs.files.set("edupdf-opfs-deadbeef1234-in-1", { bytes: new Uint8Array([1, 2]), lastModified: Date.now() });

  const env1 = loadWebBackendWithStubs({ opfs, locks: lockEnv.locks });
  const tab1 = env1.backendMod.createWebBackend();
  const fakeFile1 = { name: "a.pdf", size: 4, async arrayBuffer() { return new Uint8Array([1, 2, 3, 4]).buffer; } };
  await tab1.inspectBrowserFiles([fakeFile1]);

  const tab1Keys = Array.from(opfs.files.keys()).filter((k) => !k.includes("deadbeef1234"));
  assert.equal(tab1Keys.length, 1);
  assert.equal(opfs.files.has("edupdf-opfs-deadbeef1234-in-1"), false, "orphaned unheld session entry should be swept");

  // Second tab opens on same origin: must NOT overwrite tab1 key or sweep tab1's live file.
  const env2 = loadWebBackendWithStubs({ opfs, locks: lockEnv.locks });
  const tab2 = env2.backendMod.createWebBackend();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(opfs.files.has(tab1Keys[0]), true, "tab2 startup sweep must preserve tab1 live entry");

  const fakeFile2 = { name: "b.pdf", size: 4, async arrayBuffer() { return new Uint8Array([9, 9, 9, 9]).buffer; } };
  await tab2.inspectBrowserFiles([fakeFile2]);
  const allKeys = Array.from(opfs.files.keys());
  assert.equal(allKeys.length, 2, "tab1 and tab2 must use distinct session OPFS keys");
  assert.deepEqual(Array.from(opfs.files.get(tab1Keys[0]).bytes), [1, 2, 3, 4]);
});

test("PartialOPFSWriteFallsBackWithoutLeavingInputBytes", async () => {
  const removed = [];
  let closed = false;
  const mockNav = {
    storage: {
      getDirectory: async () => ({
        async getFileHandle() {
          return {
            async createSyncAccessHandle() {
              let writes = 0;
              return {
                truncate() {},
                write(chunk) {
                  writes++;
                  if (writes === 1) return Math.min(128, chunk.byteLength);
                  throw new Error("QuotaExceededError");
                },
                flush() {},
                close() {
                  closed = true;
                },
              };
            },
          };
        },
        async removeEntry(name) {
          removed.push(name);
        },
      }),
    },
  };
  const loadOpfs = transpileTS("../src/lib/web/opfsStorage.ts", ["navigator"]);
  const opfsMod = {};
  loadOpfs(() => ({}), opfsMod, mockNav);

  const ok = await opfsMod.writeOPFSBytesInWorker("edupdf-opfs-s1-in-1", new Uint8Array(512));
  assert.equal(ok, false);
  assert.equal(closed, true, "access handle must be closed on failure");
  assert.deepEqual(removed, ["edupdf-opfs-s1-in-1"], "partial OPFS file must be removed");
});

test("DeleteOpfsFileAfterRecycleRemovesEntryOnMainThread", async () => {
  const removed = [];
  const loadClient = transpileTS("../src/lib/web/wasmClient.ts", ["document", "self"]);
  const clientMod = {};
  loadClient(
    (id) => {
      if (id === "./jpegliWasm") return { CHROMA_420: 2, loadJpegliModule: async () => ({}) };
      if (id === "./jpegliPool") return { getSharedJpegliPool: () => ({}) };
      if (id === "./opfsStorage") return { removeOPFSFile: async (k) => { removed.push(k); } };
      return {};
    },
    clientMod,
    { baseURI: "https://example.test/app/" },
    { location: { href: "https://example.test/app/" } },
  );

  const client = new clientMod.WasmWorkerClient("https://example.test/app/");
  client.terminateWorker();
  await client.deleteOpfsFile("edupdf-opfs-s1-out-3");
  assert.deepEqual(removed, ["edupdf-opfs-s1-out-3"]);
});

test("PreviewWithoutOPFSKeepsInputsForCompression", async () => {
  const opfs = createMemoryOPFS();
  const lockEnv = createLockEnv();
  const seenByteLengths = [];
  const client = {
    preload: async () => {},
    inspectFile: async (name, bytes) => ({ info: { name, kind: "pdf", pageCount: 1, size: bytes.byteLength }, storedOpfs: false }),
    mergeInputs: async (refs) => {
      seenByteLengths.push(refs[0].data.byteLength);
      // Simulate worker postMessage transfer detaching refs[0].data.
      structuredClone(refs[0].data, { transfer: [refs[0].data] });
      return { pdfBytes: new Uint8Array([1, 2]), heapSys: 100 };
    },
    compressInputs: async (refs) => {
      seenByteLengths.push(refs[0].data.byteLength);
      structuredClone(refs[0].data, { transfer: [refs[0].data] });
      return {
        pdfBytes: new Uint8Array([1]),
        result: { originalSize: 16, compressedSize: 1, targetBytes: 9_961_472, pageCount: 1, passes: 1, usedDPI: 0, usedQuality: 85, needsRasterFallback: false },
        heapSys: 100,
      };
    },
    deleteOpfsFile: async () => {},
    recycleIfNeeded: () => {},
  };

  const { backendMod } = loadWebBackendWithStubs({ opfs, locks: lockEnv.locks, clientOverride: client, quotaBytes: 0 });
  const backend = backendMod.createWebBackend();
  const file = { name: "a.pdf", size: 16, async arrayBuffer() { return new Uint8Array(16).buffer; } };
  const insp = await backend.inspectBrowserFiles([file]);
  const preview = await backend.createPreview([insp.files[0].path], 9_961_472);
  assert.deepEqual(seenByteLengths, [16, 16]);
  assert.equal(preview.origSize, 16);
});

test("WebFallbackDownloadsSmallestCandidateAndPreservesOriginalSize", async () => {
  const opfs = createMemoryOPFS();
  const lockEnv = createLockEnv();
  const deleted = [];
  let replaceOrigArg = -1;
  let outSeq = 0;

  const client = {
    preload: async () => {},
    inspectFile: async (name, bytes, opfsKey) => {
      if (opfsKey) await opfsModGlobal.writeOPFSBytesInWorker(opfsKey, bytes);
      return { info: { name, kind: "pdf", pageCount: 3, size: bytes.byteLength }, storedOpfs: Boolean(opfsKey) };
    },
    compressInputs: async (_refs, targetBytes, outOpfsKey) => {
      const k = outOpfsKey || `mem-${++outSeq}`;
      await opfsModGlobal.writeOPFSBytesInWorker(k, new Uint8Array(100));
      return {
        opfsKey: k,
        result: { originalSize: 8_000_000, compressedSize: 5_100_000, targetBytes, pageCount: 3, passes: 5, usedDPI: 75, usedQuality: 38, needsRasterFallback: true },
        heapSys: 100,
      };
    },
    replacePagesWithJPEGs: async (_k, _b, _reps, origSize, targetBytes, outOpfsKey) => {
      replaceOrigArg = origSize;
      await opfsModGlobal.writeOPFSBytesInWorker(outOpfsKey, new Uint8Array(100));
      return {
        opfsKey: outOpfsKey,
        result: { originalSize: origSize, compressedSize: 5_020_000, targetBytes, pageCount: 3, needsRasterFallback: true },
        heapSys: 100,
      };
    },
    buildPDFFromJPEGs: async (_p, _d, origSize, targetBytes, outOpfsKey) => {
      await opfsModGlobal.writeOPFSBytesInWorker(outOpfsKey, new Uint8Array(100));
      return {
        opfsKey: outOpfsKey,
        result: { originalSize: origSize, compressedSize: 5_400_000, targetBytes, pageCount: 3, needsRasterFallback: true },
        heapSys: 100,
      };
    },
    deleteOpfsFile: async (key) => {
      deleted.push(key);
      await opfsModGlobal.removeOPFSFile(key);
    },
    recycleIfNeeded: () => {},
  };

  const { backendMod, opfsMod } = loadWebBackendWithStubs({ opfs, locks: lockEnv.locks, clientOverride: client });
  const opfsModGlobal = opfsMod;
  const backend = backendMod.createWebBackend();
  const file = { name: "doc.pdf", size: 8_000_000, async arrayBuffer() { return new Uint8Array(16).buffer; } };
  const insp = await backend.inspectBrowserFiles([file]);

  const first = await backend.compressAndMerge([insp.files[0].path], "doc_품의용.pdf", 4_980_736);
  assert.equal(first.compressedSize, 5_100_000);

  const sel = await backend.saveSelectiveRasterPDF(
    { pageNumbers: [1], pages: [], rawPages: [new Uint8Array([1])], pageDims: [{ widthPt: 595, heightPt: 842 }] },
    "doc_품의용.pdf",
    4_980_736,
  );
  assert.equal(sel.saved, false);
  assert.equal(replaceOrigArg, 8_000_000, "selective raster must receive original input size");

  const finalRes = await backend.saveRasterizedPDF(
    { pages: [], rawPages: [new Uint8Array([1])], pageDims: [{ widthPt: 595, heightPt: 842 }] },
    "doc_품의용.pdf",
    8_000_000,
    4_980_736,
  );
  assert.equal(finalRes.compressedSize, 5_020_000, "smaller selective candidate must beat larger full raster");
  assert.equal(finalRes.originalSize, 8_000_000);
  assert.ok(deleted.some((k) => k.includes("-rast-")), "larger full-raster OPFS output should be deleted");
});

test("WasmLoadersAcceptAlreadyDecodedHTTPBodies", async () => {
  const wasmMagic = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);
  const loadJpegli = transpileTS("../src/lib/web/jpegliWasm.ts", ["fetch", "WebAssembly", "DecompressionStream", "Response", "Blob", "URL"]);
  const mod = {};
  let arrayBufferCalls = 0;
  let compiledBytes = null;
  class FailingDecompressionStream {
    constructor() {
      return new TransformStream({
        transform() {
          throw new Error("not gzip");
        },
      });
    }
  }
  const fakeFetch = async () => ({
    ok: true,
    body: new ReadableStream({
      start(c) {
        c.enqueue(wasmMagic);
        c.close();
      },
    }),
    async arrayBuffer() {
      arrayBufferCalls++;
      return wasmMagic.buffer.slice(0);
    },
  });
  const fakeWA = {
    async compile(bytes) {
      compiledBytes = new Uint8Array(bytes);
      return {};
    },
    // The loader commits only a module with jpegli's encoder exports.
    Module: { exports: () => [
      { name: "memory", kind: "memory" },
      ...["_initialize", "malloc", "free", "encode"].map(name => ({ name, kind: "function" })),
    ] },
  };
  loadJpegli(() => ({}), mod, fakeFetch, fakeWA, FailingDecompressionStream, Response, Blob, URL);
  let progress = 0;
  await mod.loadJpegliModule("https://example.test/app/", undefined, download => download(() => { progress++; }));
  // The body is read once, chunk by chunk through its stream, reporting progress.
  assert.equal(arrayBufferCalls, 0);
  assert.ok(progress >= 2, "response and body chunk must report progress");
  assert.deepEqual(Array.from(compiledBytes), Array.from(wasmMagic));
});

test("WasmWorkerRejectsPendingCallsWhenGoRuntimeExits", async () => {
  const listeners = {};
  const posted = [];
  const workerGlobal = {
    location: { href: "https://example.test/app/assets/wasmWorker.js" },
    addEventListener(ev, fn) {
      listeners[ev] = fn;
    },
    postMessage(msg) {
      posted.push(msg);
    },
    Go: class {
      constructor() {
        this.importObject = {};
      }
      async run() {
        // Exit immediately before calling __edupdfWasmReady.
      }
    },
  };
  const wasmMagic = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);
  const loadWorker = transpileTS("../src/lib/web/wasmWorker.ts", ["self", "fetch", "WebAssembly", "Response", "Blob", "URL", "DecompressionStream"]);
  loadWorker(
    (id) => {
      if (id === "./engineAssets") return { fetchWasmBytes: async () => wasmMagic.buffer };
      if (id === "./jpegliWasm") return { CHROMA_420: 2, CHROMA_444: 0, JpegliRunner: class {} };
      if (id === "./opfsStorage") return { readOPFSBytesInWorker: async () => null, removeOPFSFile: async () => {}, writeOPFSBytesInWorker: async () => false };
      return {};
    },
    {},
    workerGlobal,
    async () => ({ ok: true, async arrayBuffer() { return wasmMagic.buffer.slice(0); } }),
    { async instantiate() { return { instance: {} }; } },
    Response,
    Blob,
    URL,
    DecompressionStream,
  );

  await listeners.message({ data: { type: "init", id: 1, baseUrl: "https://example.test/app/" } });
  const resp = posted.find((m) => m.type === "response" && m.id === 1);
  assert.ok(resp, "init request must receive response when Go exits early");
  assert.equal(resp.ok, false);
});

test("CancelActiveWebCompressionRejectsWithAbortErrorAndTerminatesWorker", async () => {
  let terminated = 0;
  class StubWorker {
    addEventListener() {}
    postMessage() {}
    terminate() {
      terminated++;
    }
  }
  const loadClient = transpileTS("../src/lib/web/wasmClient.ts", ["Worker", "document", "self"]);
  const clientMod = {};
  loadClient(
    (id) => {
      if (id.includes("?worker")) return {default:StubWorker};
      if (id === "./engineAssets") return { loadEngineAssets:async () => ({}) };
      if (id === "./jpegliWasm") return { CHROMA_420: 2, loadJpegliModule: async () => ({}) };
      if (id === "./jpegliPool") return { getSharedJpegliPool: () => ({}) };
      if (id === "./opfsStorage") return { removeOPFSFile: async () => {} };
      return {};
    },
    clientMod,
    StubWorker,
    { baseURI: "https://example.test/app/" },
    { location: { href: "https://example.test/app/" } },
  );

  const client = new clientMod.WasmWorkerClient("https://example.test/app/");
  const p = client.compressInputs([{ name: "a.pdf", data: new ArrayBuffer(4) }], 9_961_472);
  client.cancelActive();
  await assert.rejects(p, (err) => err && err.name === "AbortError");
  assert.equal(terminated, 1);
});

test("AppWebRetryClearsWarningAndStartFreshDisposesOldInputs", () => {
  const source = readFileSync(join(__dirname, "../src/App.tsx"), "utf8");
  assert.match(source, /succeededWebNames/);
  assert.match(source, /backendRef\.current\?\.disposeInputs\?\.\(stalePaths\)/);
  assert.match(source, /handleCancelCompression/);
  assert.match(source, /href="\.\.\/"[\s\S]*?홈으로/);
  assert.match(source, /오프라인 변환 준비 완료/);
});

const { mount, inspection, deferred } = require("./app-test-harness.cjs");

function file(name, value) {
  return { name, size: 1, async arrayBuffer() { return Uint8Array.of(value).buffer; } };
}

// A browser <input type="file"> double installed as document.createElement for
// one test. onClick(input) runs on input.click(); input.choose(files) delivers
// the user's selection (a "change" event), input.cancel() closes the dialog.
function stubFilePicker(t, onClick = () => {}) {
  const inputs = [];
  const previous = Object.getOwnPropertyDescriptor(globalThis, "document");
  globalThis.document = {
    createElement(tag) {
      assert.equal(tag, "input");
      const listeners = {};
      const input = {
        files: null,
        clicks: 0,
        addEventListener(type, fn) { (listeners[type] ??= []).push(fn); },
        removeEventListener(type, fn) { listeners[type] = (listeners[type] ?? []).filter(l => l !== fn); },
        remove() {},
        click() { this.clicks++; onClick(this); },
        choose(files) { this.files = files; for (const fn of listeners.change ?? []) fn({}); },
        cancel() { for (const fn of listeners.cancel ?? []) fn({}); },
      };
      inputs.push(input);
      return input;
    },
  };
  t.after(() => {
    if (previous) Object.defineProperty(globalThis, "document", previous);
    else delete globalThis.document;
  });
  return inputs;
}

async function compressionFixture(quotaBytes = 0) {
  const opfs = createMemoryOPFS();
  const downloads = [];
  const { backendMod, client } = loadWebBackendWithStubs({
    opfs, locks: createLockEnv().locks, quotaBytes,
    onDownload: async blob => downloads.push(...new Uint8Array(await blob.arrayBuffer())),
  });
  let calls = 0;
  client.compressInputs = async ([ref], targetBytes, key) => {
    calls++;
    const bytes = new Uint8Array(ref.data ?? [1]);
    if (key) opfs.files.set(key, { bytes, lastModified: Date.now() });
    return { opfsKey: key, pdfBytes: key ? undefined : bytes,
      result: { originalSize: 1, compressedSize: 1, targetBytes, pageCount: 1 }, heapSys: 0 };
  };
  const backend = backendMod.createWebBackend();
  const add = async f => (await backend.inspectBrowserFiles([f])).files[0].path;
  const compress = path => backend.compressAndMerge([path], "out.pdf", 100);
  return { client, backend, opfs, downloads, add, compress, calls: () => calls };
}

test("CanceledInputReadCannotOverwriteNewerDownload", async () => {
  const f = await compressionFixture();
  const old = file("a.pdf", 1);
  const a = await f.add(old), b = await f.add(file("b.pdf", 2));
  const reading = deferred(), release = deferred();
  old.arrayBuffer = () => { reading.resolve(); return release.promise; };
  const stale = f.compress(a).catch(err => err);
  await reading.promise;
  await f.backend.cancelCompression();
  await f.compress(b);
  release.resolve(Uint8Array.of(1).buffer);
  const err = await stale;
  await f.backend.openOrSaveOutput("out.pdf");
  assert.deepEqual(f.downloads, [2]);
  assert.equal(err.name, "AbortError");
});

test("CancelBeforeWorkerDispatchDoesNotStartCompression", async () => {
  const f = await compressionFixture();
  const a = await f.add(file("a.pdf", 1));
  const loading = deferred();
  f.client.preload = () => loading.promise;
  const stale = f.compress(a).catch(err => err);
  await f.backend.cancelCompression();
  loading.resolve();
  const err = await stale;
  assert.equal(f.calls(), 0);
  assert.equal(err.name, "AbortError");
});

test("CancelAfterOutputFlushBeforeReplyRemovesUnclaimedPdf", async () => {
  const f = await compressionFixture(100000);
  const a = await f.add(file("a.pdf", 1));
  const flushed = deferred(), reply = deferred();
  f.client.compressInputs = async (_refs, _target, key) => {
    f.opfs.files.set(key, { bytes: Uint8Array.of(1), lastModified: Date.now() });
    flushed.resolve(key);
    return reply.promise;
  };
  const pending = f.compress(a).catch(err => err);
  const key = await flushed.promise;
  await f.backend.cancelCompression();
  reply.reject(new DOMException("cancel", "AbortError"));
  assert.equal((await pending).name, "AbortError");
  await new Promise(setImmediate);
  assert.equal(f.opfs.files.has(key), false, "unclaimed flushed PDF still present");
});

test("SweepPreservesIdleLiveInputAndSessionsOpenedAfterSnapshot", async t => {
  for (const withLocks of [true, false]) await t.test(withLocks ? "concurrent lock" : "no locks", async () => {
    const opfs = createMemoryOPFS();
    const env = createLockEnv();
    const { opfsMod } = loadWebBackendWithStubs({ opfs, locks: withLocks ? env.locks : undefined });
    const key = "edupdf-opfs-late-in-1";
    opfs.root.keys = async function* () {
      if (withLocks) opfsMod.acquireOpfsSessionLock("late");
      opfs.files.set(key, { bytes: Uint8Array.of(3), lastModified: Date.now() - 86400000 });
      yield key;
    };
    await opfsMod.sweepStaleOPFSEntries("self");
    assert.ok(opfs.files.has(key), "live input was deleted");
  });
});

test("DropAfterSuccessReleasesPreviousOutputWithNewInputAlreadyRegistered", async () => {
  const f = await compressionFixture(100 * 1024 * 1024);
  const app = mount({}, {}, {
    compressAndMerge: f.backend.compressAndMerge, disposeInputs: f.backend.disposeInputs,
    disposeOutputs: f.backend.disposeOutputs,
  });
  async function drop(name) {
    const pending = app.drop(name);
    const path = await f.add(file(name, 1));
    const res = inspection(name);
    res.files[0].path = path;
    app.finish(name, res);
    await pending;
    return path;
  }
  await drop("a.pdf");
  const saving = app.save();
  app.closeSave("out.pdf");
  await saving;
  const oldOutput = [...f.opfs.files.keys()].find(k => k.includes("-out-"));
  assert.ok(oldOutput, "saved output must exist before next drop");
  const b = await drop("b.pdf");
  await new Promise(setImmediate); // disposeOutputs schedules OPFS removal.
  assert.equal(f.opfs.files.has(oldOutput), false);
  await assert.rejects(f.backend.openOrSaveOutput("out.pdf"), /찾을 수 없습니다/);
  assert.equal([...f.opfs.files.keys()].filter(k => k.includes("-in-")).length, 1);
  await f.compress(b);
});

test("ClearDisposesCompletedInspectionQueuedBehindPendingOne", async () => {
  const disposed = [];
  const app = mount({}, {}, { disposeInputs: paths => disposed.push(...paths) });
  const seed = app.drop("seed.pdf");
  app.finish("seed.pdf", inspection("seed.pdf"));
  await seed;
  const slow = app.drop("slow.pdf"), fast = app.drop("fast.pdf");
  app.finish("fast.pdf", inspection("fast.pdf"));
  await fast;
  app.click("전체 비우기");
  app.finish("slow.pdf", inspection("slow.pdf"));
  await slow;
  assert.deepEqual(disposed.sort(), ["fast.pdf", "seed.pdf", "slow.pdf"]);
});

test("PreloadPdfJsAssetsCachesWorkerAsBlobUrl", async () => {
  const pdfjs = { GlobalWorkerOptions: {} };
  const baseURI = "https://example.test/app/";
  const fetched = [];
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window","document","fetch"])(
    id => id === "react-pdf" ? {pdfjs} : {}, mod, {}, {baseURI}, async url => {
      url = String(url);
      fetched.push(url);
      if (fetched.length === 1) return new Response("/* worker */");
      if (url.endsWith(".json")) {
        return new Response(offlineAssetsJson({"Test.bcmap": OFFLINE_DATA_URL}));
      }
      return new Response(url.endsWith(".wasm") ? taggedWasm(url) : "// " + url);
    });
  const original = pdfjs.GlobalWorkerOptions.workerSrc;
  await mod.preloadPdfJsAssets();
  const src = pdfjs.GlobalWorkerOptions.workerSrc;
  assert.match(src, /^blob:/);
  const source = await fetch(src);
  assert.match(source.headers.get("content-type"), /javascript/);
  // Execute the worker's module-local fetch and synchronous XHR routing with HTTP denied.
  const offline = {
    fetch(url) { assert.match(String(url), /^(blob|data):/); return fetch(url); },
    XMLHttpRequest: class { open(_method, url) { this.url = url; } },
  };
  const worker = compileFunction((await source.text()) + "\nreturn {fetch, XMLHttpRequest};", ["globalThis"])(offline);
  const { wasmUrl, cMapUrl } = mod.pdfDocumentOptions;
  assert.deepEqual(new Uint8Array(await (await worker.fetch(wasmUrl + "openjpeg.wasm")).arrayBuffer()), taggedWasm(baseURI + "pdfjs-wasm/openjpeg.wasm"));
  assert.equal(await (await worker.fetch(cMapUrl + "Test.bcmap")).text(), "test");
  const xhr = new worker.XMLHttpRequest();
  xhr.open("GET", wasmUrl + "qcms_bg.wasm", false);
  assert.deepEqual(new Uint8Array(await (await offline.fetch(xhr.url)).arrayBuffer()), taggedWasm(baseURI + "pdfjs-wasm/qcms_bg.wasm"));
  for (const url of [original, baseURI+"pdfjs-wasm/openjpeg.wasm", baseURI+"pdfjs-wasm/qcms_bg.wasm", baseURI+"pdfjs-wasm/pdfjs-offline-assets.json"]) {
    assert.ok(fetched.includes(url), url);
  }
  const count = fetched.length;
  await mod.preloadPdfJsAssets();
  assert.equal(fetched.length, count);
});

test("WebEngineStaysOfflineReadyAfterCancelAndRecycle", async () => {
  const f = await compressionFixture();
  const states = [];
  let broken = false, warmed = 0;
  f.client.preload = async () => {
    if (broken) throw new Error("worker creation failed");
    warmed++;
  };
  f.backend.subscribeEngineState(state => states.push(state));
  await f.backend.preloadEngine();
  await f.backend.cancelCompression();
  await new Promise(setImmediate);
  assert.deepEqual(states.slice(-2), ["loading", "ready"]);
  const a = await f.add(file("a.pdf", 1));
  f.client.recycleIfNeeded = () => true;
  const beforeRecycle = states.length;
  await f.compress(a);
  await new Promise(setImmediate);
  assert.deepEqual(states.slice(beforeRecycle), ["loading", "ready"]);
  assert.ok(warmed >= 3);
  broken = true;
  await f.backend.cancelCompression();
  await new Promise(setImmediate);
  assert.deepEqual(states.slice(-2), ["loading", "error"]);
});

test("OfflineWorkerRestartsUseCachedGoAndJpegliModules", async () => {
  const init = [], reads = [];
  let offline = false;
  const wasm = Uint8Array.of(0,97,115,109,1,0,0,0);
  const jpegli = await WebAssembly.compile(wasm);
  const load = async url => {
    reads.push(String(url));
    if (offline) throw Error("offline");
    return new Response(String(url).endsWith(".js") ? "// Go runtime" : wasm);
  };
  class Worker {
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() {}
    postMessage(msg) {
      if (msg.type === "init") init.push(msg);
      queueMicrotask(() => this.receive({data:{type:"response",id:msg.id,ok:true,data:{heapSys:0}}}));
    }
  }
  const mod = {};
  const assets = {};
  transpileTS("../src/lib/web/engineAssets.ts", ["fetch"])(() => ({loadJpegliModule:async () => jpegli}), assets, load);
  const req = id => {
    if (id.endsWith("engineAssets")) return assets;
    if (id.includes("?worker")) return {default:Worker};
    if (id.endsWith("jpegliWasm")) return { loadJpegliModule:async () => jpegli };
    return {};
  };
  transpileTS("../src/lib/web/wasmClient.ts", ["Worker","fetch"])(req,mod,Worker,load);
  const client = new mod.WasmWorkerClient("https://example.test/app/");
  await client.preload();
  offline = true;
  client.cancelActive();
  await client.preload();
  await client.compressInputs([], 100, undefined, 32*1024*1024);
  client.recycleIfNeeded();
  await client.preload();
  assert.equal(init.length,3);
  for (const msg of init) {
    assert.equal(msg.execText, "// Go runtime");
    assert.ok(msg.wasmModule instanceof WebAssembly.Module);
    assert.equal(msg.jpegliModule,jpegli);
  }
  assert.equal(reads.length,2);
});

test("RecreatedJpegliPoolEncodesOfflineWithPreloadedModule", async () => {
  const base = "https://example.test/app/";
  const compressed = readFileSync(join(__dirname, "../../docs/app/wasm/jpegli.wasm.gz"));
  let requests = 0;
  const mainJpegli = {};
  const workerJpegli = {};
  const loadJpegli = transpileTS("../src/lib/web/jpegliWasm.ts", ["fetch"]);
  loadJpegli(() => ({}), mainJpegli, async () => {
    assert.equal(++requests, 1, "main thread downloaded jpegli twice");
    return new Response(compressed);
  });
  loadJpegli(() => ({}), workerJpegli, async () => { throw Error("worker is offline"); });
  await mainJpegli.loadJpegliModule(base);

  const loadWorker = transpileTS("../src/lib/web/jpegliWorker.ts", ["self"]);
  class Worker {
    constructor() {
      loadWorker(() => workerJpegli, {}, {
        addEventListener: (_type, cb) => { this.encode = cb; },
        postMessage: data => this.receive({data}),
      });
    }
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    postMessage(msg) { void this.encode({data:structuredClone(msg)}); }
    terminate() {}
  }
  const pool = {};
  transpileTS("../src/lib/web/jpegliPool.ts", ["Worker"])(
    id => id.includes("?worker") ? {default:Worker} : mainJpegli, pool, Worker);
  for (let i = 0; i < 2; i++) {
    const jpeg = await pool.getSharedJpegliPool(base).encodeRGBA(new Uint8Array(32*32*4).fill(255), 32, 32, 85);
    assert.deepEqual([...jpeg.slice(0, 2)], [255, 216]);
    pool.disposeSharedJpegliPool();
  }
  assert.equal(requests, 1);
});

test("LateRasterAbortCannotDiscardNextRunsSmallerCandidate", async () => {
  const f = await compressionFixture();
  const path = await f.add(file("same.pdf", 1));
  const pdf = (size, byte) => ({
    pdfBytes: new Uint8Array(size).fill(byte), heapSys: 0,
    result: { originalSize: 200, compressedSize: size, pageCount: 1, needsRasterFallback: true },
  });
  let run = 0;
  f.client.compressInputs = async () => pdf(++run === 1 ? 130 : 120, run);
  f.client.buildPDFFromJPEGs = async () => pdf(150, 3);
  const renders = [deferred(), deferred()], started = [deferred(), deferred()];
  let index = 0, saved;
  const app = mount({}, { rasterizePdfToJpegs() {
    started[index].resolve();
    return renders[index++].promise;
  } }, {
    isDesktop: false, compressAndMerge: f.backend.compressAndMerge,
    planRasterPages: async () => null, prepareMergedForRaster: async () => "blob:merged",
    discardCandidate: f.backend.discardCandidate, cancelCompression: f.backend.cancelCompression,
    async saveRasterizedPDF(...args) { return saved = await f.backend.saveRasterizedPDF(...args); },
  });
  const adding = app.drop("same.pdf");
  const res = inspection("same.pdf");
  res.files[0].path = path;
  app.finish("same.pdf", res);
  await adding;
  const first = app.save();
  app.closeSave("out.pdf");
  await started[0].promise;
  app.click("변환 취소");
  const second = app.save();
  app.closeSave("out.pdf");
  await started[1].promise;
  renders[0].reject(new DOMException("cancel", "AbortError"));
  await first;
  renders[1].resolve({rawPages: [], pages: [], pageDims: []});
  await second;
  await f.backend.openOrSaveOutput("out.pdf");
  assert.equal(saved.compressedSize, 120);
  assert.deepEqual(f.downloads, Array(120).fill(2));
});

test("CanceledOrDiscardedRasterReleasesIntermediateOutput", async t => {
  for (const quota of [0, 100000]) for (const action of ["cancelCompression", "discardCandidate"]) {
    await t.test(action + (quota ? " OPFS" : " memory"), async () => {
      const f = await compressionFixture(quota);
      const a = await f.add(file("a.pdf", 1));
      const inputKeys = [...f.opfs.files.keys()];
      const compress = f.client.compressInputs;
      f.client.compressInputs = async (...args) => {
        const out = await compress(...args);
        out.result.needsRasterFallback = true;
        return out;
      };
      await f.compress(a);
      if (quota) assert.ok([...f.opfs.files.keys()].some(k => k.includes("-out-")));
      await f.backend[action]("out.pdf");
      await new Promise(setImmediate);
      assert.deepEqual([...f.opfs.files.keys()], inputKeys);
      await assert.rejects(f.backend.openOrSaveOutput("out.pdf"), /찾을 수 없습니다/);
    });
  }
});

test("LockedOPFSFileIsRemovedAfterHandleCloses", async () => {
  const opfs = createMemoryOPFS();
  const { opfsMod } = loadWebBackendWithStubs({opfs, locks: createLockEnv().locks});
  opfs.files.set("key", {});
  const remove = opfs.root.removeEntry;
  let tries = 0;
  opfs.root.removeEntry = async key => {
    if (++tries < 3) throw new DOMException("locked", "NoModificationAllowedError");
    await remove(key);
  };
  await opfsMod.removeOPFSFile("key");
  assert.equal(opfs.files.has("key"), false);
  assert.equal(tries, 3);
});

test("InspectionWorkerFailureAfterFlushRemovesUnclaimedInput", async () => {
  const f = await compressionFixture(100000);
  await f.add(file("keep.pdf", 1));
  const keep = [...f.opfs.files.keys()];
  const flush = deferred(), reply = deferred();
  f.client.inspectFile = async (_name, bytes, key) => {
    f.opfs.files.set(key, {bytes, lastModified: Date.now()});
    flush.resolve(key);
    return reply.promise;
  };
  const inspecting = f.add(file("lost.pdf", 2));
  assert.match(await flush.promise, /-in-/);
  reply.reject(Error("worker crashed"));
  await assert.rejects(inspecting, /worker crashed/);
  await new Promise(setImmediate);
  assert.deepEqual([...f.opfs.files.keys()], keep);
});

function symbolPdfBytes() {
  const text = "BT /F 12 Tf (a) Tj ET";
  const objects = ["<< /Type /Catalog /Pages 2 0 R >>",
    "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
    "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F 4 0 R >> >> /Contents 5 0 R >>",
    "<< /Type /Font /Subtype /Type1 /BaseFont /Symbol >>",
    `<< /Length ${text.length} >>\nstream\n${text}\nendstream`];
  let pdf = "%PDF-1.4\n";
  const offsets = objects.map((obj,i) => {
    const offset = pdf.length;
    pdf += `${i+1} 0 obj\n${obj}\nendobj\n`;
    return offset;
  });
  const xref = pdf.length;
  pdf += "xref\n0 6\n0000000000 65535 f \n" + offsets.map(n => String(n).padStart(10,"0")+" 00000 n \n").join("")
    + `trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n${xref}\n%%EOF`;
  return new TextEncoder().encode(pdf);
}

// engineHashes stands for the web build's __EDUPDF_ENGINE_ASSET_HASHES__ define.
function engineFixture(fetchAsset, heapSys = 0, workerOverride, backendOptions = {}, engineHashes = undefined) {
  const workers = [];
  class Worker {
    constructor() { this.calls = []; workers.push(this); }
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() { this.terminated = true; }
    postMessage(msg) {
      this.calls.push(msg);
      const data = msg.type === "inspect" ? {info: {pageCount: 1}, heapSys} : {heapSys: 0};
      queueMicrotask(() => this.receive({data:{type:"response",id:msg.id,ok:true,data}}));
    }
  }
  const assets = {}, jpegli = {}, clientMod = {};
  transpileTS("../src/lib/web/jpegliWasm.ts", ["fetch", "__EDUPDF_ENGINE_ASSET_HASHES__"])(() => ({}), jpegli, fetchAsset, engineHashes);
  const req = id => id.includes("?worker") ? { default: workerOverride ?? Worker }
    : id.endsWith("engineAssets") ? assets : id.endsWith("jpegliWasm") ? jpegli : {};
  transpileTS("../src/lib/web/engineAssets.ts", ["fetch", "__EDUPDF_ENGINE_ASSET_HASHES__"])(req, assets, fetchAsset, engineHashes);
  transpileTS("../src/lib/web/wasmClient.ts")(req, clientMod);
  const client = new clientMod.WasmWorkerClient("https://example.test/app/");
  const { backendMod } = loadWebBackendWithStubs({opfs:createMemoryOPFS(), locks:createLockEnv().locks,
    quotaBytes:0, clientOverride:client, ...backendOptions});
  return {workers, client, backend: backendMod.createWebBackend()};
}

function engineResponse(url) {
  return new Response(url.endsWith(".js") ? "// runtime" : Uint8Array.of(0,97,115,109,1,0,0,0));
}

test("MissingJpegliAssetDoesNotBlockTextPdfInspection", async t => {
  const { Worker: NodeWorker } = require("node:worker_threads");
  const source = readFileSync(join(__dirname, "../src/lib/web/wasmWorker.ts"), "utf8");
  const { outputText } = ts.transpileModule(source, {compilerOptions: {
    module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022,
  }});
  const bootstrap = `
    const {parentPort} = require("node:worker_threads");
    globalThis.self = globalThis;
    for (const fn of ["getuid", "getgid", "geteuid", "getegid"]) {
      if (typeof process[fn] !== "function") process[fn] = () => -1;
    }
    self.addEventListener = (_, cb) => parentPort.on("message", data => cb({data}));
    self.postMessage = (msg, transfer) => parentPort.postMessage(msg, transfer);
    (function(require, exports) { ${outputText} })(() => ({}), {});
  `;
  for (const mode of ["503", "invalid module"]) await t.test(mode, async t => {
    let requests = 0;
    const calls = [];
    class GoWorker extends NodeWorker {
      constructor() {
        super(bootstrap, {eval: true});
        t.after(() => this.terminate());
      }
      addEventListener(type, cb) {
        this.on(type, event => cb(type === "message" ? {data:event} : event));
      }
      postMessage(msg, transfer) {
        calls.push(msg);
        super.postMessage(msg, transfer);
      }
    }
    const f = engineFixture(async url => {
      if (url.endsWith("jpegli.wasm.gz")) {
        requests++;
        return mode === "503" ? new Response(null, {status:503}) : new Response("bad wasm");
      }
      return new Response(readFileSync(join(__dirname, "../../docs/app/wasm", url.split("/").at(-1))));
    }, 0, GoWorker);
    const states = [];
    f.backend.subscribeEngineState(s => states.push(s));
    await f.backend.preloadEngine();
    const input = new Blob([symbolPdfBytes()]);
    input.name = "text.pdf";
    const result = await f.backend.inspectBrowserFiles([input]);
    assert.equal(states.at(-1), "ready");
    assert.equal(result.files[0].kind, "pdf");
    assert.equal(result.files[0].pageCount, 1);
    assert.equal(calls[0].jpegliModule, undefined);
    assert.equal(f.backend.getRasterOptions(), undefined);
    assert.equal(requests, 1);
  });
});

test("NextInspectionRecyclesWorkerAboveHeapWatermark", async () => {
  const f = engineFixture(engineResponse, 300 * 1024 * 1024);
  await f.backend.inspectBrowserFiles([file("first.pdf", 1)]);
  await f.backend.inspectBrowserFiles([file("second.pdf", 2)]);
  assert.ok(f.workers[0].terminated);
  assert.deepEqual(f.workers.slice(0,2).map(w => w.calls.filter(m => m.type === "inspect").map(m => m.name)),
    [["first.pdf"], ["second.pdf"]]);
});

test("StalledEngineAssetCanBeAbortedAndRetried", async t => {
  for (const action of ["timeout", "cancel"]) await t.test(action, async t => {
    t.mock.timers.enable({apis:["setTimeout"]});
    const stalled = deferred();
    let requests = 0, aborted = false;
    const f = engineFixture(async (url, opts) => {
      if (url.endsWith("edupdf.wasm.gz") && ++requests === 1) {
        return new Response(new ReadableStream({start(c) {
          c.enqueue(Uint8Array.of(0));
          opts?.signal?.addEventListener("abort", () => {aborted = true; c.error(opts.signal.reason);});
          stalled.resolve();
        }}));
      }
      return engineResponse(url);
    });
    const first = f.backend.preloadEngine().catch(err => err);
    const inspect = f.backend.inspectBrowserFiles([file("text.pdf",1)]).catch(err => err);
    await stalled.promise;
    if (action === "timeout") t.mock.timers.tick(120000);
    else await f.backend.cancelCompression();
    await new Promise(setImmediate);
    assert.ok(aborted, "stalled response body was never aborted");
    assert.ok(await first instanceof Error);
    assert.ok(await inspect instanceof Error);
    await f.backend.preloadEngine();
    assert.equal(requests, 2);
    assert.equal((await f.backend.inspectBrowserFiles([file("retry.pdf",1)])).files[0].pageCount, 1);
  });
});

test("OfflineSymbolPreviewLoadsBundledStandardFont", async t => {
  const pdfjs = await import("pdfjs-dist/legacy/build/pdf.mjs");
  const baseURI = "https://example.test/app/";
  const symbol = readFileSync(require.resolve("pdfjs-dist/standard_fonts/FoxitSymbol.pfb"));
  const workerSource = readFileSync(require.resolve("pdfjs-dist/build/pdf.worker.min.mjs"));
  const mod = {};
  const bundled = JSON.parse(readFileSync(join(deployedPdfJsDir, "pdfjs-offline-assets.json"), "utf8"));
  assert.ok(bundled.standardFontUrls["FoxitSymbol.pfb"], "deployed offline asset map lacks the standard fonts");
  assert.ok(Object.keys(bundled.cMapUrls).length > 100, "deployed offline asset map lacks the CMaps");
  const prevSrc = pdfjs.GlobalWorkerOptions.workerSrc;
  const oldWorker = globalThis.pdfjsWorker;
  const oldXHR = globalThis.XMLHttpRequest;
  t.after(() => {
    pdfjs.GlobalWorkerOptions.workerSrc = prevSrc;
    if (oldWorker) globalThis.pdfjsWorker = oldWorker;
    else delete globalThis.pdfjsWorker;
    if (!oldXHR) delete globalThis.XMLHttpRequest;
  });
  globalThis.XMLHttpRequest ??= class {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch"])(
    id => id === "react-pdf" ? {pdfjs} : {},
    mod, {}, {baseURI}, async url => url.endsWith("pdf.worker.min.mjs") ? new Response(workerSource) : deployedPdfJsAsset(url));
  await mod.preloadPdfJsAssets();
  const source = await (await fetch(pdfjs.GlobalWorkerOptions.workerSrc)).text();
  // Run PDF.js's actual worker module through its Node loopback transport.
  await import("data:text/javascript;base64," + Buffer.from(source).toString("base64"));
  const requests = [];
  const localFetch = globalThis.fetch;
  t.mock.method(globalThis, "fetch", async (url, opts) => {
    if (!/^(blob|data):/.test(url)) throw Error("offline: " + url);
    const response = await localFetch(url, opts);
    requests.push(Buffer.from(await response.clone().arrayBuffer()));
    return response;
  });
  const task = pdfjs.getDocument({data:symbolPdfBytes(), ...mod.pdfDocumentOptions});
  try {
    const doc = await task.promise;
    const page = await doc.getPage(1);
    await page.getOperatorList();
    assert.deepEqual(requests, [symbol]);
  } finally { await task.destroy(); }
});


function goWorkerFixture(t) {
  const { Worker: NodeWorker } = require("node:worker_threads");
  const source = readFileSync(join(__dirname, "../src/lib/web/wasmWorker.ts"), "utf8");
  const { outputText } = ts.transpileModule(source, {compilerOptions: {
    module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022,
  }});
  const bootstrap = `
    const {parentPort} = require("node:worker_threads");
    globalThis.self = globalThis;
    for (const fn of ["getuid", "getgid", "geteuid", "getegid"]) {
      if (typeof process[fn] !== "function") process[fn] = () => -1;
    }
    self.addEventListener = (_, cb) => parentPort.on("message", data => cb({data}));
    self.postMessage = (msg, transfer) => parentPort.postMessage(msg, transfer);
    (function(require, exports) { ${outputText} })(() => ({}), {});
  `;
  return class GoWorker extends NodeWorker {
    constructor() {
      super(bootstrap, {eval: true});
      t.after(() => this.terminate());
    }
    addEventListener(type, cb) {
      this.on(type, event => cb(type === "message" ? {data:event} : event));
    }
  };
}

test("RetryAfterInvalidRuntimeScriptRefetchesAssets", async t => {
  let runtimeRequests = 0;
  const f = engineFixture(async url => {
    if (url.endsWith("jpegli.wasm.gz")) return new Response(null, {status: 503});
    if (url.endsWith("wasm_exec.js") && ++runtimeRequests === 1) return new Response("");
    return new Response(readFileSync(join(__dirname, "../../docs/app/wasm", url.split("/").at(-1))));
  }, 0, goWorkerFixture(t));
  const first = await f.backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "empty runtime script must fail the first preload");
  const input = new Blob([symbolPdfBytes()]);
  input.name = "text.pdf";
  const result = await f.backend.inspectBrowserFiles([input]);
  assert.equal(result.files[0].pageCount, 1);
  assert.equal(runtimeRequests, 2, "invalid runtime script stayed cached after failed init");
});

test("SlowButProgressingEngineAssetIsNotAborted", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  let requests = 0, aborted = false;
  const wasm = [0,97,115,109,1,0,0,0];
  const f = engineFixture(async (url, opts) => {
    if (url.endsWith("edupdf.wasm.gz")) {
      requests++;
      return new Response(new ReadableStream({start(c) {
        let sent = 0;
        const next = () => {
          if (aborted) return;
          c.enqueue(Uint8Array.of(wasm[sent++]));
          if (sent === wasm.length) c.close();
          else setTimeout(next, 10_000);
        };
        opts?.signal?.addEventListener("abort", () => { aborted = true; c.error(opts.signal.reason); });
        next();
      }}));
    }
    return engineResponse(url);
  });
  const states = [];
  f.backend.subscribeEngineState(s => states.push(s));
  const ready = f.backend.preloadEngine().then(() => "ready", err => err);
  for (let i = 0; i < 8; i++) {
    await new Promise(setImmediate);
    t.mock.timers.tick(10_000);
    await new Promise(setImmediate);
  }
  assert.equal(await ready, "ready");
  assert.equal(aborted, false, "progressing download was aborted");
  assert.equal(requests, 1);
  assert.equal(states.at(-1), "ready");
});

function pdfJsAssetFixture(stallWhen, respond) {
  const pdfjs = { GlobalWorkerOptions: {} };
  const requests = [];
  let aborted = 0;
  const stalled = deferred();
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window","document","fetch"])(
    id => id === "react-pdf" ? {pdfjs} : {}, mod, {}, {baseURI:"https://example.test/app/"},
    async (url, opts) => {
      url = String(url);
      requests.push(url);
      if (respond) return respond(url, opts);
      if (stallWhen(url, requests.filter(u => u === url).length)) {
        return new Response(new ReadableStream({start(c) {
          c.enqueue(Uint8Array.of(1));
          opts?.signal?.addEventListener("abort", () => { aborted++; c.error(opts.signal.reason); });
          stalled.resolve();
        }}));
      }
      return pdfJsStub(url);
    });
  const { backendMod } = loadWebBackendWithStubs({opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod});
  const backend = backendMod.createWebBackend();
  const states = [];
  backend.subscribeEngineState(s => states.push(s));
  return { backend, states, requests, stalled: stalled.promise, aborted: () => aborted, mod, pdfjs,
    count: suffix => requests.filter(u => u.endsWith(suffix)).length };
}

test("StalledPdfJsBodyReleasesOfflinePreloadForRetry", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  const f = pdfJsAssetFixture((url, n) => url.endsWith("qcms_bg.wasm") && n === 1);
  let settled = false;
  const first = f.backend.preloadEngine().then(() => "ready", err => err).finally(() => { settled = true; });
  await f.stalled;
  t.mock.timers.tick(120_000);
  for (let i = 0; i < 5; i++) await new Promise(setImmediate);
  assert.ok(settled, "stalled PDF.js preload never settled");
  assert.ok(f.aborted() >= 1, "stalled PDF.js body was never aborted");
  assert.ok(await first instanceof Error);
  assert.equal(f.states.at(-1), "error");
  await f.backend.preloadEngine();
  assert.equal(f.count("qcms_bg.wasm"), 2);
  assert.equal(f.states.at(-1), "ready");
});

test("StalledPdfJsAssetDoesNotPinEngineStateToLoading", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  const f = pdfJsAssetFixture((url, n) => url.endsWith("pdf.worker.min.mjs") && n === 1);
  void f.backend.preloadEngine().catch(() => {});
  await f.stalled;
  t.mock.timers.tick(600_000);
  for (let i = 0; i < 3; i++) await new Promise(setImmediate);
  assert.notEqual(f.states.at(-1), "loading", "engine state pinned to loading");
  await f.backend.cancelCompression();
  for (let i = 0; i < 5; i++) await new Promise(setImmediate);
  assert.equal(f.count("pdf.worker.min.mjs"), 2, "retry reused the stalled PDF.js promise");
  assert.equal(f.states.at(-1), "ready");
});

test("ClosedSessionWithoutWebLocksLeavesNoStagedInput", async () => {
  const opfs = createMemoryOPFS();
  const original = Uint8Array.of(7, 7, 7, 7);
  const a = loadWebBackendWithStubs({ opfs, locks: undefined });
  const tabA = a.backendMod.createWebBackend();
  const res = await tabA.inspectBrowserFiles([{ name: "a.pdf", size: 4, async arrayBuffer() { return original.slice().buffer; } }]);
  assert.equal(res.files[0].pageCount, 1);
  // Tab A closes without disposing its inputs. Tab B starts on the same origin.
  const b = loadWebBackendWithStubs({ opfs, locks: undefined });
  b.backendMod.createWebBackend();
  await b.opfsMod.sweepStaleOPFSEntries("tabB");
  for (const [key, rec] of opfs.files) {
    assert.notDeepEqual(Array.from(rec.bytes ?? []), Array.from(original), "closed tab input left in OPFS: " + key);
  }
});

test("ReleasedCandidateIsRetriedAfterInitialLockBackoff", async t => {
  for (const errorName of ["NoModificationAllowedError", "InvalidStateError"]) await t.test(errorName, async () => {
    const f = await compressionFixture(100000);
    const a = await f.add(file("a.pdf", 1));
    const compress = f.client.compressInputs;
    f.client.compressInputs = async (...args) => {
      const out = await compress(...args);
      out.result.needsRasterFallback = true;
      return out;
    };
    await f.compress(a);
    const outKey = [...f.opfs.files.keys()].find(k => k.includes("-out-"));
    assert.ok(outKey);
    const remove = f.opfs.root.removeEntry;
    let locked = true, attempts = 0;
    f.opfs.root.removeEntry = async key => {
      if (key === outKey) {
        attempts++;
        if (locked) throw new DOMException("locked", errorName);
      }
      return remove(key);
    };
    await f.backend.discardCandidate("out.pdf");
    await new Promise(r => setTimeout(r, 600)); // initial backoff: 0, 25, 75, 175, 375 ms
    assert.equal(attempts, 5);
    assert.ok(f.opfs.files.has(outKey));
    locked = false;
    f.backend.disposeInputs([a]);
    const b = await f.add(file("b.pdf", 2));
    await f.compress(b);
    await new Promise(setImmediate);
    assert.equal(f.opfs.files.has(outKey), false, "released output key was never retried");
    assert.ok(attempts >= 6);
  });
});

test("SavedPreviewRecyclesWorkerAboveHeapWatermark", async () => {
  const workers = [];
  const pdf = Uint8Array.of(37, 80, 68, 70);
  let mergeHeap = 0;
  class Worker {
    constructor() { this.calls = []; workers.push(this); }
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() { this.terminated = true; }
    postMessage(msg) {
      this.calls.push(msg);
      let data = {heapSys: 0};
      if (msg.type === "inspect") data = {info: {pageCount: 1}, heapSys: 0};
      if (msg.type === "compress") data = {pdfBytes: Uint8Array.of(1, 2).buffer, heapSys: 0,
        result: {originalSize: 4, compressedSize: 2, targetBytes: 100, pageCount: 1, needsRasterFallback: false}};
      if (msg.type === "merge") data = {pdfBytes: pdf.slice().buffer, heapSys: mergeHeap};
      queueMicrotask(() => this.receive({data:{type:"response",id:msg.id,ok:true,data}}));
    }
  }
  const urls = [], downloads = [];
  const f = engineFixture(engineResponse, 0, Worker, {objectUrls: urls,
    onDownload: async blob => downloads.push(...new Uint8Array(await blob.arrayBuffer()))});
  const path = (await f.backend.inspectBrowserFiles([file("a.pdf", 1)])).files[0].path;
  await f.backend.compressAndMerge([path], "out.pdf", 100);
  const worker = workers.at(-1);
  mergeHeap = 300 * 1024 * 1024;
  const preview = await f.backend.createPreviewFromSaved([path], "out.pdf", 100);
  assert.equal(preview.origUrl, "blob:mock");
  assert.equal(preview.compUrl, "blob:mock");
  assert.deepEqual([...new Uint8Array(await urls.at(-2).arrayBuffer())], [...pdf]);
  await f.backend.cleanupPreview();
  await new Promise(setImmediate);
  assert.ok(worker.terminated, "high-heap worker survived saved preview");
  await f.backend.openOrSaveOutput("out.pdf");
  assert.deepEqual(downloads, [1, 2], "saved result must stay downloadable");
});

test("SinglePdfRasterUsesFileWithoutReadingAnotherFullBuffer", async () => {
  const urls = [];
  let reads = 0, merges = 0;
  const client = {
    preload: async () => {},
    inspectFile: async (name, bytes) => ({ info: { name, kind: "pdf", pageCount: 1, size: bytes.byteLength }, storedOpfs: false }),
    mergeInputs: async () => { merges++; return { pdfBytes: Uint8Array.of(1), heapSys: 0 }; },
    deleteOpfsFile: async () => true,
    recycleIfNeeded: () => false,
  };
  const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks,
    clientOverride: client, quotaBytes: 0, objectUrls: urls });
  const backend = backendMod.createWebBackend();
  const input = { name: "a.pdf", size: 16, async arrayBuffer() { reads++; return new Uint8Array(16).buffer; } };
  const id = (await backend.inspectBrowserFiles([input])).files[0].path;
  reads = 0;
  for (let i = 0; i < 2; i++) {
    assert.equal(await backend.prepareMergedForRaster([id]), "blob:mock");
  }
  assert.deepEqual(urls, [input, input]);
  assert.equal(reads, 0, "single PDF raster read the whole input again");
  assert.equal(merges, 0);
});

test("BatchInspectionRecyclesHighHeapWorkerBetweenFiles", async () => {
  const f = engineFixture(engineResponse, 300 * 1024 * 1024);
  await f.backend.inspectBrowserFiles([file("first.pdf", 1), file("second.pdf", 2)]);
  assert.ok(f.workers[0].terminated, "first worker kept after exceeding watermark");
  assert.deepEqual(f.workers.slice(0, 2).map(w => w.calls.filter(m => m.type === "inspect").map(m => m.name)),
    [["first.pdf"], ["second.pdf"]]);
});


const flush = async (n = 5) => { for (let i = 0; i < n; i++) await new Promise(setImmediate); };

test("StalledCMapBodyReleasesPreloadForRetry", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  const f = pdfJsAssetFixture((url, n) => url.endsWith("pdfjs-offline-assets.json") && n === 1);
  let settled = false;
  const first = f.backend.preloadEngine().then(() => "ready", err => err).finally(() => { settled = true; });
  await f.stalled; // Every other PDF.js asset has completed; only the CMap body is pending.
  await flush();
  assert.equal(f.count("pdf.worker.min.mjs"), 1);
  t.mock.timers.tick(120_000);
  await flush();
  assert.ok(settled, "preload waited forever on the stalled CMap body");
  assert.ok(f.aborted() >= 1, "stalled CMap body was never aborted");
  assert.ok(await first instanceof Error);
  assert.equal(f.states.at(-1), "error");
  await f.backend.preloadEngine();
  assert.equal(f.count("pdfjs-offline-assets.json"), 2, "retry reused the stalled preload promise");
  assert.equal(f.count("pdf.worker.min.mjs"), 2);
  assert.equal(f.states.at(-1), "ready");
  assert.match(f.pdfjs.GlobalWorkerOptions.workerSrc, /^blob:/);
});

test("StalledCMapRequestDoesNotPinEngineStateToLoading", async t => {
  await t.test("stalled request", async t => {
    t.mock.timers.enable({apis:["setTimeout"]});
    let cmapRequests = 0;
    const f = pdfJsAssetFixture(() => false, (url, opts) => {
      if (url.endsWith("pdfjs-offline-assets.json") && ++cmapRequests === 1) {
        return new Promise((_, reject) => opts?.signal?.addEventListener("abort", () => reject(opts.signal.reason)));
      }
      return pdfJsStub(url);
    });
    let settled = false;
    const first = f.backend.preloadEngine().then(() => "ready", err => err).finally(() => { settled = true; });
    await flush();
    t.mock.timers.tick(600_000);
    await flush();
    assert.ok(settled, "preload never settled");
    assert.notEqual(f.states.at(-1), "loading", "engine state pinned to loading");
    assert.ok(await first instanceof Error);
    await f.backend.preloadEngine();
    assert.equal(cmapRequests, 2);
    assert.equal(f.count("pdf.worker.min.mjs"), 2);
    assert.equal(f.states.at(-1), "ready");
  });
  await t.test("slow but progressing 90 s CMap download is not cut off", async t => {
    t.mock.timers.enable({apis:["setTimeout"]});
    let aborted = false;
    const json = offlineAssetsJson();
    const parts = json.match(new RegExp(`.{1,${Math.ceil(json.length / 10)}}`, "g")); // Ten chunks, one every 10 s: 90 s in total.
    const f = pdfJsAssetFixture(() => false, (url, opts) => {
      if (!url.endsWith("pdfjs-offline-assets.json")) return pdfJsStub(url);
      return new Response(new ReadableStream({start(c) {
        let sent = 0;
        const next = () => {
          if (aborted) return;
          c.enqueue(new TextEncoder().encode(parts[sent]));
          if (++sent === parts.length) c.close(); else setTimeout(next, 10_000);
        };
        opts?.signal?.addEventListener("abort", () => { aborted = true; c.error(opts.signal.reason); });
        next();
      }}));
    });
    const ready = f.backend.preloadEngine().then(() => "ready", err => err);
    for (let i = 0; i < 12; i++) {
      await flush(2);
      t.mock.timers.tick(10_000);
      await flush(2);
    }
    assert.equal(await ready, "ready");
    assert.equal(aborted, false, "progressing CMap download was aborted");
    assert.equal(f.count("pdfjs-offline-assets.json"), 1);
    assert.equal(f.states.at(-1), "ready");
  });
});

test("InvalidPdfJsWorkerIsRefetchedBeforeOfflineReady", async t => {
  const pdfjs = await import("pdfjs-dist/legacy/build/pdf.mjs");
  const baseURI = "https://example.test/app/";
  const workerSource = readFileSync(require.resolve("pdfjs-dist/build/pdf.worker.min.mjs"));
  const prevSrc = pdfjs.GlobalWorkerOptions.workerSrc;
  const oldWorker = globalThis.pdfjsWorker;
  const oldXHR = globalThis.XMLHttpRequest;
  t.after(() => {
    pdfjs.GlobalWorkerOptions.workerSrc = prevSrc;
    if (oldWorker) globalThis.pdfjsWorker = oldWorker;
    else delete globalThis.pdfjsWorker;
    if (!oldXHR) delete globalThis.XMLHttpRequest;
  });
  globalThis.XMLHttpRequest ??= class {};
  let workerRequests = 0;
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch"])(
    id => id === "react-pdf" ? {pdfjs} : {},
    mod, {}, {baseURI}, async url => {
      if (!String(url).endsWith("pdf.worker.min.mjs")) return deployedPdfJsAsset(url);
      if (++workerRequests === 1) {
        // A captive portal or SPA fallback answers the worker URL with HTML.
        return new Response("<!doctype html><title>Unavailable</title>", {headers: {"content-type": "text/html; charset=utf-8"}});
      }
      return new Response(workerSource, {headers: {"content-type": "text/javascript"}});
    });
  const deployedSrc = pdfjs.GlobalWorkerOptions.workerSrc;
  const { backendMod } = loadWebBackendWithStubs({opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod});
  const backend = backendMod.createWebBackend();
  const states = [];
  backend.subscribeEngineState(s => states.push(s));
  const first = await backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "HTML worker response was announced as offline ready");
  assert.equal(states.at(-1), "error");
  assert.equal(pdfjs.GlobalWorkerOptions.workerSrc, deployedSrc, "failed attempt replaced the deployed worker URL");
  await backend.preloadEngine();
  assert.equal(states.at(-1), "ready");
  assert.equal(workerRequests, 2, "same-tab retry did not request the worker again");
  const source = await (await fetch(pdfjs.GlobalWorkerOptions.workerSrc)).text();
  await import("data:text/javascript;base64," + Buffer.from(source).toString("base64"));
  const task = pdfjs.getDocument({data: symbolPdfBytes(), ...mod.pdfDocumentOptions});
  try {
    const doc = await task.promise;
    assert.equal(doc.numPages, 1);
    await (await doc.getPage(1)).getOperatorList();
  } finally { await task.destroy(); }
});

test("RejectedSessionLockKeepsActiveInputUsableAcrossTabSweep", async () => {
  const opfs = createMemoryOPFS();
  const lockEnv = createLockEnv();
  let rejectSessionLock = true;
  const locks = {
    query: lockEnv.locks.query,
    request(name, options, cb) {
      // Only tab A's own session lock request (name, callback) is refused.
      if (rejectSessionLock && typeof options === "function") {
        rejectSessionLock = false;
        return Promise.reject(new DOMException("lock request refused", "AbortError"));
      }
      return lockEnv.locks.request(name, options, cb);
    },
  };
  const a = loadWebBackendWithStubs({ opfs, locks });
  const compressed = [];
  a.client.compressInputs = async ([ref], targetBytes) => {
    let bytes;
    if (ref.opfsKey) {
      const rec = opfs.files.get(ref.opfsKey);
      if (!rec) throw new Error("입력 데이터를 읽을 수 없습니다 (" + ref.opfsKey + ")");
      bytes = rec.bytes;
    } else {
      bytes = new Uint8Array(ref.data);
    }
    compressed.push(...bytes);
    return { pdfBytes: bytes, heapSys: 0,
      result: { originalSize: bytes.byteLength, compressedSize: bytes.byteLength, targetBytes, pageCount: 1, needsRasterFallback: false } };
  };
  const tabA = a.backendMod.createWebBackend();
  await flush();
  const original = Uint8Array.of(5, 6, 7, 8);
  const id = (await tabA.inspectBrowserFiles([{ name: "a.pdf", size: 4, async arrayBuffer() { return original.slice().buffer; } }])).files[0].path;
  // Tab B opens while A stays open, and sweeps sessions it can lock.
  const b = loadWebBackendWithStubs({ opfs, locks });
  b.backendMod.createWebBackend();
  await b.opfsMod.sweepStaleOPFSEntries("tabB");
  await flush();
  const res = await tabA.compressAndMerge([id], "out.pdf", 100);
  assert.equal(res.pageCount, 1);
  assert.deepEqual(compressed, [...original]);
});

test("TransientRootFailureRetriesReleasedInput", async () => {
  const opfs = createMemoryOPFS();
  const root = opfs.root;
  let failRoot = false, rootFailures = 0;
  Object.defineProperty(opfs, "root", { get() {
    if (failRoot) {
      failRoot = false;
      rootFailures++;
      throw new DOMException("storage busy", "UnknownError");
    }
    return root;
  } });
  const { backendMod } = loadWebBackendWithStubs({ opfs, locks: createLockEnv().locks });
  const backend = backendMod.createWebBackend();
  const original = Uint8Array.of(4, 3, 2, 1);
  const a = (await backend.inspectBrowserFiles([{ name: "a.pdf", size: 4, async arrayBuffer() { return original.slice().buffer; } }])).files[0].path;
  await flush(); // The startup sweep has finished.
  const aKey = [...opfs.files.keys()].find(k => k.includes("-in-"));
  assert.ok(aKey, "input was not staged in OPFS");
  assert.deepEqual([...opfs.files.get(aKey).bytes], [...original]);
  failRoot = true;
  backend.disposeInputs([a]);
  await flush();
  assert.equal(rootFailures, 1, "deletion never opened the OPFS root");
  assert.ok(opfs.files.has(aKey));
  const b = await backend.inspectBrowserFiles([{ name: "b.pdf", size: 4, async arrayBuffer() { return Uint8Array.of(9, 9, 9, 9).buffer; } }]);
  assert.equal(b.files[0].pageCount, 1);
  await flush();
  assert.equal(opfs.files.has(aKey), false, "released input stayed in OPFS after the root recovered");
  assert.equal([...opfs.files.keys()].filter(k => k.includes("-in-")).length, 1);
});

test("ProgressingJpegliBodyKeepsEncoderAvailable", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  const gz = readFileSync(join(__dirname, "../../docs/app/wasm/jpegli.wasm.gz"));
  const part = Math.ceil(gz.length / 7);
  let aborted = 0, requests = 0;
  const f = engineFixture(async (url, opts) => {
    if (!url.endsWith("jpegli.wasm.gz")) return engineResponse(url);
    requests++;
    return new Response(new ReadableStream({start(c) {
      let sent = 0;
      const next = () => {
        if (opts?.signal?.aborted) return;
        c.enqueue(new Uint8Array(gz.subarray(sent * part, (sent + 1) * part)));
        if (++sent === 7) c.close(); else setTimeout(next, 10_000);
      };
      opts?.signal?.addEventListener("abort", () => { aborted++; c.error(opts.signal.reason); });
      setTimeout(next, 10_000); // Seven chunks, one every 10 s: 70 s in total.
    }}));
  });
  const ready = f.backend.preloadEngine().then(() => "ready", err => err);
  for (let i = 0; i < 8; i++) {
    await flush(2);
    t.mock.timers.tick(10_000);
    await flush(2);
  }
  assert.equal(await ready, "ready");
  assert.equal(aborted, 0, "progressing jpegli download was aborted");
  assert.equal(requests, 1);
  assert.equal(f.client.hasJpegliModule, true);
  assert.ok(f.workers[0].calls[0].jpegliModule instanceof WebAssembly.Module);
});

test("WebDropCountsDistinctExcludedFilesWithSameName", async () => {
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  let brokenBad = true;
  const inspectFile = client.inspectFile;
  client.inspectFile = async (name, bytes, key) => {
    if (name === "bad.pdf" && brokenBad) throw new Error("손상된 PDF 파일입니다 (bad.pdf)");
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  // Two different files from different folders share the name 메모.txt.
  const memo = size => ({ name: "메모.txt", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
  const result = await backend.inspectBrowserFiles([file("a.pdf", 1), memo(3), memo(5), file("bad.pdf", 2)]);
  assert.equal(result.files.length, 1);
  assert.equal(result.excluded.length, 3);
  const app = mount({}, {}, { disposeInputs() {} });
  const drop = app.drop("a.pdf");
  app.finish("a.pdf", result);
  await drop;
  assert.deepEqual(app.names(), ["a.pdf"]);
  const lines = app.alert().split("\n");
  assert.equal(lines[0], "파일 3개를 제외했습니다.");
  assert.equal(lines.filter(line => line.includes("메모.txt")).length, 2);
  // Retrying the corrected file clears only its own exclusion.
  brokenBad = false;
  const retried = await backend.inspectBrowserFiles([file("bad.pdf", 2)]);
  const retry = app.drop("bad.pdf");
  app.finish("bad.pdf", retried);
  await retry;
  assert.deepEqual(app.names(), ["a.pdf", "bad.pdf"]);
  const after = app.alert().split("\n");
  assert.equal(after[0], "파일 2개를 제외했습니다.");
  assert.equal(after.filter(line => line.includes("메모.txt")).length, 2);
  assert.ok(!app.alert().includes("bad.pdf"));
});

test("SinglePdfRasterReadsStagedOpfsCopy", async () => {
  const urls = [];
  const opfs = createMemoryOPFS();
  const { backendMod } = loadWebBackendWithStubs({ opfs, locks: createLockEnv().locks, objectUrls: urls });
  const backend = backendMod.createWebBackend();
  let reads = 0;
  const input = { name: "a.pdf", size: 4, async arrayBuffer() { reads++; return Uint8Array.of(37, 80, 68, 70).buffer; } };
  const id = (await backend.inspectBrowserFiles([input])).files[0].path;
  const key = [...opfs.files.keys()].find(k => k.includes("-in-"));
  assert.ok(key, "input was not staged in OPFS");
  reads = 0;
  assert.equal(await backend.prepareMergedForRaster([id]), "blob:mock");
  assert.equal(urls.length, 1);
  assert.notEqual(urls[0], input, "raster URL was created from the on-disk File instead of the OPFS copy");
  assert.deepEqual([...new Uint8Array(await urls[0].arrayBuffer())], [37, 80, 68, 70]);
  assert.equal(reads, 0, "single PDF raster read the whole input again");
  // A missing OPFS copy falls back to the registered File.
  opfs.files.delete(key);
  assert.equal(await backend.prepareMergedForRaster([id]), "blob:mock");
  assert.equal(urls.at(-1), input);
});


test("SameTabCMapRetryStartsFreshNetworkRequest", async t => {
  t.mock.timers.enable({apis:["setTimeout"]});
  let cmapRequests = 0, firstAborted = false;
  const f = pdfJsAssetFixture(() => false, (url, opts) => {
    if (url.endsWith("pdfjs-wasm/pdfjs-offline-assets.json") && ++cmapRequests === 1) {
      // The first CMap GET never answers; only aborting its own signal ends it.
      return new Promise((_, reject) => opts?.signal?.addEventListener("abort", () => {
        firstAborted = true;
        reject(opts.signal.reason);
      }));
    }
    return pdfJsStub(url);
  });
  let settled = false;
  const first = f.backend.preloadEngine().then(() => "ready", err => err).finally(() => { settled = true; });
  await flush();
  t.mock.timers.tick(120_000);
  await flush();
  assert.ok(settled, "preload waited forever on the stalled CMap request");
  assert.ok(await first instanceof Error, "stalled CMap request was announced as offline ready");
  assert.equal(f.states.at(-1), "error");
  assert.ok(firstAborted, "stalled CMap request was never aborted");
  // Same tab, no reload: the retry must issue its own GET, not wait on the first.
  await f.backend.preloadEngine();
  assert.equal(cmapRequests, 2);
  assert.equal(f.states.at(-1), "ready");
  assert.match(f.pdfjs.GlobalWorkerOptions.workerSrc, /^blob:/);
});

test("InvalidQcmsAssetCannotCommitOfflineCache", async t => {
  const html = () => new Response("<!doctype html><title>Unavailable</title>", {headers: {"content-type": "text/html; charset=utf-8"}});
  const cases = [
    ["empty qcms_bg.wasm", "qcms_bg.wasm", () => new Response("")],
    ["HTML qcms_bg.wasm", "qcms_bg.wasm", html],
    ["truncated qcms_bg.wasm", "qcms_bg.wasm", () => new Response("\0asm")],
    ["non-WASM openjpeg.wasm", "openjpeg.wasm", () => new Response("not wasm at all")],
    ["HTML openjpeg fallback", "openjpeg_nowasm_fallback.js", html],
    ["empty openjpeg fallback", "openjpeg_nowasm_fallback.js", () => new Response("")],
    ["HTML offline asset map", "pdfjs-offline-assets.json", html],
    ["empty offline asset map", "pdfjs-offline-assets.json", () => new Response("")],
    ["malformed offline asset map", "pdfjs-offline-assets.json", () => new Response('{"cMapUrls":')],
    ["offline asset map without fonts", "pdfjs-offline-assets.json", () => new Response('{"cMapUrls":{}}')],
    ["offline asset map with a non-string entry", "pdfjs-offline-assets.json", () => new Response('{"cMapUrls":{"a.bcmap":1},"standardFontUrls":{}}')],
  ];
  for (const [name, suffix, bad] of cases) await t.test(name, async () => {
    let requests = 0;
    const f = pdfJsAssetFixture(() => false, url => {
      if (url.endsWith("pdfjs-wasm/" + suffix) && ++requests === 1) return bad();
      return pdfJsStub(url);
    });
    const deployed = f.pdfjs.GlobalWorkerOptions.workerSrc;
    const first = await f.backend.preloadEngine().then(() => "ready", err => err);
    assert.ok(first instanceof Error, name + " was announced as offline ready");
    assert.equal(f.states.at(-1), "error");
    assert.equal(f.pdfjs.GlobalWorkerOptions.workerSrc, deployed, "failed attempt replaced the deployed worker URL");
    await f.backend.preloadEngine();
    assert.equal(requests, 2, "same-tab retry did not request " + suffix + " again");
    assert.equal(f.states.at(-1), "ready");
    assert.match(f.pdfjs.GlobalWorkerOptions.workerSrc, /^blob:/);
  });
});

// A worker-like inspect stub: it reports staging success only when the OPFS write succeeded.
function stagingClient(opfsMod, issued, deleted) {
  return {
    preload: async () => {},
    inspectFile: async (name, bytes, opfsKey) => {
      if (opfsKey) issued.push(opfsKey);
      const storedOpfs = opfsKey ? await opfsMod.writeOPFSBytesInWorker(opfsKey, bytes) : false;
      return { info: { name, kind: "pdf", pageCount: 1, size: bytes.byteLength }, storedOpfs };
    },
    deleteOpfsFile: key => { deleted.push(key); return opfsMod.removeOPFSFile(key); },
    recycleIfNeeded: () => {},
    cancelActive: () => {},
  };
}

function loadWithStagingClient(storage) {
  const issued = [], deleted = [];
  const client = {};
  const loaded = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, storage, clientOverride: client });
  Object.assign(client, stagingClient(loaded.opfsMod, issued, deleted));
  client.compressInputs = async ([ref], targetBytes, key) => {
    const bytes = new Uint8Array(ref.data);
    return { opfsKey: key, pdfBytes: bytes, heapSys: 0,
      result: { originalSize: bytes.byteLength, compressedSize: bytes.byteLength, targetBytes, pageCount: 1, needsRasterFallback: false } };
  };
  return { ...loaded, issued, deleted, backend: loaded.backendMod.createWebBackend() };
}

test("MissingOpfsApiDoesNotAccumulatePhantomDeletes", async () => {
  // Web Locks work and quota is ample, but this browser has no storage.getDirectory.
  const f = loadWithStagingClient({ estimate: async () => ({ quota: 1e9, usage: 0 }) });
  await flush();
  for (const name of ["A.pdf", "B.pdf", "C.pdf"]) {
    const res = await f.backend.inspectBrowserFiles([file(name, 1)]);
    assert.equal(res.files.length, 1);
    assert.equal(res.files[0].name, name);
    await flush();
  }
  assert.deepEqual(f.issued, [], "OPFS staging keys were issued without an OPFS root");
  assert.deepEqual(f.deleted, [], "never-created OPFS keys were queued for deletion");
});

test("UnavailableOpfsRootDoesNotAccumulateRetryKeys", async () => {
  let getDirCalls = 0;
  const f = loadWithStagingClient({
    estimate: async () => ({ quota: 1e9, usage: 0 }),
    getDirectory: () => { getDirCalls++; return Promise.reject(new DOMException("x", "SecurityError")); },
  });
  await flush();
  const ids = [];
  for (const name of ["pdf1.pdf", "pdf2.pdf", "pdf3.pdf"]) {
    ids.push((await f.backend.inspectBrowserFiles([file(name, 1)])).files[0].path);
    await flush();
  }
  getDirCalls = 0;
  f.backend.disposeOutputs([]);
  await flush();
  assert.equal(getDirCalls, 0, "unwritten staging keys are retried on every idle point");
  assert.deepEqual(f.issued, []);
  const res = await f.backend.compressAndMerge([ids[0]], "out.pdf", 100);
  assert.equal(res.pageCount, 1);
});

test("CorrectingOneOfTwoSameNamedPdfsKeepsOneExclusion", async () => {
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  const broken = new Set([2, 3]);
  const inspectFile = client.inspectFile;
  client.inspectFile = async (name, bytes, key) => {
    if (name === "별첨.pdf" && broken.has(bytes.byteLength)) throw new Error("손상된 PDF 파일입니다 (별첨.pdf)");
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  // Two different files from different folders share the name 별첨.pdf.
  const attachment = size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
  const result = await backend.inspectBrowserFiles([file("ok.pdf", 1), attachment(2), attachment(3)]);
  assert.equal(result.excluded.length, 2);
  const app = mount({}, {}, { disposeInputs() {} });
  const drop = app.drop("ok.pdf");
  app.finish("ok.pdf", result);
  await drop;
  assert.equal(app.alert().split("\n")[0], "파일 2개를 제외했습니다.");
  // Only one of the two is corrected and uploaded again under the same name.
  broken.delete(2);
  const retried = await backend.inspectBrowserFiles([attachment(2)]);
  assert.equal(retried.files.length, 1);
  const retry = app.drop("별첨.pdf");
  app.finish("별첨.pdf", retried);
  await retry;
  assert.deepEqual(app.names(), ["ok.pdf", "별첨.pdf"]);
  const after = app.alert().split("\n");
  assert.equal(after[0], "파일 1개를 제외했습니다.");
  assert.equal(after.filter(line => line.includes("별첨.pdf")).length, 1);
});


// --- v140r7 regressions ---------------------------------------------------

// The required PDF.js offline entries: the 14 standard fonts and the Korean CMap.
const REQUIRED_STANDARD_FONTS = [
  "FoxitSymbol.pfb", "FoxitDingbats.pfb", "FoxitFixed.pfb", "FoxitFixedBold.pfb", "FoxitFixedBoldItalic.pfb",
  "FoxitFixedItalic.pfb", "FoxitSerif.pfb", "FoxitSerifBold.pfb", "FoxitSerifBoldItalic.pfb", "FoxitSerifItalic.pfb",
  "LiberationSans-Regular.ttf", "LiberationSans-Bold.ttf", "LiberationSans-BoldItalic.ttf", "LiberationSans-Italic.ttf",
];

test("MissingSymbolEntryCannotCommitOfflineAssets", async t => {
  const { pathToFileURL } = require("node:url");
  // A fresh pdf.mjs instance: PDF.js caches its fake-worker loader per module.
  const pdfjs = await import(pathToFileURL(require.resolve("pdfjs-dist/legacy/build/pdf.mjs")).href + "?missing-symbol");
  const baseURI = "https://example.test/app/";
  const symbol = readFileSync(require.resolve("pdfjs-dist/standard_fonts/FoxitSymbol.pfb"));
  const workerSource = readFileSync(require.resolve("pdfjs-dist/build/pdf.worker.min.mjs"));
  const fullJson = readFileSync(join(deployedPdfJsDir, "pdfjs-offline-assets.json"), "utf8");
  const partial = JSON.parse(fullJson);
  assert.ok(partial.standardFontUrls["FoxitSymbol.pfb"]);
  delete partial.standardFontUrls["FoxitSymbol.pfb"];
  let jsonRequests = 0;
  const oldWorker = globalThis.pdfjsWorker;
  const oldXHR = globalThis.XMLHttpRequest;
  t.after(() => {
    if (oldWorker) globalThis.pdfjsWorker = oldWorker;
    else delete globalThis.pdfjsWorker;
    if (!oldXHR) delete globalThis.XMLHttpRequest;
  });
  globalThis.XMLHttpRequest ??= class {};
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch"])(
    id => id === "react-pdf" ? {pdfjs} : {}, mod, {}, {baseURI}, async url => {
      url = String(url);
      if (url.endsWith("pdf.worker.min.mjs")) return new Response(workerSource);
      if (url.endsWith("pdfjs-offline-assets.json")) {
        return new Response(++jsonRequests === 1 ? JSON.stringify(partial) : fullJson, {headers: {"content-type": "application/json"}});
      }
      return deployedPdfJsAsset(url);
    });
  const { backendMod } = loadWebBackendWithStubs({opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod});
  const backend = backendMod.createWebBackend();
  const states = [];
  backend.subscribeEngineState(s => states.push(s));
  const deployed = pdfjs.GlobalWorkerOptions.workerSrc;
  const first = await backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "an asset map without FoxitSymbol.pfb was announced as offline ready");
  assert.equal(states.at(-1), "error");
  assert.equal(pdfjs.GlobalWorkerOptions.workerSrc, deployed);
  await backend.preloadEngine();
  assert.equal(states.at(-1), "ready");
  assert.equal(jsonRequests, 2);
  // Render offline: every HTTP request fails, so the font must come from a data: URL.
  const source = await (await fetch(pdfjs.GlobalWorkerOptions.workerSrc)).text();
  await import("data:text/javascript;base64," + Buffer.from(source + "\n// missing-symbol").toString("base64"));
  const http = [], fonts = [];
  const localFetch = globalThis.fetch;
  t.mock.method(globalThis, "fetch", async (url, opts) => {
    if (!/^(blob|data):/.test(String(url))) { http.push(String(url)); throw Error("offline: " + url); }
    const response = await localFetch(url, opts);
    fonts.push(Buffer.from(await response.clone().arrayBuffer()));
    return response;
  });
  const task = pdfjs.getDocument({data: symbolPdfBytes(), ...mod.pdfDocumentOptions});
  try {
    const doc = await task.promise;
    await (await doc.getPage(1)).getOperatorList();
  } finally { await task.destroy(); }
  assert.deepEqual(http, []);
  assert.deepEqual(fonts, [symbol]);
});

test("BuildManifestEntriesAreRequiredInOfflineAssets", async t => {
  const manifest = { cMaps: ["Adobe-Korea1-UCS2.bcmap", "78-EUC-H.bcmap"], standardFonts: REQUIRED_STANDARD_FONTS };
  const cases = [
    ["manifest CMap missing", base => { delete base.cMapUrls["78-EUC-H.bcmap"]; }, false],
    ["Korean CMap missing", base => { delete base.cMapUrls["Adobe-Korea1-UCS2.bcmap"]; }, false],
    ["non-data: font entry", base => { base.standardFontUrls["FoxitFixed.pfb"] = "https://cdn.example/FoxitFixed.pfb"; }, false],
    ["complete map", () => {}, true],
  ];
  for (const [name, mutate, ok] of cases) await t.test(name, async () => {
    const assets = JSON.parse(offlineAssetsJson());
    assets.cMapUrls["78-EUC-H.bcmap"] = OFFLINE_DATA_URL;
    mutate(assets);
    const mod = {};
    transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch", "__PDFJS_OFFLINE_ASSET_MANIFEST__"])(
      id => id === "react-pdf" ? {pdfjs: {GlobalWorkerOptions: {}}} : {}, mod, {}, {baseURI: "https://example.test/app/"},
      async url => String(url).endsWith(".json") ? new Response(JSON.stringify(assets)) : pdfJsStub(String(url)), manifest);
    const result = await mod.preloadPdfJsAssets().then(() => "ready", err => err);
    if (ok) assert.equal(result, "ready");
    else assert.ok(result instanceof Error, name + " was accepted");
  });
});

test("TruncatedQcmsSectionIsRefetchedBeforeReady", async () => {
  // Version 1 header, then a section id with no section length.
  const truncated = Uint8Array.of(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01);
  assert.equal(WebAssembly.validate(truncated), false);
  let requests = 0;
  const f = pdfJsAssetFixture(() => false, url => {
    if (!url.endsWith("pdfjs-wasm/qcms_bg.wasm")) return pdfJsStub(url);
    return ++requests === 1 ? new Response(truncated) : deployedPdfJsAsset(url);
  });
  const deployed = f.pdfjs.GlobalWorkerOptions.workerSrc;
  const first = await f.backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "a section-truncated QCMS binary was announced as offline ready");
  assert.equal(f.states.at(-1), "error");
  assert.equal(f.pdfjs.GlobalWorkerOptions.workerSrc, deployed);
  await f.backend.preloadEngine();
  assert.equal(requests, 2);
  assert.equal(f.states.at(-1), "ready");
  assert.match(f.pdfjs.GlobalWorkerOptions.workerSrc, /^blob:/);
});

test("JpegliDispatchFailureReleasesSingleWorkerSlot", async () => {
  let sends = 0;
  class Worker {
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() {}
    postMessage(msg) {
      if (++sends === 1) throw new DOMException("could not clone", "DataCloneError");
      queueMicrotask(() => this.receive({data: {type: "result", id: msg.id, ok: true, jpeg: Uint8Array.of(255, 216, 255, 217).buffer}}));
    }
  }
  const module = {};
  const pool = {};
  transpileTS("../src/lib/web/jpegliPool.ts", ["Worker", "navigator"])(
    id => id.includes("?worker") ? {default: Worker}
      : {CHROMA_420: 0, isJpegliSimdKnownUnsupported: () => false, loadJpegliModule: async () => module},
    pool, Worker, {hardwareConcurrency: 1, userAgent: "test"});
  const p = new pool.JpegliWorkerPool("https://example.test/app/");
  const rgba = () => new Uint8Array(32 * 32 * 4).fill(255);
  await assert.rejects(p.encodeRGBA(rgba(), 32, 32, 85), /could not clone/);
  let timer;
  const second = await Promise.race([
    p.encodeRGBA(rgba(), 32, 32, 85),
    new Promise(resolve => { timer = setTimeout(() => resolve("timeout"), 1000); }),
  ]);
  clearTimeout(timer);
  assert.notEqual(second, "timeout", "the second encode waited forever for the leaked slot");
  assert.deepEqual([...second.slice(0, 2)], [255, 216]);
  assert.equal(sends, 2);
});

test("RetryingOneStillBrokenSameNamedFileKeepsOtherExclusion", async () => {
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  const inspectFile = client.inspectFile;
  client.inspectFile = async (name, bytes, key) => {
    if (name === "별첨.pdf") throw new Error("손상된 PDF 파일입니다 (별첨.pdf)");
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  const attachment = size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
  const result = await backend.inspectBrowserFiles([file("ok.pdf", 1), attachment(2), attachment(3)]);
  assert.equal(result.excluded.length, 2);
  const app = mount({}, {}, { disposeInputs() {} });
  const drop = app.drop("ok.pdf");
  app.finish("ok.pdf", result);
  await drop;
  assert.equal(app.alert().split("\n")[0], "파일 2개를 제외했습니다.");
  // Without saving or clearing, retry only A, which is still broken, with a new good file.
  const retried = await backend.inspectBrowserFiles([file("ok2.pdf", 4), attachment(2)]);
  assert.equal(retried.excluded.length, 1);
  const retry = app.drop("ok2.pdf");
  app.finish("ok2.pdf", retried);
  await retry;
  assert.deepEqual(app.names(), ["ok.pdf", "ok2.pdf"]);
  const after = app.alert().split("\n");
  assert.equal(after[0], "파일 2개를 제외했습니다.");
  assert.equal(after.filter(line => line.includes("별첨.pdf")).length, 2);
});

test("OfflinePreparationCanRecoverFromTheFileSelectionScreen", async t => {
  const RETRY = "오프라인 준비 다시 시도";
  const failFirstJson = () => {
    let json = 0;
    return pdfJsAssetFixture(() => false, url =>
      url.endsWith("pdfjs-offline-assets.json") && ++json === 1 ? new Response(null, {status: 503}) : pdfJsStub(url));
  };
  const webApp = f => mount({}, {}, {
    isDesktop: false,
    preloadEngine: f.backend.preloadEngine,
    subscribeEngineState: f.backend.subscribeEngineState,
    disposeInputs: f.backend.disposeInputs,
    inspectBrowserFiles: f.backend.inspectBrowserFiles,
  });
  await t.test("retry button", async () => {
    const f = failFirstJson();
    const app = webApp(f);
    await flush(10);
    assert.equal(f.states.at(-1), "error");
    assert.equal(f.count("pdfjs-offline-assets.json"), 1);
    assert.match(app.text(), /오프라인 준비에 실패했습니다/);
    await app.click(RETRY);
    await flush(10);
    assert.equal(f.count("pdfjs-offline-assets.json"), 2);
    assert.equal(f.states.at(-1), "ready");
    assert.doesNotMatch(app.text(), /오프라인 준비에 실패했습니다/);
    assert.match(app.text(), /오프라인 변환 준비 완료/);
  });
  await t.test("ordinary file selection", async t => {
    stubFilePicker(t, input => input.choose([file("small.pdf", 1)]));
    const f = failFirstJson();
    const app = webApp(f);
    await flush(10);
    assert.equal(f.states.at(-1), "error");
    const dropzone = emptyDropzone(app);
    assert.ok(dropzone, "empty file selection screen");
    void dropzone.props.onClick();
    await flush(10);
    assert.deepEqual(app.names(), ["small.pdf"]);
    assert.equal(f.count("pdfjs-offline-assets.json"), 2, "inspecting a file did not retry offline preparation");
    assert.equal(f.states.at(-1), "ready");
    await app.click("전체 비우기");
    assert.doesNotMatch(app.text(), /오프라인 준비에 실패했습니다/);
    assert.match(app.text(), /오프라인 변환 준비 완료/);
  });
});


// --- v140r8 regressions ---------------------------------------------------

// A WasmWorkerClient whose worker runs the real wasmWorker.ts message handler
// in-process with a stubbed Go API. failReply(msg) can make the worker's
// postMessage throw (a DataCloneError) for chosen outgoing messages.
function bridgedEngineWorker(failReply = () => false) {
  const posted = [];
  const handled = [];
  class BridgedWorker {
    constructor() {
      this.listeners = {};
      const workerListeners = {};
      this.workerListeners = workerListeners;
      const api = {
        inspectFile: async name => ({ name, kind: "pdf", pageCount: 1 }),
        getHeapStats: () => ({ alloc: 0, sys: 0 }),
      };
      const workerGlobal = {
        location: { href: "https://example.test/app/assets/wasmWorker.js" },
        addEventListener: (type, fn) => { workerListeners[type] = fn; },
        postMessage: msg => {
          if (failReply(msg)) throw new DOMException("could not clone", "DataCloneError");
          posted.push(msg);
          queueMicrotask(() => this.listeners.message?.({ data: msg }));
        },
        Go: class {
          constructor() { this.importObject = {}; }
          run() {
            workerGlobal.__edupdfWasm = api;
            workerGlobal.__edupdfWasmReady();
            return new Promise(() => {});
          }
        },
      };
      transpileTS("../src/lib/web/wasmWorker.ts", ["self", "fetch", "WebAssembly"])(
        id => {
          if (id === "./engineAssets") return { fetchWasmBytes: async () => new ArrayBuffer(8), fetchExecText: async () => "" };
          if (id === "./jpegliWasm") return { CHROMA_420: 2, CHROMA_444: 0, JpegliRunner: class {} };
          if (id === "./opfsStorage") return { readOPFSBytesInWorker: async () => null, removeOPFSFile: async () => {}, writeOPFSBytesInWorker: async () => false };
          return {};
        },
        {},
        workerGlobal,
        async () => { throw new Error("offline"); },
        { instantiate: async () => ({ instance: {} }) },
      );
    }
    addEventListener(type, cb) { this.listeners[type] = cb; }
    postMessage(msg) { handled.push(this.workerListeners.message({ data: msg })); }
    terminate() {}
  }
  return { BridgedWorker, posted, handled };
}

test("InspectReplyPostFailureRejectsPendingCall", async () => {
  let failed = false;
  const bridge = bridgedEngineWorker(msg => {
    if (failed || msg.type !== "response" || !msg.ok || !msg.data?.info) return false;
    failed = true;
    return true;
  });
  const { client } = engineFixture(async url => engineResponse(String(url)), 0, bridge.BridgedWorker);
  let timer;
  const timeout = new Promise(resolve => { timer = setTimeout(() => resolve("timeout"), 1000); });
  const first = await Promise.race([
    client.inspectFile("a.pdf", Uint8Array.of(1)).then(() => "resolved", err => err),
    timeout,
  ]);
  clearTimeout(timer);
  assert.ok(failed, "the inspect success reply was never posted");
  // Every worker message handler has returned by now.
  await Promise.all(bridge.handled);
  const inspectId = bridge.posted.find(m => m.type === "response" && m.ok === false)?.id;
  assert.notEqual(first, "timeout", "the inspection waited forever after its success reply failed to post");
  assert.ok(first instanceof Error, "the inspection must reject");
  assert.match(first.message, /could not clone/);
  const replies = bridge.posted.filter(m => m.type === "response" && m.id === inspectId);
  assert.equal(replies.length, 1, "exactly one reply for the failed request");
  assert.equal(replies[0].ok, false);
  // The worker keeps serving: the next inspection succeeds.
  const second = await client.inspectFile("b.pdf", Uint8Array.of(2));
  assert.equal(second.info.name, "b.pdf");
});

test("JpegliConstructorFailureDoesNotReplayRejectedPage", async () => {
  let constructed = 0;
  const received = [];
  class Worker {
    constructor() {
      if (++constructed === 1) throw new Error("worker construction blocked");
    }
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() {}
    postMessage(msg) {
      received.push(new Uint8Array(msg.rgba)[0]);
      queueMicrotask(() => this.receive({data: {type: "result", id: msg.id, ok: true, jpeg: Uint8Array.of(255, 216, 255, 217).buffer}}));
    }
  }
  const module = {};
  const pool = {};
  transpileTS("../src/lib/web/jpegliPool.ts", ["Worker", "navigator"])(
    id => id.includes("?worker") ? {default: Worker}
      : {CHROMA_420: 0, isJpegliSimdKnownUnsupported: () => false, loadJpegliModule: async () => module},
    pool, Worker, {hardwareConcurrency: 1, userAgent: "test"});
  const p = new pool.JpegliWorkerPool("https://example.test/app/");
  const page = tag => new Uint8Array(32 * 32 * 4).fill(tag);
  const A = 0xa, B = 0xb;
  await assert.rejects(p.encodeRGBA(page(A), 32, 32, 85), /worker construction blocked/);
  let timer;
  const second = await Promise.race([
    p.encodeRGBA(page(B), 32, 32, 85),
    new Promise(resolve => { timer = setTimeout(() => resolve("timeout"), 1000); }),
  ]);
  clearTimeout(timer);
  assert.notEqual(second, "timeout");
  assert.deepEqual([...second.slice(0, 2)], [255, 216]);
  assert.deepEqual(received, [B], "the rejected page's RGBA was sent to the worker");
});

test("FileDropRecoversAfterInitialBackendChunkFailure", async t => {
  const RETRY = "오프라인 준비 다시 시도";
  const fixture = () => {
    let loads = 0;
    const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0,
      rasterFallback: { preloadPdfJsAssets: async () => {}, abortPdfJsAssetPreload: () => {} } });
    const backend = backendMod.createWebBackend();
    let preloads = 0, progressSubscribers = 0;
    const preloadEngine = backend.preloadEngine;
    backend.preloadEngine = () => { preloads++; return preloadEngine(); };
    const subscribeProgress = backend.subscribeProgress;
    backend.subscribeProgress = cb => { progressSubscribers++; return subscribeProgress(cb); };
    const app = mount({}, {}, {}, {
      webBackendLoader() {
        // The first request for the backendWeb chunk fails (HTTP 503 → import() rejects).
        if (++loads === 1) throw new TypeError("Failed to fetch dynamically imported module: backendWeb.js");
        return { createWebBackend: () => backend };
      },
    });
    return { app, backend, loads: () => loads, preloads: () => preloads, progressSubscribers: () => progressSubscribers };
  };
  const expectInitialFailure = async f => {
    await flush(10);
    assert.equal(f.loads(), 1);
    assert.match(f.app.text(), /오프라인 준비에 실패했습니다/, "the failed chunk load left no retry notice");
  };
  const expectConnected = f => {
    assert.equal(f.loads(), 2, "recovery did not load the backend chunk again");
    assert.equal(f.preloads(), 1, "the recovered backend's offline preparation was not started");
    assert.equal(f.progressSubscribers(), 1, "progress was not subscribed on the recovered backend");
  };
  await t.test("retry button", async () => {
    const f = fixture();
    await expectInitialFailure(f);
    await f.app.click(RETRY);
    await flush(10);
    expectConnected(f);
    assert.doesNotMatch(f.app.text(), /오프라인 준비에 실패했습니다/);
    assert.match(f.app.text(), /오프라인 변환 준비 완료/);
  });
  await t.test("file drop", async () => {
    const f = fixture();
    await expectInitialFailure(f);
    f.app.webDrop([file("small.pdf", 1)]);
    await flush(20);
    expectConnected(f);
    assert.deepEqual(f.app.names(), ["small.pdf"]);
    await f.app.click("전체 비우기");
    assert.match(f.app.text(), /오프라인 변환 준비 완료/);
  });
  await t.test("file picker", async t => {
    stubFilePicker(t, input => input.choose([file("picked.pdf", 1)]));
    const f = fixture();
    await expectInitialFailure(f);
    const dropzone = emptyDropzone(f.app);
    assert.ok(dropzone, "empty file selection screen");
    void dropzone.props.onClick();
    await flush(20);
    expectConnected(f);
    assert.deepEqual(f.app.names(), ["picked.pdf"]);
  });
});

test("RetryingSecondSameNamedFailurePreservesFirstReason", async t => {
  const ENCRYPTED = "암호가 필요한 PDF입니다 (별첨.pdf)";
  const BROKEN = "손상된 PDF 파일입니다 (별첨.pdf)";
  const run = async (retryB) => {
    const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
    const inspectFile = client.inspectFile;
    client.inspectFile = async (name, bytes, key) => {
      if (name === "별첨.pdf") throw new Error(bytes.byteLength === 2 ? ENCRYPTED : BROKEN);
      return inspectFile(name, bytes, key);
    };
    const backend = backendMod.createWebBackend();
    // Two different files from different folders share the name 별첨.pdf.
    const attachment = size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
    const A = attachment(2), B = attachment(3);
    const result = await backend.inspectBrowserFiles([file("ok.pdf", 1), A, B]);
    assert.equal(result.excluded.length, 2);
    const app = mount({}, {}, { disposeInputs() {} });
    const drop = app.drop("ok.pdf");
    app.finish("ok.pdf", result);
    await drop;
    const count = text => app.alert().split("\n").filter(line => line.includes(text)).length;
    assert.equal(app.alert().split("\n")[0], "파일 2개를 제외했습니다.");
    assert.equal(count("암호가 필요한"), 1);
    assert.equal(count("손상된"), 1);
    // Without saving or clearing, retry only B (still broken) with a new good file.
    const retried = await backend.inspectBrowserFiles([file("ok2.pdf", 4), retryB(B, attachment)]);
    assert.equal(retried.excluded.length, 1);
    const retry = app.drop("ok2.pdf");
    app.finish("ok2.pdf", retried);
    await retry;
    assert.deepEqual(app.names(), ["ok.pdf", "ok2.pdf"]);
    assert.equal(app.alert().split("\n")[0], "파일 2개를 제외했습니다.");
    assert.equal(count("암호가 필요한"), 1, "A's exclusion reason was replaced by B's");
    assert.equal(count("손상된"), 1);
  };
  await t.test("same File object", () => run(B => B));
  await t.test("new File instance with the same name and reason", () => run((_B, attachment) => attachment(3)));
});

// A one-page PDF drawing Symbol text (a bundled standard font) and an
// ICCBased CMYK fill (PDF.js's QCMS decoder).
function symbolIccPdfBytes() {
  const icc = readFileSync(require.resolve("pdfjs-dist/iccs/CGATS001Compat-v2-micro.icc"));
  const text = "q /CS0 cs 0 1 1 0 sc 0 0 50 50 re f Q BT /F 12 Tf (a) Tj ET";
  const objects = [
    "<< /Type /Catalog /Pages 2 0 R >>",
    "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
    "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F 4 0 R >> /ColorSpace << /CS0 [/ICCBased 6 0 R] >> >> /Contents 5 0 R >>",
    "<< /Type /Font /Subtype /Type1 /BaseFont /Symbol >>",
    Buffer.from("<< /Length " + text.length + " >>\nstream\n" + text + "\nendstream"),
    Buffer.concat([Buffer.from("<< /N 4 /Length " + icc.length + " >>\nstream\n"), icc, Buffer.from("\nendstream")]),
  ];
  const parts = [Buffer.from("%PDF-1.4\n")];
  let length = parts[0].length;
  const offsets = objects.map((obj, i) => {
    const offset = length;
    const chunk = Buffer.concat([Buffer.from((i + 1) + " 0 obj\n"), Buffer.from(obj), Buffer.from("\nendobj\n")]);
    parts.push(chunk);
    length += chunk.length;
    return offset;
  });
  parts.push(Buffer.from("xref\n0 7\n0000000000 65535 f \n" + offsets.map(n => String(n).padStart(10, "0") + " 00000 n \n").join("")
    + "trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n" + length + "\n%%EOF"));
  return new Uint8Array(Buffer.concat(parts));
}

test("OfflineReadyRequiresUsableBundledAssets", async t => {
  const { pathToFileURL } = require("node:url");
  const { createHash } = require("node:crypto");
  const sha = bytes => createHash("sha256").update(bytes).digest("hex");
  const baseURI = "https://example.test/app/";
  const workerSource = readFileSync(require.resolve("pdfjs-dist/build/pdf.worker.min.mjs"));
  const deployed = name => readFileSync(join(deployedPdfJsDir, name));
  const symbol = readFileSync(require.resolve("pdfjs-dist/standard_fonts/FoxitSymbol.pfb"));
  const qcms = deployed("qcms_bg.wasm");
  const fullJson = deployed("pdfjs-offline-assets.json").toString("utf8");
  // What vite.config.ts injects into the build: the digests of the deployed assets.
  const buildHashes = {
    worker: sha(workerSource),
    openjpegWasm: sha(deployed("openjpeg.wasm")),
    qcmsWasm: sha(qcms),
    openjpegFallback: sha(deployed("openjpeg_nowasm_fallback.js")),
    offlineAssetsJson: sha(deployed("pdfjs-offline-assets.json")),
  };
  const emptySymbolJson = () => {
    const assets = JSON.parse(fullJson);
    assert.ok(assets.standardFontUrls["FoxitSymbol.pfb"]);
    assets.standardFontUrls["FoxitSymbol.pfb"] = "data:application/octet-stream;base64,";
    return new Response(JSON.stringify(assets), {headers: {"content-type": "application/json"}});
  };
  // A WebAssembly v1 header and nothing else: a valid, empty module.
  const emptyWasm = () => new Response(Uint8Array.of(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00), {headers: {"content-type": "application/wasm"}});
  const truncatedWorker = () => new Response("export const WorkerMessageHandler =", {headers: {"content-type": "text/javascript"}});
  const cases = [
    ["empty FoxitSymbol.pfb data URL", "pdfjs-offline-assets.json", emptySymbolJson, buildHashes],
    ["8-byte empty qcms_bg.wasm", "qcms_bg.wasm", emptyWasm, buildHashes],
    ["truncated PDF.js worker", "pdf.worker.min.mjs", truncatedWorker, buildHashes],
    // Without build digests (CommonJS harness), the content checks still reject these.
    ["empty FoxitSymbol.pfb data URL without build hashes", "pdfjs-offline-assets.json", emptySymbolJson, undefined],
    ["8-byte empty qcms_bg.wasm without build hashes", "qcms_bg.wasm", emptyWasm, undefined],
  ];
  const oldWorker = globalThis.pdfjsWorker;
  const oldXHR = globalThis.XMLHttpRequest;
  t.after(() => {
    if (oldWorker) globalThis.pdfjsWorker = oldWorker;
    else delete globalThis.pdfjsWorker;
    if (oldXHR) globalThis.XMLHttpRequest = oldXHR;
    else delete globalThis.XMLHttpRequest;
  });
  let caseNo = 0;
  for (const [name, suffix, bad, hashes] of cases) await t.test(name, async t => {
    const tag = "usable-assets-" + ++caseNo;
    delete globalThis.pdfjsWorker;
    globalThis.XMLHttpRequest = class {};
    // A fresh pdf.mjs instance: PDF.js caches its fake-worker loader per module.
    const pdfjs = await import(pathToFileURL(require.resolve("pdfjs-dist/legacy/build/pdf.mjs")).href + "?" + tag);
    // Record every Blob URL the preload commits, so the synchronous XHR stub
    // below can serve the QCMS decoder the way a browser would.
    const blobs = [];
    const createObjectURL = URL.createObjectURL;
    t.mock.method(URL, "createObjectURL", blob => {
      const url = createObjectURL(blob);
      blobs.push([url, blob]);
      return url;
    });
    let badRequests = 0;
    const mod = {};
    transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch", "__PDFJS_OFFLINE_ASSET_HASHES__"])(
      id => id === "react-pdf" ? {pdfjs} : {}, mod, {}, {baseURI}, async url => {
        url = String(url);
        if (url.endsWith("/" + suffix) && ++badRequests === 1) return bad();
        if (url.endsWith("pdf.worker.min.mjs")) return new Response(workerSource, {headers: {"content-type": "text/javascript"}});
        return deployedPdfJsAsset(url);
      }, hashes);
    const { backendMod } = loadWebBackendWithStubs({opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod});
    const backend = backendMod.createWebBackend();
    const states = [];
    backend.subscribeEngineState(s => states.push(s));
    const deployedSrc = pdfjs.GlobalWorkerOptions.workerSrc;
    const first = await backend.preloadEngine().then(() => "ready", err => err);
    assert.ok(first instanceof Error, name + " was announced as offline ready");
    assert.equal(states.at(-1), "error");
    assert.equal(pdfjs.GlobalWorkerOptions.workerSrc, deployedSrc, "failed attempt replaced the deployed worker URL");
    await backend.preloadEngine();
    assert.equal(states.at(-1), "ready");
    assert.equal(badRequests, 2, "same-tab retry did not request " + suffix + " again");
    assert.match(pdfjs.GlobalWorkerOptions.workerSrc, /^blob:/);

    // Open a one-page PDF fully offline with the committed assets.
    const blobBytes = new Map();
    for (const [url, blob] of blobs) blobBytes.set(url, new Uint8Array(await blob.arrayBuffer()));
    const xhrServed = [];
    globalThis.XMLHttpRequest = class {
      open(_method, url) { this.url = String(url); }
      send() {
        const bytes = blobBytes.get(this.url);
        if (!bytes) throw new Error("offline: " + this.url);
        xhrServed.push(bytes);
        this.status = 200;
        this.response = bytes.slice().buffer;
      }
    };
    const source = await (await fetch(pdfjs.GlobalWorkerOptions.workerSrc)).text();
    await import("data:text/javascript;base64," + Buffer.from(source + "\n// " + tag).toString("base64"));
    const http = [], fonts = [], warnings = [];
    const localFetch = globalThis.fetch;
    t.mock.method(globalThis, "fetch", async (url, opts) => {
      if (!/^(blob|data):/.test(String(url))) { http.push(String(url)); throw Error("offline: " + url); }
      const response = await localFetch(url, opts);
      fonts.push(Buffer.from(await response.clone().arrayBuffer()));
      return response;
    });
    t.mock.method(console, "log", (...args) => { warnings.push(args.join(" ")); });
    const task = pdfjs.getDocument({data: symbolIccPdfBytes(), ...mod.pdfDocumentOptions});
    try {
      const doc = await task.promise;
      assert.equal(doc.numPages, 1);
      await (await doc.getPage(1)).getOperatorList();
    } finally { await task.destroy(); }
    assert.deepEqual(http, []);
    assert.deepEqual(fonts, [symbol], "the Symbol standard font was not read from the bundled data");
    assert.deepEqual(xhrServed.map(b => Buffer.from(b)), [qcms], "the ICC decoder was not loaded from the bundled QCMS");
    assert.deepEqual(warnings.filter(w => /ICC/.test(w)), [], "ICC color space support failed to initialize");
  });
});

test("Sha256HexMatchesNodeCrypto", () => {
  const { createHash } = require("node:crypto");
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch"])(
    id => id === "react-pdf" ? {pdfjs: {GlobalWorkerOptions: {}}} : {}, mod, undefined, undefined, async () => { throw new Error("offline"); });
  for (const n of [0, 1, 55, 56, 63, 64, 65, 119, 120, 1000, 70000]) {
    const bytes = Uint8Array.from({length: n}, (_, i) => (i * 131 + n) & 0xff);
    assert.equal(mod.sha256Hex(bytes), createHash("sha256").update(bytes).digest("hex"), "length " + n);
  }
});


// --- v140r9 regressions ---------------------------------------------------

test("OfflineRetryRevalidatesRejectedCachedAsset", async () => {
  const { createHash } = require("node:crypto");
  const deployedJson = readFileSync(join(deployedPdfJsDir, "pdfjs-offline-assets.json"));
  // A browser HTTP cache: a fresh entry (Cache-Control max-age) answers a
  // default-mode request without reaching the server; cache "no-cache"
  // revalidates with the server.
  const now = 1_000;
  const httpCache = new Map();
  const serverGets = new Map();
  const jsonModes = [];
  let servedJson = Buffer.concat([deployedJson, Buffer.from(" ")]); // one stray byte: hash mismatch
  const server = async url => {
    serverGets.set(url, (serverGets.get(url) ?? 0) + 1);
    const bytes = url.endsWith(PDF_JSON)
      ? new Uint8Array(servedJson)
      : new Uint8Array(await pdfJsStub(url).arrayBuffer());
    return { bytes, headers: { "content-type": url.endsWith(PDF_JSON) ? "application/json" : "application/octet-stream",
      "cache-control": "public, max-age=600" } };
  };
  const httpFetch = async (url, opts) => {
    url = String(url);
    const mode = opts?.cache ?? "default";
    if (url.endsWith(PDF_JSON)) jsonModes.push(mode);
    const cached = httpCache.get(url);
    if ((mode === "default" || mode === "force-cache") && cached && cached.expires > now) {
      return new Response(cached.bytes.slice(), { headers: cached.headers });
    }
    const res = await server(url);
    const maxAge = /max-age=(\d+)/.exec(res.headers["cache-control"]);
    if (mode !== "no-store" && maxAge) httpCache.set(url, { ...res, expires: now + Number(maxAge[1]) * 1000 });
    return new Response(res.bytes.slice(), { headers: res.headers });
  };
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch", "__PDFJS_OFFLINE_ASSET_HASHES__"])(
    id => id === "react-pdf" ? { pdfjs: { GlobalWorkerOptions: {} } } : {}, mod, {}, { baseURI: "https://example.test/app/" },
    httpFetch, { offlineAssetsJson: createHash("sha256").update(deployedJson).digest("hex") });
  const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod });
  const backend = backendMod.createWebBackend();
  const states = [];
  backend.subscribeEngineState(s => states.push(s));
  const jsonGets = () => [...serverGets].filter(([u]) => u.endsWith(PDF_JSON)).reduce((n, [, c]) => n + c, 0);

  const first = await backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "a JSON that differs from the build was accepted");
  assert.match(first.message, /배포된 파일과 다릅니다/);
  assert.equal(states.at(-1), "error");
  assert.equal(jsonGets(), 1);
  // The server is fixed; the bad response is still fresh in the HTTP cache.
  servedJson = deployedJson;
  const second = await backend.preloadEngine().then(() => "ready", err => err);
  assert.equal(second, "ready", "the retry reused the rejected response from the HTTP cache");
  assert.equal(states.at(-1), "ready");
  assert.equal(jsonGets(), 2, "the retry did not reach the server");
  assert.deepEqual(jsonModes, ["default", "no-cache"]);
});
const PDF_JSON = "pdfjs-offline-assets.json";

test("StalledBackendChunkReleasesFileSelectionForRetry", async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0,
    rasterFallback: { preloadPdfJsAssets: async () => {}, abortPdfJsAssetPreload: () => {} } });
  const backend = backendMod.createWebBackend();
  let progressSubscribers = 0, lateCreated = 0, loads = 0;
  const subscribeProgress = backend.subscribeProgress;
  backend.subscribeProgress = cb => { progressSubscribers++; return subscribeProgress(cb); };
  const stalled = deferred();
  const app = mount({}, {}, {}, {
    webBackendLoader() {
      // The first backendWeb chunk request never answers; a new request works.
      if (++loads === 1) return stalled.promise;
      return { createWebBackend: () => backend };
    },
  });
  await flush(10);
  assert.equal(loads, 1);
  app.webDrop([file("first.pdf", 1)]);
  await flush(10);
  assert.doesNotMatch(app.text(), /오프라인 준비에 실패했습니다/);
  t.mock.timers.tick(60_000);
  await flush(10);
  assert.match(app.text(), /오프라인 준비에 실패했습니다/, "a stalled backend chunk never showed the retry notice");
  app.webDrop([file("small.pdf", 1)]);
  await flush(20);
  assert.equal(loads, 2, "the second drop waited on the stalled chunk request");
  assert.deepEqual(app.names(), ["small.pdf"]);
  assert.equal(progressSubscribers, 1);
  assert.doesNotMatch(app.text(), /오프라인 준비에 실패했습니다/);
  // The stalled request finally answers: it must not replace the recovered backend.
  stalled.resolve({ createWebBackend: () => { lateCreated++; return { ...backend }; } });
  await flush(10);
  assert.equal(lateCreated, 0, "the timed-out chunk load created a second backend");
  assert.equal(progressSubscribers, 1);
  assert.deepEqual(app.names(), ["small.pdf"]);
});

// The browser opens a file dialog only for input.click() calls made while the
// page has transient user activation (the click handler itself).
function activationBoundPicker(t) {
  let active = false;
  const opened = [];
  const inputs = stubFilePicker(t, input => { if (active) opened.push(input); });
  return {
    inputs, opened,
    userClick: fn => { active = true; try { return fn(); } finally { active = false; } },
  };
}
const emptyDropzone = app => app.elements().find(n =>
  n.type === "button" && n.props.type === "button" && n.props.onClick && n.props.className === "web-drop"
);

test("SlowBackendLoadCannotStrandPickerAheadOfDrop", async t => {
  const picker = activationBoundPicker(t);
  const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0,
    rasterFallback: { preloadPdfJsAssets: async () => {}, abortPdfJsAssetPreload: () => {} } });
  const backend = backendMod.createWebBackend();
  const chunk = deferred();
  const app = mount({}, {}, {}, { webBackendLoader: () => chunk.promise });
  await flush(5);
  const dropzone = emptyDropzone(app);
  assert.ok(dropzone, "empty file selection screen");
  // The user clicks while the backend chunk is still downloading.
  void picker.userClick(() => dropzone.props.onClick());
  await flush(5);
  // The chunk arrives after the click's user activation has expired.
  chunk.resolve({ createWebBackend: () => backend });
  await flush(10);
  // The user picks a file in the dialog the click opened (if any), then drops another one.
  for (const input of picker.opened) input.choose([file("picked.pdf", 1)]);
  await flush(10);
  app.webDrop([file("dropped.pdf", 2)]);
  await flush(20);
  assert.deepEqual(app.names(), ["picked.pdf", "dropped.pdf"], "a picker that never opened held the inspection queue");
  assert.equal(picker.opened.length, 1, "the click did not open the file dialog");
});

test("UnopenedFilePickerDoesNotBlockLaterDrops", async t => {
  await t.test("app picker", async t => {
    // input.click() without user activation: no dialog, no change or cancel event.
    const inputs = stubFilePicker(t);
    let loads = 0;
    const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0,
      rasterFallback: { preloadPdfJsAssets: async () => {}, abortPdfJsAssetPreload: () => {} } });
    const backend = backendMod.createWebBackend();
    const app = mount({}, {}, {}, {
      webBackendLoader() {
        if (++loads === 1) throw new TypeError("Failed to fetch dynamically imported module: backendWeb.js");
        return { createWebBackend: () => backend };
      },
    });
    await flush(10);
    assert.match(app.text(), /오프라인 준비에 실패했습니다/);
    void emptyDropzone(app).props.onClick();
    await flush(20);
    app.webDrop([file("dropped.pdf", 1)]);
    await flush(20);
    assert.deepEqual(app.names(), ["dropped.pdf"], "the unopened picker blocked the later drop");
    assert.ok(inputs.length >= 1 && inputs.every(input => input.clicks === 1));
  });
  await t.test("backend picker ends after focus returns without a change", async t => {
    t.mock.timers.enable({ apis: ["setTimeout"] });
    const inputs = stubFilePicker(t);
    const winListeners = {};
    const win = {
      addEventListener(type, fn) { (winListeners[type] ??= new Set()).add(fn); },
      removeEventListener(type, fn) { winListeners[type]?.delete(fn); },
    };
    const focus = () => { for (const fn of [...(winListeners.focus ?? [])]) fn({}); };
    const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0, win });
    const backend = backendMod.createWebBackend();
    let outcome = "pending";
    void backend.selectFilesWithWarnings().then(r => { outcome = r; }, err => { outcome = err; });
    assert.equal(inputs.length, 1);
    focus();
    t.mock.timers.tick(60_000);
    await flush(5);
    assert.equal(outcome, null, "the backend picker never settled after the dialog closed without a change");
    assert.equal(winListeners.focus?.size ?? 0, 0, "the focus listener was left installed");

    // A change that arrives in time is still inspected, and clears the safety timer.
    let picked = "pending";
    void backend.selectFilesWithWarnings().then(r => { picked = r; }, err => { picked = err; });
    focus();
    inputs[1].choose([file("picked.pdf", 1)]);
    t.mock.timers.tick(60_000);
    await flush(10);
    assert.deepEqual(picked?.files?.map(f => f.name), ["picked.pdf"]);
    assert.equal(winListeners.focus?.size ?? 0, 0);

    // An explicit cancel ends it at once.
    let canceled = "pending";
    void backend.selectFilesWithWarnings().then(r => { canceled = r; });
    inputs[2].cancel();
    await flush(5);
    assert.equal(canceled, null);
    assert.equal(winListeners.focus?.size ?? 0, 0);
  });
});

test("FailedJpegRequestPostReleasesFallbackPixels", async () => {
  const posted = [];
  const listeners = {};
  let failNextJpegPost = true, failedReqId, localEncodes = 0;
  const api = { inspectFile: async name => ({ name }), getHeapStats: () => ({ alloc: 0, sys: 0 }) };
  const workerGlobal = {
    location: { href: "https://example.test/app/assets/wasmWorker.js" },
    addEventListener: (type, fn) => { listeners[type] = fn; },
    postMessage: msg => {
      if (msg.type === "jpeg-encode-req" && failNextJpegPost) {
        failNextJpegPost = false;
        failedReqId = msg.reqId;
        throw new DOMException("could not clone", "DataCloneError");
      }
      posted.push(msg);
    },
    Go: class {
      constructor() { this.importObject = {}; }
      run() {
        workerGlobal.__edupdfWasm = api;
        workerGlobal.__edupdfWasmReady();
        return new Promise(() => {});
      }
    },
  };
  class JpegliRunner {
    async encodeRGBA() { localEncodes++; return Uint8Array.of(255, 216, 255, 217); }
  }
  transpileTS("../src/lib/web/wasmWorker.ts", ["self", "fetch", "WebAssembly"])(
    id => {
      if (id === "./engineAssets") return { fetchWasmBytes: async () => new ArrayBuffer(8), fetchExecText: async () => "" };
      if (id === "./jpegliWasm") return { CHROMA_420: 2, CHROMA_444: 0, JpegliRunner };
      if (id === "./opfsStorage") return { readOPFSBytesInWorker: async () => null, removeOPFSFile: async () => {}, writeOPFSBytesInWorker: async () => false };
      return {};
    },
    {}, workerGlobal, async () => { throw new Error("offline"); }, { instantiate: async () => ({ instance: {} }) },
  );
  await listeners.message({ data: { type: "init", id: 1, baseUrl: "https://example.test/app/", jpegliModule: {} } });
  assert.equal(posted.find(m => m.type === "response" && m.id === 1)?.ok, true);
  assert.equal(typeof workerGlobal.__edupdfEncodeJPEGAsync, "function");

  const page = new Uint8Array(1024 * 1024 * 4).fill(7);
  await assert.rejects(workerGlobal.__edupdfEncodeJPEGAsync(page, 1024, 1024, 85), /could not clone/);
  assert.ok(failedReqId !== undefined);
  // A (late or forged) failure reply for the request that was never sent must
  // find nothing to re-encode: its 4 MiB copy is already released.
  await listeners.message({ data: { type: "jpeg-encode-res", reqId: failedReqId, ok: false, error: "encode failed" } });
  await flush(3);
  assert.equal(localEncodes, 0, "the rejected request's RGBA copy stayed pending and was re-encoded");

  // The worker keeps serving the next request.
  const next = workerGlobal.__edupdfEncodeJPEGAsync(new Uint8Array(16).fill(1), 2, 2, 85);
  const req = posted.find(m => m.type === "jpeg-encode-req");
  assert.ok(req, "the next request was not posted");
  await listeners.message({ data: { type: "jpeg-encode-res", reqId: req.reqId, ok: true, jpeg: Uint8Array.of(255, 216, 1, 255, 217).buffer } });
  assert.deepEqual([...await next], [255, 216, 1, 255, 217]);
  assert.equal(localEncodes, 0);
});

test("SuccessfulRetryOfSameFileClearsItsOwnExclusion", async () => {
  const ENCRYPTED = "암호가 필요한 PDF입니다 (별첨.pdf)";
  const TRANSIENT = "일시적인 검사 오류입니다 (별첨.pdf)";
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  const inspectFile = client.inspectFile;
  let bAttempts = 0;
  client.inspectFile = async (name, bytes, key) => {
    if (name === "별첨.pdf" && bytes.byteLength === 2) throw new Error(ENCRYPTED);
    if (name === "별첨.pdf" && ++bAttempts === 1) throw new Error(TRANSIENT);
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  // Two different files from different folders share the name 별첨.pdf.
  const attachment = size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
  const A = attachment(2), B = attachment(3);
  const result = await backend.inspectBrowserFiles([file("ok.pdf", 1), A, B]);
  assert.equal(result.excluded.length, 2);
  const app = mount({}, {}, { disposeInputs() {} });
  const drop = app.drop("ok.pdf");
  app.finish("ok.pdf", result);
  await drop;
  const count = text => app.alert().split("\n").filter(line => line.includes(text)).length;
  assert.equal(app.alert().split("\n")[0], "파일 2개를 제외했습니다.");
  // Without saving or clearing, the same B object is dropped again and now succeeds.
  const retried = await backend.inspectBrowserFiles([B]);
  assert.equal(retried.excluded.length, 0);
  const retry = app.drop("retry");
  app.finish("retry", retried);
  await retry;
  assert.deepEqual(app.names(), ["ok.pdf", "별첨.pdf"]);
  assert.equal(count(TRANSIENT.slice(0, 8)), 0, "B was added but its exclusion reason stayed listed");
  assert.equal(count("암호가 필요한"), 1, "A's exclusion reason was cleared by B's success");
  assert.match(app.alert(), /파일 1개를 제외했습니다/);
});

// --- v140r10 regressions --------------------------------------------------

test("LatePickerChangeAfterFocusTimeoutDoesNotStageInput", async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const inputs = stubFilePicker(t);
  const winListeners = {};
  const win = {
    addEventListener(type, fn) { (winListeners[type] ??= new Set()).add(fn); },
    removeEventListener(type, fn) { winListeners[type]?.delete(fn); },
  };
  const opfs = createMemoryOPFS();
  const { backendMod, client } = loadWebBackendWithStubs({ opfs, locks: createLockEnv().locks, win });
  const inspectFile = client.inspectFile;
  let inspections = 0;
  client.inspectFile = (...args) => { inspections++; return inspectFile(...args); };
  const backend = backendMod.createWebBackend();
  // Control: the same backend stages a picked input in OPFS when it is in time.
  const staged = await backend.inspectBrowserFiles([file("control.pdf", 1)]);
  const inputKeys = () => [...opfs.files.keys()].filter(k => k.includes("-in-"));
  assert.equal(inputKeys().length, 1, "the fixture did not stage inputs in OPFS");
  backend.disposeInputs(staged.files.map(f => f.path));
  await flush(10);
  assert.equal(inputKeys().length, 0);
  inspections = 0;

  let outcome = "pending";
  void backend.selectFilesWithWarnings().then(r => { outcome = r; }, err => { outcome = err; });
  for (const fn of [...(winListeners.focus ?? [])]) fn({});
  t.mock.timers.tick(3_000);
  await flush(5);
  assert.equal(outcome, null, "the picker did not settle after focus returned");
  // The dialog's change event arrives after the picker already gave up.
  inputs[0].choose([file("late.pdf", 1)]);
  await flush(20);
  assert.equal(inspections, 0, "a closed picker inspected a late selection");
  assert.equal(inputKeys().length, 0, "a closed picker staged an input nobody owns");
  assert.equal(outcome, null);
});

test("SuccessfulOriginalFileClearsReplacementExclusion", async () => {
  const TRANSIENT = "일시적인 검사 오류입니다 (별첨.pdf)";
  const ENCRYPTED = "암호가 필요한 PDF입니다 (별첨.pdf)";
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  const inspectFile = client.inspectFile;
  let attempts = 0;
  client.inspectFile = async (name, bytes, key) => {
    // A separate same-named document (2 bytes) always fails for another reason.
    if (name === "별첨.pdf" && bytes.byteLength === 2) throw new Error(ENCRYPTED);
    // The shared document (3 bytes) fails twice the same way, then succeeds.
    if (name === "별첨.pdf" && ++attempts <= 2) throw new Error(TRANSIENT);
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  const attachment = size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } });
  // A and A′: two File objects for the same document; C: another document with the same name.
  const A = attachment(3), A2 = attachment(3), C = attachment(2);
  const app = mount({}, {}, { disposeInputs() {} });
  const count = text => app.alert().split("\n").filter(line => line.includes(text)).length;
  const apply = async (key, files) => {
    const result = await backend.inspectBrowserFiles(files);
    const drop = app.drop(key);
    app.finish(key, result);
    await drop;
    return result;
  };
  await apply("first", [file("ok1.pdf", 1), A, C]);
  assert.equal(count(TRANSIENT.slice(0, 8)), 1);
  assert.equal(count("암호가 필요한"), 1);
  // Re-selecting the document as a new File object fails the same way: its warning replaces A's.
  await apply("second", [file("ok2.pdf", 2), A2]);
  assert.equal(count(TRANSIENT.slice(0, 8)), 1);
  assert.equal(count("암호가 필요한"), 1);
  // The original File A now succeeds and reports its old exclusion key.
  const third = await apply("third", [A]);
  assert.equal(third.excluded.length, 0);
  assert.equal(third.clearedExclusionPaths?.length, 1);
  assert.deepEqual(app.names(), ["ok1.pdf", "ok2.pdf", "별첨.pdf"]);
  assert.equal(count(TRANSIENT.slice(0, 8)), 0, "A succeeded but the replacement warning (A′) stayed listed");
  assert.equal(count("암호가 필요한"), 1, "the other same-named document's warning was cleared");
});

// A browser HTTP cache in front of a fake server: a fresh entry (Cache-Control
// max-age, any status) answers a default-mode request without reaching the
// server; cache "no-cache" revalidates with the server. intercept(url, mode,
// cached) may answer a request itself (for example, a stalled cached body).
function httpCacheFixture(serve, intercept) {
  const now = 1_000;
  const cache = new Map();
  const serverGets = new Map();
  const modes = new Map();
  const fetchImpl = async (url, opts) => {
    url = String(url);
    const mode = opts?.cache ?? "default";
    modes.set(url, [...(modes.get(url) ?? []), mode]);
    const cached = cache.get(url);
    const fresh = (mode === "default" || mode === "force-cache") && cached && cached.expires > now;
    const custom = intercept?.(url, mode, fresh ? cached : undefined, opts);
    if (custom) return custom;
    if (fresh) return new Response(cached.bytes.slice(), { status: cached.status, headers: cached.headers });
    serverGets.set(url, (serverGets.get(url) ?? 0) + 1);
    const res = await serve(url);
    const status = res.status ?? 200;
    const maxAge = /max-age=(\d+)/.exec(res.headers["cache-control"] ?? "");
    if (mode !== "no-store" && maxAge) cache.set(url, { ...res, status, expires: now + Number(maxAge[1]) * 1000 });
    return new Response(status === 404 || status >= 500 ? (res.bytes?.length ? res.bytes.slice() : null) : res.bytes.slice(),
      { status, headers: res.headers });
  };
  const count = (map, suffix) => [...map].filter(([u]) => u.endsWith(suffix)).reduce((n, [, v]) => n + (Array.isArray(v) ? v.length : v), 0);
  return {
    fetchImpl, cache, now,
    gets: suffix => count(serverGets, suffix),
    modes: suffix => [...modes].filter(([u]) => u.endsWith(suffix)).flatMap(([, v]) => v),
  };
}

function pdfJsHttpBackend(fetchImpl, hashes) {
  const mod = {};
  transpileTS("../src/lib/rasterFallback.ts", ["window", "document", "fetch", "__PDFJS_OFFLINE_ASSET_HASHES__"])(
    id => id === "react-pdf" ? { pdfjs: { GlobalWorkerOptions: {} } } : {}, mod, {}, { baseURI: "https://example.test/app/" },
    fetchImpl, hashes);
  const { backendMod } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, rasterFallback: mod });
  const backend = backendMod.createWebBackend();
  const states = [];
  backend.subscribeEngineState(s => states.push(s));
  return { backend, states };
}

test("OfflineRetryRevalidatesCached404", async () => {
  const { createHash } = require("node:crypto");
  const deployedJson = readFileSync(join(deployedPdfJsDir, PDF_JSON));
  let jsonMissing = true;
  const http = httpCacheFixture(async url => {
    const headers = { "cache-control": "public, max-age=600" };
    if (url.endsWith(PDF_JSON)) {
      // GitHub Pages caches a 404 like any other response (max-age=600).
      if (jsonMissing) return { status: 404, bytes: new Uint8Array(0), headers };
      return { bytes: new Uint8Array(deployedJson), headers: { ...headers, "content-type": "application/json" } };
    }
    return { bytes: new Uint8Array(await pdfJsStub(url).arrayBuffer()), headers };
  });
  const { backend, states } = pdfJsHttpBackend(http.fetchImpl,
    { offlineAssetsJson: createHash("sha256").update(deployedJson).digest("hex") });

  const first = await backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "a 404 offline asset map was accepted");
  assert.match(first.message, /HTTP 404/);
  assert.equal(states.at(-1), "error");
  assert.equal(http.gets(PDF_JSON), 1);
  // The file is restored on the server; the 404 is still fresh in the HTTP cache.
  jsonMissing = false;
  const second = await backend.preloadEngine().then(() => "ready", err => err);
  assert.equal(second, "ready", "the retry reused the cached 404");
  assert.equal(states.at(-1), "ready");
  assert.equal(http.gets(PDF_JSON), 2, "the retry did not reach the server");
  assert.deepEqual(http.modes(PDF_JSON), ["default", "no-cache"]);
});

test("OfflineRetryRevalidatesAssetsAbortedBySiblingFailure", async () => {
  const { createHash } = require("node:crypto");
  const sha = bytes => createHash("sha256").update(bytes).digest("hex");
  const deployedJson = readFileSync(join(deployedPdfJsDir, PDF_JSON));
  const headers = { "cache-control": "public, max-age=600" };
  let jsonCacheHits = 0, jsonAborted = 0;
  const http = httpCacheFixture(async url => ({
    bytes: url.endsWith(PDF_JSON) ? new Uint8Array(deployedJson) : new Uint8Array(await pdfJsStub(url).arrayBuffer()),
    headers,
  }), (url, _mode, cached, opts) => {
    // The first cached JSON body sends one chunk, then waits until the attempt is aborted.
    if (!url.endsWith(PDF_JSON) || !cached || ++jsonCacheHits !== 1) return undefined;
    return new Response(new ReadableStream({ start(c) {
      c.enqueue(cached.bytes.slice(0, 1024));
      opts?.signal?.addEventListener("abort", () => { jsonAborted++; c.error(opts.signal.reason); });
    } }), { headers: cached.headers });
  });
  // An older deployment left both assets fresh in the HTTP cache.
  const base = "https://example.test/app/pdfjs-wasm/";
  http.cache.set(base + "qcms_bg.wasm", { bytes: taggedWasm("previous deployment"), status: 200, headers, expires: http.now + 600_000 });
  http.cache.set(base + PDF_JSON, { bytes: new Uint8Array(Buffer.concat([deployedJson, Buffer.from(" ")])), status: 200,
    headers, expires: http.now + 600_000 });
  const { backend, states } = pdfJsHttpBackend(http.fetchImpl,
    { qcmsWasm: sha(WASM_STUB), offlineAssetsJson: sha(deployedJson) });

  const first = await backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "a stale qcms_bg.wasm was accepted");
  assert.match(first.message, /qcms_bg\.wasm/);
  assert.equal(jsonAborted, 1, "the JSON download was not aborted by the sibling failure");
  // One retry is enough: the aborted JSON is revalidated too, not reread from the cache.
  const second = await backend.preloadEngine().then(() => "ready", err => err);
  assert.equal(second, "ready", "the aborted sibling was reread from the stale HTTP cache");
  assert.equal(states.at(-1), "ready");
  assert.deepEqual(http.modes("qcms_bg.wasm"), ["default", "no-cache"]);
  assert.deepEqual(http.modes(PDF_JSON), ["default", "no-cache"]);
});

// The deployed Go engine assets behind an HTTP cache; broken(name, n) may
// replace the server's n-th response for an asset (1-based) with another body.
function engineHttpFixture(t, broken) {
  const deployedWasmDir = join(__dirname, "../../docs/app/wasm");
  const serverResponses = new Map();
  let fixed = false;
  const http = httpCacheFixture(async url => {
    const name = url.split("/").at(-1);
    const n = (serverResponses.get(name) ?? 0) + 1;
    serverResponses.set(name, n);
    const headers = { "cache-control": "public, max-age=600" };
    // jpegli is optional; it stays unavailable (and uncached) here.
    if (name === "jpegli.wasm.gz") return { status: 503, bytes: new Uint8Array(0), headers: {} };
    if (name === "edupdf.wasm") return { status: 404, bytes: new Uint8Array(0), headers };
    const body = !fixed ? broken(name) : undefined;
    return { bytes: body ?? new Uint8Array(readFileSync(join(deployedWasmDir, name))), headers };
  });
  const f = engineFixture(http.fetchImpl, 0, goWorkerFixture(t));
  return { ...f, http, fix: () => { fixed = true; } };
}

const textPdfFile = () => {
  const input = new Blob([symbolPdfBytes()]);
  input.name = "text.pdf";
  return input;
};

test("FileInspectionRevalidatesCachedInvalidGoRuntime", async t => {
  // The first wasm_exec.js is an empty 200, fresh in the HTTP cache for 600 s.
  const f = engineHttpFixture(t, name => name === "wasm_exec.js" ? new Uint8Array(0) : undefined);
  const first = await f.backend.preloadEngine().then(() => "ready", err => err);
  assert.ok(first instanceof Error, "an empty Go runtime script must fail the first preload");
  assert.equal(f.http.cache.get("https://example.test/app/wasm/wasm_exec.js")?.headers["cache-control"], "public, max-age=600");
  // The server is fixed; the next file inspection must not reuse the cached empty script.
  f.fix();
  const result = await f.backend.inspectBrowserFiles([textPdfFile()]);
  assert.equal(result.files[0].pageCount, 1);
  assert.equal(f.http.gets("wasm_exec.js"), 2, "the inspection reused the rejected runtime from the HTTP cache");
});

test("EngineRetryRevalidatesRejectedCachedRuntime", async t => {
  const deployedGz = readFileSync(join(__dirname, "../../docs/app/wasm/edupdf.wasm.gz"));
  for (const [variant, asset, body] of [
    ["empty wasm_exec.js", "wasm_exec.js", () => new Uint8Array(0)],
    ["truncated edupdf.wasm.gz", "edupdf.wasm.gz", () => new Uint8Array(deployedGz.subarray(0, deployedGz.length >> 1))],
  ]) await t.test(variant, async t => {
    const f = engineHttpFixture(t, name => name === asset ? body() : undefined);
    const states = [];
    f.backend.subscribeEngineState(s => states.push(s));
    const first = await f.backend.preloadEngine().then(() => "ready", err => err);
    assert.ok(first instanceof Error, "a broken " + asset + " must fail the first preload");
    assert.equal(states.at(-1), "error");
    assert.equal(f.http.cache.get("https://example.test/app/wasm/" + asset)?.headers["cache-control"], "public, max-age=600");
    f.fix();
    const second = await f.backend.preloadEngine().then(() => "ready", err => err);
    assert.equal(second, "ready", "the retry reused the rejected " + asset + " from the HTTP cache");
    assert.equal(states.at(-1), "ready");
    assert.equal(f.http.gets(asset), 2, "the retry did not reach the server");
    assert.deepEqual(f.http.modes(asset), ["default", "no-cache"]);
    const result = await f.backend.inspectBrowserFiles([textPdfFile()]);
    assert.equal(result.files[0].pageCount, 1);
  });
});

// The web build (docs/app) must not load backendWeb through a second dynamic
// import(): a first request for that chunk that never answers would keep the
// browser's module map entry pending, and every retry in the same tab would
// wait on it. The desktop build (frontend/dist) keeps backendWeb out of its entry.
test("WebBuildBundlesBackendStaticallyWithoutDynamicChunk", () => {
  const { readdirSync } = require("node:fs");
  const WEB_BACKEND_MARKER = "웹 환경에서는 파일 경로 직접 검사를 지원하지 않습니다.";
  const entryScript = dir => {
    const html = readFileSync(join(dir, "index.html"), "utf8");
    const src = /<script[^>]*type="module"[^>]*src="([^"]+)"/.exec(html)?.[1];
    assert.ok(src, "no module entry script in " + dir);
    return readFileSync(join(dir, src.replace(/^\.?\//, "")), "utf8");
  };
  const webDir = join(__dirname, "../../docs/app");
  const webAssets = readdirSync(join(webDir, "assets"));
  assert.deepEqual(webAssets.filter(name => /^backendWeb-.*\.js$/.test(name)), [],
    "the web build still emits backendWeb as a separate dynamic chunk");
  const webEntry = entryScript(webDir);
  assert.ok(webEntry.includes(WEB_BACKEND_MARKER), "the web entry bundle does not contain the web backend");
  assert.doesNotMatch(webEntry, /backendWeb-[\w-]+\.js/, "the web entry still imports a backendWeb chunk");

  const desktopDir = join(__dirname, "../dist");
  const desktopAssets = readdirSync(join(desktopDir, "assets"));
  const desktopChunks = desktopAssets.filter(name => /^backendWeb-.*\.js$/.test(name));
  assert.equal(desktopChunks.length, 1, "the desktop build no longer keeps backendWeb in its own chunk");
  assert.ok(!entryScript(desktopDir).includes(WEB_BACKEND_MARKER), "the desktop entry bundles the web backend");
});

// --- v140r11 regressions --------------------------------------------------

// A WebAssembly custom section: ignored by the engine, but it changes the bytes.
function wasmCustomSection(name) {
  const content = [name.length, ...Buffer.from(name), 1, 2, 3, 4];
  return Buffer.from([0x00, content.length, ...content]);
}

test("WebBuildDoesNotInitializeWithPreviousReleaseEngine", async t => {
  const { createHash } = require("node:crypto");
  const { gunzipSync, gzipSync } = require("node:zlib");
  const sha = bytes => createHash("sha256").update(bytes).digest("hex");
  const wasmDir = join(__dirname, "../../docs/app/wasm");
  const currentGz = readFileSync(join(wasmDir, "edupdf.wasm.gz"));
  const currentWasm = gunzipSync(currentGz);
  // The previous release: a working engine, served under the same URL, whose
  // bytes differ from the engine this web build bundled.
  const previousGz = gzipSync(Buffer.concat([currentWasm, wasmCustomSection("previous-release")]));
  const hashes = { engineWasm: sha(currentWasm), wasmExec: sha(readFileSync(join(wasmDir, "wasm_exec.js"))) };
  const gzUrl = "https://example.test/app/wasm/edupdf.wasm.gz";

  for (const server of ["current release", "previous release"]) await t.test("server serves the " + server, async t => {
    const headers = { "cache-control": "public, max-age=600" };
    const http = httpCacheFixture(async url => {
      const name = url.split("/").at(-1);
      if (name === "jpegli.wasm.gz") return { status: 503, bytes: new Uint8Array(0), headers: {} };
      if (name === "edupdf.wasm") return { status: 404, bytes: new Uint8Array(0), headers };
      if (name === "edupdf.wasm.gz") return { bytes: new Uint8Array(server === "current release" ? currentGz : previousGz), headers };
      return { bytes: new Uint8Array(readFileSync(join(wasmDir, name))), headers };
    });
    // The previous deployment's engine is still fresh in the browser's HTTP cache.
    http.cache.set(gzUrl, { bytes: new Uint8Array(previousGz), status: 200, headers, expires: http.now + 600_000 });
    const inits = [];
    const GoWorker = goWorkerFixture(t);
    class RecordingWorker extends GoWorker {
      postMessage(msg, transfer) {
        if (msg.type === "init") inits.push(msg);
        super.postMessage(msg, transfer);
      }
    }
    const f = engineFixture(http.fetchImpl, 0, RecordingWorker, {}, hashes);
    const states = [];
    f.backend.subscribeEngineState(s => states.push(s));
    const outcome = await f.backend.preloadEngine().then(() => "ready", err => err);
    // The cached engine failed the build hash and was revalidated with the server once.
    assert.deepEqual(http.modes("edupdf.wasm.gz"), ["default", "no-cache"]);
    assert.equal(http.gets("edupdf.wasm.gz"), 1);
    assert.deepEqual(http.modes("wasm_exec.js"), ["default"]);
    if (server === "current release") {
      assert.equal(outcome, "ready");
      assert.equal(states.at(-1), "ready");
      assert.equal(inits.length, 1);
      assert.equal(WebAssembly.Module.customSections(inits[0].wasmModule, "previous-release").length, 0,
        "the worker that announced ready was initialized with the previous release's engine");
      const result = await f.backend.inspectBrowserFiles([textPdfFile()]);
      assert.equal(result.files[0].pageCount, 1);
    } else {
      assert.ok(outcome instanceof Error, "an engine that differs from this build was accepted");
      assert.match(outcome.message, /edupdf\.wasm\.gz/);
      assert.equal(states.at(-1), "error");
      assert.equal(inits.length, 0, "a worker was initialized with an engine that failed the build hash");
      assert.deepEqual(http.modes("edupdf.wasm"), [], "a mismatched engine fell back to another copy");
    }
  });
});

test("SilentWorkerInitReleasesPreloadAndInspectionForRetry", async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const workers = [];
  const initReceived = deferred();
  class Worker {
    constructor() { this.calls = []; this.index = workers.push(this) - 1; }
    addEventListener(type, cb) { if (type === "message") this.receive = cb; }
    terminate() { this.terminated = true; }
    postMessage(msg) {
      this.calls.push(msg);
      // The first worker receives init and never answers, without an error event.
      if (this.index === 0) {
        if (msg.type === "init") initReceived.resolve();
        return;
      }
      const data = msg.type === "inspect" ? { info: { pageCount: 1 }, heapSys: 0 } : { heapSys: 0 };
      queueMicrotask(() => this.receive({ data: { type: "response", id: msg.id, ok: true, data } }));
    }
  }
  const gzModes = [];
  const f = engineFixture(async (url, opts) => {
    if (String(url).endsWith("edupdf.wasm.gz")) gzModes.push(opts?.cache ?? "default");
    return engineResponse(String(url));
  }, 0, Worker);
  const states = [];
  f.backend.subscribeEngineState(s => states.push(s));
  let preloadDone = false, inspectDone = false;
  const preload = f.backend.preloadEngine().then(() => "ready", err => err).finally(() => { preloadDone = true; });
  await initReceived.promise;
  const inspect = f.backend.inspectBrowserFiles([file("text.pdf", 1)]).then(r => r, err => err).finally(() => { inspectDone = true; });
  await flush(20);
  assert.equal(preloadDone || inspectDone, false, "the fixture's silent worker answered");
  assert.equal(states.at(-1), "loading");
  t.mock.timers.tick(60_000);
  await flush(20);
  assert.ok(preloadDone && inspectDone, "preload or the file inspection still waits on the silent worker");
  const [first, inspected] = await Promise.all([preload, inspect]);
  assert.ok(first instanceof Error, "preload kept waiting on a silent worker");
  assert.match(first.message, /응답하지 않습니다/);
  assert.ok(inspected instanceof Error, "the first file inspection kept waiting on a silent worker");
  assert.ok(workers[0].terminated, "the silent worker was not terminated");
  assert.equal(states.at(-1), "error");
  // Retry: a new worker initializes and the next file is inspected.
  await f.backend.preloadEngine();
  assert.equal(states.at(-1), "ready");
  const result = await f.backend.inspectBrowserFiles([file("retry.pdf", 1)]);
  assert.equal(result.files[0].pageCount, 1);
  assert.ok(workers.slice(1).some(w => w.calls.some(m => m.type === "inspect" && m.name === "retry.pdf")));
  assert.ok(!workers[0].calls.some(m => m.type === "inspect"), "the silent worker was sent an inspection");
  // The unverified assets of the timed-out attempt are revalidated by the retry.
  assert.deepEqual(gzModes, ["default", "no-cache"]);
});

test("CancelRefreshRevalidatesInterruptedPdfJsAssetImmediately", async () => {
  const { createHash } = require("node:crypto");
  const sha = bytes => createHash("sha256").update(bytes).digest("hex");
  const deployedJson = readFileSync(join(deployedPdfJsDir, PDF_JSON));
  const headers = { "cache-control": "public, max-age=600" };
  const jsonStarted = deferred();
  let jsonCacheHits = 0;
  const http = httpCacheFixture(async url => ({
    bytes: url.endsWith(PDF_JSON) ? new Uint8Array(deployedJson) : new Uint8Array(await pdfJsStub(url).arrayBuffer()),
    headers,
  }), (url, _mode, cached, opts) => {
    // The first cached JSON body sends one chunk, then waits until the attempt is aborted.
    if (!url.endsWith(PDF_JSON) || !cached || ++jsonCacheHits !== 1) return undefined;
    return new Response(new ReadableStream({ start(c) {
      c.enqueue(cached.bytes.slice(0, 1024));
      opts?.signal?.addEventListener("abort", () => c.error(opts.signal.reason));
      jsonStarted.resolve();
    } }), { headers: cached.headers });
  });
  // A previous deployment's offline asset map is still fresh in the HTTP cache.
  http.cache.set("https://example.test/app/pdfjs-wasm/" + PDF_JSON, {
    bytes: new Uint8Array(Buffer.concat([deployedJson, Buffer.from(" ")])), status: 200, headers, expires: http.now + 600_000,
  });
  const { backend, states } = pdfJsHttpBackend(http.fetchImpl, { offlineAssetsJson: sha(deployedJson) });
  const first = backend.preloadEngine().then(() => "ready", err => err);
  await jsonStarted.promise;
  // The cancel button aborts the preload and immediately starts a new one.
  await backend.cancelCompression();
  await first;
  for (let i = 0; i < 200 && states.at(-1) === "loading"; i++) await new Promise(setImmediate);
  assert.equal(states.at(-1), "ready", "the automatic refresh reread the interrupted, stale cached JSON");
  assert.deepEqual(http.modes(PDF_JSON), ["default", "no-cache"]);
});

test("ExportlessJpegliModuleDoesNotEnableRasterEncoder", async t => {
  const wasmDir = join(__dirname, "../../docs/app/wasm");
  const emptyModule = Uint8Array.of(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00);
  for (const jpegliBody of ["8-byte module without exports", "deployed jpegli.wasm.gz"]) await t.test(jpegliBody, async () => {
    let jpegliRequests = 0;
    const f = engineFixture(async url => {
      const name = String(url).split("/").at(-1);
      if (name === "jpegli.wasm.gz") {
        jpegliRequests++;
        if (jpegliBody.startsWith("8-byte")) return new Response(emptyModule);
      }
      return new Response(readFileSync(join(wasmDir, name)));
    });
    const states = [];
    f.backend.subscribeEngineState(s => states.push(s));
    await f.backend.preloadEngine();
    const result = await f.backend.inspectBrowserFiles([textPdfFile()]);
    assert.equal(states.at(-1), "ready");
    assert.equal(result.files[0].pageCount, 1);
    assert.equal(jpegliRequests, 1);
    const init = f.workers[0].calls.find(m => m.type === "init");
    if (jpegliBody.startsWith("8-byte")) {
      assert.equal(init.jpegliModule === undefined, true, "a module without the encoder exports was handed to the worker");
      assert.equal(f.client.hasJpegliModule, false, "a module without the encoder exports enabled the raster encoder");
      assert.equal(f.backend.getRasterOptions(), undefined);
    } else {
      assert.ok(init.jpegliModule instanceof WebAssembly.Module);
      assert.equal(f.client.hasJpegliModule, true);
    }
  });
  // The loader itself rejects the module before committing it.
  const jpegli = {};
  transpileTS("../src/lib/web/jpegliWasm.ts", ["fetch"])(() => ({}), jpegli, async () => new Response(emptyModule));
  await assert.rejects(jpegli.loadJpegliModule("https://example.test/app/"), /export/);
});

function sameNamedExclusionFixture(inspect) {
  const { backendMod, client } = loadWebBackendWithStubs({ opfs: createMemoryOPFS(), locks: createLockEnv().locks, quotaBytes: 0 });
  const inspectFile = client.inspectFile;
  client.inspectFile = async (name, bytes, key) => {
    inspect(name, bytes);
    return inspectFile(name, bytes, key);
  };
  const backend = backendMod.createWebBackend();
  const app = mount({}, {}, { disposeInputs() {} });
  const apply = async (key, files) => {
    const result = await backend.inspectBrowserFiles(files);
    const drop = app.drop(key);
    app.finish(key, result);
    await drop;
    return result;
  };
  return {
    app, apply,
    attachment: size => ({ name: "별첨.pdf", size, async arrayBuffer() { return new Uint8Array(size).buffer; } }),
    count: text => app.alert().split("\n").filter(line => line.includes(text)).length,
  };
}

test("RepeatedSuccessOfKnownFilePreservesOtherSameNamedExclusion", async () => {
  const TRANSIENT = "일시적인 검사 오류입니다 (별첨.pdf)";
  const ENCRYPTED = "암호가 필요한 PDF입니다 (별첨.pdf)";
  let attempts = 0;
  const f = sameNamedExclusionFixture((name, bytes) => {
    // A separate same-named document (2 bytes) always fails for another reason.
    if (name === "별첨.pdf" && bytes.byteLength === 2) throw new Error(ENCRYPTED);
    // The shared document (3 bytes) fails twice the same way, then succeeds.
    if (name === "별첨.pdf" && ++attempts <= 2) throw new Error(TRANSIENT);
  });
  const A = f.attachment(3), A2 = f.attachment(3), C = f.attachment(2);
  await f.apply("first", [file("ok1.pdf", 1), A, C]);
  await f.apply("second", [file("ok2.pdf", 2), A2]);
  const third = await f.apply("third", [A]);
  assert.equal(third.clearedExclusionPaths?.length, 1);
  assert.equal(f.count(TRANSIENT.slice(0, 8)), 0);
  assert.equal(f.count("암호가 필요한"), 1);
  // Without saving or clearing, the same File A is added and succeeds once more.
  const fourth = await f.apply("fourth", [A]);
  assert.equal(fourth.excluded.length, 0);
  assert.equal(fourth.clearedExclusionPaths?.length, 1, "the fixture no longer reports A's old exclusion key again");
  assert.equal(f.count("암호가 필요한"), 1, "A's repeated success cleared C's exclusion; C was not inspected again");
  assert.match(f.app.alert(), /파일 1개를 제외했습니다/);
});

test("OriginalFileSuccessKeepsDifferentReasonSameNamedExclusion", async () => {
  const TRANSIENT = "일시적인 검사 오류입니다 (별첨.pdf)";
  const ENCRYPTED = "암호가 필요한 PDF입니다 (별첨.pdf)";
  let bAttempts = 0;
  const f = sameNamedExclusionFixture((name, bytes) => {
    // C (2 bytes) is an encrypted document; B (3 bytes) fails once, transiently.
    if (name === "별첨.pdf" && bytes.byteLength === 2) throw new Error(ENCRYPTED);
    if (name === "별첨.pdf" && bytes.byteLength === 3 && ++bAttempts === 1) throw new Error(TRANSIENT);
  });
  const B = f.attachment(3), C = f.attachment(2);
  await f.apply("first", [file("ok1.pdf", 1), B]);
  assert.equal(f.count(TRANSIENT.slice(0, 8)), 1);
  // C is excluded for a different reason: by design it replaces B's same-named entry.
  await f.apply("second", [file("ok2.pdf", 2), C]);
  assert.equal(f.count("암호가 필요한"), 1);
  assert.equal(f.count(TRANSIENT.slice(0, 8)), 0);
  // The original File B now succeeds; C was not retried and is still encrypted.
  const third = await f.apply("third", [B]);
  assert.equal(third.clearedExclusionPaths?.length, 1);
  assert.equal(f.count("암호가 필요한"), 1, "B's success cleared the exclusion of another same-named document");
  assert.match(f.app.alert(), /파일 1개를 제외했습니다/);
  assert.deepEqual(f.app.names(), ["ok1.pdf", "ok2.pdf", "별첨.pdf"]);
});

test("WebOptionsChangeTheQueuedTargetAndKeepFileOrder", async () => {
  const f = pdfJsAssetFixture(() => false, url => pdfJsStub(url));
  const app = mount({}, {}, { isDesktop: false, inspectBrowserFiles: f.backend.inspectBrowserFiles });
  const options = name => app.elements().filter(n => n.type === "input" && n.props.name === name);
  assert.deepEqual(options("limit").map(n => n.props.checked), [true, false, false]);
  options("limit")[1].props.onChange();
  app.webDrop([file("first.pdf", 1), file("second.pdf", 2)]);
  await flush(20);
  assert.match(app.text(), /5MB 미만으로 압축하기/);
  assert.match(app.text(), /내 문서 미리보기/);
  options("output")[1].props.onChange();
  assert.match(app.text(), /총합 5MB 미만으로 압축하기/);
  assert.doesNotMatch(app.text(), /내 문서 미리보기/);
  options("limit")[2].props.onChange();
  assert.match(app.text(), /개별 초경량으로 압축하기/);
  options("limit")[0].props.onChange();
  assert.match(app.text(), /총합 10MB 미만으로 압축하기/);
  assert.deepEqual(app.names(), ["first.pdf", "second.pdf"]);
});

test("OfflineStatusBarPersistsAndAnnouncesEachTransitionOnce", async () => {
  let stateListener = null;
  const preloadCalls = [];
  const f = pdfJsAssetFixture(() => false, url => pdfJsStub(url));
  const app = mount({}, {}, {
    isDesktop: false,
    preloadEngine: () => {
      preloadCalls.push(1);
      return Promise.resolve();
    },
    subscribeEngineState: cb => {
      stateListener = cb;
      cb("loading");
      return () => { stateListener = null; };
    },
    inspectBrowserFiles: f.backend.inspectBrowserFiles,
  });

  await flush(10);
  assert.ok(stateListener, "subscribeEngineState was not registered");
  assert.match(app.text(), /오프라인 변환 엔진 준비 중/);

  // Queue a file while loading: the status bar must stay visible in file-queue view too.
  app.webDrop([file("queued.pdf", 1)]);
  await flush(20);
  assert.deepEqual(app.names(), ["queued.pdf"]);
  assert.match(app.text(), /오프라인 변환 엔진 준비 중/);

  // Only one persistent announcement and retry action, even with a queue.
  stateListener("error");
  assert.equal(app.text().match(/오프라인 준비에 실패했습니다/g)?.length, 1);
  assert.doesNotMatch(app.text(), /오프라인 준비 실패/);
  assert.equal(app.text().match(/다시 시도/g)?.length, 1);
  const prevCalls = preloadCalls.length;
  app.click("오프라인 준비 다시 시도");
  assert.equal(preloadCalls.length, prevCalls + 1);
  stateListener("loading");
  assert.doesNotMatch(app.text(), /오프라인 준비에 실패했습니다|다시 시도/);
  stateListener("ready");
  assert.equal(app.text().match(/오프라인 변환 준비 완료/g)?.length, 1);
  assert.deepEqual(app.names(), ["queued.pdf"]);
});

test("PreviewModalAndStandaloneLayoutContracts", () => {
  const appSrc = readFileSync(join(__dirname, "../src/App.tsx"), "utf8");
  const previewSrc = readFileSync(join(__dirname, "../src/PdfPreview.tsx"), "utf8");
  const docsIndex = readFileSync(join(__dirname, "../../docs/index.html"), "utf8");

  // Preview dialog explicitly overrides sm:max-w-sm in both standalone and embed modes.
  assert.match(appSrc, /sm:max-w-\[1200px\]/);
  assert.match(appSrc, /sm:max-w-none/);

  // Standalone web mode is top-aligned and wider (860px) while desktop stays 720px.
  assert.match(appSrc, /isStandaloneWeb \? "max-w-\[860px\]" : "max-w-\[720px\]"/);
  assert.match(appSrc, /justify-start pt-4 pb-3/);

  // PdfPreview adapts to container width via ResizeObserver and supports zoom & scroll sync.
  assert.doesNotMatch(previewSrc, /width=\{380\}/);
  assert.match(previewSrc, /ResizeObserver/);
  assert.match(previewSrc, /스크롤 동기화/);
  assert.match(previewSrc, /handlePaneScroll/);

  // Embed frame hides outer chrome during expanded preview and wires engine status sync.
  assert.match(docsIndex, /\.app-embed-frame\.is-preview-expanded \.app-embed-bar,\s*\.app-embed-frame\.is-preview-expanded \.app-embed-trust\s*\{\s*display:\s*none;/);
  assert.match(docsIndex, /id="embed-engine-status"/);
  assert.match(docsIndex, /edupdf-engine-state/);
  assert.match(docsIndex, /edupdf-engine-retry/);
  assert.match(docsIndex, /edupdf-embed-preview-close/);
});

test("WebPreviewReusesOnlyTheSameOrderedInputsAndRequestedBudget", async () => {
  const f = await compressionFixture();
  const a = await f.add(file("same.pdf", 1));
  const b = await f.add(file("same.pdf", 2));
  f.client.mergeInputs = async () => ({ pdfBytes: Uint8Array.of(0) });
  await f.backend.createPreview([a,b], 100);
  await f.backend.cleanupPreview();
  const saved = await f.backend.compressAndMerge([a,b], "out.pdf", 100);
  assert.equal(f.calls(), 1, "should save the actual preview");
  assert.equal(saved.outputPath, "out.pdf");
  await f.backend.openOrSaveOutput("out.pdf");
  assert.deepEqual(f.downloads, [1]);
  await f.backend.createPreview([a,b], 100);
  await f.backend.compressAndMerge([b,a], "out.pdf", 100);
  assert.equal(f.calls(), 3);
  await f.backend.openOrSaveOutput("out.pdf");
  assert.deepEqual(f.downloads, [1,2]);
  await f.backend.createPreview([a], 100);
  await f.backend.compressAndMerge([a], "out.pdf", 99);
  assert.equal(f.calls(), 5);
  await f.backend.createPreview([a], 100);
  await f.backend.compressAndMerge([b], "out.pdf", 100);
  assert.equal(f.calls(), 7);
  await f.backend.createPreview([a], 100);
  await f.backend.cancelCompression();
  await f.compress(a);
  assert.equal(f.calls(), 9);
  await f.backend.createPreview([a], 100);
  f.backend.disposeInputs([a]);
  await assert.rejects(f.compress(a), /입력 파일/);
});

test("WebPreviewOverBudgetDoesNotBypassRasterOrBecomeFinal", async () => {
  const f = await compressionFixture();
  const a = await f.add(file("same.pdf", 1));
  f.client.mergeInputs = async () => ({ pdfBytes: Uint8Array.of(0) });
  let calls = 0;
  f.client.compressInputs = async () => {
    calls++;
    return {pdfBytes:new Uint8Array(120),result:{pageCount:1,compressedSize:120,
      originalSize:200,targetBytes:100,needsRasterFallback:true}};
  };
  await f.backend.createPreview([a], 100);
  await f.backend.cleanupPreview();
  const result = await f.compress(a);
  assert.equal(calls, 2);
  assert.equal(result.needsRasterFallback, true);
});

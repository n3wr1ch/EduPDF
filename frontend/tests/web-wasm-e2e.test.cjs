const assert = require("node:assert/strict");
const { existsSync, readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { Worker } = require("node:worker_threads");
const ts = require("typescript");

function createPNG(width, height, seed) {
  const { deflateSync } = require("node:zlib");
  function crc32(buf) {
    let crc = 0xffffffff;
    for (let i = 0; i < buf.length; i++) {
      crc ^= buf[i];
      for (let b = 0; b < 8; b++) {
        crc = (crc >>> 1) ^ (crc & 1 ? 0xedb88320 : 0);
      }
    }
    return (crc ^ 0xffffffff) >>> 0;
  }
  function chunk(type, data) {
    const out = Buffer.alloc(12 + data.length);
    out.writeUInt32BE(data.length, 0);
    out.write(type, 4, 4, "ascii");
    data.copy(out, 8);
    out.writeUInt32BE(crc32(out.subarray(4, 8 + data.length)), 8 + data.length);
    return out;
  }

  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 2; // RGB

  const rowStride = 1 + width * 3;
  const raw = Buffer.alloc(rowStride * height);
  for (let y = 0; y < height; y++) {
    const rowOff = y * rowStride;
    raw[rowOff] = 0; // filter None
    for (let x = 0; x < width; x++) {
      const px = rowOff + 1 + x * 3;
      raw[px] = (x * 3 + seed) & 0xff;
      raw[px + 1] = (y * 5 + seed * 2) & 0xff;
      raw[px + 2] = ((x + y) * 2 + seed) & 0xff;
    }
  }

  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk("IHDR", ihdr),
    chunk("IDAT", deflateSync(raw)),
    chunk("IEND", Buffer.alloc(0)),
  ]);
}

const workerScript = `
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { gunzipSync } = require("node:zlib");
const { parentPort, workerData } = require("node:worker_threads");
const { compileFunction } = require("node:vm");

// Provide browser-compatible process stubs for wasm_exec.js on Windows Node.
for (const fn of ["getuid", "getgid", "geteuid", "getegid"]) {
  if (typeof process[fn] !== "function") process[fn] = () => -1;
}

(async () => {
  try {
    const buildDir = workerData.buildDir;
    const jpegliMod = {};
    compileFunction(workerData.jpegliCode, ["require", "exports"])(() => ({}), jpegliMod);

    const jpegliBytes = gunzipSync(readFileSync(join(buildDir, "jpegli.wasm.gz")));
    const jpegliModule = await WebAssembly.compile(jpegliBytes);
    const jpegliExports = await jpegliMod.instantiateJpegli(jpegliModule);

    let externalEncodeCalls = 0;
    globalThis.__edupdfEncodeJPEGAsync = async (rgba, width, height, quality) => {
      externalEncodeCalls++;
      return jpegliMod.encodeRGBAWithExports(jpegliExports, rgba, width, height, quality);
    };

    const execCode = readFileSync(join(buildDir, "wasm_exec.js"), "utf8");
    (0, eval)(execCode);
    const go = new globalThis.Go();

    const readyPromise = new Promise((resolve) => {
      globalThis.__edupdfWasmReady = resolve;
    });
    const edupdfBytes = gunzipSync(readFileSync(join(buildDir, "edupdf.wasm.gz")));
    const { instance } = await WebAssembly.instantiate(edupdfBytes, go.importObject);
    void go.run(instance);
    await readyPromise;

    const api = globalThis.__edupdfWasm;
    const png1 = new Uint8Array(workerData.png1);
    const png2 = new Uint8Array(workerData.png2);

    const imgInfo = await api.inspectFile("scan1.png", png1);
    const progressEvents = [];
    const compressed = await api.compressInputs(
      [{ name: "scan1.png", data: png1 }, { name: "scan2.png", data: png2 }],
      9_961_472,
      (pct, msg) => progressEvents.push({ pct, msg }),
    );
    const pdfInfo = await api.inspectFile("out.pdf", compressed.pdfBytes);
    const plan = await api.planRasterPages(compressed.pdfBytes, 1000);
    const heap = api.getHeapStats();

    parentPort.postMessage({
      ok: true,
      imgInfo,
      result: compressed.result,
      pdfHeader: Buffer.from(compressed.pdfBytes.subarray(0, 5)).toString("ascii"),
      pdfLen: compressed.pdfBytes.byteLength,
      pdfInfo,
      plan,
      progressStart: progressEvents.slice(0, 2),
      externalEncodeCalls,
      heap,
    });
  } catch (err) {
    parentPort.postMessage({ ok: false, error: err && err.stack ? err.stack : String(err) });
  }
})();
`;

test("GoWasmEndToEndInspectMergeCompressWithJpegliHook", async () => {
  const png1 = createPNG(160, 120, 1);
  const png2 = createPNG(140, 180, 9);
  const jpegliSrc = readFileSync(join(__dirname, "../src/lib/web/jpegliWasm.ts"), "utf8");
  const { outputText: jpegliCode } = ts.transpileModule(jpegliSrc, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  });

  const buildDir = join(__dirname, "../../build/wasm");
  const docsDir = join(__dirname, "../../docs/app/wasm");
  const wasmDir = existsSync(join(buildDir, "edupdf.wasm.gz")) ? buildDir : docsDir;
  const outcome = await new Promise((resolve, reject) => {
    const worker = new Worker(workerScript, {
      eval: true,
      workerData: {
        buildDir: wasmDir,
        jpegliCode,
        png1,
        png2,
      },
    });
    worker.on("message", async (msg) => {
      await worker.terminate();
      resolve(msg);
    });
    worker.on("error", async (err) => {
      await worker.terminate();
      reject(err);
    });
  });

  assert.equal(outcome.ok, true, outcome.error);
  assert.equal(outcome.imgInfo.kind, "image");
  assert.equal(outcome.imgInfo.pageCount, 1);
  assert.equal(outcome.pdfHeader, "%PDF-");
  assert.ok(outcome.pdfLen > 200);
  assert.equal(outcome.result.pageCount, 2);
  assert.equal(outcome.result.engine, "go-wasm");
  assert.equal(outcome.pdfInfo.kind, "pdf");
  assert.equal(outcome.pdfInfo.pageCount, 2);
  assert.equal(outcome.plan.pageCount, 2);
  assert.deepEqual(outcome.progressStart.map(({pct}) => pct), [10, 12]);
  assert.match(outcome.progressStart[0].msg, /병합 중/);
  assert.match(outcome.progressStart[1].msg, /병합 완료/);
  assert.ok(outcome.externalEncodeCalls >= 2, `expected >=2 external jpegli calls, got ${outcome.externalEncodeCalls}`);
  assert.ok(outcome.heap.sys > 0);
});

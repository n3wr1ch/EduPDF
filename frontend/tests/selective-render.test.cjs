const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { compileFunction } = require("node:vm");
const ts = require("typescript");

const src = readFileSync(join(__dirname, "../src/lib/rasterFallback.ts"), "utf8");
// The production worker URL is module-relative. Supply a module origin in this CommonJS fixture.
const { outputText } = ts.transpileModule(src.replace(/import\.meta\.url/g, '"https://local.test/raster.js"'), {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
});
const loadRaster = compileFunction(outputText, ["require", "exports", "document"]);

function documentFixture(jpegSize = () => 25, failPage = 0) {
  const requested = [], cleaned = [], qualities = [], dpi = [], canvases = [];
  let taskDestroyed = 0, docDestroyed = 0;
  const document = {
    baseURI: "https://local.test/",
    createElement() {
      const canvas = {
        getContext: () => ({ fillRect() {} }),
        toDataURL(type, quality) {
          assert.equal(type, "image/jpeg");
          qualities.push(quality);
          return "data:image/jpeg;base64," + Buffer.alloc(jpegSize(qualities.length), qualities.length).toString("base64");
        },
      };
      canvases.push(canvas);
      return canvas;
    },
  };
  const pdfDoc = {
    numPages: 4,
    async getPage(n) {
      requested.push(n);
      return {
        getViewport({ scale }) { return { width: (72 + n) * scale, height: 144 * scale }; },
        render({ viewport }) {
          dpi.push(Math.round(viewport.height / 2));
          return { promise: n === failPage ? Promise.reject(Error("render failure")) : Promise.resolve() };
        },
        cleanup() { cleaned.push(n); },
      };
    },
    // rasterFallback destroys an opened document and then its loading task.
    async destroy() { docDestroyed++; },
  };
  const pdfjs = {
    GlobalWorkerOptions: {},
    getDocument: () => ({ promise: Promise.resolve(pdfDoc), async destroy() { taskDestroyed++; } }),
  };
  const raster = {};
  loadRaster(() => ({ pdfjs }), raster, document);
  function verifyCleanup() {
    assert.equal(docDestroyed, 1);
    assert.equal(taskDestroyed, 1);
    assert.deepEqual(cleaned, requested);
    assert.ok(canvases.every(canvas => canvas.width === 0 && canvas.height === 0));
  }
  return { raster, requested, dpi, qualities, verifyCleanup };
}

test("RasterFallbackModuleLoadsInCommonJsHarness", () => {
  const raster = {};
  const pdfjs = { GlobalWorkerOptions: {} };
  assert.doesNotThrow(() => loadRaster(() => ({ pdfjs }), raster, { baseURI: "https://local.test/" }));
  // assetBase follows document.baseURI; the worker stays module-relative.
  assert.equal(raster.pdfDocumentOptions.cMapUrl, "https://local.test/pdfjs-cmaps/");
  assert.equal(raster.pdfDocumentOptions.standardFontDataUrl, "https://local.test/pdfjs-standard-fonts/");
  assert.equal(raster.pdfDocumentOptions.wasmUrl, "https://local.test/pdfjs-wasm/");
  assert.equal(pdfjs.GlobalWorkerOptions.workerSrc, "https://local.test/pdfjs-dist/build/pdf.worker.min.mjs");
});

test("SelectedPagesUseOriginalNumbersAndPointDimensions", async () => {
  const { raster, requested, dpi, qualities, verifyCleanup } = documentFixture();
  const messages = [];
  const result = await raster.rasterizeSelectedPages("snapshot", [2, 4], 4, 100, (_, message) => messages.push(message));
  assert.deepEqual(requested, [2, 4]);
  assert.deepEqual(result.pageNumbers, [2, 4]);
  assert.deepEqual(result.pageDims, [{ widthPt: 74, heightPt: 144 }, { widthPt: 76, heightPt: 144 }]);
  assert.deepEqual(dpi, [150, 150]);
  assert.deepEqual(qualities, [0.72, 0.72]);
  assert.equal(result.pages.length, 2);
  assert.equal(result.estimatedBytes, 50);
  assert.equal(result.overTarget, false);
  for (const number of requested) assert.ok(messages.some(m => m.includes("원본 " + number + "쪽")));
  verifyCleanup();
});

test("SelectedPagesRequireExpectedPageCountAndReleaseOnErrors", async () => {
  const mismatch = documentFixture();
  await assert.rejects(mismatch.raster.rasterizeSelectedPages("snapshot", [2], 3, 100), /페이지 수 불일치/);
  assert.deepEqual(mismatch.requested, []);
  mismatch.verifyCleanup();
  const failed = documentFixture(undefined, 4);
  await assert.rejects(failed.raster.rasterizeSelectedPages("snapshot", [2, 4], 4, 100), /render failure/);
  failed.verifyCleanup();
});

test("SelectedPagesReserveHeadroomAndLimitQualityLoss", async () => {
  const retry = documentFixture(attempt => attempt === 1 ? 95 : 90);
  const below = await retry.raster.rasterizeSelectedPages("snapshot", [2], 4, 100);
  assert.deepEqual(retry.requested, [2, 2]); // 95 bytes fits 100 but exceeds the 92-byte safety margin.
  assert.equal(below.estimatedBytes, 90);
  assert.equal(below.overTarget, false);
  retry.verifyCleanup();

  const exhausted = documentFixture(() => 1000);
  const above = await exhausted.raster.rasterizeSelectedPages("snapshot", [4], 4, 100);
  assert.deepEqual(exhausted.dpi, [150, 96, 96]);
  assert.equal(exhausted.qualities.at(-1), 0.4);
  assert.equal(above.overTarget, true);
  assert.equal(above.estimatedBytes, 1000);
  assert.equal(above.pages.length, 1);
  exhausted.verifyCleanup();
});

test("FullRasterKeepsOriginalProgressAndQuality", async () => {
  const { raster, requested, dpi, qualities, verifyCleanup } = documentFixture();
  const progress = [];
  const result = await raster.rasterizePdfToJpegs("snapshot", 100, percent => progress.push(percent));
  assert.deepEqual(requested, [1, 2, 3, 4]);
  assert.deepEqual(dpi, Array(4).fill(120));
  assert.deepEqual(qualities, Array(4).fill(0.68));
  assert.deepEqual(progress, [10, 20, 24, 29, 33]);
  assert.equal(result.overTarget, false);
  verifyCleanup();
});

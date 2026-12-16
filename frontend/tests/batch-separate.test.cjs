const assert = require("node:assert/strict");
const { execFileSync } = require("node:child_process");
const { mkdtempSync, readFileSync, rmSync, writeFileSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { join } = require("node:path");
const test = require("node:test");
const { compileFunction } = require("node:vm");
const ts = require("typescript");

function loadTsModule(relPath, localModules = {}) {
  const src = readFileSync(join(__dirname, relPath), "utf8");
  const { outputText } = ts.transpileModule(src, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  });
  const exportsObj = {};
  const moduleObj = { exports: exportsObj };
  const fn = compileFunction(outputText, ["require", "exports", "module"]);
  fn(
    (specifier) => {
      if (Object.prototype.hasOwnProperty.call(localModules, specifier)) {
        return localModules[specifier];
      }
      return require(specifier);
    },
    exportsObj,
    moduleObj,
  );
  return moduleObj.exports;
}

const batchBudget = loadTsModule("../src/lib/batchBudget.ts");
const zipStore = loadTsModule("../src/lib/zipStore.ts");
const batchRunner = loadTsModule("../src/lib/batchRunner.ts", { "./batchBudget": batchBudget });

const KB = 1024;
const MB = 1024 * 1024;

function makeItem(id, name, size, kind = "pdf", pageCount = 4) {
  return { id, path: `/in/${id}/${name}`, name, size, pageCount, kind };
}

function createFakeRasterizer(overrides = {}) {
  const calls = { selective: [], full: [] };
  return {
    calls,
    rasterizer: {
      async rasterizeSelectedPages(pdfUrl, pageNumbers, expectedPageCount, budgetBytes, onProgress, targetLabel, options) {
        calls.selective.push({ pdfUrl, pageNumbers, expectedPageCount, budgetBytes, targetLabel, options });
        if (overrides.rasterizeSelectedPages) {
          return overrides.rasterizeSelectedPages(pdfUrl, pageNumbers, expectedPageCount, budgetBytes, onProgress, targetLabel, options);
        }
        onProgress?.(50, "선별 렌더");
        return {
          pageNumbers,
          pages: pageNumbers.map(() => "data:image/jpeg;base64,AA=="),
          pageDims: pageNumbers.map(() => ({ widthPt: 595, heightPt: 842 })),
          estimatedBytes: Math.floor(budgetBytes * 0.8),
          overTarget: false,
        };
      },
      async rasterizePdfToJpegs(pdfUrl, targetBytes, onProgress, targetLabel, options) {
        calls.full.push({ pdfUrl, targetBytes, targetLabel, options });
        if (overrides.rasterizePdfToJpegs) {
          return overrides.rasterizePdfToJpegs(pdfUrl, targetBytes, onProgress, targetLabel, options);
        }
        onProgress?.(50, "전체 렌더");
        return {
          pages: ["data:image/jpeg;base64,AA=="],
          pageDims: [{ widthPt: 595, heightPt: 842 }],
          estimatedBytes: Math.floor(targetBytes * 0.85),
          overTarget: false,
        };
      },
    },
  };
}

function parseZipBuffer(buf) {
  const view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
  const decoder = new TextDecoder("utf-8", { fatal: true });
  assert.ok(buf.byteLength >= 22, "ZIP must contain at least a 22-byte EOCD");

  const eocdOffset = buf.byteLength - 22;
  assert.equal(view.getUint32(eocdOffset, true), 0x06054b50, "EOCD signature");
  const diskEntries = view.getUint16(eocdOffset + 8, true);
  const totalEntries = view.getUint16(eocdOffset + 10, true);
  const centralSize = view.getUint32(eocdOffset + 12, true);
  const centralOffset = view.getUint32(eocdOffset + 16, true);
  assert.equal(diskEntries, totalEntries);
  assert.equal(centralOffset + centralSize, eocdOffset);

  const entries = [];
  let cursor = centralOffset;
  for (let i = 0; i < totalEntries; i++) {
    assert.equal(view.getUint32(cursor, true), 0x02014b50, "central header signature");
    const cdFlag = view.getUint16(cursor + 8, true);
    const cdMethod = view.getUint16(cursor + 10, true);
    const cdCrc = view.getUint32(cursor + 16, true);
    const cdCompSize = view.getUint32(cursor + 20, true);
    const cdUncompSize = view.getUint32(cursor + 24, true);
    const cdNameLen = view.getUint16(cursor + 28, true);
    const cdExtraLen = view.getUint16(cursor + 30, true);
    const cdCommentLen = view.getUint16(cursor + 32, true);
    const localOffset = view.getUint32(cursor + 42, true);
    const cdName = decoder.decode(buf.subarray(cursor + 46, cursor + 46 + cdNameLen));
    cursor += 46 + cdNameLen + cdExtraLen + cdCommentLen;

    assert.equal(view.getUint32(localOffset, true), 0x04034b50, "local header signature");
    const lfFlag = view.getUint16(localOffset + 6, true);
    const lfMethod = view.getUint16(localOffset + 8, true);
    const lfCrc = view.getUint32(localOffset + 14, true);
    const lfCompSize = view.getUint32(localOffset + 18, true);
    const lfUncompSize = view.getUint32(localOffset + 22, true);
    const lfNameLen = view.getUint16(localOffset + 26, true);
    const lfExtraLen = view.getUint16(localOffset + 28, true);
    const lfName = decoder.decode(buf.subarray(localOffset + 30, localOffset + 30 + lfNameLen));
    const dataStart = localOffset + 30 + lfNameLen + lfExtraLen;
    const data = buf.slice(dataStart, dataStart + lfCompSize);

    assert.equal(lfFlag, cdFlag);
    assert.equal(lfMethod, 0);
    assert.equal(cdMethod, 0);
    assert.equal(lfCrc, cdCrc);
    assert.equal(lfCompSize, lfUncompSize);
    assert.equal(lfCompSize, cdCompSize);
    assert.equal(lfUncompSize, cdUncompSize);
    assert.equal(lfName, cdName);

    entries.push({ name: cdName, flag: cdFlag, crc: cdCrc, bytes: data });
  }
  assert.equal(cursor, eocdOffset);
  return entries;
}

test("planBatchOutputNames preserves PDFs, converts images, sanitizes, and avoids future collisions", () => {
  assert.deepEqual(
    batchBudget.planBatchOutputNames([
      { name: "1. 기안서.pdf" },
      { name: "REPORT.PDF" },
      { name: "현장사진.JPG" },
      { name: "scan.png" },
      { name: "2026.04.증빙.webp" },
      { name: "1. 기안서" },
    ]),
    [
      "1. 기안서.pdf",
      "REPORT.pdf",
      "현장사진.pdf",
      "scan.pdf",
      "2026.04.증빙.pdf",
      "1. 기안서 (2).pdf",
    ],
  );

  assert.deepEqual(
    batchBudget.planBatchOutputNames([
      { name: "a.pdf" },
      { name: "a.pdf" },
      { name: "a (2).pdf" },
    ]),
    ["a.pdf", "a (3).pdf", "a (2).pdf"],
  );

  assert.deepEqual(
    batchBudget.planBatchOutputNames([
      { name: "foo.pdf" },
      { name: "FOO.PDF" },
      { name: "Foo.jpeg" },
      { name: "foo (2).png" },
    ]),
    ["foo.pdf", "FOO (3).pdf", "Foo (4).pdf", "foo (2).pdf"],
  );

  assert.deepEqual(
    batchBudget.planBatchOutputNames([
      { name: 'dir/sub\\bad:name*?"<>|.jpg' },
      { name: "   ...   " },
      { name: ".pdf" },
      { name: "trailing... .pdf" },
    ]),
    [
      "dir_sub_bad_name______.pdf",
      "문서.pdf",
      "문서 (2).pdf",
      "trailing.pdf",
    ],
  );
});

test("orderIndicesForNativePass sorts ascending and stays stable on ties", () => {
  const order = batchBudget.orderIndicesForNativePass([
    { size: 500 },
    { size: 100 },
    { size: 500 },
    { size: 100 },
    { size: 300 },
  ]);
  assert.deepEqual(order, [1, 3, 4, 0, 2]);
});

test("allocateNativeBudget protects small files, shares slack when under budget, and respects floor", () => {
  const underBudget = batchBudget.allocateNativeBudget({
    itemSize: 2 * MB,
    remainingBudget: 9 * MB,
    remainingOriginalSum: 6 * MB,
    remainingCount: 3,
  });
  assert.equal(underBudget, 3 * MB);

  const smallProtected = batchBudget.allocateNativeBudget({
    itemSize: 200 * KB,
    remainingBudget: 9.5 * MB,
    remainingOriginalSum: 20.2 * MB,
    remainingCount: 3,
  });
  assert.equal(smallProtected, 200 * KB);

  const lastItem = batchBudget.allocateNativeBudget({
    itemSize: 8 * MB,
    remainingBudget: 4.5 * MB,
    remainingOriginalSum: 8 * MB,
    remainingCount: 1,
  });
  assert.equal(lastItem, 4.5 * MB);

  const cramped = batchBudget.allocateNativeBudget({
    itemSize: 1 * MB,
    remainingBudget: 100 * KB,
    remainingOriginalSum: 5 * MB,
    remainingCount: 5,
  });
  assert.equal(cramped, batchBudget.MIN_FILE_FLOOR_BYTES);
});

test("planOverflowRasterOrder and allocateRasterBudgetForItem prioritize pending then heavy files", () => {
  const states = [
    { index: 0, currentSize: 180 * KB, originalSize: 180 * KB, pageCount: 2, pendingCandidate: false },
    { index: 1, currentSize: 3 * MB, originalSize: 6 * MB, pageCount: 10, pendingCandidate: true },
    { index: 2, currentSize: 5 * MB, originalSize: 10 * MB, pageCount: 12, pendingCandidate: true },
    { index: 3, currentSize: 2 * MB, originalSize: 3 * MB, pageCount: 5, pendingCandidate: false },
  ];

  assert.deepEqual(batchBudget.planOverflowRasterOrder(states, 12 * MB), []);
  assert.deepEqual(batchBudget.planOverflowRasterOrder(states, 9 * MB), [2, 1, 3]);

  const split = batchBudget.allocateRasterBudgetForItem({
    itemCurrentSize: 6 * MB,
    remainingGroupCurrentSum: 12 * MB,
    totalCurrentSize: 12 * MB,
    totalTargetBytes: 10 * MB,
    remainingGroupCount: 2,
  });
  assert.equal(split.safeTargetBytes, 5 * MB);
  assert.equal(split.rasterTargetBytes, Math.floor(5 * MB * 0.92));

  const last = batchBudget.allocateRasterBudgetForItem({
    itemCurrentSize: 5 * MB,
    remainingGroupCurrentSum: 5 * MB,
    totalCurrentSize: 11 * MB,
    totalTargetBytes: 10 * MB,
    remainingGroupCount: 1,
  });
  assert.equal(last.safeTargetBytes, 4 * MB);
  assert.equal(last.rasterTargetBytes, Math.floor(4 * MB * 0.92));
});

test("runSeparateBatchCompression: total already under limit skips raster and preserves input order", async () => {
  const files = [
    makeItem("f1", "큰문서.pdf", 4 * MB, "pdf", 6),
    makeItem("f2", "작은문서.pdf", 1 * MB, "pdf", 2),
    makeItem("f3", "사진.jpg", 2 * MB, "image", 1),
  ];
  const compressCalls = [];
  const committed = [];
  const discarded = [];
  const { rasterizer, calls: rasterCalls } = createFakeRasterizer();

  const result = await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        compressCalls.push({ inputPath, savePath, targetBytes });
        const item = files.find((f) => f.path === inputPath);
        return {
          outputPath: savePath,
          originalSize: item.size,
          compressedSize: Math.floor(item.size * 0.8),
          targetBytes,
          pageCount: item.pageCount,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { throw new Error("should not plan raster"); },
      async prepareMergedForRaster() { throw new Error("should not prepare raster"); },
      async saveSelectiveRasterPDF() { throw new Error("should not save selective"); },
      async saveRasterizedPDF() { throw new Error("should not save full raster"); },
      async commitCandidate(savePath) { committed.push(savePath); },
      async discardCandidate(savePath) { discarded.push(savePath); },
    },
    rasterizer,
  });

  assert.deepEqual(
    compressCalls.map((c) => c.savePath),
    ["/out/작은문서.pdf", "/out/사진.pdf", "/out/큰문서.pdf"],
  );
  assert.deepEqual(committed, []);
  assert.deepEqual(discarded, []);
  assert.equal(rasterCalls.selective.length, 0);
  assert.equal(rasterCalls.full.length, 0);
  assert.deepEqual(result.items.map((i) => i.outputName), ["큰문서.pdf", "작은문서.pdf", "사진.pdf"]);
  assert.equal(result.totalOriginalSize, 7 * MB);
  assert.equal(result.totalCompressedSize, Math.floor(4 * MB * 0.8) + Math.floor(1 * MB * 0.8) + Math.floor(2 * MB * 0.8));
  assert.equal(result.totalPages, 9);
  assert.ok(result.items.every((i) => i.usedRasterFallback === false));
});

test("runSeparateBatchCompression: small text PDF is protected and surplus redistributes to large photo PDFs", async () => {
  const files = [
    makeItem("photo1", "현장사진1.pdf", 10 * MB, "pdf", 10),
    makeItem("text1", "기안서.pdf", 200 * KB, "pdf", 3),
    makeItem("photo2", "현장사진2.pdf", 10 * MB, "pdf", 10),
  ];
  const budgets = new Map();
  const { rasterizer, calls: rasterCalls } = createFakeRasterizer();

  const result = await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        budgets.set(savePath, targetBytes);
        const item = files.find((f) => f.path === inputPath);
        const compressedSize = item.id === "text1" ? 180 * KB : Math.min(item.size, targetBytes - 200 * KB);
        return {
          outputPath: savePath,
          originalSize: item.size,
          compressedSize,
          targetBytes,
          pageCount: item.pageCount,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { return null; },
      async prepareMergedForRaster() { return "blob:src"; },
      async saveSelectiveRasterPDF() { return { saved: false }; },
      async saveRasterizedPDF() { throw new Error("unexpected"); },
      async commitCandidate() {},
      async discardCandidate() {},
    },
    rasterizer,
  });

  assert.equal(budgets.get("/out/기안서.pdf"), 200 * KB);
  assert.ok(budgets.get("/out/현장사진1.pdf") > 4.5 * MB);
  assert.ok(budgets.get("/out/현장사진2.pdf") > budgets.get("/out/현장사진1.pdf"));
  assert.ok(result.totalCompressedSize <= 9.5 * MB);
  assert.equal(rasterCalls.selective.length, 0);
  assert.equal(rasterCalls.full.length, 0);
});

test("runSeparateBatchCompression: irreducible pending text PDF is committed with zero raster when photo PDF absorbs difference", async () => {
  const files = [
    makeItem("vec", "도면벡터.pdf", 4 * MB, "pdf", 5),
    makeItem("photo", "사진첩.pdf", 12 * MB, "pdf", 20),
  ];
  const committed = [];
  const { rasterizer, calls: rasterCalls } = createFakeRasterizer();

  const result = await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        const item = files.find((f) => f.path === inputPath);
        if (item.id === "vec") {
          return {
            outputPath: savePath,
            originalSize: item.size,
            compressedSize: 3.8 * MB,
            targetBytes,
            pageCount: item.pageCount,
            needsRasterFallback: true,
          };
        }
        return {
          outputPath: savePath,
          originalSize: item.size,
          compressedSize: 5.0 * MB,
          targetBytes,
          pageCount: item.pageCount,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { throw new Error("raster must not run when total fits"); },
      async prepareMergedForRaster() { throw new Error("raster must not run when total fits"); },
      async saveSelectiveRasterPDF() { throw new Error("raster must not run when total fits"); },
      async saveRasterizedPDF() { throw new Error("raster must not run when total fits"); },
      async commitCandidate(savePath) { committed.push(savePath); },
      async discardCandidate() { throw new Error("should not discard"); },
    },
    rasterizer,
  });

  assert.deepEqual(committed, ["/out/도면벡터.pdf"]);
  assert.equal(rasterCalls.selective.length, 0);
  assert.equal(rasterCalls.full.length, 0);
  assert.equal(result.totalCompressedSize, 8.8 * MB);
  assert.equal(result.items[0].usedRasterFallback, false);
  assert.equal(result.items[1].usedRasterFallback, false);
});

test("runSeparateBatchCompression: Stage 2 selectively rasterizes heaviest file, stops early once under budget, and commits remaining pending", async () => {
  const files = [
    makeItem("small", "표지.pdf", 150 * KB, "pdf", 1),
    makeItem("heavy1", "화보1.pdf", 10 * MB, "pdf", 10),
    makeItem("heavy2", "화보2.pdf", 9 * MB, "pdf", 8),
  ];
  const committed = [];
  const { rasterizer, calls: rasterCalls } = createFakeRasterizer();

  const result = await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    usedSubfolder: true,
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        const item = files.find((f) => f.path === inputPath);
        if (item.id === "small") {
          return { outputPath: savePath, originalSize: item.size, compressedSize: 150 * KB, targetBytes, pageCount: 1, needsRasterFallback: false };
        }
        if (item.id === "heavy1") {
          return { outputPath: savePath, originalSize: item.size, compressedSize: 6.5 * MB, targetBytes, pageCount: 10, needsRasterFallback: true };
        }
        return { outputPath: savePath, originalSize: item.size, compressedSize: 5.0 * MB, targetBytes, pageCount: 8, needsRasterFallback: true };
      },
      async planRasterPages(savePath, targetBytes) {
        assert.equal(savePath, "/out/화보1.pdf");
        return { mode: "selective", pages: [2, 5, 9], pageCount: 10, pageBudgetBytes: Math.floor(targetBytes * 0.6) };
      },
      async prepareMergedForRaster(paths) {
        assert.deepEqual(paths, [files[1].path]);
        return "blob:heavy1";
      },
      async saveSelectiveRasterPDF(_raster, savePath, targetBytes) {
        return {
          saved: true,
          result: {
            outputPath: savePath,
            originalSize: 10 * MB,
            compressedSize: 3.5 * MB,
            targetBytes,
            pageCount: 10,
            needsRasterFallback: false,
          },
        };
      },
      async saveRasterizedPDF() { throw new Error("selective succeeded; full raster not needed"); },
      async commitCandidate(savePath) { committed.push(savePath); },
      async discardCandidate() { throw new Error("should not discard"); },
    },
    rasterizer,
  });

  assert.equal(result.usedSubfolder, true);
  assert.equal(rasterCalls.selective.length, 1);
  assert.equal(rasterCalls.full.length, 0);
  assert.deepEqual(committed, ["/out/화보2.pdf"]);
  assert.equal(result.totalCompressedSize, 150 * KB + 3.5 * MB + 5.0 * MB);
  assert.ok(result.totalCompressedSize <= 9.5 * MB);
  assert.equal(result.items[0].usedRasterFallback, false);
  assert.equal(result.items[1].usedRasterFallback, true);
  assert.equal(result.items[2].usedRasterFallback, false);
});

test("runSeparateBatchCompression: Stage 2 falls back to full raster when selective fails and re-compresses non-pending heavy file", async () => {
  const files = [
    makeItem("p1", "무거운1.pdf", 8 * MB, "pdf", 6),
    makeItem("p2", "무거운2.pdf", 8 * MB, "pdf", 6),
  ];
  const compressHistory = [];
  const { rasterizer, calls: rasterCalls } = createFakeRasterizer();

  const result = await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        compressHistory.push({ savePath, targetBytes });
        const item = files.find((f) => f.path === inputPath);
        if (item.id === "p1") {
          return { outputPath: savePath, originalSize: item.size, compressedSize: 5.5 * MB, targetBytes, pageCount: 6, needsRasterFallback: true };
        }
        const isSecondCall = compressHistory.filter((h) => h.savePath === savePath).length > 1;
        return {
          outputPath: savePath,
          originalSize: item.size,
          compressedSize: isSecondCall ? 4.2 * MB : 5.2 * MB,
          targetBytes,
          pageCount: 6,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() {
        return { mode: "selective", pages: [1, 2], pageCount: 6, pageBudgetBytes: 2 * MB };
      },
      async prepareMergedForRaster() { return "blob:p1"; },
      async saveSelectiveRasterPDF() { return { saved: false, reason: "still over target" }; },
      async saveRasterizedPDF(_raster, savePath, originalSize, targetBytes) {
        return {
          outputPath: savePath,
          originalSize,
          compressedSize: 5.0 * MB,
          targetBytes,
          pageCount: 6,
          needsRasterFallback: false,
        };
      },
      async commitCandidate() {},
      async discardCandidate() {},
    },
    rasterizer,
  });

  assert.equal(rasterCalls.selective.length, 1);
  assert.equal(rasterCalls.full.length, 1);
  assert.equal(compressHistory.filter((h) => h.savePath === "/out/무거운2.pdf").length, 2);
  assert.equal(result.totalCompressedSize, 9.2 * MB);
  assert.equal(result.items[0].usedRasterFallback, true);
  assert.equal(result.items[1].usedRasterFallback, false);
});

test("runSeparateBatchCompression: abort and errors clean up all pending candidates", async () => {
  const files = [
    makeItem("a", "파일A.pdf", 2 * MB),
    makeItem("b", "파일B.pdf", 5 * MB),
    makeItem("c", "파일C.pdf", 8 * MB),
  ];

  const ac = new AbortController();
  const discardedOnAbort = [];
  const { rasterizer } = createFakeRasterizer();

  await assert.rejects(
    batchRunner.runSeparateBatchCompression({
      files,
      outputDir: "/out",
      resolveOutputPath: (name) => `/out/${name}`,
      totalSafeBytes: 9.5 * MB,
      signal: ac.signal,
      backend: {
        async compressSingle(inputPath, savePath, targetBytes) {
          const item = files.find((f) => f.path === inputPath);
          if (item.id === "b") ac.abort();
          return {
            outputPath: savePath,
            originalSize: item.size,
            compressedSize: item.size,
            targetBytes,
            pageCount: 4,
            needsRasterFallback: true,
          };
        },
        async planRasterPages() { return null; },
        async prepareMergedForRaster() { return "blob:x"; },
        async saveSelectiveRasterPDF() { return { saved: false }; },
        async saveRasterizedPDF() { throw new Error("unexpected"); },
        async commitCandidate() { throw new Error("must not commit on abort"); },
        async discardCandidate(savePath) { discardedOnAbort.push(savePath); },
      },
      rasterizer,
    }),
    (err) => err instanceof Error && err.name === "AbortError",
  );
  assert.deepEqual(discardedOnAbort, ["/out/파일A.pdf", "/out/파일B.pdf"]);

  const discardedOnErr = [];
  await assert.rejects(
    batchRunner.runSeparateBatchCompression({
      files,
      outputDir: "/out",
      resolveOutputPath: (name) => `/out/${name}`,
      totalSafeBytes: 9.5 * MB,
      backend: {
        async compressSingle(inputPath, savePath, targetBytes) {
          const item = files.find((f) => f.path === inputPath);
          if (item.id === "c") throw new Error("disk full");
          return {
            outputPath: savePath,
            originalSize: item.size,
            compressedSize: item.size,
            targetBytes,
            pageCount: 4,
            needsRasterFallback: item.id === "a",
          };
        },
        async planRasterPages() { return null; },
        async prepareMergedForRaster() { return "blob:x"; },
        async saveSelectiveRasterPDF() { return { saved: false }; },
        async saveRasterizedPDF() { throw new Error("unexpected"); },
        async commitCandidate() {},
        async discardCandidate(savePath) { discardedOnErr.push(savePath); },
      },
      rasterizer,
    }),
    /disk full/,
  );
  assert.deepEqual(discardedOnErr, ["/out/파일A.pdf"]);
});

test("buildStoreZip generates standard UTF-8 ZIP with valid IEEE CRC-32 and Korean filenames", () => {
  const emptyZip = zipStore.buildStoreZip([]);
  assert.equal(emptyZip.byteLength, 22);
  assert.deepEqual(parseZipBuffer(emptyZip), []);

  const encoder = new TextEncoder();
  const checkVector = encoder.encode("123456789");
  const pdf1 = new Uint8Array([0x25, 0x50, 0x44, 0x46, 0x2d, 0x31, 0x2e, 0x37, 0x0a]);
  const pdf2 = new Uint8Array(4096);
  for (let i = 0; i < pdf2.length; i++) pdf2[i] = (i * 31 + 7) & 0xff;
  const zeroBytes = new Uint8Array(0);

  const archive = zipStore.buildStoreZip([
    { name: "crc-check.txt", bytes: checkVector },
    { name: "1. 기안서.pdf", bytes: pdf1 },
    { name: "현장사진.pdf", bytes: pdf2 },
    { name: "빈파일.pdf", bytes: zeroBytes },
  ]);

  const parsed = parseZipBuffer(archive);
  assert.equal(parsed.length, 4);
  assert.equal(parsed[0].name, "crc-check.txt");
  assert.equal(parsed[0].crc, 0xcbf43926);
  assert.equal(parsed[0].flag, 0x0800);
  assert.deepEqual(parsed[0].bytes, checkVector);

  assert.equal(parsed[1].name, "1. 기안서.pdf");
  assert.equal(parsed[1].flag, 0x0800);
  assert.deepEqual(parsed[1].bytes, pdf1);

  assert.equal(parsed[2].name, "현장사진.pdf");
  assert.equal(parsed[2].flag, 0x0800);
  assert.deepEqual(parsed[2].bytes, pdf2);

  assert.equal(parsed[3].name, "빈파일.pdf");
  assert.equal(parsed[3].crc, 0x00000000);
  assert.equal(parsed[3].bytes.byteLength, 0);

  if (process.platform === "win32") {
    const dir = mkdtempSync(join(tmpdir(), "edupdf-zip-"));
    try {
      const zipPath = join(dir, "bundle.zip");
      writeFileSync(zipPath, archive);
      const psScript = [
        "[Console]::OutputEncoding = [System.Text.Encoding]::UTF8",
        "Add-Type -AssemblyName System.IO.Compression.FileSystem",
        "$z = [System.IO.Compression.ZipFile]::OpenRead($env:EDUPDF_TEST_ZIP)",
        "try {",
        "  $z.Entries | ForEach-Object {",
        "    $s = $_.Open()",
        "    $ms = New-Object System.IO.MemoryStream",
        "    $s.CopyTo($ms)",
        "    $s.Dispose()",
        "    [PSCustomObject]@{ Name = $_.FullName; Len = $ms.Length; B64 = [Convert]::ToBase64String($ms.ToArray()) }",
        "    $ms.Dispose()",
        "  } | ConvertTo-Json -Compress",
        "} finally { $z.Dispose() }",
      ].join("; ");
      const raw = execFileSync(
        "powershell.exe",
        ["-NoProfile", "-NonInteractive", "-Command", psScript],
        { encoding: "utf8", env: { ...process.env, EDUPDF_TEST_ZIP: zipPath } },
      );
      const osEntries = JSON.parse(raw.trim());
      assert.equal(osEntries.length, 4);
      assert.deepEqual(
        osEntries.map((e) => e.Name),
        ["crc-check.txt", "1. 기안서.pdf", "현장사진.pdf", "빈파일.pdf"],
      );
      assert.deepEqual(Buffer.from(osEntries[1].B64, "base64"), Buffer.from(pdf1));
      assert.deepEqual(Buffer.from(osEntries[2].B64, "base64"), Buffer.from(pdf2));
      assert.equal(osEntries[3].Len, 0);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  }
});

const { mount } = require("./app-test-harness.cjs");

test("App UI separate mode compresses multiple files individually and previews per-file outcomes", async () => {
  const dirSelections = [];
  const batchPlans = [];
  const compressCalls = [];
  const previewCalls = [];
  const openedPaths = [];

  const app = mount({
    async SelectSaveDirectory() {
      dirSelections.push(true);
      return "C:\\Docs";
    },
    async PrepareBatchOutputDir(dir, inputPaths, outputNames) {
      batchPlans.push({ dir, inputPaths, outputNames });
      const subDir = `${dir}\\에듀PDF_최적화`;
      return {
        outputDir: subDir,
        outputPaths: outputNames.map((name) => `${subDir}\\${name}`),
        usedSubfolder: true,
      };
    },
    async CompressAndMerge(inputPaths, savePath, targetBytes) {
      compressCalls.push({ inputPaths, savePath, targetBytes });
      const isDoc = inputPaths[0].endsWith(".pdf");
      return {
        outputPath: savePath,
        originalSize: isDoc ? 2 * MB : 4 * MB,
        compressedSize: isDoc ? 1 * MB : 2 * MB,
        pageCount: isDoc ? 3 : 1,
        targetBytes,
        needsRasterFallback: false,
      };
    },
    async CreatePreviewFromSaved(inputPaths, savedOutputPath, targetBytes) {
      previewCalls.push({ inputPaths, savedOutputPath, targetBytes });
      return {
        origUrl: "/orig",
        compUrl: "/comp",
        origSize: 2 * MB,
        compSize: 1 * MB,
        targetBytes,
        pageCount: 3,
        needsRasterFallback: false,
      };
    },
    async CleanupPreview() {},
    async OpenOutputFolder(path) {
      openedPaths.push(path);
    },
  });

  const dropTask = app.drop("C:\\Docs\\1. 기안서.pdf", "C:\\Docs\\현장사진.jpg");
  app.finish("C:\\Docs\\1. 기안서.pdf", {
    files: [
      { name: "1. 기안서.pdf", path: "C:\\Docs\\1. 기안서.pdf", kind: "pdf", size: 2 * MB, pageCount: 3 },
      { name: "현장사진.jpg", path: "C:\\Docs\\현장사진.jpg", kind: "image", size: 4 * MB, pageCount: 1 },
    ],
    warnings: [],
  });
  await dropTask;

  app.choose("output", "separate");
  const queueText = app.text();
  assert.ok(queueText.includes("현장사진.pdf"), "image output filename badge should be shown");
  assert.ok(!queueText.includes("품질 미리보기"), "pre-save preview button should be hidden in multi-file separate mode");

  await app.click("PDF 2개로 압축 저장");

  assert.equal(dirSelections.length, 1);
  assert.deepEqual(batchPlans, [
    {
      dir: "C:\\Docs",
      inputPaths: ["C:\\Docs\\1. 기안서.pdf", "C:\\Docs\\현장사진.jpg"],
      outputNames: ["1. 기안서.pdf", "현장사진.pdf"],
    },
  ]);
  assert.equal(compressCalls.length, 2);
  assert.ok(compressCalls.every((c) => c.inputPaths.length === 1));
  assert.deepEqual(
    compressCalls.map((c) => c.savePath).sort(),
    ["C:\\Docs\\에듀PDF_최적화\\1. 기안서.pdf", "C:\\Docs\\에듀PDF_최적화\\현장사진.pdf"].sort(),
  );

  const doneText = app.text();
  assert.ok(doneText.includes("PDF 2개를 저장했습니다"));
  assert.match(doneText, /일반 첨부[\s\S]*총합\s*10MB\s*미만 충족/);
  assert.ok(doneText.includes("원본 보호 · 새 폴더 저장"));
  assert.ok(doneText.includes("1. 기안서.pdf"));
  assert.ok(doneText.includes("현장사진.pdf"));
  assert.ok(doneText.includes("저장 폴더 열기"));

  const previewButtons = app
    .elements()
    .filter(({ props }) => props.onClick && [props.children].flat().includes("품질 비교"));
  assert.equal(previewButtons.length, 2);
  await previewButtons[0].props.onClick();
  assert.equal(previewCalls.length, 1);
  assert.deepEqual(previewCalls[0].inputPaths, ["C:\\Docs\\1. 기안서.pdf"]);
  assert.equal(previewCalls[0].savedOutputPath, "C:\\Docs\\에듀PDF_최적화\\1. 기안서.pdf");

  await app.click("저장 폴더 열기");
  assert.deepEqual(openedPaths, ["C:\\Docs\\에듀PDF_최적화"]);
});

test("App UI single file in separate mode preserves exact filename without suffix", async () => {
  const defaultNames = [];
  const app = mount({
    async SelectSavePath(defaultName) {
      defaultNames.push(defaultName);
      return "";
    },
  });

  const dropTask = app.drop("C:\\Docs\\기안서.pdf");
  app.finish("C:\\Docs\\기안서.pdf", {
    files: [{ name: "기안서.pdf", path: "C:\\Docs\\기안서.pdf", kind: "pdf", size: 1 * MB, pageCount: 2 }],
    warnings: [],
  });
  await dropTask;

  await app.save();
  assert.equal(defaultNames[0], "기안서_에듀PDF.pdf");

  app.choose("output", "separate");
  await app.save();
  assert.equal(defaultNames[1], "기안서.pdf");
});

test("Web backend batch flow compresses, commits pending candidate, downloads clean filename, and builds valid ZIP", async () => {
  const downloads = [];
  const opfsStub = {
    OPFS_TEMP_PREFIX: "edupdf-opfs-",
    acquireOpfsSessionLock() {},
    createOpfsSessionId: () => "testsession1",
    getOPFSRoot: async () => null,
    hasOpfsSessionLock: () => false,
    hasSufficientStorageQuota: async () => false,
    readOPFSFile: async () => null,
    sweepStaleOPFSEntries: async () => {},
    async saveOutputBlob(blob, suggestedName, fileType) {
      downloads.push({
        suggestedName,
        fileType,
        bytes: new Uint8Array(await blob.arrayBuffer()),
      });
      return true;
    },
  };

  const pdf1Bytes = new TextEncoder().encode("%PDF-1.7\n1-doc-content\n%%EOF\n");
  const pdf2Bytes = new TextEncoder().encode("%PDF-1.7\n2-photo-content\n%%EOF\n");
  const mockClient = {
    hasJpegliModule: false,
    preload: async () => {},
    inspectFile: async (name, bytes) => ({
      info: { name, kind: name.endsWith(".pdf") ? "pdf" : "image", pageCount: 1, size: bytes.byteLength },
      storedOpfs: false,
    }),
    compressInputs: async (refs, targetBytes) => {
      const isDoc = refs[0].name === "1. 기안서.pdf";
      const outBytes = isDoc ? pdf1Bytes : pdf2Bytes;
      return {
        pdfBytes: outBytes,
        result: {
          originalSize: 2048,
          compressedSize: outBytes.byteLength,
          pageCount: 1,
          targetBytes,
          needsRasterFallback: !isDoc,
        },
      };
    },
    deleteOpfsFile: async () => true,
    recycleIfNeeded: () => false,
    cancelActive: () => {},
  };

  const backendWebMod = loadTsModule("../src/lib/backendWeb.ts", {
    "./web/opfsStorage": opfsStub,
    "./web/wasmClient": { getSharedWasmClient: () => mockClient },
    "./web/jpegliPool": {
      getSharedJpegliPool: () => ({ isAvailable: () => false }),
      disposeSharedJpegliPool: () => {},
    },
    "./rasterFallback": {
      preloadPdfJsAssets: async () => {},
      abortPdfJsAssetPreload: () => {},
    },
    "./zipStore": zipStore,
  });

  const backend = backendWebMod.createWebBackend();
  const makeBrowserFile = (name, content) => ({
    name,
    size: content.byteLength,
    async arrayBuffer() {
      return content.slice().buffer;
    },
  });

  const inspected = await backend.inspectBrowserFiles([
    makeBrowserFile("1. 기안서.pdf", pdf1Bytes),
    makeBrowserFile("현장사진.jpg", pdf2Bytes),
  ]);
  const inputPaths = inspected.files.map((f) => f.path);

  assert.equal(await backend.selectSaveDirectory(), "web-batch");
  const plan = await backend.prepareBatchOutputDir("web-batch", inputPaths, ["1. 기안서.pdf", "현장사진.pdf"]);
  assert.equal(plan.usedSubfolder, false);
  assert.equal(plan.outputPaths.length, 2);
  assert.match(plan.outputPaths[0], /^web-out:\d+\/0\/1\. 기안서\.pdf$/);
  assert.match(plan.outputPaths[1], /^web-out:\d+\/1\/현장사진\.pdf$/);

  const res1 = await backend.compressAndMerge([inputPaths[0]], plan.outputPaths[0], 5 * MB);
  const res2 = await backend.compressAndMerge([inputPaths[1]], plan.outputPaths[1], 5 * MB);
  assert.equal(res1.needsRasterFallback, false);
  assert.equal(res2.needsRasterFallback, true);

  const committed2 = await backend.commitCandidate(plan.outputPaths[1]);
  assert.equal(committed2.outputPath, plan.outputPaths[1]);
  assert.equal(committed2.compressedSize, pdf2Bytes.byteLength);

  await backend.openOrSaveOutput(plan.outputPaths[0]);
  assert.equal(downloads.length, 1);
  assert.equal(downloads[0].suggestedName, "1. 기안서.pdf");
  assert.deepEqual(downloads[0].bytes, pdf1Bytes);

  await backend.saveBatchZip(plan.outputPaths, "에듀PDF_개별최적화.zip");
  assert.equal(downloads.length, 2);
  assert.equal(downloads[1].suggestedName, "에듀PDF_개별최적화.zip");
  assert.deepEqual(downloads[1].fileType, {
    description: "ZIP 압축 파일",
    accept: { "application/zip": [".zip"] },
  });

  const zipEntries = parseZipBuffer(downloads[1].bytes);
  assert.deepEqual(
    zipEntries.map((e) => e.name),
    ["1. 기안서.pdf", "현장사진.pdf"],
  );
  assert.deepEqual(zipEntries[0].bytes, pdf1Bytes);
  assert.deepEqual(zipEntries[1].bytes, pdf2Bytes);
});

test("resolveMinFileFloorBytes avoids 64KiB collision for 80 files under 4.75MiB", async () => {
  const totalSafeBytes = 4_980_736; // TargetPoomuiBytes (4.75 MiB)
  const floor = batchBudget.resolveMinFileFloorBytes(totalSafeBytes, 80);
  assert.ok(floor < batchBudget.MIN_FILE_FLOOR_BYTES, `expected floor < 64KiB, got ${floor}`);
  assert.ok(floor * 80 <= totalSafeBytes, "80 * floor must fit within totalSafeBytes");
  const rasterBudget = batchBudget.allocateRasterBudgetForItem({
    itemCurrentSize: 100 * KB,
    remainingGroupCurrentSum: 80 * 100 * KB,
    totalCurrentSize: 80 * 100 * KB,
    totalTargetBytes: totalSafeBytes,
    remainingGroupCount: 80,
    rasterSafetyRatio: 4_450_000 / 4_980_736,
    minFileFloorBytes: floor,
  });
  assert.equal(rasterBudget.safeTargetBytes, floor);
  assert.ok(
    rasterBudget.rasterTargetBytes < rasterBudget.safeTargetBytes,
    `rasterTargetBytes (${rasterBudget.rasterTargetBytes}) must preserve safety headroom below safeTargetBytes (${rasterBudget.safeTargetBytes})`,
  );

  const files = Array.from({ length: 80 }, (_, i) =>
    makeItem(`f${i}`, `doc_${i + 1}.pdf`, 200 * KB, "pdf", 1),
  );
  const budgets = [];
  const { rasterizer } = createFakeRasterizer();
  await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes,
    backend: {
      async compressSingle(_inputPath, savePath, targetBytes) {
        budgets.push(targetBytes);
        return {
          outputPath: savePath,
          originalSize: 200 * KB,
          compressedSize: targetBytes,
          targetBytes,
          pageCount: 1,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { return null; },
      async prepareMergedForRaster() { return "blob:src"; },
      async saveSelectiveRasterPDF() { return { saved: false }; },
      async saveRasterizedPDF() { throw new Error("unexpected"); },
      async commitCandidate() {},
      async discardCandidate() {},
    },
    rasterizer,
  });
  const totalAllocated = budgets.reduce((sum, b) => sum + b, 0);
  assert.ok(totalAllocated <= totalSafeBytes, `allocated ${totalAllocated} exceeded ${totalSafeBytes}`);
});

test("runSeparateBatchCompression: early overflow does not starve subsequent files in Stage 1", async () => {
  const files = [
    makeItem("f1", "고정1.pdf", 4 * MB, "pdf", 4),
    makeItem("f2", "사진2.pdf", 6 * MB, "pdf", 6),
    makeItem("f3", "사진3.pdf", 6 * MB, "pdf", 6),
  ];
  const stage1Budgets = new Map();
  const { rasterizer } = createFakeRasterizer();
  await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 9.5 * MB,
    backend: {
      async compressSingle(inputPath, savePath, targetBytes) {
        if (!stage1Budgets.has(savePath)) {
          stage1Budgets.set(savePath, targetBytes);
        }
        const item = files.find((f) => f.path === inputPath);
        if (item.id === "f1") {
          return {
            outputPath: savePath,
            originalSize: item.size,
            compressedSize: 7.5 * MB, // massively overflows its ~2.375MB budget
            targetBytes,
            pageCount: 4,
            needsRasterFallback: true,
          };
        }
        return {
          outputPath: savePath,
          originalSize: item.size,
          compressedSize: Math.min(item.size, targetBytes),
          targetBytes,
          pageCount: 6,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { return null; },
      async prepareMergedForRaster() { return "blob:src"; },
      async saveSelectiveRasterPDF() { return { saved: false }; },
      async saveRasterizedPDF(_r, savePath, orig, targetBytes) {
        return {
          outputPath: savePath,
          originalSize: orig,
          compressedSize: targetBytes,
          targetBytes,
          pageCount: 4,
          needsRasterFallback: false,
        };
      },
      async commitCandidate() {},
      async discardCandidate() {},
    },
    rasterizer,
  });
  // f2 and f3 should each receive ~3.5MB (fair split of remaining ~7.1MB), NOT be starved to ~1MB.
  assert.ok(stage1Budgets.get("/out/사진2.pdf") > 3 * MB, `f2 was starved: ${stage1Budgets.get("/out/사진2.pdf")}`);
  assert.ok(stage1Budgets.get("/out/사진3.pdf") > 3 * MB, `f3 was starved: ${stage1Budgets.get("/out/사진3.pdf")}`);
});

test("runSeparateBatchCompression: compactMode forwards sentinel target -2 to compressSingle", async () => {
  const files = [
    makeItem("a", "파일A.pdf", 2 * MB),
    makeItem("b", "파일B.pdf", 3 * MB),
  ];
  const passedTargets = [];
  const { rasterizer } = createFakeRasterizer();
  await batchRunner.runSeparateBatchCompression({
    files,
    outputDir: "/out",
    resolveOutputPath: (name) => `/out/${name}`,
    totalSafeBytes: 4_980_736,
    compactMode: true,
    compactTargetSentinel: -2,
    backend: {
      async compressSingle(_inputPath, savePath, targetBytes) {
        passedTargets.push(targetBytes);
        return {
          outputPath: savePath,
          originalSize: 2 * MB,
          compressedSize: 900_000,
          targetBytes: 4_980_736,
          pageCount: 2,
          needsRasterFallback: false,
        };
      },
      async planRasterPages() { return null; },
      async prepareMergedForRaster() { return "blob:src"; },
      async saveSelectiveRasterPDF() { return { saved: false }; },
      async saveRasterizedPDF() { throw new Error("unexpected"); },
      async commitCandidate() {},
      async discardCandidate() {},
    },
    rasterizer,
  });
  assert.deepEqual(passedTargets, [-2, -2]);
});

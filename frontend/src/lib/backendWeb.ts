import type { main, pdfcomp } from "../../wailsjs/go/models";
import type { BrowserFileInspection, EduPDFBackend, EngineState, ProgressEvent } from "./backend";
import { abortPdfJsAssetPreload, preloadPdfJsAssets, type RasterizeResult } from "./rasterFallback";
import { disposeSharedJpegliPool, getSharedJpegliPool } from "./web/jpegliPool";
import {
  OPFS_TEMP_PREFIX,
  acquireOpfsSessionLock,
  createOpfsSessionId,
  getOPFSRoot,
  hasOpfsSessionLock,
  hasSufficientStorageQuota,
  readOPFSFile,
  saveOutputBlob,
  sweepStaleOPFSEntries,
} from "./web/opfsStorage";
import { getSharedWasmClient, type WasmInputRef, type WasmPdfOutput } from "./web/wasmClient";
import { buildStoreZip } from "./zipStore";

const SUPPORTED_EXT_RE = /\.(pdf|jpe?g|png|bmp|gif|webp|tiff?)$/i;
const WEB_BATCH_OUTPUT_RE = /^web-out:\d+\/\d+\/(.+)$/;

function extractDisplayFileName(savePath: string): string {
  const match = WEB_BATCH_OUTPUT_RE.exec(savePath);
  return match ? match[1] : savePath;
}

/**
 * After the file dialog returns focus to the window, a selection's "change"
 * event follows almost at once. If none arrives within this time the dialog
 * was dismissed without a "cancel" event (older engines) and the picker ends.
 */
const PICKER_FOCUS_GRACE_MS = 3_000;

interface StoredInput {
  id: string;
  name: string;
  file: File;
  opfsKey?: string;
}

interface StoredOutput {
  name: string;
  opfsKey?: string;
  bytes?: Uint8Array;
  pageCount?: number;
  originalSize?: number;
  compressedSize?: number;
}

interface StoredCandidate {
  opfsKey?: string;
  bytes?: Uint8Array;
  result: pdfcomp.CompressResult;
}

function base64DataUrlToBytes(dataUrl: string): Uint8Array {
  const comma = dataUrl.indexOf(",");
  const b64 = comma >= 0 ? dataUrl.slice(comma + 1) : dataUrl;
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

function rasterResultToBytePages(raster: RasterizeResult): Uint8Array[] {
  if (raster.rawPages && raster.rawPages.length > 0) {
    if (raster.pageDims.length > 0 && raster.rawPages.length !== raster.pageDims.length) {
      throw new Error(`래스터 페이지 수 불일치 (${raster.rawPages.length}/${raster.pageDims.length})`);
    }
    return raster.rawPages;
  }
  return raster.pages.map(base64DataUrlToBytes);
}

export function createWebBackend(): EduPDFBackend {
  const client = getSharedWasmClient();
  const sessionId = createOpfsSessionId();
  const storedInputs = new Map<string, StoredInput>();
  const storedOutputs = new Map<string, StoredOutput>();
  const candidateSrcs = new Map<string, StoredCandidate>();
  const activePreviewUrls: string[] = [];
  // At most one verified in-memory result for the next save. Input IDs are
  // unique per inspection, including files with identical names and sizes.
  let previewOutput: { ids: string[]; target: number; out: WasmPdfOutput } | undefined;
  const activeRasterUrls: string[] = [];
  const progressListeners = new Set<(ev: ProgressEvent) => void>();
  let seq = 1;
  let cancelEpoch = 0;
  const inFlightOutOpfsKeys = new Set<string>();
  const checkEpoch = (epoch: number) => {
    if (epoch !== cancelEpoch) throw new DOMException("변환이 취소되었습니다.", "AbortError");
  };

  const engineListeners = new Set<(state: EngineState) => void>();
  let engineState: EngineState = "idle";
  let preloadGeneration = 0;
  const setEngineState = (state: EngineState) => {
    engineState = state;
    for (const cb of engineListeners) cb(state);
  };
  const preloadEngine = async () => {
    const generation = ++preloadGeneration;
    setEngineState("loading");
    try {
      await Promise.all([client.preload(), preloadPdfJsAssets()]);
      if (generation === preloadGeneration) setEngineState("ready");
    } catch (err) {
      if (generation === preloadGeneration) setEngineState("error");
      throw err;
    }
  };
  const refreshEngine = () => { void preloadEngine().catch(() => {}); };
  const recycleIfNeeded = () => {
    retryPendingOpfsDeletes();
    if (client.recycleIfNeeded()) refreshEngine();
  };

  acquireOpfsSessionLock(sessionId);
  void sweepStaleOPFSEntries(sessionId);
  // Session-keyed OPFS files are protected from other tabs' sweeps only while
  // this session holds its Web Lock. Without Web Locks, or while the request is
  // refused or still pending, keep data in File/memory. A key is issued only
  // when the OPFS root opens now: without storage.getDirectory, or when it is
  // refused, nothing could be written, so no key may enter the delete retries.
  const canStageInOpfs = async (expectedBytes: number) =>
    hasOpfsSessionLock(sessionId)
    && await hasSufficientStorageQuota(expectedBytes)
    && await getOPFSRoot() !== null;

  const emitProgress = (percent: number, message: string) => {
    for (const cb of progressListeners) {
      cb({ percent, message });
    }
  };

  const nextOpfsKey = (prefix: string) => `${OPFS_TEMP_PREFIX}${sessionId}-${prefix}-${seq++}`;

  const isOpfsKeyReferenced = (key: string): boolean => {
    for (const item of storedInputs.values()) {
      if (item.opfsKey === key) return true;
    }
    for (const out of storedOutputs.values()) {
      if (out.opfsKey === key) return true;
    }
    for (const cand of candidateSrcs.values()) {
      if (cand.opfsKey === key) return true;
    }
    return false;
  };

  // Keys whose removal failed after the initial lock backoff (a handle closed
  // late). They are retried at idle points, cleanup and the start of new work.
  const undeletedOpfsKeys = new Set<string>();
  const deletingOpfsKeys = new Set<string>();
  const deleteOpfsKey = (key: string) => {
    if (deletingOpfsKeys.has(key)) return;
    deletingOpfsKeys.add(key);
    void Promise.resolve()
      .then(() => client.deleteOpfsFile(key))
      .then(removed => removed !== false, () => false)
      .then(removed => {
        deletingOpfsKeys.delete(key);
        if (removed || isOpfsKeyReferenced(key)) undeletedOpfsKeys.delete(key);
        else undeletedOpfsKeys.add(key);
      });
  };
  const safeDeleteOpfsKey = (key?: string) => {
    if (key && !isOpfsKeyReferenced(key)) {
      deleteOpfsKey(key);
    }
  };
  function retryPendingOpfsDeletes() {
    for (const key of Array.from(undeletedOpfsKeys)) {
      if (isOpfsKeyReferenced(key) || inFlightOutOpfsKeys.has(key)) {
        undeletedOpfsKeys.delete(key);
        continue;
      }
      deleteOpfsKey(key);
    }
  }

  const withOutputKey = async <T>(prefix: string, useOpfs: boolean, run: (key?: string) => Promise<T>) => {
    retryPendingOpfsDeletes();
    const key = useOpfs ? nextOpfsKey(prefix) : undefined;
    if (key) inFlightOutOpfsKeys.add(key);
    try {
      return await run(key);
    } finally {
      if (key) {
        inFlightOutOpfsKeys.delete(key);
        safeDeleteOpfsKey(key);
      }
    }
  };

  const resolveInputRefs = async (inputIds: string[], epoch = cancelEpoch): Promise<{ refs: WasmInputRef[]; totalBytes: number }> => {
    const refs: WasmInputRef[] = [];
    let totalBytes = 0;
    for (const id of inputIds) {
      const entry = storedInputs.get(id);
      if (!entry) {
        throw new Error(`입력 파일을 찾을 수 없습니다 (${id})`);
      }
      totalBytes += entry.file.size;
      if (entry.opfsKey) {
        refs.push({ name: entry.name, opfsKey: entry.opfsKey });
      } else {
        const buf = await entry.file.arrayBuffer();
        checkEpoch(epoch);
        refs.push({ name: entry.name, data: buf });
      }
    }
    return { refs, totalBytes };
  };

  const outputToBlob = async (out: StoredOutput): Promise<Blob> => {
    if (out.opfsKey) {
      const f = await readOPFSFile(out.opfsKey);
      if (f) return f;
    }
    if (out.bytes) {
      const copy = new Uint8Array(out.bytes.byteLength);
      copy.set(out.bytes);
      return new Blob([copy.buffer], { type: "application/pdf" });
    }
    throw new Error("변환된 PDF 데이터를 찾을 수 없습니다.");
  };

  const releaseOutput = (key: string) => {
    const prev = storedOutputs.get(key);
    storedOutputs.delete(key);
    safeDeleteOpfsKey(prev?.opfsKey);
  };

  const clearCandidate = (key: string) => {
    const prev = candidateSrcs.get(key);
    if (prev) releaseOutput(key);
    candidateSrcs.delete(key);
    safeDeleteOpfsKey(prev?.opfsKey);
  };

  const recordOutput = (name: string, wasmOut: WasmPdfOutput, fallbackFileName?: string): pdfcomp.CompressResult => {
    const prev = storedOutputs.get(name);
    const res = wasmOut.result as pdfcomp.CompressResult;
    storedOutputs.set(name, {
      name: extractDisplayFileName(fallbackFileName ?? name),
      opfsKey: wasmOut.opfsKey,
      bytes: wasmOut.pdfBytes,
      pageCount: res.pageCount,
      originalSize: res.originalSize,
      compressedSize: res.compressedSize,
    });
    if (wasmOut.opfsKey) inFlightOutOpfsKeys.delete(wasmOut.opfsKey);
    if (prev?.opfsKey && prev.opfsKey !== wasmOut.opfsKey) {
      safeDeleteOpfsKey(prev.opfsKey);
    }
    return { ...res, outputPath: name };
  };

  const cleanupUrls = (urls: string[]) => {
    while (urls.length > 0) {
      const u = urls.pop();
      if (u) URL.revokeObjectURL(u);
    }
  };

  // Browser Files carry no directory, so two excluded files may share a name.
  // Give each File object its own stable web id ("web:file-<id>/<name>"), so
  // re-inspecting the same File reuses its exclusion key; the UI shows the name.
  const webFileIds = new WeakMap<File, number>();
  let webFileSeq = 1;
  const excludedId = (file: File) => {
    let fileId = webFileIds.get(file);
    if (fileId === undefined) {
      fileId = webFileSeq++;
      webFileIds.set(file, fileId);
    }
    return `web:file-${fileId}/${file.name}`;
  };

  const inspectFileList = async (files: File[]): Promise<BrowserFileInspection> => {
    if (files.length === 0) {
      throw new Error("추가할 파일이 없습니다");
    }

    retryPendingOpfsDeletes();
    // After a failed offline preparation, choosing files retries it in the
    // background; inspection itself needs only the Go client.
    if (engineState === "error") refreshEngine();
    emitProgress(2, "로컬 PDF 엔진 준비 중...");
    await client.preload();

    const validFiles: pdfcomp.PDFFileInfo[] = [];
    const warnings: string[] = [];
    const excluded: Array<{ path: string; message: string }> = [];
    // Exclusion keys of File objects that failed earlier and succeed now.
    const clearedExclusionPaths: string[] = [];
    let firstErr: Error | null = null;

    for (const file of files) {
      if (!SUPPORTED_EXT_RE.test(file.name)) {
        const msg = `지원하지 않는 파일 형식입니다 (${file.name})`;
        warnings.push(msg);
        excluded.push({ path: excludedId(file), message: msg });
        continue;
      }

      let opfsKey: string | undefined;
      try {
        const bytes = new Uint8Array(await file.arrayBuffer());
        const id = `web:${seq++}/${file.name}`;
        const canOpfs = await canStageInOpfs(bytes.byteLength);
        opfsKey = canOpfs ? nextOpfsKey("in") : undefined;
        const { info, storedOpfs } = await client.inspectFile(file.name, bytes, opfsKey);
        const typedInfo = info as pdfcomp.PDFFileInfo;
        storedInputs.set(id, {
          id,
          name: file.name,
          file,
          opfsKey: storedOpfs ? opfsKey : undefined,
        });
        if (storedOpfs) opfsKey = undefined; // storedInputs now owns the key.
        validFiles.push({ ...typedInfo, path: id, name: file.name });
        const previousId = webFileIds.get(file);
        if (previousId !== undefined) clearedExclusionPaths.push(`web:file-${previousId}/${file.name}`);
      } catch (err) {
        const e = err instanceof Error ? err : new Error(String(err));
        if (!firstErr) firstErr = e;
        warnings.push(e.message);
        excluded.push({ path: excludedId(file), message: e.message });
      } finally {
        safeDeleteOpfsKey(opfsKey);
      }
      // Recycle between files so a high-heap worker does not take the next
      // (possibly large) file of the same batch.
      recycleIfNeeded();
    }

    if (validFiles.length === 0) {
      if (firstErr) throw firstErr;
      throw new Error("유효한 PDF 또는 이미지(JPG·PNG·WebP·BMP·TIFF·GIF) 파일만 추가할 수 있습니다");
    }

    const inspection = { files: validFiles, warnings, excluded } as BrowserFileInspection;
    if (clearedExclusionPaths.length > 0) inspection.clearedExclusionPaths = clearedExclusionPaths;
    return inspection;
  };

  return {
    isDesktop: false,
    getAppVersion: async () => "Web",
    checkForUpdate: async () => null,
    applyUpdate: async () => {},
    launchPendingUpdate: async () => {},
    openExternalUrl: (url: string) => {
      window.open(url, "_blank", "noopener,noreferrer");
    },
    subscribeProgress: (cb) => {
      progressListeners.add(cb);
      return () => {
        progressListeners.delete(cb);
      };
    },
    subscribeUpdateProgress: () => () => {},
    registerNativeFileDrop: () => () => {},
    autoResizeWindow: async () => {},
    selectFilesWithWarnings: () => {
      return new Promise<main.FileInspection | null>((resolve, reject) => {
        const input = document.createElement("input");
        input.type = "file";
        input.multiple = true;
        input.accept = ".pdf,.jpg,.jpeg,.png,.bmp,.gif,.webp,.tif,.tiff";
        let settled = false;
        let changed = false;
        let focusTimer: ReturnType<typeof setTimeout> | undefined;
        let onChange: () => void = () => {};
        let onCancel: () => void = () => {};
        const stopWatchingFocus = () => {
          window.removeEventListener("focus", onFocus);
          if (focusTimer !== undefined) clearTimeout(focusTimer);
          focusTimer = undefined;
        };
        const finish = (fn: () => void) => {
          if (settled) return;
          settled = true;
          stopWatchingFocus();
          // A dialog that answers after this picker gave up (focus timeout)
          // must not inspect or stage files no caller will ever receive.
          input.removeEventListener("change", onChange);
          input.removeEventListener("cancel", onCancel);
          input.remove();
          fn();
        };
        // Safety net: a dialog dismissed without "change" or "cancel" would
        // otherwise leave this promise pending forever.
        function onFocus() {
          if (focusTimer !== undefined) clearTimeout(focusTimer);
          focusTimer = setTimeout(() => {
            if (!changed) finish(() => resolve(null));
          }, PICKER_FOCUS_GRACE_MS);
        }
        window.addEventListener("focus", onFocus);
        onChange = () => {
          if (settled) return;
          changed = true;
          stopWatchingFocus();
          const list = input.files ? Array.from(input.files) : [];
          if (list.length === 0) {
            finish(() => resolve(null));
            return;
          }
          inspectFileList(list)
            .then((res) => finish(() => resolve(res)))
            .catch((err) => finish(() => reject(err)));
        };
        onCancel = () => finish(() => resolve(null));
        input.addEventListener("change", onChange);
        input.addEventListener("cancel", onCancel);
        input.click();
      });
    },
    inspectFilePaths: async () => {
      throw new Error("웹 환경에서는 파일 경로 직접 검사를 지원하지 않습니다.");
    },
    inspectBrowserFiles: (files) => inspectFileList(Array.from(files)),
    selectSavePath: async (defaultName: string) => defaultName,
    selectSaveDirectory: async () => "web-batch",
    prepareBatchOutputDir: async (_dir, _inputPaths, outputNames) => {
      const batchId = seq++;
      return {
        outputDir: "",
        outputPaths: outputNames.map((name, i) => `web-out:${batchId}/${i}/${name}`),
        usedSubfolder: false,
      };
    },
    async compressAndMerge(inputPaths, savePath, targetBytes) {
      const epoch = cancelEpoch;
      clearCandidate(savePath);
      const preview = previewOutput;
      previewOutput = undefined;
      if (preview && preview.target === targetBytes && preview.ids.length === inputPaths.length &&
          preview.ids.every((id, i) => id === inputPaths[i] && storedInputs.has(id))) {
        return recordOutput(savePath, preview.out);
      }
      emitProgress(5, "로컬 PDF 엔진 준비 중...");
      await client.preload();
      checkEpoch(epoch);
      const { refs, totalBytes } = await resolveInputRefs(inputPaths);
      checkEpoch(epoch);
      const canOpfs = await canStageInOpfs(Math.max(totalBytes, targetBytes));
      checkEpoch(epoch);
      return withOutputKey("out", canOpfs, async outOpfsKey => {
        const out = await client.compressInputs(refs, targetBytes, outOpfsKey, totalBytes, (pct, msg) => {
          emitProgress(pct, msg);
        });
        checkEpoch(epoch);
        const res = out.result as pdfcomp.CompressResult;
        if (res.needsRasterFallback && (out.opfsKey || out.pdfBytes)) {
          candidateSrcs.set(savePath, { opfsKey: out.opfsKey, bytes: out.pdfBytes, result: res });
        }
        recycleIfNeeded();
        return recordOutput(savePath, out, savePath);
      });
    },
    async planRasterPages(savePath, targetBytes) {
      const epoch = cancelEpoch;
      const stored = storedOutputs.get(savePath);
      if (!stored) return null;
      const plan = await client.planRasterPages(stored.opfsKey, stored.bytes, targetBytes);
      checkEpoch(epoch);
      return plan as pdfcomp.RasterPagePlan;
    },
    async prepareMergedForRaster(inputPaths) {
      const epoch = cancelEpoch;
      cleanupUrls(activeRasterUrls);
      const single = inputPaths.length === 1 ? storedInputs.get(inputPaths[0]) : undefined;
      if (single?.name.toLowerCase().endsWith(".pdf")) {
        // PDF.js reads a File handle directly; reading its bytes here would
        // only duplicate the whole input in memory. Prefer the OPFS snapshot
        // that compression used, so a moved or edited original cannot break
        // the raster fallback; fall back to the registered File without one.
        const staged = single.opfsKey ? await readOPFSFile(single.opfsKey) : null;
        checkEpoch(epoch);
        const url = URL.createObjectURL(staged ?? single.file);
        activeRasterUrls.push(url);
        return url;
      }
      const { refs } = await resolveInputRefs(inputPaths);
      checkEpoch(epoch);
      const merged = await client.mergeInputs(refs, undefined);
      checkEpoch(epoch);
      const blob = await outputToBlob({ name: "merged.pdf", opfsKey: merged.opfsKey, bytes: merged.pdfBytes });
      checkEpoch(epoch);
      const url = URL.createObjectURL(blob);
      activeRasterUrls.push(url);
      return url;
    },
    async saveSelectiveRasterPDF(raster, savePath, targetBytes) {
      const epoch = cancelEpoch;
      const storedOut = storedOutputs.get(savePath);
      const candidate: StoredCandidate | undefined =
        candidateSrcs.get(savePath) ??
        (storedOut
          ? {
              opfsKey: storedOut.opfsKey,
              bytes: storedOut.bytes,
              result: {
                originalSize: storedOut.originalSize ?? 0,
                compressedSize: storedOut.compressedSize ?? Number.MAX_SAFE_INTEGER,
                pageCount: storedOut.pageCount ?? 0,
                outputPath: savePath,
                targetBytes,
                passes: 0,
                usedDPI: 0,
                usedQuality: 0,
                needsRasterFallback: true,
              } as pdfcomp.CompressResult,
            }
          : undefined);
      if (!candidate) {
        throw new Error("선별 교체할 원본 PDF 데이터를 찾을 수 없습니다.");
      }
      const bytePages = rasterResultToBytePages(raster);
      const reps = raster.pageNumbers.map((pageNr, idx) => ({
        pageNr,
        jpeg: bytePages[idx],
        dim: raster.pageDims[idx],
      }));
      const canOpfs = await canStageInOpfs(targetBytes);
      checkEpoch(epoch);
      return withOutputKey("sel", canOpfs, async outOpfsKey => {
        const origSize = candidate.result.originalSize || storedOut?.originalSize || 0;

        const out = await client.replacePagesWithJPEGs(
          candidate.opfsKey,
          candidate.bytes,
          reps,
          origSize,
          targetBytes,
          outOpfsKey,
        );
        checkEpoch(epoch);
        const res = out.result as pdfcomp.CompressResult;
        if (res.needsRasterFallback) {
          if (res.compressedSize > 0 && res.compressedSize < candidate.result.compressedSize) {
            const prevCand = candidateSrcs.get(savePath);
            candidateSrcs.set(savePath, { opfsKey: out.opfsKey, bytes: out.pdfBytes, result: res });
            if (prevCand?.opfsKey && prevCand.opfsKey !== out.opfsKey) {
              safeDeleteOpfsKey(prevCand.opfsKey);
            }
            recordOutput(savePath, out, savePath);
          }
          return { saved: false, reason: "선별 교체 후에도 목표 용량을 초과했습니다." } as main.SelectiveRasterResult;
        }
        candidateSrcs.delete(savePath);
        const recorded = recordOutput(savePath, out, savePath);
        safeDeleteOpfsKey(candidate.opfsKey);
        cleanupUrls(activeRasterUrls);
        recycleIfNeeded();
        return { saved: true, result: recorded, reason: "" } as main.SelectiveRasterResult;
      });
    },
    async saveRasterizedPDF(raster, savePath, originalSize, targetBytes) {
      const epoch = cancelEpoch;
      const candidate = candidateSrcs.get(savePath);
      const effectiveOrigSize = candidate?.result.originalSize || originalSize;
      const bytePages = rasterResultToBytePages(raster);
      const canOpfs = await canStageInOpfs(targetBytes);
      checkEpoch(epoch);
      return withOutputKey("rast", canOpfs, async outOpfsKey => {
        const out = await client.buildPDFFromJPEGs(bytePages, raster.pageDims, effectiveOrigSize, targetBytes, outOpfsKey);
        checkEpoch(epoch);
        const res = out.result as pdfcomp.CompressResult;

        let recorded: pdfcomp.CompressResult;
        if (candidate && candidate.result.compressedSize > 0 && candidate.result.compressedSize <= res.compressedSize) {
          candidateSrcs.delete(savePath);
          recorded = recordOutput(
            savePath,
            { opfsKey: candidate.opfsKey, pdfBytes: candidate.bytes, result: candidate.result, heapSys: out.heapSys },
            savePath,
          );
        } else {
          candidateSrcs.delete(savePath);
          recorded = recordOutput(savePath, out, savePath);
          safeDeleteOpfsKey(candidate?.opfsKey);
        }
        cleanupUrls(activeRasterUrls);
        recycleIfNeeded();
        return recorded;
      });
    },
    async commitCandidate(savePath) {
      const candidate = candidateSrcs.get(savePath);
      if (candidate) {
        candidateSrcs.delete(savePath);
        if (!storedOutputs.has(savePath)) {
          storedOutputs.set(savePath, {
            name: extractDisplayFileName(savePath),
            opfsKey: candidate.opfsKey,
            bytes: candidate.bytes,
            pageCount: candidate.result.pageCount,
            originalSize: candidate.result.originalSize,
            compressedSize: candidate.result.compressedSize,
          });
        }
        return { ...candidate.result, outputPath: savePath };
      }
      const stored = storedOutputs.get(savePath);
      if (stored) {
        return {
          outputPath: savePath,
          originalSize: stored.originalSize ?? 0,
          compressedSize: stored.compressedSize ?? 0,
          pageCount: stored.pageCount ?? 0,
          targetBytes: 0,
          passes: 0,
          usedDPI: 0,
          usedQuality: 0,
          engine: "go-native",
          needsRasterFallback: false,
        } as pdfcomp.CompressResult;
      }
      throw new Error("확정할 변환 결과를 찾을 수 없습니다.");
    },
    async discardCandidate(savePath) {
      clearCandidate(savePath);
      cleanupUrls(activeRasterUrls);
      retryPendingOpfsDeletes();
    },
    async createPreview(inputPaths, targetBytes) {
      const epoch = cancelEpoch;
      previewOutput = undefined;
      cleanupUrls(activePreviewUrls);
      emitProgress(5, "미리보기 생성 중...");
      await client.preload();
      const mergeRefs = await resolveInputRefs(inputPaths);
      const merged = await client.mergeInputs(mergeRefs.refs, undefined);
      const origBlob = await outputToBlob({ name: "orig.pdf", opfsKey: merged.opfsKey, bytes: merged.pdfBytes });
      safeDeleteOpfsKey(merged.opfsKey);

      const compRefs = await resolveInputRefs(inputPaths);
      const compOut = await client.compressInputs(compRefs.refs, targetBytes, undefined, compRefs.totalBytes, (pct, msg) => {
        emitProgress(pct, msg);
      });
      const compBlob = await outputToBlob({ name: "comp.pdf", opfsKey: compOut.opfsKey, bytes: compOut.pdfBytes });
      safeDeleteOpfsKey(compOut.opfsKey);
      checkEpoch(epoch);
      const origUrl = URL.createObjectURL(origBlob);
      const compUrl = URL.createObjectURL(compBlob);
      activePreviewUrls.push(origUrl, compUrl);
      const res = compOut.result as pdfcomp.CompressResult;
      if (!res.needsRasterFallback && res.pageCount > 0 && res.compressedSize > 0 &&
          res.compressedSize <= res.targetBytes && res.compressedSize <= 10_000_000 &&
          compOut.pdfBytes?.byteLength === res.compressedSize && !compOut.opfsKey &&
          inputPaths.every(id => storedInputs.has(id))) {
        previewOutput = { ids: [...inputPaths], target: targetBytes, out: compOut };
      }
      recycleIfNeeded();
      return {
        origUrl,
        compUrl,
        origSize: res.originalSize,
        compSize: res.compressedSize,
        targetBytes: res.targetBytes,
        pageCount: res.pageCount,
        passes: res.passes,
        usedDPI: res.usedDPI,
        usedQuality: res.usedQuality,
        needsRasterFallback: res.needsRasterFallback,
      } as main.PreviewResponse;
    },
    async createPreviewFromSaved(inputPaths, savedOutputPath, targetBytes) {
      cleanupUrls(activePreviewUrls);
      const out = storedOutputs.get(savedOutputPath);
      if (!out) {
        throw new Error("저장된 결과 PDF를 찾을 수 없습니다.");
      }
      const { refs, totalBytes } = await resolveInputRefs(inputPaths);
      const merged = await client.mergeInputs(refs, undefined);
      const origBlob = await outputToBlob({ name: "orig.pdf", opfsKey: merged.opfsKey, bytes: merged.pdfBytes });
      const compBlob = await outputToBlob(out);
      const origUrl = URL.createObjectURL(origBlob);
      const compUrl = URL.createObjectURL(compBlob);
      activePreviewUrls.push(origUrl, compUrl);
      // The merge result now lives in a Blob; release a high-heap worker.
      recycleIfNeeded();
      return {
        origUrl,
        compUrl,
        origSize: totalBytes,
        compSize: compBlob.size,
        targetBytes,
        pageCount: out.pageCount ?? 0,
        passes: 0,
        usedDPI: 0,
        usedQuality: 0,
        needsRasterFallback: compBlob.size > targetBytes,
      } as main.PreviewResponse;
    },
    async cleanupPreview() {
      cleanupUrls(activePreviewUrls);
      recycleIfNeeded();
    },
    async openOrSaveOutput(outputPath) {
      const out = storedOutputs.get(outputPath);
      if (!out) {
        throw new Error("저장할 변환 파일을 찾을 수 없습니다.");
      }
      const blob = await outputToBlob(out);
      await saveOutputBlob(blob, out.name || extractDisplayFileName(outputPath) || "에듀PDF_최적화.pdf");
    },
    async saveBatchZip(outputPaths, zipFileName) {
      const entries: Array<{ name: string; bytes: Uint8Array }> = [];
      for (const outputPath of outputPaths) {
        const out = storedOutputs.get(outputPath);
        if (!out) {
          throw new Error(`압축할 결과 파일을 찾을 수 없습니다 (${extractDisplayFileName(outputPath)})`);
        }
        const blob = await outputToBlob(out);
        entries.push({
          name: out.name || extractDisplayFileName(outputPath),
          bytes: new Uint8Array(await blob.arrayBuffer()),
        });
      }
      const zipBytes = buildStoreZip(entries);
      await saveOutputBlob(
        new Blob([zipBytes.slice().buffer], { type: "application/zip" }),
        zipFileName,
        { description: "ZIP 압축 파일", accept: { "application/zip": [".zip"] } },
      );
    },
    disposeInputs(paths) {
      if (previewOutput && paths.some(id => previewOutput?.ids.includes(id))) previewOutput = undefined;
      for (const p of paths) {
        const entry = storedInputs.get(p);
        storedInputs.delete(p);
        safeDeleteOpfsKey(entry?.opfsKey);
      }
      if (storedInputs.size === 0) {
        for (const k of Array.from(candidateSrcs.keys())) {
          clearCandidate(k);
        }
        for (const k of Array.from(storedOutputs.keys())) {
          releaseOutput(k);
        }
        cleanupUrls(activePreviewUrls);
        cleanupUrls(activeRasterUrls);
        recycleIfNeeded();
      }
      retryPendingOpfsDeletes();
    },
    disposeOutputs(paths) {
      for (const path of paths) {
        clearCandidate(path);
        releaseOutput(path);
      }
      retryPendingOpfsDeletes();
    },
    getRasterOptions() {
      if (!client.hasJpegliModule) return undefined;
      const pool = getSharedJpegliPool();
      if (!pool.isAvailable()) return undefined;
      return {
        encodeRGBA: (rgba, width, height, quality) => pool.encodeRGBA(rgba, width, height, quality, undefined, true),
      };
    },
    preloadEngine,
    subscribeEngineState(cb) {
      engineListeners.add(cb);
      cb(engineState);
      return () => { engineListeners.delete(cb); };
    },
    async cancelCompression() {
      cancelEpoch++;
      previewOutput = undefined;
      client.cancelActive("변환이 취소되었습니다.");
      disposeSharedJpegliPool();
      for (const key of inFlightOutOpfsKeys) safeDeleteOpfsKey(key);
      inFlightOutOpfsKeys.clear();
      // Restart a stalled PDF.js preload too, instead of waiting on its promise.
      abortPdfJsAssetPreload();
      refreshEngine();
      cleanupUrls(activeRasterUrls);
      for (const k of Array.from(candidateSrcs.keys())) {
        clearCandidate(k);
      }
    },
  };
}

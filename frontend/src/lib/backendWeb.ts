import type { main, pdfcomp } from "../../wailsjs/go/models";
import type { EduPDFBackend, ProgressEvent } from "./backend";
import type { RasterizeResult } from "./rasterFallback";
import { getSharedJpegliPool } from "./web/jpegliPool";
import {
  OPFS_TEMP_PREFIX,
  hasSufficientStorageQuota,
  readOPFSFile,
  saveOutputBlob,
  sweepStaleOPFSEntries,
} from "./web/opfsStorage";
import { getSharedWasmClient, type WasmInputRef, type WasmPdfOutput } from "./web/wasmClient";

const SUPPORTED_EXT_RE = /\.(pdf|jpe?g|png|bmp|gif|webp|tiff?)$/i;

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
  if (raster.rawPages && raster.rawPages.length === raster.pages.length) {
    return raster.rawPages;
  }
  return raster.pages.map(base64DataUrlToBytes);
}

export function createWebBackend(): EduPDFBackend {
  const client = getSharedWasmClient();
  const storedInputs = new Map<string, StoredInput>();
  const storedOutputs = new Map<string, StoredOutput>();
  const candidateSrcs = new Map<string, { opfsKey?: string; bytes?: Uint8Array }>();
  const activePreviewUrls: string[] = [];
  const activeRasterUrls: string[] = [];
  const progressListeners = new Set<(ev: ProgressEvent) => void>();
  let seq = 1;

  void sweepStaleOPFSEntries();

  const emitProgress = (percent: number, message: string) => {
    for (const cb of progressListeners) {
      cb({ percent, message });
    }
  };

  const nextOpfsKey = (prefix: string) => `${OPFS_TEMP_PREFIX}${prefix}-${seq++}`;

  const resolveInputRefs = async (inputIds: string[]): Promise<{ refs: WasmInputRef[]; totalBytes: number }> => {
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
    if (prev?.opfsKey) {
      void client.deleteOpfsFile(prev.opfsKey);
    }
    storedOutputs.delete(key);
  };

  const recordOutput = (name: string, wasmOut: WasmPdfOutput, fallbackFileName?: string): pdfcomp.CompressResult => {
    releaseOutput(name);
    const res = wasmOut.result as pdfcomp.CompressResult;
    storedOutputs.set(name, {
      name: fallbackFileName ?? name,
      opfsKey: wasmOut.opfsKey,
      bytes: wasmOut.pdfBytes,
      pageCount: res.pageCount,
    });
    return { ...res, outputPath: name };
  };

  const cleanupUrls = (urls: string[]) => {
    while (urls.length > 0) {
      const u = urls.pop();
      if (u) URL.revokeObjectURL(u);
    }
  };

  const inspectFileList = async (files: File[]): Promise<main.FileInspection> => {
    if (files.length === 0) {
      throw new Error("추가할 파일이 없습니다");
    }

    emitProgress(2, "로컬 PDF 엔진 준비 중...");
    await client.preload();

    const validFiles: pdfcomp.PDFFileInfo[] = [];
    const warnings: string[] = [];
    const excluded: Array<{ path: string; message: string }> = [];
    let firstErr: Error | null = null;

    for (const file of files) {
      if (!SUPPORTED_EXT_RE.test(file.name)) {
        const msg = `지원하지 않는 파일 형식입니다 (${file.name})`;
        warnings.push(msg);
        excluded.push({ path: file.name, message: msg });
        continue;
      }

      try {
        const bytes = new Uint8Array(await file.arrayBuffer());
        const id = `web:${seq++}/${file.name}`;
        const canOpfs = await hasSufficientStorageQuota(bytes.byteLength);
        const opfsKey = canOpfs ? nextOpfsKey("in") : undefined;
        const { info, storedOpfs } = await client.inspectFile(file.name, bytes, opfsKey);
        const typedInfo = info as pdfcomp.PDFFileInfo;
        storedInputs.set(id, {
          id,
          name: file.name,
          file,
          opfsKey: storedOpfs ? opfsKey : undefined,
        });
        validFiles.push({ ...typedInfo, path: id, name: file.name });
      } catch (err) {
        const e = err instanceof Error ? err : new Error(String(err));
        if (!firstErr) firstErr = e;
        warnings.push(e.message);
        excluded.push({ path: file.name, message: e.message });
      }
    }

    if (validFiles.length === 0) {
      if (firstErr) throw firstErr;
      throw new Error("유효한 PDF 또는 이미지(JPG·PNG·WebP·BMP·TIFF·GIF) 파일만 추가할 수 있습니다");
    }

    return { files: validFiles, warnings, excluded } as main.FileInspection;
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
        const finish = (fn: () => void) => {
          if (settled) return;
          settled = true;
          input.remove();
          fn();
        };
        input.addEventListener("change", () => {
          const list = input.files ? Array.from(input.files) : [];
          if (list.length === 0) {
            finish(() => resolve(null));
            return;
          }
          inspectFileList(list)
            .then((res) => finish(() => resolve(res)))
            .catch((err) => finish(() => reject(err)));
        });
        input.addEventListener("cancel", () => finish(() => resolve(null)));
        input.click();
      });
    },
    inspectFilePaths: async () => {
      throw new Error("웹 환경에서는 파일 경로 직접 검사를 지원하지 않습니다.");
    },
    inspectBrowserFiles: (files) => inspectFileList(Array.from(files)),
    selectSavePath: async (defaultName: string) => defaultName,
    async compressAndMerge(inputPaths, savePath, targetBytes) {
      emitProgress(5, "로컬 PDF 엔진 준비 중...");
      await client.preload();
      const { refs, totalBytes } = await resolveInputRefs(inputPaths);
      const canOpfs = await hasSufficientStorageQuota(Math.max(totalBytes, targetBytes));
      const outOpfsKey = canOpfs ? nextOpfsKey("out") : undefined;

      const out = await client.compressInputs(refs, targetBytes, outOpfsKey, totalBytes, (pct, msg) => {
        emitProgress(pct, msg);
      });
      if (out.opfsKey || out.pdfBytes) {
        candidateSrcs.set(savePath, { opfsKey: out.opfsKey, bytes: out.pdfBytes });
      }
      client.recycleIfNeeded();
      return recordOutput(savePath, out, savePath);
    },
    async planRasterPages(savePath, targetBytes) {
      const stored = storedOutputs.get(savePath);
      if (!stored) return null;
      const plan = await client.planRasterPages(stored.opfsKey, stored.bytes, targetBytes);
      return plan as pdfcomp.RasterPagePlan;
    },
    async prepareMergedForRaster(inputPaths) {
      cleanupUrls(activeRasterUrls);
      const { refs } = await resolveInputRefs(inputPaths);
      if (refs.length === 1 && storedInputs.get(inputPaths[0])?.name.toLowerCase().endsWith(".pdf")) {
        const url = URL.createObjectURL(storedInputs.get(inputPaths[0])!.file);
        activeRasterUrls.push(url);
        return url;
      }
      const merged = await client.mergeInputs(refs, undefined);
      const blob = await outputToBlob({ name: "merged.pdf", opfsKey: merged.opfsKey, bytes: merged.pdfBytes });
      const url = URL.createObjectURL(blob);
      activeRasterUrls.push(url);
      return url;
    },
    async saveSelectiveRasterPDF(raster, savePath, targetBytes) {
      const candidate = candidateSrcs.get(savePath) ?? storedOutputs.get(savePath);
      if (!candidate) {
        throw new Error("선별 교체할 원본 PDF 데이터를 찾을 수 없습니다.");
      }
      const bytePages = rasterResultToBytePages(raster);
      const reps = raster.pageNumbers.map((pageNr, idx) => ({
        pageNr,
        jpeg: bytePages[idx],
        dim: raster.pageDims[idx],
      }));
      const canOpfs = await hasSufficientStorageQuota(targetBytes);
      const outOpfsKey = canOpfs ? nextOpfsKey("sel") : undefined;
      const prevRes = storedOutputs.get(savePath);
      const origSize = prevRes?.bytes?.byteLength ?? 0;

      const out = await client.replacePagesWithJPEGs(
        candidate.opfsKey,
        candidate.bytes,
        reps,
        origSize,
        targetBytes,
        outOpfsKey,
      );
      const res = out.result as pdfcomp.CompressResult;
      if (res.needsRasterFallback) {
        if (out.opfsKey) void client.deleteOpfsFile(out.opfsKey);
        return { saved: false, reason: "선별 교체 후에도 목표 용량을 초과했습니다." } as main.SelectiveRasterResult;
      }
      const recorded = recordOutput(savePath, out, savePath);
      candidateSrcs.delete(savePath);
      cleanupUrls(activeRasterUrls);
      client.recycleIfNeeded();
      return { saved: true, result: recorded, reason: "" } as main.SelectiveRasterResult;
    },
    async saveRasterizedPDF(raster, savePath, originalSize, targetBytes) {
      const bytePages = rasterResultToBytePages(raster);
      const canOpfs = await hasSufficientStorageQuota(targetBytes);
      const outOpfsKey = canOpfs ? nextOpfsKey("rast") : undefined;
      const out = await client.buildPDFFromJPEGs(bytePages, raster.pageDims, originalSize, targetBytes, outOpfsKey);
      const recorded = recordOutput(savePath, out, savePath);
      candidateSrcs.delete(savePath);
      cleanupUrls(activeRasterUrls);
      client.recycleIfNeeded();
      return recorded;
    },
    async discardCandidate(savePath) {
      candidateSrcs.delete(savePath);
      cleanupUrls(activeRasterUrls);
    },
    async createPreview(inputPaths, targetBytes) {
      cleanupUrls(activePreviewUrls);
      emitProgress(5, "미리보기 생성 중...");
      await client.preload();
      const { refs, totalBytes } = await resolveInputRefs(inputPaths);
      const merged = await client.mergeInputs(refs, undefined);
      const origBlob = await outputToBlob({ name: "orig.pdf", opfsKey: merged.opfsKey, bytes: merged.pdfBytes });
      const compOut = await client.compressInputs(refs, targetBytes, undefined, totalBytes, (pct, msg) => {
        emitProgress(pct, msg);
      });
      const compBlob = await outputToBlob({ name: "comp.pdf", opfsKey: compOut.opfsKey, bytes: compOut.pdfBytes });
      const origUrl = URL.createObjectURL(origBlob);
      const compUrl = URL.createObjectURL(compBlob);
      activePreviewUrls.push(origUrl, compUrl);
      const res = compOut.result as pdfcomp.CompressResult;
      client.recycleIfNeeded();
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
    },
    async openOrSaveOutput(outputPath) {
      const out = storedOutputs.get(outputPath);
      if (!out) {
        throw new Error("저장할 변환 파일을 찾을 수 없습니다.");
      }
      const blob = await outputToBlob(out);
      await saveOutputBlob(blob, out.name || outputPath || "에듀PDF_최적화.pdf");
    },
    disposeInputs(paths) {
      for (const p of paths) {
        const entry = storedInputs.get(p);
        if (entry?.opfsKey) {
          void client.deleteOpfsFile(entry.opfsKey);
        }
        storedInputs.delete(p);
      }
      if (storedInputs.size === 0) {
        for (const k of Array.from(storedOutputs.keys())) {
          releaseOutput(k);
        }
        candidateSrcs.clear();
        cleanupUrls(activePreviewUrls);
        cleanupUrls(activeRasterUrls);
        client.recycleIfNeeded();
      }
    },
    getRasterOptions() {
      const pool = getSharedJpegliPool();
      if (!pool.isAvailable()) return undefined;
      return {
        encodeRGBA: (rgba, width, height, quality) => pool.encodeRGBA(rgba, width, height, quality),
      };
    },
  };
}

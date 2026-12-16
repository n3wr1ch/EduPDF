import {
  MIN_FILE_FLOOR_BYTES,
  allocateNativeBudget,
  allocateRasterBudgetForItem,
  orderIndicesForNativePass,
  planBatchOutputNames,
  planOverflowRasterOrder,
  resolveMinFileFloorBytes,
  type BatchInputItem,
} from "./batchBudget";

export interface BatchFileOutcome {
  inputPath: string;
  inputName: string;
  outputName: string;
  outputPath: string;
  originalSize: number;
  compressedSize: number;
  pageCount: number;
  targetBytes: number;
  usedRasterFallback: boolean;
}

export interface BatchCompressionResult {
  outputDir: string;
  usedSubfolder: boolean;
  totalOriginalSize: number;
  totalCompressedSize: number;
  totalPages: number;
  targetBytes: number;
  items: BatchFileOutcome[];
}

export interface SingleCompressResult {
  outputPath: string;
  originalSize: number;
  compressedSize: number;
  targetBytes: number;
  pageCount: number;
  needsRasterFallback: boolean;
}

export interface RasterPlanLike {
  mode: string;
  pages: number[];
  pageCount: number;
  pageBudgetBytes: number;
}

export interface PageDimLike {
  widthPt: number;
  heightPt: number;
}

export interface RasterResultLike {
  pages: string[];
  rawPages?: Uint8Array[];
  pageDims: PageDimLike[];
  estimatedBytes: number;
  overTarget: boolean;
}

export interface SelectiveRasterResultLike extends RasterResultLike {
  pageNumbers: number[];
}

export interface SaveSelectiveRasterResponse {
  saved: boolean;
  result?: SingleCompressResult;
  reason?: string;
}

export interface BatchRasterOptions {
  encodeRGBA?: (rgba: Uint8Array, width: number, height: number, quality: number) => Promise<Uint8Array>;
  signal?: AbortSignal;
}

export interface SeparateBatchBackend {
  compressSingle(inputPath: string, savePath: string, targetBytes: number): Promise<SingleCompressResult>;
  planRasterPages(savePath: string, targetBytes: number): Promise<RasterPlanLike | null>;
  prepareMergedForRaster(inputPaths: string[]): Promise<string>;
  saveSelectiveRasterPDF(
    raster: SelectiveRasterResultLike,
    savePath: string,
    targetBytes: number,
  ): Promise<SaveSelectiveRasterResponse>;
  saveRasterizedPDF(
    raster: RasterResultLike,
    savePath: string,
    originalSize: number,
    targetBytes: number,
  ): Promise<SingleCompressResult>;
  commitCandidate(savePath: string): Promise<SingleCompressResult | void>;
  discardCandidate(savePath: string): Promise<void>;
}

export interface SeparateBatchRasterizer {
  rasterizeSelectedPages(
    pdfUrl: string,
    pageNumbers: number[],
    expectedPageCount: number,
    budgetBytes: number,
    onProgress?: (percent: number, message: string) => void,
    targetLabel?: string,
    options?: BatchRasterOptions,
  ): Promise<SelectiveRasterResultLike>;
  rasterizePdfToJpegs(
    pdfUrl: string,
    targetBytes: number,
    onProgress?: (percent: number, message: string) => void,
    targetLabel?: string,
    options?: BatchRasterOptions,
  ): Promise<RasterResultLike>;
}

export interface SeparateBatchParams {
  files: ReadonlyArray<BatchInputItem>;
  outputDir: string;
  usedSubfolder?: boolean;
  outputNames?: ReadonlyArray<string>;
  resolveOutputPath: (outputName: string, index: number) => string;
  totalSafeBytes: number;
  compactMode?: boolean;
  compactTargetSentinel?: number;
  targetLabel?: string;
  rasterSafetyRatio?: number;
  backend: SeparateBatchBackend;
  rasterizer: SeparateBatchRasterizer;
  rasterOptions?: BatchRasterOptions;
  signal?: AbortSignal;
  onProgress?: (percent: number, message: string) => void;
}

interface WorkingItemState {
  index: number;
  file: BatchInputItem;
  outputName: string;
  outputPath: string;
  originalSize: number;
  compressedSize: number;
  pageCount: number;
  targetBytes: number;
  pendingCandidate: boolean;
  usedRasterFallback: boolean;
}

function createAbortError(): Error {
  const err = new Error("변환이 취소되었습니다.");
  err.name = "AbortError";
  return err;
}

function throwIfAborted(signal?: AbortSignal): void {
  if (signal?.aborted) throw createAbortError();
}

function isAbortError(err: unknown, signal?: AbortSignal): boolean {
  return Boolean(signal?.aborted || (err instanceof Error && err.name === "AbortError"));
}

export async function runSeparateBatchCompression(
  params: SeparateBatchParams,
): Promise<BatchCompressionResult> {
  const {
    files,
    outputDir,
    usedSubfolder = false,
    resolveOutputPath,
    totalSafeBytes,
    compactMode = false,
    compactTargetSentinel = -2,
    targetLabel = "10MB",
    rasterSafetyRatio = 0.92,
    backend,
    rasterizer,
    rasterOptions,
    signal,
    onProgress,
  } = params;

  throwIfAborted(signal);

  if (files.length === 0) {
    return {
      outputDir,
      usedSubfolder,
      totalOriginalSize: 0,
      totalCompressedSize: 0,
      totalPages: 0,
      targetBytes: totalSafeBytes,
      items: [],
    };
  }

  const plannedNames = params.outputNames ?? planBatchOutputNames(files);
  if (plannedNames.length !== files.length) {
    throw new Error("outputNames length must match files length.");
  }

  const states: WorkingItemState[] = files.map((file, index) => ({
    index,
    file,
    outputName: plannedNames[index],
    outputPath: resolveOutputPath(plannedNames[index], index),
    originalSize: file.size,
    compressedSize: 0,
    pageCount: file.pageCount,
    targetBytes: 0,
    pendingCandidate: false,
    usedRasterFallback: false,
  }));

  const emitProgress = (percent: number, message: string) => {
    if (!signal?.aborted) onProgress?.(percent, message);
  };

  try {
    const nativeOrder = orderIndicesForNativePass(files);
    const effectiveMinFloor = resolveMinFileFloorBytes(totalSafeBytes, files.length, MIN_FILE_FLOOR_BYTES);
    let usedBytesSoFar = 0;
    let remainingOriginalSum = files.reduce((sum, file) => sum + file.size, 0);

    for (let step = 0; step < nativeOrder.length; step++) {
      throwIfAborted(signal);
      const idx = nativeOrder[step];
      const st = states[idx];
      const remainingCount = nativeOrder.length - step;
      const remainingBudget = Math.max(effectiveMinFloor, totalSafeBytes - usedBytesSoFar);
      const fileBudget = allocateNativeBudget({
        itemSize: st.file.size,
        remainingBudget,
        remainingOriginalSum,
        remainingCount,
        minFileFloorBytes: effectiveMinFloor,
      });

      const stage1Percent = 5 + Math.round((step / nativeOrder.length) * 55);
      emitProgress(stage1Percent, `${st.outputName} 최적화 중 (${step + 1}/${files.length})...`);

      const nativeTarget = compactMode ? compactTargetSentinel : fileBudget;
      const res = await backend.compressSingle(st.file.path, st.outputPath, nativeTarget);
      st.originalSize = res.originalSize || st.file.size;
      st.compressedSize = res.compressedSize;
      st.pageCount = res.pageCount || st.file.pageCount;
      st.outputPath = res.outputPath || st.outputPath;
      st.targetBytes = fileBudget;
      st.pendingCandidate = Boolean(res.needsRasterFallback);
      usedBytesSoFar += Math.min(res.compressedSize, fileBudget);
      remainingOriginalSum = Math.max(0, remainingOriginalSum - st.file.size);
      throwIfAborted(signal);
    }

    let totalCurrentSize = states.reduce((sum, st) => sum + st.compressedSize, 0);

    if (totalCurrentSize > totalSafeBytes) {
      const overflowOrder = planOverflowRasterOrder(
        states.map((st) => ({
          index: st.index,
          currentSize: st.compressedSize,
          originalSize: st.originalSize,
          pageCount: st.pageCount,
          pendingCandidate: st.pendingCandidate,
        })),
        totalSafeBytes,
      );

      const itemRasterOpts: BatchRasterOptions = { ...rasterOptions, signal };

      for (let pos = 0; pos < overflowOrder.length; pos++) {
        if (totalCurrentSize <= totalSafeBytes) break;
        throwIfAborted(signal);

        const idx = overflowOrder[pos];
        const st = states[idx];
        if (st.compressedSize <= effectiveMinFloor) continue;

        let remainingGroupCurrentSum = 0;
        for (let k = pos; k < overflowOrder.length; k++) {
          remainingGroupCurrentSum += states[overflowOrder[k]].compressedSize;
        }
        const remainingGroupCount = overflowOrder.length - pos;

        const { safeTargetBytes, rasterTargetBytes } = allocateRasterBudgetForItem({
          itemCurrentSize: st.compressedSize,
          remainingGroupCurrentSum,
          totalCurrentSize,
          totalTargetBytes: totalSafeBytes,
          remainingGroupCount,
          rasterSafetyRatio,
          minFileFloorBytes: effectiveMinFloor,
        });

        const basePercent = 60 + Math.round((pos / overflowOrder.length) * 35);
        const spanPercent = Math.max(1, Math.round(35 / overflowOrder.length));
        const itemProgress = (p: number, msg: string) => {
          emitProgress(basePercent + Math.round((p / 100) * spanPercent), `${st.outputName}: ${msg}`);
        };

        if (!st.pendingCandidate) {
          emitProgress(basePercent, `${st.outputName} 추가 압축 중...`);
          const retry = await backend.compressSingle(st.file.path, st.outputPath, safeTargetBytes);
          totalCurrentSize += retry.compressedSize - st.compressedSize;
          st.compressedSize = retry.compressedSize;
          st.outputPath = retry.outputPath || st.outputPath;
          st.pageCount = retry.pageCount || st.pageCount;
          st.targetBytes = safeTargetBytes;
          st.pendingCandidate = Boolean(retry.needsRasterFallback);
          throwIfAborted(signal);
          if (totalCurrentSize <= totalSafeBytes) break;
        }

        if (!st.pendingCandidate || totalCurrentSize <= totalSafeBytes) continue;

        const plan = await backend.planRasterPages(st.outputPath, safeTargetBytes).catch((err) => {
          if (isAbortError(err, signal)) throw err;
          return null;
        });
        throwIfAborted(signal);

        let savedSelectively = false;
        if (plan && plan.mode === "selective" && plan.pages.length > 0) {
          emitProgress(basePercent, `${st.outputName} 무거운 ${plan.pages.length}쪽 선별 변환 중...`);
          try {
            const srcUrl = await backend.prepareMergedForRaster([st.file.path]);
            throwIfAborted(signal);
            const selective = await rasterizer.rasterizeSelectedPages(
              srcUrl,
              plan.pages,
              plan.pageCount,
              plan.pageBudgetBytes,
              itemProgress,
              targetLabel,
              itemRasterOpts,
            );
            throwIfAborted(signal);
            const saved = await backend.saveSelectiveRasterPDF(
              selective,
              st.outputPath,
              safeTargetBytes,
            );
            if (saved.saved && saved.result) {
              totalCurrentSize += saved.result.compressedSize - st.compressedSize;
              st.compressedSize = saved.result.compressedSize;
              st.outputPath = saved.result.outputPath || st.outputPath;
              st.pageCount = saved.result.pageCount || st.pageCount;
              st.targetBytes = safeTargetBytes;
              st.pendingCandidate = false;
              st.usedRasterFallback = true;
              savedSelectively = true;
            }
            throwIfAborted(signal);
          } catch (selErr) {
            if (isAbortError(selErr, signal)) throw selErr;
          }
        }

        if (!savedSelectively) {
          emitProgress(basePercent, `${st.outputName} 고강도 변환 중...`);
          const srcUrl = await backend.prepareMergedForRaster([st.file.path]);
          throwIfAborted(signal);
          const raster = await rasterizer.rasterizePdfToJpegs(
            srcUrl,
            rasterTargetBytes,
            itemProgress,
            targetLabel,
            itemRasterOpts,
          );
          throwIfAborted(signal);
          const saved = await backend.saveRasterizedPDF(
            raster,
            st.outputPath,
            st.originalSize,
            safeTargetBytes,
          );
          totalCurrentSize += saved.compressedSize - st.compressedSize;
          st.compressedSize = saved.compressedSize;
          st.outputPath = saved.outputPath || st.outputPath;
          st.pageCount = saved.pageCount || st.pageCount;
          st.targetBytes = safeTargetBytes;
          st.pendingCandidate = false;
          st.usedRasterFallback = true;
          throwIfAborted(signal);
        }
      }
    }

    for (const st of states) {
      if (!st.pendingCandidate) continue;
      throwIfAborted(signal);
      const committed = await backend.commitCandidate(st.outputPath);
      st.pendingCandidate = false;
      if (committed) {
        st.compressedSize = committed.compressedSize;
        st.outputPath = committed.outputPath || st.outputPath;
        st.pageCount = committed.pageCount || st.pageCount;
      }
      throwIfAborted(signal);
    }

    emitProgress(100, "개별 파일 압축이 완료되었습니다.");

    const items: BatchFileOutcome[] = states.map((st) => ({
      inputPath: st.file.path,
      inputName: st.file.name,
      outputName: st.outputName,
      outputPath: st.outputPath,
      originalSize: st.originalSize,
      compressedSize: st.compressedSize,
      pageCount: st.pageCount,
      targetBytes: st.targetBytes,
      usedRasterFallback: st.usedRasterFallback,
    }));

    return {
      outputDir,
      usedSubfolder,
      totalOriginalSize: items.reduce((sum, item) => sum + item.originalSize, 0),
      totalCompressedSize: items.reduce((sum, item) => sum + item.compressedSize, 0),
      totalPages: items.reduce((sum, item) => sum + item.pageCount, 0),
      targetBytes: totalSafeBytes,
      items,
    };
  } catch (err) {
    for (const st of states) {
      if (st.pendingCandidate) {
        st.pendingCandidate = false;
        await backend.discardCandidate(st.outputPath).catch(() => {});
      }
    }
    throw err;
  }
}

import type { main, pdfcomp, updater } from "../../wailsjs/go/models";
import type { RasterOptions, RasterizeResult, SelectiveRasterizeResult } from "./rasterFallback";
import { createDesktopBackend } from "./backendDesktop";
import { bundledWebBackend } from "./backendWebEntry";

export interface ProgressEvent {
  percent: number;
  message: string;
}

export interface UpdateProgressEvent {
  stage: string;
  percent: number;
  downloaded: number;
  total: number;
  speedBps: number;
  message: string;
}

export interface AutoResizeWindowOptions {
  fileCount: number;
  isCompressing: boolean;
  hasResult: boolean;
}

export type EngineState = "idle" | "loading" | "ready" | "error";

export interface BatchOutputPlan {
  outputDir: string;
  outputPaths: string[];
  usedSubfolder: boolean;
}

/**
 * A browser-file inspection (web build only, not part of the Go/Wails model).
 * clearedExclusionPaths holds the earlier exclusion keys ("web:file-<id>/<name>")
 * of File objects that were excluded before and now inspected successfully.
 */
export type BrowserFileInspection = main.FileInspection & { clearedExclusionPaths?: string[] };

export interface EduPDFBackend {
  readonly isDesktop: boolean;
  getAppVersion(): Promise<string>;
  checkForUpdate(): Promise<updater.UpdateInfo | null>;
  applyUpdate(): Promise<void>;
  launchPendingUpdate(): Promise<void>;
  openExternalUrl(url: string): void;
  subscribeProgress(cb: (ev: ProgressEvent) => void): () => void;
  subscribeUpdateProgress(cb: (ev: UpdateProgressEvent) => void): () => void;
  registerNativeFileDrop(cb: (paths: string[]) => void): () => void;
  autoResizeWindow(opts: AutoResizeWindowOptions): Promise<void>;
  selectFilesWithWarnings(): Promise<main.FileInspection | null>;
  inspectFilePaths(paths: string[]): Promise<main.FileInspection>;
  inspectBrowserFiles?(files: FileList | File[]): Promise<BrowserFileInspection>;
  selectSavePath(defaultName: string): Promise<string>;
  selectSaveDirectory(): Promise<string>;
  prepareBatchOutputDir(dir: string, inputPaths: string[], outputNames: string[]): Promise<BatchOutputPlan>;
  compressAndMerge(inputPaths: string[], savePath: string, targetBytes: number): Promise<pdfcomp.CompressResult>;
  planRasterPages(savePath: string, targetBytes: number): Promise<pdfcomp.RasterPagePlan | null>;
  prepareMergedForRaster(inputPaths: string[]): Promise<string>;
  saveSelectiveRasterPDF(
    raster: SelectiveRasterizeResult,
    savePath: string,
    targetBytes: number,
  ): Promise<main.SelectiveRasterResult>;
  saveRasterizedPDF(
    raster: RasterizeResult,
    savePath: string,
    originalSize: number,
    targetBytes: number,
  ): Promise<pdfcomp.CompressResult>;
  commitCandidate(savePath: string): Promise<pdfcomp.CompressResult>;
  discardCandidate(savePath: string): Promise<void>;
  createPreview(inputPaths: string[], targetBytes: number): Promise<main.PreviewResponse>;
  createPreviewFromSaved(inputPaths: string[], savedOutputPath: string, targetBytes: number): Promise<main.PreviewResponse>;
  cleanupPreview(): Promise<void>;
  openOrSaveOutput(outputPath: string): Promise<void>;
  saveBatchZip?(outputPaths: string[], zipFileName: string): Promise<void>;
  disposeInputs?(paths: string[]): void;
  disposeOutputs?(outputPaths: string[]): void;
  subscribeEngineState?(cb: (state: EngineState) => void): () => void;
  getRasterOptions?(): RasterOptions | undefined;
  preloadEngine?(): Promise<void>;
  cancelCompression?(): Promise<void>;
}

let cachedBackendPromise: Promise<EduPDFBackend> | null = null;

/**
 * How long the web build waits for its backend chunk. A request that never
 * answers would otherwise keep every caller (mount, drop, file picker) waiting
 * with no retry offered.
 */
export const BACKEND_CHUNK_LOAD_TIMEOUT_MS = 60_000;

/**
 * Loads the web backend chunk, rejecting with a TimeoutError if it stalls.
 * The web build bundles backendWeb into the entry (backendWebEntry.web.ts), so
 * there this resolves without a network request; the dynamic import() remains
 * for the dev server and tests.
 */
function loadWebBackendChunk(): Promise<EduPDFBackend> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let timedOut = false;
  const chunk = (bundledWebBackend ? Promise.resolve(bundledWebBackend) : import("./backendWeb")).then((m) => {
    // A load that answers after its deadline must not create a second
    // backend next to the one a retry already connected.
    if (timedOut) throw new DOMException("웹 엔진 모듈 로드 시간이 초과되었습니다.", "TimeoutError");
    return m.createWebBackend();
  });
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      timedOut = true;
      reject(new DOMException("웹 엔진 모듈을 불러오지 못했습니다(응답 시간 초과). 다시 시도해 주세요.", "TimeoutError"));
    }, BACKEND_CHUNK_LOAD_TIMEOUT_MS);
  });
  chunk.catch(() => {});
  return Promise.race([chunk, deadline]).finally(() => {
    if (timer !== undefined) clearTimeout(timer);
  });
}

function isWebMode(): boolean {
  try {
    const metaEnv = (import.meta as unknown as { env?: { MODE?: string; DEV?: boolean } }).env;
    if (metaEnv?.MODE === "web") return true;
    const isWails =
      typeof window !== "undefined" &&
      Boolean((window as unknown as { go?: { main?: { App?: unknown } } }).go?.main?.App);
    if (metaEnv?.DEV && !isWails) return true;
  } catch {
    // CommonJS test environment falls back to desktop backend.
  }
  return false;
}

export async function getBackend(): Promise<EduPDFBackend> {
  if (!cachedBackendPromise) {
    if (isWebMode()) {
      const loading = loadWebBackendChunk();
      cachedBackendPromise = loading;
      // A failed or timed-out chunk load (network error, 503, stalled response)
      // must not stay cached: the next getBackend() call starts a fresh import
      // so the same tab can recover.
      loading.catch(() => {
        if (cachedBackendPromise === loading) cachedBackendPromise = null;
      });
    } else {
      cachedBackendPromise = Promise.resolve(createDesktopBackend());
    }
  }
  return cachedBackendPromise;
}

export function getSyncDesktopBackendIfAvailable(): EduPDFBackend | null {
  return isWebMode() ? null : createDesktopBackend();
}

import type { main, pdfcomp, updater } from "../../wailsjs/go/models";
import type { RasterOptions, RasterizeResult, SelectiveRasterizeResult } from "./rasterFallback";
import { createDesktopBackend } from "./backendDesktop";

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
  inspectBrowserFiles?(files: FileList | File[]): Promise<main.FileInspection>;
  selectSavePath(defaultName: string): Promise<string>;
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
  discardCandidate(savePath: string): Promise<void>;
  createPreview(inputPaths: string[], targetBytes: number): Promise<main.PreviewResponse>;
  createPreviewFromSaved(inputPaths: string[], savedOutputPath: string, targetBytes: number): Promise<main.PreviewResponse>;
  cleanupPreview(): Promise<void>;
  openOrSaveOutput(outputPath: string): Promise<void>;
  disposeInputs?(paths: string[]): void;
  getRasterOptions?(): RasterOptions | undefined;
}

let cachedBackendPromise: Promise<EduPDFBackend> | null = null;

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
      cachedBackendPromise = import("./backendWeb").then((m) => m.createWebBackend());
    } else {
      cachedBackendPromise = Promise.resolve(createDesktopBackend());
    }
  }
  return cachedBackendPromise;
}

export function getSyncDesktopBackendIfAvailable(): EduPDFBackend | null {
  return isWebMode() ? null : createDesktopBackend();
}

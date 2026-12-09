import {
  ApplyUpdate,
  CheckForUpdate,
  CleanupPreview,
  CommitGoCandidate,
  CompressAndMerge,
  CreatePreview,
  CreatePreviewFromSaved,
  DiscardGoCandidate,
  GetAppVersion,
  InspectFilesWithWarnings,
  LaunchPendingUpdate,
  OpenOutputFolder,
  PlanRasterPagesWithTarget,
  PrepareBatchOutputDir,
  PrepareMergedForRaster,
  SaveRasterizedPDF,
  SaveSelectiveRasterPDF,
  SelectPDFFilesWithWarnings,
  SelectSaveDirectory,
  SelectSavePath,
} from "../../wailsjs/go/main/App";
import {
  BrowserOpenURL,
  EventsOn,
  OnFileDrop,
  OnFileDropOff,
  ScreenGetAll,
  WindowGetSize,
  WindowIsFullscreen,
  WindowIsMaximised,
  WindowSetSize,
} from "../../wailsjs/runtime/runtime";
import type { AutoResizeWindowOptions, EduPDFBackend, ProgressEvent, UpdateProgressEvent } from "./backend";

const BASE_WINDOW_HEIGHT = 700;
const MIN_WINDOW_HEIGHT = 620;
const MAX_AUTO_WINDOW_HEIGHT = 850;
const QUEUE_FIXED_CHROME_HEIGHT = 500;
const FILE_ROW_HEIGHT = 72;
const QUEUE_BOTTOM_BUFFER = 20;

let lastAutoHeight: number | null = null;

export function createDesktopBackend(): EduPDFBackend {
  return {
    isDesktop: true,
    getAppVersion: () => GetAppVersion(),
    checkForUpdate: () => CheckForUpdate(),
    applyUpdate: () => ApplyUpdate(),
    launchPendingUpdate: () => LaunchPendingUpdate(),
    openExternalUrl: (url: string) => {
      BrowserOpenURL(url);
    },
    subscribeProgress: (cb: (ev: ProgressEvent) => void) => {
      const off = EventsOn("compress-progress", cb);
      return typeof off === "function" ? off : () => {};
    },
    subscribeUpdateProgress: (cb: (ev: UpdateProgressEvent) => void) => {
      const off = EventsOn("update-progress", cb);
      return typeof off === "function" ? off : () => {};
    },
    registerNativeFileDrop: (cb: (paths: string[]) => void) => {
      OnFileDrop((_x, _y, paths) => {
        cb(paths);
      }, false);
      return () => {
        if (typeof OnFileDropOff === "function") {
          OnFileDropOff();
        }
      };
    },
    async autoResizeWindow({ fileCount, isCompressing, hasResult }: AutoResizeWindowOptions) {
      if (
        typeof WindowGetSize !== "function" ||
        typeof WindowSetSize !== "function" ||
        typeof WindowIsMaximised !== "function" ||
        typeof WindowIsFullscreen !== "function"
      ) {
        return;
      }
      try {
        const [maximised, fullscreen] = await Promise.all([
          WindowIsMaximised(),
          WindowIsFullscreen(),
        ]);
        if (maximised || fullscreen) return;

        const size = await WindowGetSize();
        if (!size) return;

        let usableHeight =
          typeof window.screen?.availHeight === "number" && window.screen.availHeight > 300
            ? window.screen.availHeight
            : 0;

        if (typeof ScreenGetAll === "function") {
          const screens = await ScreenGetAll();
          const current =
            screens.find((s) => s.isCurrent) ??
            screens.find((s) => s.isPrimary) ??
            screens[0];
          const logicalHeight = (current as { size?: { height?: number } } | undefined)?.size?.height;
          if (typeof logicalHeight === "number" && logicalHeight > 300) {
            const screenUsable = logicalHeight - 48;
            usableHeight = usableHeight > 0 ? Math.min(usableHeight, screenUsable) : screenUsable;
          }
        }

        if (usableHeight <= 0) usableHeight = 1032;

        const margin = usableHeight >= 900 ? 120 : usableHeight >= 800 ? 76 : 24;
        const safeMaxHeight = Math.min(
          MAX_AUTO_WINDOW_HEIGHT,
          Math.max(MIN_WINDOW_HEIGHT, Math.floor(usableHeight - margin)),
        );

        const desiredHeight =
          !isCompressing && !hasResult && fileCount > 0
            ? Math.max(
                BASE_WINDOW_HEIGHT,
                QUEUE_FIXED_CHROME_HEIGHT + fileCount * FILE_ROW_HEIGHT + QUEUE_BOTTOM_BUFFER,
              )
            : BASE_WINDOW_HEIGHT;
        const targetH = Math.round(Math.min(desiredHeight, safeMaxHeight));

        const expectedH = lastAutoHeight ?? BASE_WINDOW_HEIGHT;
        if (Math.abs(size.h - expectedH) > 24) return;

        if (Math.abs(size.h - targetH) >= 8) {
          WindowSetSize(Math.round(size.w), targetH);
          lastAutoHeight = targetH;
        } else if (lastAutoHeight === null) {
          lastAutoHeight = size.h;
        }
      } catch {
        // Ignore transient window runtime errors.
      }
    },
    selectFilesWithWarnings: () => SelectPDFFilesWithWarnings(),
    inspectFilePaths: (paths: string[]) => InspectFilesWithWarnings(paths),
    selectSavePath: (defaultName: string) => SelectSavePath(defaultName),
    selectSaveDirectory: () => SelectSaveDirectory(),
    prepareBatchOutputDir: (dir: string, inputPaths: string[], outputNames: string[]) =>
      PrepareBatchOutputDir(dir, inputPaths, outputNames),
    compressAndMerge: (inputPaths: string[], savePath: string, targetBytes: number) =>
      CompressAndMerge(inputPaths, savePath, targetBytes),
    planRasterPages: (savePath: string, targetBytes: number) =>
      PlanRasterPagesWithTarget(savePath, targetBytes),
    prepareMergedForRaster: (inputPaths: string[]) => PrepareMergedForRaster(inputPaths),
    saveSelectiveRasterPDF: (raster, savePath, targetBytes) =>
      SaveSelectiveRasterPDF(raster.pageNumbers, raster.pages, raster.pageDims, savePath, targetBytes),
    saveRasterizedPDF: (raster, savePath, originalSize, targetBytes) =>
      SaveRasterizedPDF(raster.pages, raster.pageDims, savePath, originalSize, targetBytes),
    commitCandidate: (savePath: string) => CommitGoCandidate(savePath),
    discardCandidate: (savePath: string) => DiscardGoCandidate(savePath),
    createPreview: (inputPaths: string[], targetBytes: number) => CreatePreview(inputPaths, targetBytes),
    createPreviewFromSaved: (inputPaths: string[], savedOutputPath: string, targetBytes: number) =>
      CreatePreviewFromSaved(inputPaths, savedOutputPath, targetBytes),
    cleanupPreview: () => CleanupPreview(),
    openOrSaveOutput: (outputPath: string) => OpenOutputFolder(outputPath),
  };
}

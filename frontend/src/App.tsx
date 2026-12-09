import { useState, useEffect, useMemo, useRef } from "react";
import {
  FileUp,
  FileText,
  Trash2,
  ArrowUp,
  ArrowDown,
  ArrowLeft,
  FolderOpen,
  Download,
  CheckCircle2,
  AlertCircle,
  Loader2,
  X,
  Plus,
  Eye,
  ArrowRight,
  Sparkles,
  RotateCcw,
  ExternalLink,
  Globe,
  ShieldCheck,
  ArrowUpCircle,
  Image as ImageIcon,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { PdfPreview } from "./PdfPreview";
import {
  UpdateDialog,
  UpdateProgressState,
  UpdateStatus,
} from "./UpdateDialog";
import {
  rasterizePdfToJpegs,
  rasterizeSelectedPages,
  type RasterizeResult,
  type SelectiveRasterizeResult,
} from "@/lib/rasterFallback";
import {
  getBackend,
  getSyncDesktopBackendIfAvailable,
  type BrowserFileInspection,
  type EduPDFBackend,
} from "./lib/backend";
import { planBatchOutputNames, type OutputMode } from "./lib/batchBudget";
import {
  runSeparateBatchCompression,
  type BatchCompressionResult,
  type BatchFileOutcome,
} from "./lib/batchRunner";
import type { main, pdfcomp, updater } from "../wailsjs/go/models";

interface PDFFileItem {
  id: string;
  path: string;
  name: string;
  size: number;
  pageCount: number;
  kind: "pdf" | "image";
}

interface PendingInspection {
  epoch: number;
  done: boolean;
  result?: main.FileInspection | null;
  error?: string;
}

interface InspectionWarning {
  key: string;
  path?: string;
  message: string;
  /** Browser file name of a web exclusion, whose key is a per-file "web:file-N/name" id. */
  webName?: string;
}

/** File types the web file picker offers. */
const WEB_FILE_ACCEPT = ".pdf,.jpg,.jpeg,.png,.bmp,.gif,.webp,.tif,.tiff";

function webExcludedName(path: string): string | undefined {
  return /^web:(?:file-)?\d+\//.test(path) ? path.slice(path.indexOf("/") + 1) : undefined;
}

function formatInspectionWarnings(warnings: InspectionWarning[]): string {
  if (warnings.length === 0) return "";
  const groups = new Map<string, { count: number; suffixCounts: Map<string, number> }>();
  const entries = warnings.map(({ message, path }) => {
    const group = groups.get(message) ?? { count: 0, suffixCounts: new Map<string, number>() };
    groups.set(message, group);
    group.count++;
    const parts = path?.split(/[\\/]/) ?? [];
    const suffixes: string[] = [];
    for (let i = parts.length - 2; i >= 0; i--) {
      const suffix = parts.slice(i).join("/");
      suffixes.push(suffix);
      group.suffixCounts.set(suffix, (group.suffixCounts.get(suffix) ?? 0) + 1);
    }
    return { message, path, basename: parts[parts.length - 1], group, suffixes };
  });
  const lines = entries.map(({ message, path, basename, group, suffixes }) => {
    if (group.count === 1 || !path) return message;
    const label = suffixes.find(suffix => group.suffixCounts.get(suffix) === 1) ?? path;
    const filename = `(${basename})`;
    return message.endsWith(filename)
      ? `${message.slice(0, -filename.length)}(${label})`
      : `${message} (${label})`;
  });
  return [`파일 ${warnings.length}개를 제외했습니다.`, ...lines].join("\n");
}

interface ProgressState {
  percent: number;
  message: string;
}

type TargetMode = "general" | "poomui";

type CompressionOutcome =
  | { kind: "single"; mode: TargetMode; inputPaths: string[]; result: pdfcomp.CompressResult }
  | { kind: "batch"; mode: TargetMode; inputPaths: string[]; result: BatchCompressionResult };

const OUTPUT_MODE_STORAGE_KEY = "edupdf.outputMode";

function readSavedOutputMode(): OutputMode {
  try {
    const saved =
      typeof localStorage !== "undefined" ? localStorage.getItem(OUTPUT_MODE_STORAGE_KEY) : null;
    return saved === "separate" ? "separate" : "merge";
  } catch {
    return "merge";
  }
}

function outcomeOutputPaths(outcome: CompressionOutcome | null): string[] {
  if (!outcome) return [];
  return outcome.kind === "single"
    ? [outcome.result.outputPath]
    : outcome.result.items.map((item) => item.outputPath);
}

interface TargetPreset {
  mode: TargetMode;
  label: string;
  badgeLabel: string;
  toggleLabel: string;
  limitLabel: string;
  safeLabel: string;
  limitBytes: number;
  safeBytes: number;
  rasterTargetBytes: number;
  saveButtonLabel: string;
  separateSaveButtonLabel: string;
  fileSuffix: string;
  mergedDefaultName: string;
  batchZipName: string;
}

const TARGET_PRESETS: Record<TargetMode, TargetPreset> = {
  general: {
    mode: "general",
    label: "일반 첨부",
    badgeLabel: "10MB 미만",
    toggleLabel: "일반 · 10MB",
    limitLabel: "10MB",
    safeLabel: "9.5MiB",
    limitBytes: 10_000_000,
    safeBytes: 9_961_472,
    rasterTargetBytes: 9_200_000,
    saveButtonLabel: "에듀파인용(10MB 미만) 압축 저장",
    separateSaveButtonLabel: "개별 파일 총합(10MB 미만) 압축 저장",
    fileSuffix: "_에듀PDF.pdf",
    mergedDefaultName: "에듀PDF_병합최적화.pdf",
    batchZipName: "에듀PDF_개별최적화.zip",
  },
  poomui: {
    mode: "poomui",
    label: "품의용",
    badgeLabel: "5MB 미만",
    toggleLabel: "품의 · 5MB",
    limitLabel: "5MB",
    safeLabel: "4.75MiB",
    limitBytes: 5_000_000,
    safeBytes: 4_980_736,
    rasterTargetBytes: 4_450_000,
    saveButtonLabel: "품의용(5MB 미만) 압축 저장",
    separateSaveButtonLabel: "품의용 개별 총합(5MB 미만) 압축 저장",
    fileSuffix: "_품의용.pdf",
    mergedDefaultName: "에듀PDF_품의용_병합.pdf",
    batchZipName: "에듀PDF_품의용_개별최적화.zip",
  },
};

export default function App() {
  const [files, setFiles] = useState<PDFFileItem[]>([]);
  const [targetMode, setTargetMode] = useState<TargetMode>("general");
  const [outputMode, setOutputMode] = useState<OutputMode>(readSavedOutputMode);
  const [previewMode, setPreviewMode] = useState<TargetMode>("general");
  const [previewTitle, setPreviewTitle] = useState<string | null>(null);
  const [isDragging, setIsDragging] = useState(false);
  const [isCompressing, setIsCompressing] = useState(false);
  const [progress, setProgress] = useState<ProgressState>({ percent: 0, message: "" });
  const [lastOutcome, setLastOutcome] = useState<CompressionOutcome | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [inspectWarnings, setInspectWarnings] = useState<InspectionWarning[]>([]);

  const [isPreviewOpen, setIsPreviewOpen] = useState(false);
  const [isPreviewLoading, setIsPreviewLoading] = useState(false);
  const [previewData, setPreviewData] = useState<main.PreviewResponse | null>(null);

  const [appVersion, setAppVersion] = useState("");
  const [updateStatus, setUpdateStatus] = useState<UpdateStatus>("idle");
  const [updateInfo, setUpdateInfo] = useState<updater.UpdateInfo | null>(null);
  const [updateProgress, setUpdateProgress] = useState<UpdateProgressState>({
    stage: "",
    percent: 0,
    downloaded: 0,
    total: 0,
    speedBps: 0,
    message: "",
  });
  const [updateError, setUpdateError] = useState<string | null>(null);
  const [isUpdateDialogOpen, setIsUpdateDialogOpen] = useState(false);
  const [isUpdateBannerDismissed, setIsUpdateBannerDismissed] = useState(false);

  const [webEngineState, setWebEngineState] = useState<"idle" | "loading" | "ready" | "error">("idle");
  const [engineToast, setEngineToast] = useState<"ready" | "error" | null>(null);
  const prevWebEngineStateRef = useRef<"idle" | "loading" | "ready" | "error">("idle");
  const webEngineStateRef = useRef<"idle" | "loading" | "ready" | "error">("idle");
  const backendRef = useRef<EduPDFBackend | null>(getSyncDesktopBackendIfAvailable());
  const [isDesktop, setIsDesktop] = useState(() => backendRef.current?.isDesktop ?? false);
  const filesRef = useRef<PDFFileItem[]>([]);
  filesRef.current = files;
  // Web exclusion keys replaced by a newer same-named, same-reason exclusion
  // (old key -> new key), so a later success of the old File still finds the
  // warning shown in its place.
  const replacedExclusionKeysRef = useRef<Map<string, string>>(new Map());
  const isCompressingRef = useRef(false);
  const batchRunningRef = useRef(false);
  const compressionAbortRef = useRef<AbortController | null>(null);
  const compressionRunIdRef = useRef(0);
  const saveDialogOpenRef = useRef(false);
  const pendingInspectionsRef = useRef<PendingInspection[]>([]);
  const inputEpochRef = useRef(0);
  const previewReqIdRef = useRef(0);
  const previewBusyRef = useRef(false);
  const previewVisibleRef = useRef(false);
  const dragCounterRef = useRef(0);
  const lastOutcomeRef = useRef<CompressionOutcome | null>(null);
  /** Connects a backend loaded after mount (subscriptions, offline preload). */
  const connectBackendRef = useRef<((backend: EduPDFBackend) => void) | null>(null);

  const updateLastOutcome = (next: CompressionOutcome | null) => {
    lastOutcomeRef.current = next;
    setLastOutcome(next);
  };

  const applyWebEngineState = (next: "idle" | "loading" | "ready" | "error") => {
    const prev = prevWebEngineStateRef.current;
    prevWebEngineStateRef.current = next;
    webEngineStateRef.current = next;
    setWebEngineState(next);
    if (next === "ready" && prev !== "ready") {
      setEngineToast("ready");
    } else if (next === "error" && prev !== "error") {
      setEngineToast("error");
    } else if (next === "loading") {
      setEngineToast((curr) => (curr === "error" ? null : curr));
    }
  };

  const ensureBackend = async (): Promise<EduPDFBackend> => {
    if (backendRef.current) return backendRef.current;
    let b: EduPDFBackend;
    try {
      b = await getBackend();
    } catch (err) {
      // The web backend chunk failed to load: show the offline-preparation
      // retry; the retry button, file picker and drop load it again.
      if (!backendRef.current) applyWebEngineState("error");
      throw err;
    }
    if (!backendRef.current) {
      backendRef.current = b;
      setIsDesktop(b.isDesktop);
      connectBackendRef.current?.(b);
    }
    return backendRef.current;
  };

  const activePreset = TARGET_PRESETS[targetMode];
  const resultPreset = TARGET_PRESETS[lastOutcome?.mode ?? "general"];
  const previewPreset = TARGET_PRESETS[previewMode];

  const handleSelectOutputMode = (mode: OutputMode) => {
    if (mode === outputMode) return;
    invalidatePreview();
    setOutputMode(mode);
    try {
      if (typeof localStorage !== "undefined") {
        localStorage.setItem(OUTPUT_MODE_STORAGE_KEY, mode);
      }
    } catch {}
  };

  const invalidatePreview = () => {
    previewReqIdRef.current++;
    if (!previewVisibleRef.current) return;
    previewVisibleRef.current = false;
    setIsPreviewOpen(false);
    setPreviewTitle(null);
    setPreviewData(null);
    previewBusyRef.current = true;
    setIsPreviewLoading(true);
    void ensureBackend()
      .then((b) => b.cleanupPreview())
      .catch((err) => setErrorMsg(String(err)))
      .finally(() => {
        previewBusyRef.current = false;
        setIsPreviewLoading(false);
      });
  };

  const appendInspection = (inspection: main.FileInspection) => {
    const startFresh = inspection.files.length > 0 && lastOutcomeRef.current !== null;
    if (startFresh && lastOutcomeRef.current) {
      const outputsToDispose = outcomeOutputPaths(lastOutcomeRef.current);
      if (outputsToDispose.length > 0) {
        backendRef.current?.disposeOutputs?.(outputsToDispose);
      }
      const stalePaths = [
        ...new Set([
          ...filesRef.current.map((f) => f.path),
          ...lastOutcomeRef.current.inputPaths,
        ]),
      ];
      if (stalePaths.length > 0) {
        backendRef.current?.disposeInputs?.(stalePaths);
      }
      replacedExclusionKeysRef.current.clear();
    }
    const succeededPaths = new Set(inspection.files.map(f => f.path));
    // Earlier exclusion keys of the same File objects that now succeeded (web only).
    const clearedExclusionPaths = (inspection as BrowserFileInspection).clearedExclusionPaths ?? [];
    // Browser files carry only a name: N successes named X clear at most N
    // earlier exclusions of X, so the other same-named failures stay listed.
    const succeededWebNames = new Map<string, number>();
    for (const f of inspection.files) {
      if (f.path.startsWith("web:")) succeededWebNames.set(f.name, (succeededWebNames.get(f.name) ?? 0) + 1);
    }
    const warnings: InspectionWarning[] = inspection.excluded?.length
      ? inspection.excluded.map(({ path, message }) => {
        // Same-named browser files stay separate entries, but show only the name.
        const webName = webExcludedName(path);
        return { key: path, path: webName ?? path, message, webName };
      })
      : inspection.warnings.map(message => ({ key: message, message }));
    // A newer batch that excludes X again M times (and accepts it N times)
    // replaces at most N + M earlier web exclusions of X, one for one, so
    // same-named files that were not retried stay listed. Each re-exclusion
    // replaces, in order of preference: the entry of the same File (same
    // stable key), then an entry with the same name and reason, and only then
    // any entry with that name.
    if (startFresh || warnings.length || succeededPaths.size > 0) {
      setInspectWarnings(prev => {
        const byKey = new Map((startFresh ? [] : prev).map(warning => [warning.key, warning]));
        for (const path of succeededPaths) byKey.delete(path);
        // A File that failed before and succeeds now clears exactly its own
        // earlier exclusion, and that success no longer counts against the
        // other same-named exclusions below. It is used up even when there is
        // nothing left to clear (its entry was cleared by an earlier success or
        // replaced by a different-reason exclusion of another File): it is
        // this File's success, never evidence about another same-named file.
        const nameSuccesses = new Map(succeededWebNames);
        const replacedKeys = replacedExclusionKeysRef.current;
        for (const path of clearedExclusionPaths) {
          // Follow replacements (A -> A′ -> ...) to the entry shown now.
          let key = path;
          const seen = new Set<string>();
          while (!byKey.has(key) && replacedKeys.has(key) && !seen.has(key)) {
            seen.add(key);
            key = replacedKeys.get(key)!;
          }
          byKey.delete(key);
          const name = webExcludedName(path);
          const left = name === undefined ? 0 : nameSuccesses.get(name) ?? 0;
          if (name !== undefined && left > 0) nameSuccesses.set(name, left - 1);
        }
        // Re-exclusions of the same File keep their key and are overwritten below.
        const newKeys = new Set(warnings.map(w => w.key));
        const earlier = (match: (warning: InspectionWarning) => boolean) => {
          for (const [key, warning] of byKey) {
            if (!newKeys.has(key) && warning.webName !== undefined && match(warning)) return key;
          }
          return undefined;
        };
        const nameOnly = new Map(nameSuccesses);
        for (const w of warnings) {
          if (w.webName === undefined || byKey.has(w.key)) continue;
          const sameReason = earlier(prior => prior.webName === w.webName && prior.message === w.message);
          if (sameReason !== undefined) {
            byKey.delete(sameReason);
            replacedKeys.set(sameReason, w.key);
          } else nameOnly.set(w.webName, (nameOnly.get(w.webName) ?? 0) + 1);
        }
        for (const [name, count] of nameOnly) {
          for (let i = 0; i < count; i++) {
            const key = earlier(prior => prior.webName === name);
            if (key === undefined) break;
            byKey.delete(key);
          }
        }
        for (const warning of warnings) byKey.set(warning.key, warning);
        return [...byKey.values()];
      });
    }
    if (!inspection.files.length) return;
    invalidatePreview();
    setFiles((prev) => {
      const base = startFresh ? [] : prev;
      const existingPaths = new Set(base.map((f) => f.path));
      const additions: PDFFileItem[] = [];
      for (const info of inspection.files) {
        if (!existingPaths.has(info.path)) {
          existingPaths.add(info.path);
          additions.push({
            id: Math.random().toString(36).substring(2, 10),
            path: info.path,
            name: info.name,
            size: info.size,
            pageCount: info.pageCount,
            kind: info.kind === "image" ? "image" : "pdf",
          });
        }
      }
      return [...base, ...additions];
    });
    updateLastOutcome(null);
  };

  const flushPendingInspections = () => {
    if (saveDialogOpenRef.current || isCompressingRef.current) return;
    const queue = pendingInspectionsRef.current;
    const ready: PendingInspection[] = [];
    while (queue[0]?.done) {
      const slot = queue.shift()!;
      if (slot.epoch === inputEpochRef.current) ready.push(slot);
    }
    if (ready.length === 0) return;
    const flushErrors = [...new Set(ready.flatMap(slot => slot.error ? [slot.error] : []))];
    for (const slot of ready) {
      if (slot.result) appendInspection(slot.result);
    }
    if (ready.some(slot => Boolean(slot.error || slot.result))) {
      setErrorMsg(flushErrors.length > 0 ? flushErrors.join("\n") : null);
    }
  };

  const runInspection = async (inspect: () => Promise<main.FileInspection | null>, errorPrefix = "") => {
    if (saveDialogOpenRef.current || isCompressingRef.current) return;
    const startEpoch = inputEpochRef.current;
    const slot: PendingInspection = { epoch: startEpoch, done: false };
    pendingInspectionsRef.current.push(slot);
    try {
      slot.result = await inspect();
      if (startEpoch !== inputEpochRef.current && slot.result?.files?.length) {
        backendRef.current?.disposeInputs?.(slot.result.files.map((f) => f.path));
        slot.result = null;
      }
    } catch (err) {
      slot.error = errorPrefix + String(err);
    } finally {
      slot.done = true;
      flushPendingInspections();
    }
  };

  const invalidatePendingInspections = () => {
    inputEpochRef.current++;
    const paths = pendingInspectionsRef.current.flatMap(slot => slot.result?.files.map(f => f.path) ?? []);
    if (paths.length) backendRef.current?.disposeInputs?.(paths);
    pendingInspectionsRef.current = [];
  };

  useEffect(() => {
    let disposed = false;
    let offNativeDrop = () => {};
    let offProg = () => {};
    let offEngineState = () => {};
    let offUpdateProg = () => {};
    let startupCheckTimer: number | undefined;

    const setupBackend = (backend: EduPDFBackend) => {
      offNativeDrop = backend.registerNativeFileDrop((paths) => {
        dragCounterRef.current = 0;
        setIsDragging(false);
        if (!Array.isArray(paths) || paths.length === 0) return;
        return runInspection(() => backend.inspectFilePaths(paths));
      });

      offProg = backend.subscribeProgress((ev) => {
        if (batchRunningRef.current) return;
        if (ev && typeof ev.percent === "number") {
          setProgress({ percent: ev.percent, message: ev.message || "" });
        }
      });

      offUpdateProg = backend.subscribeUpdateProgress((ev) => {
        if (ev && typeof ev.percent === "number") {
          setUpdateProgress({
            stage: ev.stage || "",
            percent: ev.percent,
            downloaded: ev.downloaded || 0,
            total: ev.total || 0,
            speedBps: ev.speedBps || 0,
            message: ev.message || "",
          });
        }
      });

      backend
        .getAppVersion()
        .then((ver) => {
          if (ver) setAppVersion(ver);
        })
        .catch(() => {});

      if (!backend.isDesktop && backend.preloadEngine) {
        if (backend.subscribeEngineState) offEngineState = backend.subscribeEngineState(applyWebEngineState);
        void backend.preloadEngine().catch(() => {});
      }

      if (backend.isDesktop) {
        startupCheckTimer = window.setTimeout(async () => {
          try {
            const info = await backend.checkForUpdate();
            if (info) {
              setUpdateInfo(info);
              if (info.available) {
                setUpdateStatus("available");
              }
            }
          } catch {
            // Silent background check: keep offline or firewalled startups uninterrupted.
          }
        }, 1500);
      }
    };

    // Whichever call loads the backend first (mount, retry, file picker or
    // drop) connects it here, exactly once.
    connectBackendRef.current = (backend) => {
      if (!disposed) setupBackend(backend);
    };
    if (backendRef.current) {
      setupBackend(backendRef.current);
    } else {
      void ensureBackend().catch(() => {});
    }

    const handleDragEnter = (e: DragEvent) => {
      if (e.dataTransfer?.types?.includes("Files")) {
        dragCounterRef.current += 1;
        setIsDragging(true);
      }
    };
    const handleDragOver = (e: DragEvent) => {
      if (e.dataTransfer?.types?.includes("Files")) {
        e.preventDefault();
      }
    };
    const handleDragLeave = (e: DragEvent) => {
      if (e.dataTransfer?.types?.includes("Files")) {
        dragCounterRef.current = Math.max(0, dragCounterRef.current - 1);
        if (dragCounterRef.current === 0) {
          setIsDragging(false);
        }
      }
    };
    const handleDropVisual = (e: DragEvent) => {
      dragCounterRef.current = 0;
      setIsDragging(false);
      const dropped = e.dataTransfer?.files;
      if (!backendRef.current?.isDesktop && dropped && dropped.length > 0) {
        e.preventDefault();
        const fileList = Array.from(dropped);
        void runInspection(async () => {
          const b = await ensureBackend();
          if (!b.inspectBrowserFiles) return null;
          return b.inspectBrowserFiles(fileList);
        });
      }
    };

    window.addEventListener("dragenter", handleDragEnter);
    window.addEventListener("dragover", handleDragOver);
    window.addEventListener("dragleave", handleDragLeave);
    window.addEventListener("drop", handleDropVisual);

    return () => {
      disposed = true;
      connectBackendRef.current = null;
      compressionAbortRef.current?.abort();
      offNativeDrop();
      offProg();
      offUpdateProg();
      offEngineState();
      if (startupCheckTimer !== undefined) {
        window.clearTimeout(startupCheckTimer);
      }
      window.removeEventListener("dragenter", handleDragEnter);
      window.removeEventListener("dragover", handleDragOver);
      window.removeEventListener("dragleave", handleDragLeave);
      window.removeEventListener("drop", handleDropVisual);
    };
  }, []);

  useEffect(() => {
    const backend = backendRef.current;
    if (!backend?.isDesktop) return;
    void backend.autoResizeWindow({
      fileCount: files.length,
      isCompressing,
      hasResult: lastOutcome !== null,
    });
  }, [files.length, isCompressing, lastOutcome]);

  const totalOriginalSize = useMemo(
    () => files.reduce((acc, f) => acc + f.size, 0),
    [files],
  );
  const totalPages = useMemo(
    () => files.reduce((acc, f) => acc + f.pageCount, 0),
    [files],
  );
  const plannedBatchNames = useMemo(() => planBatchOutputNames(files), [files]);
  const isSeparateMulti = outputMode === "separate" && files.length > 1;

  // Web: open the file dialog synchronously inside the click (browsers open it
  // only while the click's user activation lasts) and queue an inspection only
  // once files were chosen, so a dialog that never opens or reports nothing
  // cannot hold the inspection queue. The backend is awaited afterwards.
  const openWebFilePicker = () => {
    if (saveDialogOpenRef.current || isCompressingRef.current) return;
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    input.accept = WEB_FILE_ACCEPT;
    input.addEventListener("change", () => {
      const picked = input.files ? Array.from(input.files) : [];
      if (picked.length === 0) return;
      void runInspection(async () => {
        const b = await ensureBackend();
        if (!b.inspectBrowserFiles) return null;
        return b.inspectBrowserFiles(picked);
      }, "파일을 불러오지 못했습니다: ");
    });
    input.click();
  };

  const handleSelectFiles = () => {
    if (!backendRef.current?.isDesktop) {
      openWebFilePicker();
      return;
    }
    return runInspection(
      () => backendRef.current!.selectFilesWithWarnings(),
      "파일을 불러오지 못했습니다: ",
    );
  };

  const removeFile = (id: string) => {
    invalidatePreview();
    setFiles((prev) => {
      const removed = prev.find((f) => f.id === id);
      if (removed) backendRef.current?.disposeInputs?.([removed.path]);
      return prev.filter((f) => f.id !== id);
    });
    updateLastOutcome(null);
  };

  const clearFiles = () => {
    invalidatePreview();
    invalidatePendingInspections();
    const pathsToDispose = [
      ...new Set([
        ...filesRef.current.map((f) => f.path),
        ...(lastOutcomeRef.current?.inputPaths ?? []),
      ]),
    ];
    backendRef.current?.disposeInputs?.(pathsToDispose);
    const outputsToDispose = outcomeOutputPaths(lastOutcomeRef.current);
    if (outputsToDispose.length > 0) backendRef.current?.disposeOutputs?.(outputsToDispose);
    updateLastOutcome(null);
    setFiles([]);
    setErrorMsg(null);
    setInspectWarnings([]);
    replacedExclusionKeysRef.current.clear();
  };

  const moveFile = (index: number, delta: -1 | 1) => {
    invalidatePreview();
    setFiles((prev) => {
      const target = index + delta;
      if (target < 0 || target >= prev.length) return prev;
      const next = [...prev];
      const [item] = next.splice(index, 1);
      next.splice(target, 0, item);
      return next;
    });
    updateLastOutcome(null);
  };

  const formatSize = (bytes: number) => {
    if (bytes <= 0) return "0 B";
    const k = 1000;
    const sizes = ["B", "KB", "MB", "GB"];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return `${parseFloat((bytes / Math.pow(k, i)).toFixed(2))} ${sizes[i]}`;
  };

  const calcSavingsPercent = (orig: number, comp: number) => {
    if (orig <= 0) return 0;
    return Math.max(0, Math.round(((orig - comp) / orig) * 100));
  };

  const handleCancelCompression = () => {
    if (!isCompressingRef.current) return;
    compressionRunIdRef.current++;
    compressionAbortRef.current?.abort();
    compressionAbortRef.current = null;
    batchRunningRef.current = false;
    isCompressingRef.current = false;
    setIsCompressing(false);
    setProgress({ percent: 0, message: "" });
    setErrorMsg(null);
    void backendRef.current?.cancelCompression?.();
  };

  const startCompression = async () => {
    if (!files.length || saveDialogOpenRef.current || isCompressingRef.current || previewBusyRef.current || previewVisibleRef.current) return;
    const backend = backendRef.current ?? (await ensureBackend());
    const controller = new AbortController();
    compressionAbortRef.current = controller;
    const runId = ++compressionRunIdRef.current;
    const runSeparateBatch = outputMode === "separate" && files.length > 1;
    saveDialogOpenRef.current = true;
    setIsCompressing(true);
    setProgress({
      percent: 0,
      message: backend.isDesktop
        ? (runSeparateBatch ? "저장 폴더 선택 중..." : "저장 위치 선택 중...")
        : "로컬 PDF 엔진 준비 중...",
    });
    setErrorMsg(null);
    const preset = activePreset;
    const inputPaths = files.map((f) => f.path);

    try {
      if (runSeparateBatch) {
        let selectedDir = "";
        try {
          selectedDir = await backend.selectSaveDirectory();
        } finally {
          saveDialogOpenRef.current = false;
          if (!selectedDir) flushPendingInspections();
        }
        if (!selectedDir || runId !== compressionRunIdRef.current || controller.signal.aborted) return;
        invalidatePendingInspections();
        isCompressingRef.current = true;
        batchRunningRef.current = true;
        updateLastOutcome(null);
        setProgress({
          percent: 3,
          message: `${preset.label}(${preset.badgeLabel}) 개별 압축 준비 중...`,
        });

        const outputNames = planBatchOutputNames(files);
        const batchPlan = await backend.prepareBatchOutputDir(selectedDir, inputPaths, outputNames);
        if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;

        const batchResult = await runSeparateBatchCompression({
          files,
          outputDir: batchPlan.outputDir,
          usedSubfolder: batchPlan.usedSubfolder,
          outputNames,
          resolveOutputPath: (_name, idx) => batchPlan.outputPaths[idx],
          totalSafeBytes: preset.safeBytes,
          targetLabel: preset.limitLabel,
          rasterSafetyRatio: preset.rasterTargetBytes / preset.safeBytes,
          backend: {
            compressSingle: (inputPath, savePath, targetBytes) =>
              backend.compressAndMerge([inputPath], savePath, targetBytes),
            planRasterPages: (savePath, targetBytes) =>
              backend.planRasterPages(savePath, targetBytes),
            prepareMergedForRaster: (paths) =>
              backend.prepareMergedForRaster(paths),
            saveSelectiveRasterPDF: (raster, savePath, targetBytes) =>
              backend.saveSelectiveRasterPDF(raster as SelectiveRasterizeResult, savePath, targetBytes),
            saveRasterizedPDF: (raster, savePath, originalSize, targetBytes) =>
              backend.saveRasterizedPDF(raster as RasterizeResult, savePath, originalSize, targetBytes),
            commitCandidate: (savePath) =>
              backend.commitCandidate(savePath),
            discardCandidate: (savePath) =>
              backend.discardCandidate(savePath),
          },
          rasterizer: { rasterizeSelectedPages, rasterizePdfToJpegs },
          rasterOptions: backend.getRasterOptions?.(),
          signal: controller.signal,
          onProgress: (percent, message) => {
            if (runId === compressionRunIdRef.current && !controller.signal.aborted) {
              setProgress({ percent, message });
            }
          },
        });
        if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
        setInspectWarnings([]);
        updateLastOutcome({
          kind: "batch",
          mode: preset.mode,
          inputPaths,
          result: batchResult,
        });
        return;
      }

      const baseName =
        files.length === 1
          ? (outputMode === "separate"
              ? planBatchOutputNames(files)[0]
              : files[0].name.replace(/\.[^.]+$/, "") + preset.fileSuffix)
          : preset.mergedDefaultName;

      let savePath = "";
      try {
        savePath = await backend.selectSavePath(baseName);
      } finally {
        saveDialogOpenRef.current = false;
        if (!savePath) flushPendingInspections();
      }
      if (!savePath || runId !== compressionRunIdRef.current || controller.signal.aborted) return;
      invalidatePendingInspections();
      isCompressingRef.current = true;
      updateLastOutcome(null);
      setProgress({
        percent: 5,
        message: `${preset.label}(${preset.badgeLabel}) 최적화 준비 중...`,
      });

      let result = await backend.compressAndMerge(inputPaths, savePath, preset.safeBytes);
      if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;

      if (result.needsRasterFallback) {
        const onProgress = (percent: number, message: string) => {
          if (runId === compressionRunIdRef.current && !controller.signal.aborted) {
            setProgress({ percent, message });
          }
        };
        const rasterOpts = { ...backend.getRasterOptions?.(), signal: controller.signal };
        try {
          const plan = await backend.planRasterPages(savePath, preset.safeBytes).catch(() => null);
          if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
          let savedSelectively = false;
          if (plan?.mode === "selective" && plan.pages.length > 0) {
            onProgress(12, `무거운 ${plan.pages.length}쪽만 선별 변환 중...`);
            try {
              const srcUrl = await backend.prepareMergedForRaster(inputPaths);
              if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
              const raster = await rasterizeSelectedPages(
                srcUrl, plan.pages, plan.pageCount, plan.pageBudgetBytes, onProgress, preset.limitLabel, rasterOpts,
              );
              if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
              const saved = await backend.saveSelectiveRasterPDF(
                raster, savePath, preset.safeBytes,
              );
              if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
              if (saved.saved && saved.result) {
                result = saved.result;
                savedSelectively = true;
              }
            } catch (selErr) {
              if (controller.signal.aborted || (selErr instanceof Error && selErr.name === "AbortError")) {
                throw selErr;
              }
              // Retain the candidate and its original snapshot for the full fallback.
            }
          }
          if (!savedSelectively) {
            onProgress(12, `${preset.limitLabel} 목표에 맞춰 고강도 정밀 변환 중...`);
            const srcUrl = await backend.prepareMergedForRaster(inputPaths);
            if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
            const raster = await rasterizePdfToJpegs(
              srcUrl, preset.rasterTargetBytes, onProgress, preset.limitLabel, rasterOpts,
            );
            if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
            result = await backend.saveRasterizedPDF(
              raster, savePath, result.originalSize, preset.safeBytes,
            );
            if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
          }
        } catch (err) {
          if (runId === compressionRunIdRef.current) {
            await backend.discardCandidate(savePath).catch(() => {});
          }
          throw err;
        }
      }

      if (runId !== compressionRunIdRef.current || controller.signal.aborted) return;
      setInspectWarnings([]);
      updateLastOutcome({
        kind: "single",
        mode: preset.mode,
        inputPaths,
        result,
      });
    } catch (err) {
      if (controller.signal.aborted || (err instanceof Error && err.name === "AbortError")) {
        return;
      }
      if (runId === compressionRunIdRef.current) {
        setErrorMsg(`변환 중 오류가 발생했습니다: ${String(err)}`);
      }
    } finally {
      if (runId === compressionRunIdRef.current) {
        compressionAbortRef.current = null;
        batchRunningRef.current = false;
        isCompressingRef.current = false;
        setIsCompressing(false);
      }
    }
  };

  const handlePreview = async () => {
    if (!files.length || saveDialogOpenRef.current || isCompressingRef.current || previewBusyRef.current || previewVisibleRef.current) return;
    const backend = backendRef.current ?? (await ensureBackend());
    const request = ++previewReqIdRef.current;
    previewBusyRef.current = true;
    setIsPreviewLoading(true);
    setErrorMsg(null);
    const singleOutcome = lastOutcome?.kind === "single" ? lastOutcome : null;
    try {
      const resp = singleOutcome
        ? await backend.createPreviewFromSaved(
            singleOutcome.inputPaths,
            singleOutcome.result.outputPath,
            TARGET_PRESETS[singleOutcome.mode].safeBytes,
          )
        : await backend.createPreview(files.map((f) => f.path), activePreset.safeBytes);
      if (request !== previewReqIdRef.current) {
        await backend.cleanupPreview();
        return;
      }
      setPreviewMode(singleOutcome ? singleOutcome.mode : targetMode);
      setPreviewTitle(null);
      setPreviewData(resp);
      previewVisibleRef.current = true;
      setIsPreviewOpen(true);
    } catch (err) {
      if (request === previewReqIdRef.current) setErrorMsg(`미리보기 생성 중 오류: ${String(err)}`);
    } finally {
      previewBusyRef.current = false;
      setIsPreviewLoading(false);
    }
  };

  const handlePreviewBatchItem = async (item: BatchFileOutcome) => {
    if (saveDialogOpenRef.current || isCompressingRef.current || previewBusyRef.current || previewVisibleRef.current) return;
    const outcome = lastOutcomeRef.current;
    if (!outcome || outcome.kind !== "batch") return;
    const backend = backendRef.current ?? (await ensureBackend());
    const request = ++previewReqIdRef.current;
    previewBusyRef.current = true;
    setIsPreviewLoading(true);
    setErrorMsg(null);
    try {
      const resp = await backend.createPreviewFromSaved(
        [item.inputPath],
        item.outputPath,
        TARGET_PRESETS[outcome.mode].safeBytes,
      );
      if (request !== previewReqIdRef.current) {
        await backend.cleanupPreview();
        return;
      }
      setPreviewMode(outcome.mode);
      setPreviewTitle(item.outputName);
      setPreviewData(resp);
      previewVisibleRef.current = true;
      setIsPreviewOpen(true);
    } catch (err) {
      if (request === previewReqIdRef.current) setErrorMsg(`미리보기 생성 중 오류: ${String(err)}`);
    } finally {
      previewBusyRef.current = false;
      setIsPreviewLoading(false);
    }
  };

  const handleOpenReleasePage = (url: string) => {
    void ensureBackend().then((b) =>
      b.openExternalUrl(url || "https://github.com/n3wr1ch/EduPDF/releases/latest"),
    );
  };

  const runUpdateCheck = async (openModal: boolean) => {
    const backend = backendRef.current ?? (await ensureBackend());
    if (!backend.isDesktop) return;
    setUpdateError(null);
    setUpdateStatus("checking");
    if (openModal) {
      setIsUpdateDialogOpen(true);
    }
    try {
      const info = await backend.checkForUpdate();
      setUpdateInfo(info);
      if (info?.available) {
        setIsUpdateBannerDismissed(false);
        setUpdateStatus("available");
      } else {
        setUpdateStatus("up-to-date");
      }
    } catch (err) {
      setUpdateError(String(err));
      setUpdateStatus("error");
    }
  };

  const handleStartUpdate = async () => {
    const backend = backendRef.current ?? (await ensureBackend());
    if (!backend.isDesktop || isCompressing) return;
    setUpdateError(null);
    setUpdateStatus("updating");
    setUpdateProgress({
      stage: "connecting",
      percent: 0,
      downloaded: 0,
      total: updateInfo?.assetSize || 0,
      speedBps: 0,
      message: "업데이트 서버에 연결하는 중...",
    });
    try {
      await backend.applyUpdate();
    } catch (err) {
      setUpdateError(String(err));
      setUpdateStatus("error");
    }
  };

  const handleRetryOfflineEngine = () => {
    const backend = backendRef.current;
    if (backend) {
      void backend.preloadEngine?.().catch(() => {});
    } else {
      // The backend itself failed to load: loading it again
      // connects it and starts its offline preparation.
      applyWebEngineState("loading");
      void ensureBackend().catch(() => {});
    }
  };

  const singleResult = lastOutcome?.kind === "single" ? lastOutcome.result : null;
  const batchResult = lastOutcome?.kind === "batch" ? lastOutcome.result : null;
  const isPassed = singleResult !== null && singleResult.compressedSize <= resultPreset.safeBytes && !singleResult.needsRasterFallback;
  const isBatchPassed = batchResult !== null && batchResult.totalCompressedSize <= resultPreset.safeBytes;
  const isOverSafeTarget = totalOriginalSize > activePreset.safeBytes;
  const isOverHardLimit = totalOriginalSize >= activePreset.limitBytes;
  const isFileQueueView = !isCompressing && !lastOutcome && files.length > 0;
  const isEmbed = useMemo(
    () =>
      !isDesktop &&
      typeof window !== "undefined" &&
      typeof window.location?.search === "string" &&
      new URLSearchParams(window.location.search).get("embed") === "1",
    [isDesktop],
  );
  const isStandaloneWeb = !isDesktop && !isEmbed;
  const containerWidthClass = isStandaloneWeb ? "max-w-[860px]" : "max-w-[720px]";

  useEffect(() => {
    if (engineToast !== "ready") return;
    const timer = window.setTimeout(() => {
      setEngineToast((curr) => (curr === "ready" ? null : curr));
    }, 4000);
    return () => window.clearTimeout?.(timer);
  }, [engineToast]);

  useEffect(() => {
    if (!isEmbed || typeof window === "undefined" || window.parent === window) return;
    window.parent.postMessage(
      { type: "edupdf-embed-preview", open: isPreviewOpen },
      window.location.origin,
    );
  }, [isEmbed, isPreviewOpen]);

  useEffect(() => {
    if (!isEmbed || typeof window === "undefined" || window.parent === window) return;
    window.parent.postMessage(
      { type: "edupdf-engine-state", state: webEngineState },
      window.location.origin,
    );
  }, [isEmbed, webEngineState]);

  useEffect(() => {
    if (!isEmbed || typeof window === "undefined") return;
    const onMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data as { type?: string } | null;
      if (!data) return;
      if (data.type === "edupdf-embed-preview-close") {
        invalidatePreview();
      } else if (data.type === "edupdf-engine-retry") {
        handleRetryOfflineEngine();
      } else if (data.type === "edupdf-embed-hello" && window.parent !== window) {
        window.parent.postMessage(
          { type: "edupdf-engine-state", state: webEngineStateRef.current },
          window.location.origin,
        );
      }
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, [isEmbed]);

  const warningMessage = useMemo(() => formatInspectionWarnings(inspectWarnings), [inspectWarnings]);
  const alertMessage = [errorMsg, warningMessage].filter(Boolean).join("\n");

  return (
    <div
      className={
        isEmbed
          ? "relative h-screen w-full overflow-hidden flex flex-col bg-white p-0"
          : isStandaloneWeb
            ? "relative h-screen w-full overflow-hidden flex flex-col px-6 pt-5 pb-4"
            : "relative h-screen w-full overflow-hidden flex flex-col justify-between px-6 py-4"
      }
    >
      {/* Full-Window Frosted Drop Overlay */}
      {isDragging && !isCompressing && (
        <div className="fixed inset-0 z-50 bg-indigo-950/25 backdrop-blur-sm flex items-center justify-center p-6 pointer-events-none">
          <div className="w-full max-w-lg rounded-3xl border-2 border-dashed border-indigo-400 bg-white/95 shadow-2xl p-10 flex flex-col items-center text-center animate-in fade-in zoom-in-95 duration-150">
            <div className="w-16 h-16 rounded-2xl bg-gradient-to-br from-indigo-600 to-violet-600 text-white flex items-center justify-center shadow-lg shadow-indigo-500/30 mb-4">
              <FileUp className="w-8 h-8" />
            </div>
            <p className="text-lg font-bold text-slate-900">여기에 놓아서 PDF · 이미지 추가</p>
            <p className="text-xs text-slate-500 mt-1">
              {outputMode === "separate"
                ? "PDF와 이미지(JPG·PNG·WebP 등)를 놓으면 각 파일명을 유지한 채 총합을 맞춰 압축합니다"
                : "PDF와 이미지(JPG·PNG·WebP 등)를 함께 놓으면 순서대로 자동 병합됩니다"}
            </p>
          </div>
        </div>
      )}

      {/* Header */}
      {!isEmbed && (
      <header className={`w-full ${containerWidthClass} mx-auto flex items-center justify-between shrink-0`}>
        {!isDesktop ? (
          <a
            href="../"
            title="에듀PDF 홈으로 돌아가기"
            className="flex items-center gap-3 group rounded-xl focus:outline-none focus-visible:ring-2 focus-visible:ring-indigo-500"
          >
            <img
              src="appicon.png"
              alt="에듀PDF"
              className="w-10 h-10 rounded-xl shadow-md shadow-indigo-500/20 group-hover:scale-105 transition-transform"
              draggable={false}
            />
            <div>
              <div className="flex items-center gap-2">
                <h1 className="text-xl font-extrabold tracking-tight text-slate-900 group-hover:text-indigo-700 transition-colors">에듀PDF</h1>
                <span className="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-semibold bg-indigo-50 text-indigo-700 border border-indigo-200/70">
                  에듀파인 10MB · 품의 5MB
                </span>
                <span className="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-semibold bg-emerald-50 text-emerald-700 border border-emerald-200/80">
                  웹 로컬 변환
                </span>
              </div>
              <p className="text-xs text-slate-500 mt-0.5">
                화질은 선명하게, 용량은 일반 10MB · 품의 5MB 미만으로 자동 최적화
              </p>
            </div>
          </a>
        ) : (
        <div className="flex items-center gap-3">
          <img
            src="appicon.png"
            alt="에듀PDF"
            className="w-10 h-10 rounded-xl shadow-md shadow-indigo-500/20"
            draggable={false}
          />
          <div>
            <div className="flex items-center gap-2">
              <h1 className="text-xl font-extrabold tracking-tight text-slate-900">에듀PDF</h1>
              <span className="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-semibold bg-indigo-50 text-indigo-700 border border-indigo-200/70">
                에듀파인 10MB · 품의 5MB
              </span>
            </div>
            <p className="text-xs text-slate-500 mt-0.5">
              화질은 선명하게, 용량은 일반 10MB · 품의 5MB 미만으로 자동 최적화
            </p>
          </div>
        </div>
        )}

        <div className="flex items-center gap-2 shrink-0">
          {!isDesktop && (
            <a
              href="../"
              className="inline-flex items-center gap-1 px-2.5 py-1.5 rounded-full text-xs font-semibold text-slate-600 hover:text-indigo-700 bg-white/90 hover:bg-indigo-50 border border-slate-200/80 hover:border-indigo-200 transition shadow-xs"
            >
              <ArrowLeft className="w-3.5 h-3.5" />
              <span>홈으로</span>
            </a>
          )}
          {updateInfo?.available && !isUpdateBannerDismissed && !isCompressing && (
            <div className="inline-flex items-center gap-1 pl-2.5 pr-1 py-1 rounded-full bg-indigo-50 border border-indigo-200/80 text-indigo-700 text-xs font-semibold shadow-xs">
              <button
                type="button"
                onClick={() => {
                  if (updateStatus !== "updating") {
                    setUpdateStatus("available");
                  }
                  setIsUpdateDialogOpen(true);
                }}
                className="inline-flex items-center gap-1.5 hover:text-indigo-900 transition tabular-nums"
              >
                <ArrowUpCircle className="w-3.5 h-3.5 text-indigo-600 shrink-0" />
                <span>v{updateInfo.latestVersion} 업데이트</span>
              </button>
              <button
                type="button"
                onClick={() => setIsUpdateBannerDismissed(true)}
                className="p-0.5 text-indigo-400 hover:text-indigo-700 hover:bg-indigo-100 rounded-full transition"
                aria-label="업데이트 알림 닫기"
              >
                <X className="w-3 h-3" />
              </button>
            </div>
          )}

          {files.length > 0 && !lastOutcome && (
            <div
              className={`px-3 py-1.5 rounded-full text-xs font-semibold tabular-nums border ${
                isOverSafeTarget
                  ? "bg-amber-50 text-amber-700 border-amber-200"
                  : "bg-emerald-50 text-emerald-700 border-emerald-200"
              }`}
            >
              {files.length}개 · {formatSize(totalOriginalSize)}
            </div>
          )}
        </div>
      </header>
      )}

      {/* Main Content Studio */}
      <main
        className={
          isEmbed
            ? "w-full flex-1 min-h-0 flex flex-col justify-center p-0"
            : isStandaloneWeb
              ? `w-full ${containerWidthClass} mx-auto flex-1 min-h-0 flex flex-col justify-start pt-4 pb-3`
              : `w-full ${containerWidthClass} mx-auto flex-1 min-h-0 flex flex-col justify-center py-3`
        }
      >
        {alertMessage && (
          <div className={`${isEmbed ? "mx-4 mt-3 mb-0" : "mb-3"} px-4 py-2.5 rounded-xl bg-red-50 border border-red-200 text-red-700 flex items-center justify-between text-xs shrink-0`}>
            <div className="flex items-center gap-2 min-w-0">
              <AlertCircle className="w-4 h-4 shrink-0" />
              <span role="alert" className="max-h-24 overflow-y-auto whitespace-pre-line break-words">{alertMessage}</span>
            </div>
            <button
              onClick={() => {
                setErrorMsg(null);
                setInspectWarnings([]);
              }}
              className="p-1 hover:bg-red-100 rounded-md shrink-0 ml-2"
            >
              <X className="w-3.5 h-3.5" />
            </button>
          </div>
        )}

        <div
          className={`${
            isEmbed
              ? "bg-white px-4 py-3 flex flex-col flex-1 min-h-0 max-h-full"
              : "bg-white/95 backdrop-blur-xl rounded-3xl border border-slate-200/80 shadow-[0_20px_50px_-15px_rgba(79,70,229,0.12)] p-5 flex flex-col max-h-full"
          } ${isFileQueueView ? "overflow-hidden" : "overflow-y-auto custom-scrollbar"}`}
        >
          {/* STATE 1: Processing */}
          {isCompressing ? (
            <div className="py-12 px-4 flex flex-col items-center text-center">
              <div className="relative mb-5">
                <div className="w-16 h-16 rounded-2xl bg-indigo-50 border border-indigo-100 flex items-center justify-center">
                  <Loader2 className="w-8 h-8 animate-spin text-indigo-600" />
                </div>
              </div>
              <p className="text-3xl font-extrabold text-slate-900 tabular-nums tracking-tight">
                {progress.percent}%
              </p>
              <p className="text-sm font-medium text-slate-600 mt-1.5 mb-6">
                {progress.message ||
                  `${activePreset.limitLabel} 기준에 맞춰 최적화하는 중...`}
              </p>
              <div className="w-full max-w-md">
                <Progress value={progress.percent} className="w-full" />
              </div>
              <p className="text-[11px] text-slate-400 mt-4">
                원본 화질 보호를 위해 무리사이즈 고화질 압축부터 단계적으로 적용됩니다
              </p>
              {!isDesktop && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={handleCancelCompression}
                  className="mt-4 rounded-xl border-slate-200 text-slate-600 hover:text-slate-900"
                >
                  변환 취소
                </Button>
              )}
            </div>
          ) : singleResult ? (
            <div className="py-2 flex flex-col">
              <div className="flex items-center justify-between mb-5">
                <div className="flex items-center gap-2.5">
                  <div className={`w-10 h-10 rounded-xl flex items-center justify-center ${isPassed ? "bg-emerald-100 text-emerald-600" : "bg-amber-100 text-amber-700"}`}>
                    {isPassed ? <CheckCircle2 className="w-6 h-6" /> : <AlertCircle className="w-6 h-6" />}
                  </div>
                  <div>
                    <h2 className="text-lg font-bold text-slate-900">
                      {isPassed ? `${resultPreset.label} 업로드 준비 완료` : "목표 용량 초과 (파일 분할 필요)"}
                    </h2>
                    <p className="text-xs text-slate-500">
                      총 {singleResult.pageCount}페이지
                    </p>
                  </div>
                </div>
                <span
                  className={`px-3 py-1 rounded-full text-xs font-bold ${
                    isPassed
                      ? "bg-emerald-100 text-emerald-700"
                      : "bg-amber-100 text-amber-700"
                  }`}
                >
                  {isPassed
                    ? `${resultPreset.limitLabel} 미만 통과`
                    : "안전 목표 초과"}
                </span>
              </div>

              {/* Before -> After Metric Card */}
              <div className="grid grid-cols-[1fr_auto_1fr] items-center gap-3 p-5 rounded-2xl bg-slate-50 border border-slate-200/70 mb-4">
                <div className="text-center">
                  <p className="text-[11px] font-medium text-slate-400 uppercase tracking-wider">
                    원본 용량
                  </p>
                  <p className="text-xl font-bold text-slate-600 tabular-nums mt-1">
                    {formatSize(singleResult.originalSize)}
                  </p>
                </div>

                <div className="flex flex-col items-center gap-1 px-2">
                  <div className="w-8 h-8 rounded-full bg-indigo-100 text-indigo-600 flex items-center justify-center">
                    <ArrowRight className="w-4 h-4" />
                  </div>
                  <span className="text-[11px] font-bold text-emerald-600 bg-emerald-50 border border-emerald-200 px-2 py-0.5 rounded-full tabular-nums">
                    -{calcSavingsPercent(singleResult.originalSize, singleResult.compressedSize)}% 절감
                  </span>
                </div>

                <div className="text-center">
                  <p className="text-[11px] font-medium text-indigo-500 uppercase tracking-wider">
                    최적화 용량
                  </p>
                  <p className="text-2xl font-extrabold text-indigo-600 tabular-nums mt-1">
                    {formatSize(singleResult.compressedSize)}
                  </p>
                </div>
              </div>

              <div className="px-3.5 py-2.5 rounded-xl bg-slate-50 border border-slate-200/60 text-xs text-slate-500 mb-5 flex items-center justify-between gap-2">
                <span className="truncate">{isDesktop ? "저장 위치: " : "파일명: "}{singleResult.outputPath}</span>
              </div>

              <div className="flex items-center gap-2.5">
                <Button
                  className="flex-1 h-11 rounded-xl bg-gradient-to-r from-indigo-600 to-violet-600 hover:from-indigo-700 hover:to-violet-700 text-white shadow-lg shadow-indigo-500/25 gap-2 font-semibold"
                  onClick={() =>
                    ensureBackend()
                      .then((b) => b.openOrSaveOutput(singleResult.outputPath))
                      .catch((err) =>
                        setErrorMsg(`${isDesktop ? "폴더를 열지" : "파일을 저장하지"} 못했습니다: ${String(err)}`),
                      )
                  }
                >
                  {isDesktop ? <FolderOpen className="w-4 h-4" /> : <Download className="w-4 h-4" />}
                  {isDesktop ? "폴더에서 파일 보기" : "PDF 파일 저장 (다운로드)"}
                </Button>
                <Button
                  variant="outline"
                  className="h-11 px-4 rounded-xl border-slate-200 hover:bg-slate-50 text-slate-700 gap-1.5 font-medium"
                  disabled={isPreviewLoading || isCompressing}
                  onClick={handlePreview}
                >
                  {isPreviewLoading ? (
                    <Loader2 className="w-4 h-4 animate-spin" />
                  ) : (
                    <Eye className="w-4 h-4" />
                  )}
                  품질 비교 보기
                </Button>
              </div>
              <Button
                variant="outline"
                className="mt-2.5 w-full h-11 rounded-xl bg-indigo-50/90 hover:bg-indigo-100 border-indigo-200 text-indigo-700 hover:text-indigo-800 gap-2 font-semibold shadow-xs"
                onClick={clearFiles}
              >
                <RotateCcw className="w-4 h-4" />
                다른 파일 변환하기 (새 작업)
              </Button>
              <p className="mt-2 text-center text-[11px] text-slate-400">
                또는 새 PDF·이미지를 창 아무 곳에나 바로 끌어다 놓으세요
              </p>
            </div>
          ) : batchResult ? (
            <div className="py-1.5 flex flex-col">
              <div className="flex items-center justify-between mb-4">
                <div className="flex items-center gap-2.5">
                  <div className={`w-10 h-10 rounded-xl flex items-center justify-center ${isBatchPassed ? "bg-emerald-100 text-emerald-600" : "bg-amber-100 text-amber-700"}`}>
                    {isBatchPassed ? <CheckCircle2 className="w-6 h-6" /> : <AlertCircle className="w-6 h-6" />}
                  </div>
                  <div>
                    <h2 className="text-lg font-bold text-slate-900">
                      {isBatchPassed
                        ? `${resultPreset.label} 개별 파일 준비 완료`
                        : "총합 목표 용량 초과 (일부 파일 분할 필요)"}
                    </h2>
                    <p className="text-xs text-slate-500 tabular-nums">
                      총 {batchResult.items.length}개 파일 · {batchResult.totalPages}페이지
                    </p>
                  </div>
                </div>
                <span
                  className={`px-3 py-1 rounded-full text-xs font-bold shrink-0 ${
                    isBatchPassed
                      ? "bg-emerald-100 text-emerald-700"
                      : "bg-amber-100 text-amber-700"
                  }`}
                >
                  {isBatchPassed
                    ? `총합 ${resultPreset.limitLabel} 미만 통과`
                    : "안전 목표 초과"}
                </span>
              </div>

              <div className="grid grid-cols-[1fr_auto_1fr] items-center gap-3 p-4 rounded-2xl bg-slate-50 border border-slate-200/70 mb-3">
                <div className="text-center">
                  <p className="text-[11px] font-medium text-slate-400 uppercase tracking-wider">
                    원본 총합
                  </p>
                  <p className="text-xl font-bold text-slate-600 tabular-nums mt-0.5">
                    {formatSize(batchResult.totalOriginalSize)}
                  </p>
                </div>

                <div className="flex flex-col items-center gap-1 px-2">
                  <div className="w-8 h-8 rounded-full bg-indigo-100 text-indigo-600 flex items-center justify-center">
                    <ArrowRight className="w-4 h-4" />
                  </div>
                  <span className="text-[11px] font-bold text-emerald-600 bg-emerald-50 border border-emerald-200 px-2 py-0.5 rounded-full tabular-nums">
                    -{calcSavingsPercent(batchResult.totalOriginalSize, batchResult.totalCompressedSize)}% 절감
                  </span>
                </div>

                <div className="text-center">
                  <p className="text-[11px] font-medium text-indigo-500 uppercase tracking-wider">
                    최적화 총합
                  </p>
                  <p className="text-2xl font-extrabold text-indigo-600 tabular-nums mt-0.5">
                    {formatSize(batchResult.totalCompressedSize)}
                  </p>
                </div>
              </div>

              {isDesktop && batchResult.outputDir && (
                <div className="px-3.5 py-2 rounded-xl bg-slate-50 border border-slate-200/60 text-xs text-slate-500 mb-3 flex items-center justify-between gap-2">
                  <span className="truncate">저장 폴더: {batchResult.outputDir}</span>
                  {batchResult.usedSubfolder && (
                    <span className="px-2 py-0.5 rounded-full text-[11px] font-semibold bg-emerald-50 text-emerald-700 border border-emerald-200 shrink-0">
                      원본 보호 · 새 폴더 저장
                    </span>
                  )}
                </div>
              )}

              <div className="max-h-[240px] overflow-y-auto space-y-1.5 pr-1 custom-scrollbar mb-4">
                {batchResult.items.map((item) => (
                  <div
                    key={item.outputPath}
                    className="flex items-center justify-between gap-2 px-3 py-2 rounded-xl border border-slate-200/70 bg-slate-50/70 hover:bg-white transition-colors"
                  >
                    <div className="min-w-0 flex-1">
                      <p className="text-xs font-semibold text-slate-800 truncate">
                        {item.outputName}
                      </p>
                      <p className="text-[11px] text-slate-500 tabular-nums mt-0.5">
                        {item.pageCount}쪽 · {formatSize(item.originalSize)} →{" "}
                        <span className="font-semibold text-indigo-600">{formatSize(item.compressedSize)}</span>{" "}
                        (-{calcSavingsPercent(item.originalSize, item.compressedSize)}%)
                      </p>
                    </div>
                    <div className="flex items-center gap-1.5 shrink-0">
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        className="h-7 px-2.5 rounded-lg border-slate-200 text-[11px] font-medium text-slate-700 hover:bg-slate-100 gap-1"
                        disabled={isPreviewLoading || isCompressing}
                        onClick={() => handlePreviewBatchItem(item)}
                      >
                        <Eye className="w-3 h-3" />
                        품질 비교
                      </Button>
                      {isDesktop ? (
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 rounded-lg text-slate-500 hover:text-indigo-700 hover:bg-indigo-50"
                          title="폴더에서 보기"
                          aria-label={`${item.outputName} 폴더에서 보기`}
                          onClick={() =>
                            ensureBackend()
                              .then((b) => b.openOrSaveOutput(item.outputPath))
                              .catch((err) => setErrorMsg(`폴더를 열지 못했습니다: ${String(err)}`))
                          }
                        >
                          <FolderOpen className="w-3.5 h-3.5" />
                        </Button>
                      ) : (
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-7 px-2.5 rounded-lg border-indigo-200 bg-indigo-50/70 text-indigo-700 hover:bg-indigo-100 text-[11px] font-semibold gap-1"
                          onClick={() =>
                            ensureBackend()
                              .then((b) => b.openOrSaveOutput(item.outputPath))
                              .catch((err) => setErrorMsg(`파일을 저장하지 못했습니다: ${String(err)}`))
                          }
                        >
                          <Download className="w-3 h-3" />
                          저장
                        </Button>
                      )}
                    </div>
                  </div>
                ))}
              </div>

              <Button
                className="w-full h-11 rounded-xl bg-gradient-to-r from-indigo-600 to-violet-600 hover:from-indigo-700 hover:to-violet-700 text-white shadow-lg shadow-indigo-500/25 gap-2 font-semibold"
                onClick={() =>
                  ensureBackend()
                    .then((b) =>
                      isDesktop
                        ? b.openOrSaveOutput(batchResult.outputDir)
                        : b.saveBatchZip?.(
                            batchResult.items.map((item) => item.outputPath),
                            resultPreset.batchZipName,
                          ),
                    )
                    .catch((err) =>
                      setErrorMsg(
                        `${isDesktop ? "저장 폴더를 열지" : "ZIP 파일을 저장하지"} 못했습니다: ${String(err)}`,
                      ),
                    )
                }
              >
                {isDesktop ? <FolderOpen className="w-4 h-4" /> : <Download className="w-4 h-4" />}
                {isDesktop
                  ? "저장 폴더 열기"
                  : `전체 ZIP 다운로드 (${batchResult.items.length}개)`}
              </Button>
              <Button
                variant="outline"
                className="mt-2.5 w-full h-11 rounded-xl bg-indigo-50/90 hover:bg-indigo-100 border-indigo-200 text-indigo-700 hover:text-indigo-800 gap-2 font-semibold shadow-xs"
                onClick={clearFiles}
              >
                <RotateCcw className="w-4 h-4" />
                다른 파일 변환하기 (새 작업)
              </Button>
              <p className="mt-2 text-center text-[11px] text-slate-400">
                또는 새 PDF·이미지를 창 아무 곳에나 바로 끌어다 놓으세요
              </p>
            </div>
          ) : (
            <div className={isEmbed ? "flex flex-col flex-1 min-h-0" : "flex flex-col min-h-0"}>
              <div
                className={`${
                  isEmbed ? "mb-2.5 pb-2 gap-x-2 gap-y-1.5" : "mb-3 pb-2.5 gap-x-3 gap-y-2"
                } border-b border-slate-200/80 flex flex-wrap items-center justify-between shrink-0`}
              >
                <div className={`flex items-center ${isEmbed ? "gap-1.5" : "gap-2"} shrink-0`}>
                  <span
                    className={`${
                      isEmbed ? "text-[11px]" : "text-xs"
                    } font-bold text-slate-700 whitespace-nowrap`}
                  >
                    {isEmbed ? "기준" : "압축 기준"}
                  </span>
                  <div
                    role="radiogroup"
                    aria-label="목표 용량 선택"
                    className="relative grid grid-cols-2 p-0.5 rounded-lg bg-slate-100 border border-slate-200/80 shrink-0"
                  >
                    <div
                      aria-hidden="true"
                      className={`absolute top-0.5 bottom-0.5 left-0.5 w-[calc(50%-2px)] rounded-md bg-white shadow-xs pointer-events-none transition-transform duration-200 ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none ${
                        targetMode === "poomui" ? "translate-x-full" : "translate-x-0"
                      }`}
                    />
                    {(["general", "poomui"] as TargetMode[]).map((mode) => {
                      const preset = TARGET_PRESETS[mode];
                      const selected = targetMode === mode;
                      const activeColor =
                        mode === "poomui" ? "text-violet-700" : "text-indigo-700";
                      return (
                        <button
                          key={mode}
                          type="button"
                          role="radio"
                          aria-checked={selected}
                          onClick={() => {
                            if (selected) return;
                            invalidatePreview();
                            setTargetMode(mode);
                          }}
                          className={`relative z-10 ${
                            isEmbed ? "px-2 py-1 text-[11px]" : "px-2.5 py-1 text-xs"
                          } rounded-md font-semibold tabular-nums whitespace-nowrap transition-colors duration-150 motion-reduce:transition-none ${
                            selected ? activeColor : "text-slate-500 hover:text-slate-900"
                          }`}
                        >
                          {preset.toggleLabel}
                        </button>
                      );
                    })}
                  </div>
                </div>

                <div className={`flex items-center ${isEmbed ? "gap-1.5" : "gap-2"} shrink-0`}>
                  <span
                    className={`${
                      isEmbed ? "text-[11px]" : "text-xs"
                    } font-bold text-slate-700 whitespace-nowrap`}
                  >
                    {isEmbed ? "출력" : "출력 방식"}
                  </span>
                  <div
                    role="radiogroup"
                    aria-label="출력 방식 선택"
                    className="relative grid grid-cols-2 p-0.5 rounded-lg bg-slate-100 border border-slate-200/80 shrink-0"
                  >
                    <div
                      aria-hidden="true"
                      className={`absolute top-0.5 bottom-0.5 left-0.5 w-[calc(50%-2px)] rounded-md bg-white shadow-xs pointer-events-none transition-transform duration-200 ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none ${
                        outputMode === "separate" ? "translate-x-full" : "translate-x-0"
                      }`}
                    />
                    {(
                      [
                        { mode: "merge" as OutputMode, label: "하나로 병합" },
                        { mode: "separate" as OutputMode, label: "개별 유지" },
                      ]
                    ).map(({ mode, label }) => {
                      const selected = outputMode === mode;
                      return (
                        <button
                          key={mode}
                          type="button"
                          role="radio"
                          aria-checked={selected}
                          onClick={() => handleSelectOutputMode(mode)}
                          className={`relative z-10 ${
                            isEmbed ? "px-2 py-1 text-[11px]" : "px-2.5 py-1 text-xs"
                          } rounded-md font-semibold whitespace-nowrap transition-colors duration-150 motion-reduce:transition-none ${
                            selected ? "text-indigo-700" : "text-slate-500 hover:text-slate-900"
                          }`}
                        >
                          {label}
                        </button>
                      );
                    })}
                  </div>
                </div>
              </div>

              {files.length === 0 ? (
            /* STATE 3: Empty Dropzone */
            <div
              onClick={handleSelectFiles}
              className={`rounded-2xl border-2 border-dashed border-slate-200 hover:border-indigo-400 hover:bg-indigo-50/25 transition-all duration-200 ${
                isEmbed ? "py-4 px-4 flex-1" : "py-5 px-6"
              } flex flex-col items-center justify-center text-center cursor-pointer group`}
            >
              <div className="w-14 h-14 rounded-2xl bg-gradient-to-br from-indigo-50 to-violet-50 border border-indigo-100 text-indigo-600 flex items-center justify-center mb-3 group-hover:scale-105 group-hover:shadow-md group-hover:shadow-indigo-500/10 transition-all">
                <FileUp className="w-7 h-7" />
              </div>

              <h2 className="text-lg font-bold text-slate-900 mb-1.5">
                PDF 또는 이미지를 끌어다 놓거나 선택하세요
              </h2>
              <p className="text-xs text-slate-500 max-w-md leading-relaxed mb-4">
                {outputMode === "separate" ? (
                  <>
                    여러 PDF와 이미지(JPG·PNG·WebP·BMP·TIFF·GIF)의 파일명을 그대로 유지한 채,
                    <br />
                    전체 파일 총합을 에듀파인 {activePreset.label} 기준(
                    {activePreset.limitLabel} 미만)으로 맞춰드립니다.
                  </>
                ) : (
                  <>
                    여러 PDF와 이미지(JPG·PNG·WebP·BMP·TIFF·GIF)를 순서대로 하나의 PDF로 합친 뒤,
                    <br />
                    사진 가로줄이나 깨짐 없이 에듀파인 {activePreset.label} 기준(
                    {activePreset.limitLabel} 미만)으로 맞춰드립니다.
                  </>
                )}
              </p>

              <Button
                type="button"
                className="h-11 px-6 rounded-xl bg-gradient-to-r from-indigo-600 to-violet-600 hover:from-indigo-700 hover:to-violet-700 text-white shadow-lg shadow-indigo-500/25 font-semibold gap-2 pointer-events-none"
              >
                <Plus className="w-4 h-4" />
                PDF · 이미지 선택하기
              </Button>

              <div className="flex flex-wrap items-center justify-center gap-2 mt-4">
                {(outputMode === "separate"
                  ? [
                      `${activePreset.limitLabel} 미만 총합 맞춤`,
                      "원본 파일명 유지",
                      "PDF · 이미지 개별 변환",
                    ]
                  : [
                      `${activePreset.limitLabel} 미만 자동 맞춤`,
                      "사진 화질 최대 보존",
                      "PDF · 이미지 혼합 병합",
                    ]
                ).map((label) => (
                  <span
                    key={label}
                    className="inline-flex items-center gap-1 px-2.5 py-1 rounded-full text-[11px] font-medium bg-slate-100 text-slate-600"
                  >
                    <Sparkles className="w-3 h-3 text-indigo-500" />
                    {label}
                  </span>
                ))}
              </div>
            </div>
          ) : (
            /* STATE 4: File Queue Ready */
            <div className={isEmbed ? "flex flex-col flex-1 min-h-0" : "flex flex-col min-h-0"}>
              <div className={`flex items-center justify-between ${isEmbed ? "mb-2" : "mb-3"} shrink-0`}>
                <button
                  type="button"
                  onClick={handleSelectFiles}
                  className="inline-flex items-center gap-1.5 px-3 py-1.5 rounded-lg text-xs font-semibold text-indigo-700 bg-indigo-50 hover:bg-indigo-100 border border-indigo-200/70 transition"
                >
                  <Plus className="w-3.5 h-3.5" />
                  파일 추가 (PDF · 이미지 드래그 가능)
                </button>
                <button
                  type="button"
                  onClick={clearFiles}
                  className="text-xs text-slate-400 hover:text-red-500 transition px-2 py-1"
                >
                  전체 비우기
                </button>
              </div>

              <div className={`min-h-0 ${isEmbed ? "flex-1 space-y-1.5" : "space-y-2"} overflow-y-auto pr-1 custom-scrollbar`}>
                {files.map((fileObj, idx) => (
                  <div
                    key={fileObj.id}
                    className={`group flex items-center justify-between ${isEmbed ? "px-3 py-2" : "p-3"} rounded-xl border border-slate-200/70 bg-slate-50/60 hover:bg-white hover:border-indigo-200 hover:shadow-xs transition-all`}
                  >
                    <div className="flex items-center gap-3 min-w-0">
                      <span className="w-6 h-6 rounded-lg bg-slate-200/80 text-slate-700 text-xs font-bold flex items-center justify-center shrink-0 tabular-nums">
                        {idx + 1}
                      </span>
                      <div
                        className={`p-2 rounded-lg shrink-0 ${
                          fileObj.kind === "image"
                            ? "bg-violet-50 text-violet-600"
                            : "bg-indigo-50 text-indigo-600"
                        }`}
                      >
                        {fileObj.kind === "image" ? (
                          <ImageIcon className="w-4 h-4" />
                        ) : (
                          <FileText className="w-4 h-4" />
                        )}
                      </div>
                      <div className="min-w-0">
                        <div className="flex items-center gap-1.5 min-w-0">
                          <p className="text-sm font-semibold text-slate-800 truncate">
                            {fileObj.name}
                          </p>
                          {isSeparateMulti && plannedBatchNames[idx] && plannedBatchNames[idx] !== fileObj.name && (
                            <span className="inline-flex items-center px-1.5 py-0.5 rounded bg-indigo-50 text-indigo-700 border border-indigo-200/60 text-[11px] font-medium shrink-0">
                              → {plannedBatchNames[idx]}
                            </span>
                          )}
                        </div>
                        <p className="text-xs text-slate-500 tabular-nums">
                          {formatSize(fileObj.size)} ·{" "}
                          {fileObj.kind === "image"
                            ? "이미지 (A4 1페이지)"
                            : `${fileObj.pageCount}페이지`}
                        </p>
                      </div>
                    </div>

                    <div className="flex items-center gap-1 shrink-0 ml-2">
                      {files.length > 1 && !isSeparateMulti && (
                        <>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-7 w-7 text-slate-400 hover:text-slate-700"
                            disabled={idx === 0}
                            onClick={() => moveFile(idx, -1)}
                            title="위로 이동"
                          >
                            <ArrowUp className="w-3.5 h-3.5" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-7 w-7 text-slate-400 hover:text-slate-700"
                            disabled={idx === files.length - 1}
                            onClick={() => moveFile(idx, 1)}
                            title="아래로 이동"
                          >
                            <ArrowDown className="w-3.5 h-3.5" />
                          </Button>
                        </>
                      )}
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7 text-slate-400 hover:text-red-500 hover:bg-red-50"
                        onClick={() => removeFile(fileObj.id)}
                        title="목록에서 제거"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </Button>
                    </div>
                  </div>
                ))}
              </div>

              {/* Edufine Target Bar */}
              <div className={`${isEmbed ? "mt-2.5 px-3 py-2.5" : "mt-4 p-3.5"} rounded-xl bg-slate-50 border border-slate-200/70 flex items-center justify-between gap-3 shrink-0`}>
                <div className="text-xs text-slate-600 tabular-nums">
                  {isSeparateMulti ? (
                    <>
                      총 <span className="font-bold text-slate-800">{files.length}개 파일</span> ({totalPages}페이지) · 원본{" "}
                      <span className="font-bold text-slate-800">{formatSize(totalOriginalSize)}</span>
                    </>
                  ) : (
                    <>
                      총 <span className="font-bold text-slate-800">{totalPages}페이지</span> · 원본{" "}
                      <span className="font-bold text-slate-800">{formatSize(totalOriginalSize)}</span>
                    </>
                  )}
                </div>
                <span
                  className={`text-xs font-semibold px-2.5 py-1 rounded-full ${
                    isOverSafeTarget
                      ? "bg-amber-100/80 text-amber-800"
                      : "bg-emerald-100/80 text-emerald-800"
                  }`}
                >
                  {isSeparateMulti
                    ? isOverHardLimit
                      ? `총합 ${activePreset.limitLabel} 초과 → 개별 파일 총합 ${activePreset.safeLabel} 이하로 자동 압축`
                      : isOverSafeTarget
                        ? `총합 ${activePreset.limitLabel} 근접 → 개별 파일 총합 ${activePreset.safeLabel} 이하로 안전 압축`
                        : `총합 ${activePreset.limitLabel} 미만 · 파일명 유지 경량 최적화`
                    : isOverHardLimit
                      ? `${activePreset.limitLabel} 초과 → ${activePreset.safeLabel} 이하로 자동 압축`
                      : isOverSafeTarget
                        ? `${activePreset.limitLabel} 근접 → ${activePreset.safeLabel} 이하로 안전 압축`
                        : `이미 ${activePreset.limitLabel} 미만 · 병합 및 경량 최적화`}
                </span>
              </div>

              {!isDesktop && totalOriginalSize > 100_000_000 && (
                <div className="mt-2.5 px-3 py-2 rounded-xl bg-amber-50/80 border border-amber-200/70 text-[11px] text-amber-800 shrink-0">
                  100MB 이상 대용량 문서는 브라우저 메모리 한계로 느릴 수 있습니다. 대용량·다중 작업은 Windows 앱을 권장합니다.
                </div>
              )}

              {/* Action Buttons */}
              <div className={`${isEmbed ? "mt-2.5" : "mt-4"} flex gap-3 shrink-0`}>
                {!isSeparateMulti && (
                  <Button
                    variant="outline"
                    className={`${isEmbed ? "h-11" : "h-12"} px-5 rounded-xl border-slate-200 hover:bg-slate-50 text-slate-700 gap-2 font-medium`}
                    disabled={isPreviewLoading || isCompressing}
                    onClick={handlePreview}
                  >
                    {isPreviewLoading ? (
                      <Loader2 className="w-4 h-4 animate-spin" />
                    ) : (
                      <Eye className="w-4 h-4" />
                    )}
                    품질 미리보기
                  </Button>
                )}

                <Button
                  className={`flex-1 ${isEmbed ? "h-11" : "h-12"} rounded-xl text-white shadow-lg font-semibold gap-2 text-sm ${
                    targetMode === "poomui"
                      ? "bg-gradient-to-r from-violet-600 to-purple-600 hover:from-violet-700 hover:to-purple-700 shadow-violet-500/25"
                      : "bg-gradient-to-r from-indigo-600 to-violet-600 hover:from-indigo-700 hover:to-violet-700 shadow-indigo-500/25"
                  }`}
                  disabled={isPreviewLoading || isCompressing}
                  onClick={startCompression}
                >
                  <Sparkles className="w-4 h-4" />
                  {isSeparateMulti ? activePreset.separateSaveButtonLabel : activePreset.saveButtonLabel}
                </Button>
              </div>
            </div>
          )}
            </div>
          )}
        </div>
      </main>

      {/* Standalone Web Offline Readiness Bar */}
      {isStandaloneWeb && (
        <div
          role="status"
          aria-live="polite"
          className={`w-full ${containerWidthClass} mx-auto mb-2 px-3.5 py-2 rounded-xl border text-xs font-medium flex items-center justify-between gap-3 shrink-0 transition-colors ${
            webEngineState === "ready"
              ? "bg-emerald-50/90 border-emerald-200/80 text-emerald-800"
              : webEngineState === "error"
                ? "bg-amber-50 border-amber-200 text-amber-800"
                : "bg-indigo-50/70 border-indigo-200/70 text-indigo-800"
          }`}
        >
          <div className="flex items-center gap-2 min-w-0">
            {webEngineState === "ready" ? (
              <CheckCircle2 className="w-4 h-4 text-emerald-600 shrink-0" />
            ) : webEngineState === "error" ? (
              <AlertCircle className="w-4 h-4 text-amber-600 shrink-0" />
            ) : (
              <Loader2 className="w-4 h-4 text-indigo-600 animate-spin shrink-0" />
            )}
            <span className="truncate">
              {webEngineState === "ready"
                ? "오프라인 변환 준비 완료 · 인터넷을 끊어도 내 PC 안에서 그대로 변환됩니다"
                : webEngineState === "error"
                  ? "오프라인 준비에 실패했습니다. 파일 검사는 계속할 수 있습니다."
                  : "오프라인 변환 엔진 준비 중..."}
            </span>
          </div>
          {webEngineState === "error" && (
            <button
              type="button"
              onClick={handleRetryOfflineEngine}
              className="px-2.5 py-1 rounded-full text-[11px] font-semibold bg-white hover:bg-amber-100 border border-amber-300 text-amber-900 shrink-0 transition"
            >
              오프라인 준비 다시 시도
            </button>
          )}
        </div>
      )}

      {/* Footer */}
      {!isEmbed && (
      <footer className={`w-full ${containerWidthClass} mx-auto flex items-center justify-between text-[11px] text-slate-400 shrink-0 pt-1`}>
        <span className="inline-flex items-center gap-1.5">
          <ShieldCheck className="w-3.5 h-3.5 text-slate-400" />
          {isDesktop ? "100% 오프라인 로컬 처리 · 문서 외부 전송 없음" : "100% 브라우저 로컬 처리 · 문서 외부 전송 없음"}
        </span>
        {isDesktop ? (
          <span className="flex items-center gap-3">
            {updateInfo?.available ? (
              <button
                type="button"
                onClick={() => {
                  if (updateStatus !== "updating") {
                    setUpdateStatus("available");
                  }
                  setIsUpdateDialogOpen(true);
                }}
                className="inline-flex items-center gap-1 font-semibold text-indigo-600 hover:text-indigo-700 hover:underline transition tabular-nums"
              >
                <ArrowUpCircle className="w-3 h-3" />
                v{appVersion || "1.0.0"} · v{updateInfo.latestVersion} 업데이트
              </button>
            ) : (
              <button
                type="button"
                onClick={() => runUpdateCheck(true)}
                className="inline-flex items-center gap-1 font-medium text-slate-500 hover:text-slate-800 hover:underline transition tabular-nums"
              >
                v{appVersion || "1.0.0"} · 업데이트 확인
              </button>
            )}
            <span className="text-slate-300">·</span>
            <button
              type="button"
              onClick={() => void ensureBackend().then((b) => b.openExternalUrl("https://n3wr1ch.github.io/EduPDF/"))}
              className="inline-flex items-center gap-1 font-semibold text-indigo-600 hover:text-indigo-700 hover:underline transition"
            >
              <Globe className="w-3 h-3" />
              홈페이지
            </button>
            <span className="text-slate-300">·</span>
            <button
              type="button"
              onClick={() => void ensureBackend().then((b) => b.openExternalUrl("https://github.com/n3wr1ch/EduPDF"))}
              className="inline-flex items-center gap-1 font-semibold text-slate-600 hover:text-slate-900 hover:underline transition"
            >
              GitHub
              <ExternalLink className="w-3 h-3" />
            </button>
          </span>
        ) : (
          <span className="flex items-center gap-3">
            <a
              href="../"
              className="inline-flex items-center gap-1 font-semibold text-indigo-600 hover:text-indigo-700 hover:underline transition"
            >
              <Globe className="w-3 h-3" />
              홈페이지 · Windows 앱 다운로드
            </a>
            <span className="text-slate-300">·</span>
            <a
              href="https://github.com/n3wr1ch/EduPDF"
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex items-center gap-1 font-semibold text-slate-600 hover:text-slate-900 hover:underline transition"
            >
              GitHub
              <ExternalLink className="w-3 h-3" />
            </a>
          </span>
        )}
      </footer>
      )}

      <UpdateDialog
        open={isUpdateDialogOpen}
        onOpenChange={setIsUpdateDialogOpen}
        appVersion={appVersion}
        status={updateStatus}
        updateInfo={updateInfo}
        progress={updateProgress}
        errorMsg={updateError}
        isCompressing={isCompressing}
        onCheckAgain={() => runUpdateCheck(true)}
        onStartUpdate={handleStartUpdate}
        onOpenReleasePage={handleOpenReleasePage}
      />

      {/* Offline Engine Toast Notification */}
      {!isDesktop && engineToast && !isPreviewOpen && (
        <div
          role="status"
          aria-live="polite"
          className={`fixed bottom-4 right-4 z-40 max-w-sm rounded-2xl border shadow-lg backdrop-blur-md px-3.5 py-2.5 flex items-start gap-2.5 animate-in fade-in slide-in-from-bottom-2 duration-200 ${
            engineToast === "ready"
              ? "bg-emerald-50/95 border-emerald-200 text-emerald-900"
              : "bg-amber-50/95 border-amber-200 text-amber-900"
          }`}
        >
          {engineToast === "ready" ? (
            <CheckCircle2 className="w-4 h-4 text-emerald-600 shrink-0 mt-0.5" />
          ) : (
            <AlertCircle className="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
          )}
          <div className="min-w-0 flex-1">
            <p className="text-xs font-bold leading-tight">
              {engineToast === "ready" ? "오프라인 변환 준비 완료" : "오프라인 준비 실패"}
            </p>
            <p className="text-[11px] opacity-85 mt-0.5 leading-snug">
              {engineToast === "ready"
                ? "이제 인터넷을 끊어도 내 PC에서 그대로 변환됩니다."
                : "네트워크를 확인한 뒤 다시 시도해 주세요."}
            </p>
            {engineToast === "error" && (
              <button
                type="button"
                onClick={handleRetryOfflineEngine}
                className="mt-1.5 px-2.5 py-0.5 rounded-full text-[11px] font-semibold bg-white hover:bg-amber-100 border border-amber-300 text-amber-900 transition"
              >
                다시 시도
              </button>
            )}
          </div>
          <button
            type="button"
            onClick={() => setEngineToast(null)}
            aria-label="알림 닫기"
            className="p-0.5 rounded-md opacity-60 hover:opacity-100 transition shrink-0"
          >
            <X className="w-3.5 h-3.5" />
          </button>
        </div>
      )}

      {/* Preview Dialog */}
      <Dialog open={isPreviewOpen} onOpenChange={(open) => { if (!open) invalidatePreview(); }}>
        <DialogContent
          className={
            isEmbed
              ? "inset-0 top-0 left-0 translate-x-0 translate-y-0 w-full h-full max-w-none sm:max-w-none rounded-none ring-0 p-4 sm:p-5 flex flex-col gap-3"
              : "w-[94vw] max-w-[1200px] sm:max-w-[1200px] h-[90vh] p-4 sm:p-5 flex flex-col gap-3"
          }
        >
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              {previewTitle ? `품질 비교 · ${previewTitle}` : "품질 비교 미리보기"}
              {previewData && (
                <span className="text-xs font-semibold px-2.5 py-0.5 rounded-full bg-emerald-50 text-emerald-700 border border-emerald-200 tabular-nums">
                  -{calcSavingsPercent(previewData.origSize, previewData.compSize)}% 절감
                </span>
              )}
            </DialogTitle>
            <DialogDescription>
              {previewData && (
                <span className="tabular-nums">
                  원본 {formatSize(previewData.origSize)} → 최적화{" "}
                  <strong className="text-indigo-600">{formatSize(previewData.compSize)}</strong> (
                  {previewData.pageCount}페이지)
                  {lastOutcome?.kind === "batch"
                    ? (!isBatchPassed ? " · 전체 합계가 목표 용량을 초과합니다" : null)
                    : previewData.needsRasterFallback && (lastOutcome
                        ? " · 저장된 파일이 목표 용량을 초과합니다"
                        : ` · 저장 시 ${previewPreset.limitLabel} 목표에 맞춰 고강도 변환이 자동 적용됩니다`)}
                </span>
              )}
            </DialogDescription>
          </DialogHeader>
          <div className="flex-1 overflow-hidden min-h-0 py-1">
            {previewData && (
              <PdfPreview
                originalUrl={previewData.origUrl}
                compressedUrl={previewData.compUrl}
              />
            )}
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}

import EngineWorker from "./wasmWorker?worker&inline";
import {
  clearEngineAssetRevalidation,
  loadEngineAssets,
  markEngineAssetsForRevalidation,
  type EngineAssets,
} from "./engineAssets";
import { CHROMA_420 } from "./jpegliWasm";
import { getSharedJpegliPool } from "./jpegliPool";
import { removeOPFSFile } from "./opfsStorage";

export interface WasmInputRef {
  name: string;
  data?: ArrayBuffer;
  opfsKey?: string;
}

export interface WasmPdfOutput {
  opfsKey?: string;
  pdfBytes?: Uint8Array;
  result?: unknown;
  heapSys: number;
}

interface WorkerResponseMsg {
  type: "response";
  id: number;
  ok: boolean;
  data?: unknown;
  error?: string;
}

interface WorkerProgressMsg {
  type: "progress";
  id: number;
  percent: number;
  message: string;
}

interface WorkerJpegReqMsg {
  type: "jpeg-encode-req";
  reqId: number;
  rgba: ArrayBuffer;
  width: number;
  height: number;
  quality: number;
  chroma?: number;
}

type WorkerOutMsg = WorkerResponseMsg | WorkerProgressMsg | WorkerJpegReqMsg;

const HIGH_WATER_HEAP_BYTES = 256 * 1024 * 1024;
/**
 * How long a worker may take to answer "init" once the assets are downloaded
 * and compiled. Downloads have their own idle watchdog (engineAssets.ts); a
 * worker that never answers would otherwise keep preload() and every
 * inspection waiting on it with no way to retry.
 */
export const WORKER_INIT_TIMEOUT_MS = 60_000;
const HEAVY_JOB_INPUT_BYTES = 30 * 1024 * 1024;

export class WasmWorkerClient {
  private readonly baseUrl: string;
  private worker: Worker | null = null;
  private assets: Promise<EngineAssets> | null = null;
  private loadingAssets: AbortController | null = null;
  /** True once a worker initialized successfully with the cached assets. */
  private assetsVerified = false;
  private jpegliAvailable = false;
  get hasJpegliModule(): boolean { return this.jpegliAvailable; }

  private ready: Promise<void> | null = null;
  private rejectInit?: (err: Error) => void;
  private nextId = 1;
  private dirtyForRecycle = false;
  private lastHeapSys = 0;
  private pending = new Map<
    number,
    {
      resolve: (data: unknown) => void;
      reject: (err: Error) => void;
      onProgress?: (percent: number, message: string) => void;
    }
  >();

  constructor(baseUrl?: string) {
    this.baseUrl = baseUrl ?? (typeof document !== "undefined" ? document.baseURI : self.location.href);
  }

  private ensureWorker(): Worker {
    if (this.worker) return this.worker;

    const worker = new EngineWorker();
    worker.addEventListener("message", (event: MessageEvent<WorkerOutMsg>) => {
      if (this.worker !== worker) return;
      const msg = event.data;
      if (!msg) return;

      if (msg.type === "progress") {
        this.pending.get(msg.id)?.onProgress?.(msg.percent, msg.message);
        return;
      }

      if (msg.type === "jpeg-encode-req") {
        const pool = getSharedJpegliPool(this.baseUrl);
        pool
          .encodeRGBA(new Uint8Array(msg.rgba), msg.width, msg.height, msg.quality, msg.chroma ?? CHROMA_420)
          .then((jpeg) => {
            worker.postMessage(
              { type: "jpeg-encode-res", reqId: msg.reqId, ok: true, jpeg: jpeg.buffer },
              [jpeg.buffer],
            );
          })
          .catch((err) => {
            worker.postMessage({
              type: "jpeg-encode-res",
              reqId: msg.reqId,
              ok: false,
              error: err instanceof Error ? err.message : String(err),
            });
          });
        return;
      }

      if (msg.type === "response") {
        const entry = this.pending.get(msg.id);
        if (!entry) return;
        this.pending.delete(msg.id);
        if (msg.ok) {
          const dataObj = msg.data as { heapSys?: number } | undefined;
          if (typeof dataObj?.heapSys === "number") {
            this.lastHeapSys = dataObj.heapSys;
            if (dataObj.heapSys > HIGH_WATER_HEAP_BYTES) {
              this.dirtyForRecycle = true;
            }
          }
          entry.resolve(msg.data);
        } else {
          entry.reject(new Error(msg.error || "WASM 작업 실패"));
        }
      }
    });

    worker.addEventListener("error", (err) => {
      if (this.worker !== worker) return;
      const failure = new Error(err.message || "PDF WASM 워커 오류");
      for (const entry of this.pending.values()) {
        entry.reject(failure);
      }
      this.pending.clear();
      this.terminateWorker(failure);
    });

    this.worker = worker;
    this.dirtyForRecycle = false;
    return worker;
  }

  private post<T>(
    worker: Worker,
    payload: Record<string, unknown>,
    transfer: Transferable[] = [],
    onProgress?: (percent: number, message: string) => void,
  ): Promise<T> {
    const id = this.nextId++;
    return new Promise<T>((resolve, reject) => {
      this.pending.set(id, {
        resolve: resolve as (data: unknown) => void,
        reject,
        onProgress,
      });
      try {
        worker.postMessage({ ...payload, id, baseUrl: this.baseUrl }, transfer);
      } catch (err) {
        this.pending.delete(id);
        reject(err instanceof Error ? err : new Error(String(err)));
      }
    });
  }

  private loadAssets(): Promise<EngineAssets> {
    if (this.assets) return this.assets;
    const controller = new AbortController();
    this.loadingAssets = controller;
    this.assetsVerified = false;
    this.assets = loadEngineAssets(this.baseUrl, controller).then(assets => {
      if (this.loadingAssets === controller) {
        this.loadingAssets = null;
        this.jpegliAvailable = !!assets.jpegliModule;
      }
      return assets;
    }, err => {
      if (this.loadingAssets === controller) {
        this.loadingAssets = null;
        this.assets = null;
      }
      throw err;
    });
    return this.assets;
  }

  preload(): Promise<void> {
    if (this.ready) return this.ready;
    const worker = this.ensureWorker();
    let used: Promise<EngineAssets> | null = null;
    this.ready = new Promise<void>((resolve, reject) => {
      this.rejectInit = reject;
      const assets = this.loadAssets();
      used = assets;
      assets.then(loaded => {
        if (this.worker !== worker) return;
        return this.postInit(worker, loaded).then(() => {
          if (
            this.worker === worker &&
            loaded.jpegliModule &&
            typeof MessageChannel !== "undefined" &&
            typeof getSharedJpegliPool === "function"
          ) {
            const pool = getSharedJpegliPool(this.baseUrl);
            if (pool?.isAvailable?.() && typeof pool.createDirectPorts === "function") {
              try {
                const { ports, maxInFlightBytes, supportsPhotos } = pool.createDirectPorts(loaded.jpegliModule);
                if (ports.length > 0) {
                  worker.postMessage({ type: "attach-jpeg-ports", ports, maxInFlightBytes, supportsPhotos }, ports);
                }
              } catch {
                // Fall back to main-thread relayed pool if direct ports cannot be attached.
              }
            }
          }
          if (this.assets === assets) {
            this.assetsVerified = true;
            clearEngineAssetRevalidation(this.baseUrl, !!loaded.jpegliModule);
          }
          resolve();
        });
      }).catch(reject);
    }).catch(err => {
      // A 200 response can still carry a broken runtime. Keep downloaded assets
      // for offline restarts only after a worker has initialized with them.
      if (used && this.assets === used && !this.assetsVerified) {
        this.assets = null;
        this.jpegliAvailable = false;
        // The rejected bytes may still be fresh in the HTTP cache: the next
        // load revalidates every engine URL with the server.
        markEngineAssetsForRevalidation(this.baseUrl);
      }
      if (this.worker === worker) this.terminateWorker(err);
      throw err;
    });
    return this.ready;
  }

  /**
   * Sends "init" and fails it after WORKER_INIT_TIMEOUT_MS without an answer.
   * The rejection reaches preload()'s catch, which terminates the worker,
   * releases every waiting preload/inspection and, for assets no worker has
   * initialized with yet, marks the engine URLs for revalidation so the next
   * attempt starts a fresh worker with revalidated assets.
   */
  private postInit(worker: Worker, loaded: EngineAssets): Promise<unknown> {
    const init = this.post(worker, { type: "init", ...loaded });
    const timer = setTimeout(() => {
      if (this.worker !== worker) return;
      const failure = new Error("PDF 엔진이 초기화 요청에 응답하지 않습니다. 다시 시도해 주세요.");
      failure.name = "TimeoutError";
      for (const entry of this.pending.values()) entry.reject(failure);
      this.pending.clear();
    }, WORKER_INIT_TIMEOUT_MS);
    return init.finally(() => clearTimeout(timer));
  }

  private async call<T>(
    payload: Record<string, unknown>,
    transfer: Transferable[] = [],
    onProgress?: (percent: number, message: string) => void,
  ): Promise<T> {
    const worker = this.ensureWorker();
    await this.preload();
    if (this.worker !== worker) throw new DOMException("변환이 취소되었습니다.", "AbortError");
    return this.post(worker, payload, transfer, onProgress);
  }

  async inspectFile(name: string, data: Uint8Array, opfsKey?: string): Promise<{ info: unknown; storedOpfs: boolean }> {
    const copy = new Uint8Array(data.byteLength);
    copy.set(data);
    return this.call(
      { type: "inspect", name, data: copy.buffer, opfsKey },
      [copy.buffer],
    );
  }

  /** Resolves false when the entry still exists (for example, a handle is still locked). */
  deleteOpfsFile(key: string): Promise<boolean> {
    return removeOPFSFile(key);
  }

  async mergeInputs(inputs: WasmInputRef[], outOpfsKey?: string): Promise<WasmPdfOutput> {
    const transfer = inputs.flatMap((i) => (i.data ? [i.data] : []));
    const raw = await this.call<{ opfsKey?: string; pdfBytes?: ArrayBuffer; heapSys: number }>(
      { type: "merge", inputs, outOpfsKey },
      transfer,
    );
    return {
      opfsKey: raw.opfsKey,
      pdfBytes: raw.pdfBytes ? new Uint8Array(raw.pdfBytes) : undefined,
      heapSys: raw.heapSys,
    };
  }

  async compressInputs(
    inputs: WasmInputRef[],
    targetBytes: number,
    outOpfsKey: string | undefined,
    totalInputBytes: number,
    onProgress?: (percent: number, message: string) => void,
  ): Promise<WasmPdfOutput> {
    const transfer = inputs.flatMap((i) => (i.data ? [i.data] : []));
    const raw = await this.call<{ opfsKey?: string; pdfBytes?: ArrayBuffer; result: unknown; heapSys: number }>(
      { type: "compress", inputs, targetBytes, outOpfsKey },
      transfer,
      onProgress,
    );
    if (totalInputBytes > HEAVY_JOB_INPUT_BYTES || raw.heapSys > HIGH_WATER_HEAP_BYTES) {
      this.dirtyForRecycle = true;
    }
    return {
      opfsKey: raw.opfsKey,
      pdfBytes: raw.pdfBytes ? new Uint8Array(raw.pdfBytes) : undefined,
      result: raw.result,
      heapSys: raw.heapSys,
    };
  }

  async planRasterPages(pdfOpfsKey: string | undefined, pdfBytes: Uint8Array | undefined, targetBytes: number): Promise<unknown> {
    let transferBuf: ArrayBuffer | undefined;
    const transfer: Transferable[] = [];
    if (pdfBytes) {
      const copy = new Uint8Array(pdfBytes.byteLength);
      copy.set(pdfBytes);
      transferBuf = copy.buffer;
      transfer.push(transferBuf);
    }
    const res = await this.call<{ plan: unknown }>(
      { type: "planRaster", pdfOpfsKey, pdfBytes: transferBuf, targetBytes },
      transfer,
    );
    return res.plan;
  }

  async replacePagesWithJPEGs(
    srcOpfsKey: string | undefined,
    srcPdfBytes: Uint8Array | undefined,
    reps: Array<{ pageNr: number; jpeg: Uint8Array; dim: { widthPt: number; heightPt: number } }>,
    originalSize: number,
    targetBytes: number,
    outOpfsKey?: string,
  ): Promise<WasmPdfOutput> {
    const transfer: Transferable[] = [];
    let srcBuf: ArrayBuffer | undefined;
    if (srcPdfBytes) {
      const copy = new Uint8Array(srcPdfBytes.byteLength);
      copy.set(srcPdfBytes);
      srcBuf = copy.buffer;
      transfer.push(srcBuf);
    }
    const packedReps = reps.map((r) => {
      const copy = new Uint8Array(r.jpeg.byteLength);
      copy.set(r.jpeg);
      transfer.push(copy.buffer);
      return { pageNr: r.pageNr, jpeg: copy.buffer, dim: r.dim };
    });

    const raw = await this.call<{ opfsKey?: string; pdfBytes?: ArrayBuffer; result: unknown; heapSys: number }>(
      { type: "replacePages", srcOpfsKey, srcPdfBytes: srcBuf, reps: packedReps, originalSize, targetBytes, outOpfsKey },
      transfer,
    );
    if (originalSize > HEAVY_JOB_INPUT_BYTES || raw.heapSys > HIGH_WATER_HEAP_BYTES) {
      this.dirtyForRecycle = true;
    }
    return {
      opfsKey: raw.opfsKey,
      pdfBytes: raw.pdfBytes ? new Uint8Array(raw.pdfBytes) : undefined,
      result: raw.result,
      heapSys: raw.heapSys,
    };
  }

  async buildPDFFromJPEGs(
    jpegPages: Uint8Array[],
    pageDims: Array<{ widthPt: number; heightPt: number }>,
    originalSize: number,
    targetBytes: number,
    outOpfsKey?: string,
  ): Promise<WasmPdfOutput> {
    const transfer: Transferable[] = [];
    const buffers = jpegPages.map((p) => {
      const copy = new Uint8Array(p.byteLength);
      copy.set(p);
      transfer.push(copy.buffer);
      return copy.buffer;
    });
    const raw = await this.call<{ opfsKey?: string; pdfBytes?: ArrayBuffer; result: unknown; heapSys: number }>(
      { type: "buildFromJpegs", jpegPages: buffers, pageDims, originalSize, targetBytes, outOpfsKey },
      transfer,
    );
    if (originalSize > HEAVY_JOB_INPUT_BYTES || raw.heapSys > HIGH_WATER_HEAP_BYTES) {
      this.dirtyForRecycle = true;
    }
    return {
      opfsKey: raw.opfsKey,
      pdfBytes: raw.pdfBytes ? new Uint8Array(raw.pdfBytes) : undefined,
      result: raw.result,
      heapSys: raw.heapSys,
    };
  }

  recycleIfNeeded(): boolean {
    if ((this.dirtyForRecycle || this.lastHeapSys > HIGH_WATER_HEAP_BYTES) && this.pending.size === 0) {
      this.terminateWorker();
      return true;
    }
    return false;
  }

  cancelActive(reason = "변환이 취소되었습니다."): void {
    const cancelErr = new Error(reason);
    cancelErr.name = "AbortError";
    for (const entry of this.pending.values()) {
      entry.reject(cancelErr);
    }
    this.pending.clear();
    this.terminateWorker(cancelErr);
  }

  terminateWorker(reason = new Error("PDF 워커가 종료되었습니다.")): void {
    if (this.loadingAssets) {
      this.loadingAssets.abort(reason);
      this.loadingAssets = null;
      this.assets = null;
    }
    this.rejectInit?.(reason);
    this.rejectInit = undefined;
    this.ready = null;
    if (this.worker) {
      this.worker.terminate();
      this.worker = null;
    }
    this.dirtyForRecycle = false;
    this.lastHeapSys = 0;
  }
}

let sharedClient: WasmWorkerClient | null = null;

export function getSharedWasmClient(): WasmWorkerClient {
  if (!sharedClient) {
    sharedClient = new WasmWorkerClient();
  }
  return sharedClient;
}

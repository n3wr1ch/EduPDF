import { CHROMA_420 } from "./jpegliWasm";
import { getSharedJpegliPool } from "./jpegliPool";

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
const HEAVY_JOB_INPUT_BYTES = 30 * 1024 * 1024;

export class WasmWorkerClient {
  private readonly baseUrl: string;
  private worker: Worker | null = null;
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
    if (this.worker && this.dirtyForRecycle && this.pending.size === 0) {
      this.terminateWorker();
    }
    if (this.worker) return this.worker;

    const worker = new Worker(new URL("./wasmWorker.ts", import.meta.url), { type: "module" });
    worker.addEventListener("message", (event: MessageEvent<WorkerOutMsg>) => {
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
      const failure = new Error(err.message || "PDF WASM 워커 오류");
      for (const entry of this.pending.values()) {
        entry.reject(failure);
      }
      this.pending.clear();
      this.terminateWorker();
    });

    this.worker = worker;
    this.dirtyForRecycle = false;
    return worker;
  }

  private call<T>(
    payload: Record<string, unknown>,
    transfer: Transferable[] = [],
    onProgress?: (percent: number, message: string) => void,
  ): Promise<T> {
    const worker = this.ensureWorker();
    const id = this.nextId++;
    return new Promise<T>((resolve, reject) => {
      this.pending.set(id, {
        resolve: resolve as (data: unknown) => void,
        reject,
        onProgress,
      });
      worker.postMessage({ ...payload, id, baseUrl: this.baseUrl }, transfer);
    });
  }

  async preload(): Promise<void> {
    await this.call({ type: "init" });
  }

  async inspectFile(name: string, data: Uint8Array, opfsKey?: string): Promise<{ info: unknown; storedOpfs: boolean }> {
    const copy = new Uint8Array(data.byteLength);
    copy.set(data);
    return this.call(
      { type: "inspect", name, data: copy.buffer, opfsKey },
      [copy.buffer],
    );
  }

  async deleteOpfsFile(key: string): Promise<void> {
    if (!this.worker) return;
    await this.call({ type: "opfsDelete", key });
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

  recycleIfNeeded(): void {
    if ((this.dirtyForRecycle || this.lastHeapSys > HIGH_WATER_HEAP_BYTES) && this.pending.size === 0) {
      this.terminateWorker();
    }
  }

  terminateWorker(): void {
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

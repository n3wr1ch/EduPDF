import JpegliWorker from "./jpegliWorker?worker&inline";
import { CHROMA_420, isJpegliSimdKnownUnsupported, loadJpegliModule } from "./jpegliWasm";

interface WorkerSlot {
  worker: Worker;
  busy: boolean;
  currentReqId: number | null;
}

interface PendingJob {
  module: WebAssembly.Module;
  id: number;
  rgba: Uint8Array;
  width: number;
  height: number;
  quality: number;
  chroma: number;
  transfer: boolean;
  byteCost: number;
  resolve: (bytes: Uint8Array) => void;
  reject: (err: Error) => void;
}

interface WorkerResponse {
  type: "result";
  id: number;
  ok: boolean;
  jpeg?: ArrayBuffer;
  error?: string;
}

function isLikelyMobile(): boolean {
  if (typeof navigator === "undefined") return false;
  return /Android|iPhone|iPad|iPod|Mobile/i.test(navigator.userAgent);
}

function computePoolConfig(): { maxWorkers: number; maxInFlightBytes: number } {
  const mobile = isLikelyMobile();
  const cores = typeof navigator !== "undefined" && navigator.hardwareConcurrency ? navigator.hardwareConcurrency : 2;
  const deviceMemory =
    typeof navigator !== "undefined" ? (navigator as Navigator & { deviceMemory?: number }).deviceMemory : undefined;

  if (mobile || (typeof deviceMemory === "number" && deviceMemory <= 2)) {
    return { maxWorkers: Math.min(2, Math.max(1, cores)), maxInFlightBytes: 40 * 1024 * 1024 };
  }
  if (typeof deviceMemory === "number" && deviceMemory <= 4) {
    return { maxWorkers: Math.min(3, Math.max(1, cores - 1)), maxInFlightBytes: 64 * 1024 * 1024 };
  }
  return { maxWorkers: Math.min(6, Math.max(1, cores - 1)), maxInFlightBytes: 128 * 1024 * 1024 };
}

// Inlined with the entry chunk so offline restarts never require a fetch.
// Compile once and clone the module to each slot, never the decoder heap.
declare const __EDUPDF_PHOTO_WASM__: string | undefined;
let photoModule: WebAssembly.Module | undefined;
function getPhotoModule() {
  if (!photoModule && typeof __EDUPDF_PHOTO_WASM__ === "string") {
    try {
      const raw = atob(__EDUPDF_PHOTO_WASM__);
      const bytes = new Uint8Array(raw.length);
      for (let i = 0; i < bytes.length; i++) bytes[i] = raw.charCodeAt(i);
      photoModule = new WebAssembly.Module(bytes);
    } catch {
      // JPEGli and the Go decoder remain usable on their own.
    }
  }
  return photoModule;
}

export class JpegliWorkerPool {
  private readonly baseUrl: string;
  private readonly maxWorkers: number;
  private readonly maxInFlightBytes: number;
  private slots: WorkerSlot[] = [];
  private queue: PendingJob[] = [];
  private inflight = new Map<number, { job: PendingJob; slot: WorkerSlot }>();
  private inFlightBytes = 0;
  private nextId = 1;
  private disabled = false;

  constructor(baseUrl: string) {
    this.baseUrl = baseUrl;
    const cfg = computePoolConfig();
    this.maxWorkers = cfg.maxWorkers;
    this.maxInFlightBytes = cfg.maxInFlightBytes;
  }

  isAvailable(): boolean {
    return !this.disabled && typeof Worker !== "undefined" && !isJpegliSimdKnownUnsupported();
  }

  async encodeRGBA(
    rgba: Uint8Array,
    width: number,
    height: number,
    quality: number,
    chroma: number = CHROMA_420,
    transfer: boolean = false,
  ): Promise<Uint8Array> {
    if (!this.isAvailable()) {
      return Promise.reject(new Error("jpegli 워커 풀을 사용할 수 없습니다."));
    }
    const module = await loadJpegliModule(this.baseUrl);
    if (this.disabled) throw new Error("jpegli 워커 풀이 종료되었습니다.");
    return new Promise<Uint8Array>((resolve, reject) => {
      const byteCost = Math.max(1, width * height * 4);
      this.queue.push({
        id: this.nextId++,
        module,
        rgba,
        width,
        height,
        quality,
        chroma,
        transfer,
        byteCost,
        resolve,
        reject,
      });
      this.pump();
    });
  }

  createDirectPorts(module: WebAssembly.Module) {
    if (!this.isAvailable() || typeof MessageChannel === "undefined") {
      return { ports: [], maxInFlightBytes: this.maxInFlightBytes, supportsPhotos: false };
    }
    const ports: MessagePort[] = [];
    const photos = getPhotoModule();
    for (let i = 0; i < this.maxWorkers; i++) {
      let slot: WorkerSlot | null = null;
      try {
        // Direct ports have their own busy flags in the engine worker. During
        // setup every slot looks idle here, so never pick the first free one.
        slot = this.slots[i] ?? this.createSlot();
      } catch {
        break;
      }
      if (!slot) break;
      try {
        const ch = new MessageChannel();
        slot.worker.postMessage(
          { type: "attach-port", port: ch.port1, baseUrl: this.baseUrl, module, photos },
          [ch.port1],
        );
        ports.push(ch.port2);
      } catch {
        break;
      }
    }
    return { ports, maxInFlightBytes: this.maxInFlightBytes, supportsPhotos: !!photos };
  }

  private createSlot(): WorkerSlot | null {
    if (this.slots.length >= this.maxWorkers) return null;

    const worker = new JpegliWorker();
    const slot: WorkerSlot = { worker, busy: false, currentReqId: null };
    worker.addEventListener("message", (event: MessageEvent<WorkerResponse>) => {
      const msg = event.data;
      if (!msg || msg.type !== "result") return;
      this.finishJob(slot, msg);
    });
    worker.addEventListener("error", (err) => {
      const activeId = slot.currentReqId;
      slot.busy = false;
      slot.currentReqId = null;
      if (activeId !== null) {
        const entry = this.inflight.get(activeId);
        if (entry) {
          this.inflight.delete(activeId);
          this.inFlightBytes = Math.max(0, this.inFlightBytes - entry.job.byteCost);
          entry.job.reject(new Error(err.message || "jpegli 워커 오류"));
        }
      }
      this.slots = this.slots.filter((s) => s !== slot);
      worker.terminate();
      this.pump();
    });
    this.slots.push(slot);
    return slot;
  }

  private finishJob(slot: WorkerSlot, msg: WorkerResponse): void {
    slot.busy = false;
    slot.currentReqId = null;
    const entry = this.inflight.get(msg.id);
    if (!entry) {
      this.pump();
      return;
    }
    this.inflight.delete(msg.id);
    this.inFlightBytes = Math.max(0, this.inFlightBytes - entry.job.byteCost);

    if (msg.ok && msg.jpeg) {
      entry.job.resolve(new Uint8Array(msg.jpeg));
    } else {
      const message = msg.error || "jpegli 인코딩 실패";
      if (/CompileError|simd|WebAssembly/i.test(message)) {
        this.disabled = true;
      }
      entry.job.reject(new Error(message));
    }
    this.pump();
  }

  private pump(): void {
    while (this.queue.length > 0) {
      const next = this.queue[0];
      const budgetAllows = this.inflight.size === 0 || this.inFlightBytes + next.byteCost <= this.maxInFlightBytes;
      if (!budgetAllows) return;

      let slot: WorkerSlot | null;
      try {
        slot = this.slots.find(s => !s.busy) ?? this.createSlot();
      } catch (err) {
        // The worker could not be created. Reject this job and drop it from the
        // queue now, so its RGBA is released and never sent with a later job.
        this.queue.shift();
        next.reject(err instanceof Error ? err : new Error(String(err)));
        continue;
      }
      if (!slot) return;

      this.queue.shift();
      slot.busy = true;
      slot.currentReqId = next.id;
      this.inFlightBytes += next.byteCost;
      this.inflight.set(next.id, { job: next, slot });

      try {
        let transferBuf: ArrayBuffer;
        if (
          next.transfer &&
          next.rgba.byteOffset === 0 &&
          next.rgba.byteLength === next.rgba.buffer.byteLength &&
          next.rgba.buffer instanceof ArrayBuffer
        ) {
          transferBuf = next.rgba.buffer;
        } else {
          // Copy into an owned ArrayBuffer so transferring never detaches caller buffers.
          const copy = new Uint8Array(next.rgba.byteLength);
          copy.set(next.rgba);
          transferBuf = copy.buffer;
        }
        slot.worker.postMessage(
          {
            type: "encode",
            module: next.module,
            id: next.id,
            baseUrl: this.baseUrl,
            rgba: transferBuf,
            width: next.width,
            height: next.height,
            quality: next.quality,
            chroma: next.chroma,
          },
          [transferBuf],
        );
      } catch (err) {
        // Nothing reached the worker, so no reply will free this slot: release
        // it now, reject only this job and keep dispatching the queue.
        slot.busy = false;
        slot.currentReqId = null;
        this.inflight.delete(next.id);
        this.inFlightBytes = Math.max(0, this.inFlightBytes - next.byteCost);
        next.reject(err instanceof Error ? err : new Error(String(err)));
      }
    }
  }

  dispose(): void {
    this.disabled = true;
    for (const slot of this.slots) {
      slot.worker.terminate();
    }
    this.slots = [];
    for (const { job } of this.inflight.values()) {
      job.reject(new Error("jpegli 워커 풀이 종료되었습니다."));
    }
    this.inflight.clear();
    while (this.queue.length > 0) {
      this.queue.shift()?.reject(new Error("jpegli 워커 풀이 종료되었습니다."));
    }
    this.inFlightBytes = 0;
  }
}

let sharedPool: JpegliWorkerPool | null = null;

export function getSharedJpegliPool(baseUrl?: string): JpegliWorkerPool {
  if (!sharedPool) {
    const resolved = baseUrl ?? (typeof document !== "undefined" ? document.baseURI : self.location.href);
    sharedPool = new JpegliWorkerPool(resolved);
  }
  return sharedPool;
}

export function disposeSharedJpegliPool(): void {
  sharedPool?.dispose();
  sharedPool = null;
}

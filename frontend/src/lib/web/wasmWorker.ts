import type { PhotoSource } from "./photoDecoder";
import { fetchExecText, fetchWasmBytes, type EngineAssets } from "./engineAssets";
import { CHROMA_420, CHROMA_444, JpegliRunner } from "./jpegliWasm";
import { readOPFSBytesInWorker, removeOPFSFile, writeOPFSBytesInWorker } from "./opfsStorage";

interface GoRuntime {
  importObject: WebAssembly.Imports;
  run: (instance: WebAssembly.Instance) => Promise<void>;
}

interface EdupdfWasmAPI {
  inspectFile: (name: string, data: Uint8Array) => Promise<unknown>;
  mergeInputs: (inputs: Array<{ name: string; data: Uint8Array }>) => Promise<Uint8Array>;
  compressInputs: (
    inputs: Array<{ name: string; data: Uint8Array }>,
    targetBytes: number,
    onProgress?: (percent: number, message: string) => void,
  ) => Promise<{ pdfBytes: Uint8Array; result: unknown }>;
  planRasterPages: (pdfBytes: Uint8Array, targetBytes: number) => Promise<unknown>;
  replacePagesWithJPEGs: (
    srcPdfBytes: Uint8Array,
    reps: Array<{ pageNr: number; jpegBytes: Uint8Array; dim: { widthPt: number; heightPt: number } }>,
    originalSize: number,
    targetBytes: number,
  ) => Promise<{ pdfBytes: Uint8Array; result: unknown }>;
  buildPDFFromJPEGs: (
    jpegPages: Uint8Array[],
    pageDims: Array<{ widthPt: number; heightPt: number }>,
    originalSize: number,
    targetBytes: number,
  ) => Promise<{ pdfBytes: Uint8Array; result: unknown }>;
  getHeapStats: () => { alloc: number; sys: number };
}

interface InputRef {
  name: string;
  data?: ArrayBuffer;
  opfsKey?: string;
}

interface WorkerRequest extends Partial<EngineAssets> {
  type: "init" | "inspect" | "merge" | "compress" | "planRaster" | "replacePages" | "buildFromJpegs" | "opfsDelete";
  id: number;
  baseUrl?: string;
  name?: string;
  data?: ArrayBuffer;
  opfsKey?: string;
  outOpfsKey?: string;
  inputs?: InputRef[];
  targetBytes?: number;
  pdfOpfsKey?: string;
  pdfBytes?: ArrayBuffer;
  srcOpfsKey?: string;
  srcPdfBytes?: ArrayBuffer;
  reps?: Array<{ pageNr: number; jpeg: ArrayBuffer; dim: { widthPt: number; heightPt: number } }>;
  jpegPages?: ArrayBuffer[];
  pageDims?: Array<{ widthPt: number; heightPt: number }>;
  originalSize?: number;
  key?: string;
}

interface JpegEncodeResponse {
  type: "jpeg-encode-res";
  reqId: number;
  ok: boolean;
  jpeg?: ArrayBuffer;
  error?: string;
}

interface AttachJpegPortsMsg {
  type: "attach-jpeg-ports";
  ports: MessagePort[];
  maxInFlightBytes?: number;
  supportsPhotos?: boolean;
}

type IncomingMessage = WorkerRequest | JpegEncodeResponse | AttachJpegPortsMsg;

interface DirectPortSlot {
  port: MessagePort;
  ready: boolean;
  active?: DirectJpegJob;
  timer?: ReturnType<typeof setTimeout>;
  lastPhoto?: string;
}

interface DirectJpegJob {
  id: number;
  bytes: Uint8Array;
  photo?: PhotoSource;
  width: number;
  height: number;
  quality: number;
  chroma: number;
  byteCost: number;
  resolve: (jpeg: Uint8Array) => void;
  reject: (err: Error) => void;
}

const workerGlobal = self as unknown as typeof globalThis & {
  Go?: new () => GoRuntime;
  __edupdfWasm?: EdupdfWasmAPI;
  __edupdfWasmReady?: () => void;
  __edupdfTranscodePhoto?: (jpeg: Uint8Array, srcWidth: number, srcHeight: number, width: number,
    height: number, quality: number, hash: string, requirePhoto: boolean, strip: boolean) => Promise<Uint8Array>;
  __edupdfEncodeJPEGAsync?: (rgba: Uint8Array, width: number, height: number, quality: number) => Promise<Uint8Array>;
  __edupdfEncodeJPEG444Async?: (rgba: Uint8Array, width: number, height: number, quality: number) => Promise<Uint8Array>;
};

let photoHook: typeof workerGlobal.__edupdfTranscodePhoto;
let initPromise: Promise<EdupdfWasmAPI> | null = null;
let cachedBaseUrl = "";
let initAssets: Partial<EngineAssets> = {};
let localJpegli: JpegliRunner | null = null;
let jpegReqSeq = 1;
const activeReqIds = new Set<number>();
let pendingReadyReject: ((err: Error) => void) | null = null;
const pendingJpegReqs = new Map<
  number,
  {
    rgba: Uint8Array;
    width: number;
    height: number;
    quality: number;
    chroma: number;
    resolve: (jpeg: Uint8Array) => void;
    reject: (err: Error) => void;
  }
>();

let directSlots: DirectPortSlot[] = [];
const directQueue: DirectJpegJob[] = [];
let directInFlightBytes = 0;
let directMaxInFlightBytes = 128 * 1024 * 1024;

function releaseSlot(slot: DirectPortSlot) {
  const job = slot.active;
  clearTimeout(slot.timer);
  slot.active = undefined;
  if (job) directInFlightBytes -= job.byteCost;
  return job;
}

// Losing a worker does not necessarily generate a MessagePort error. Stop
// using the port on timeout, release its budget and let Go retry that image.
function retireSlot(slot: DirectPortSlot) {
  const index = directSlots.indexOf(slot);
  if (index < 0) return;
  directSlots.splice(index, 1);
  slot.port.close();
  const failure = new Error("사진 워커가 응답하지 않습니다.");
  releaseSlot(slot)?.reject(failure);
  if (!directSlots.length) {
    workerGlobal.__edupdfTranscodePhoto = undefined;
    for (const job of directQueue.splice(0)) job.reject(failure);
  }
}

function pumpDirectPorts(): void {
  while (directQueue.length > 0) {
    const next = directQueue[0];
    if (directInFlightBytes && directInFlightBytes + next.byteCost > directMaxInFlightBytes) return;
    const hash = next.photo?.hash;
    const cached = hash && directSlots.find(s => s.ready && !s.active && s.lastPhoto === hash);
    const slot = cached || directSlots.find(s => s.ready && !s.active);
    if (!slot) return;

    directQueue.shift();
    slot.active = next;
    if (hash) slot.lastPhoto = hash;
    directInFlightBytes += next.byteCost;
    try {
      const bytes = next.bytes;
      const buffer = bytes.byteOffset === 0 && bytes.byteLength === bytes.buffer.byteLength &&
        bytes.buffer instanceof ArrayBuffer ? bytes.buffer : bytes.slice().buffer;
      slot.timer = setTimeout(() => {
        if (slot.active !== next) return;
        retireSlot(slot);
        pumpDirectPorts();
      }, next.photo ? 10_000 : 60_000);
      slot.port.postMessage({
        type: "encode", id: next.id, rgba: buffer, photo: next.photo,
        width: next.width, height: next.height, quality: next.quality, chroma: next.chroma,
      }, [buffer]);
    } catch {
      retireSlot(slot);
    }
  }
}

function attachDirectPorts(ports: MessagePort[], maxBytes?: number): void {
  for (const old of [...directSlots]) retireSlot(old);
  if (typeof maxBytes === "number" && maxBytes > 0) directMaxInFlightBytes = maxBytes;
  directSlots = ports.map((port) => {
    const slot: DirectPortSlot = { port, ready: false };
    port.onmessage = (event: MessageEvent<{
      type: string; id: number; ok: boolean; jpeg?: ArrayBuffer; error?: string; decodeFallback?: boolean;
    }>) => {
      const msg = event.data;
      if (msg?.type === "ready" && !slot.ready) {
        clearTimeout(slot.timer);
        slot.ready = true;
        pumpDirectPorts();
        return;
      }
      if (!msg || msg.type !== "result" || slot.active?.id !== msg.id) return;
      const job = releaseSlot(slot);
      if (!job) return;
      if (msg.ok && msg.jpeg) {
        job.resolve(new Uint8Array(msg.jpeg));
      } else {
        // Never send the Go RGBA retry back to a failed strip encoder.
        // A decoder declining a particular JPEG leaves the encoder usable.
        if (job.photo?.strip && !msg.decodeFallback) retireSlot(slot);
        job.reject(new Error(msg.error || "jpegli 인코딩 실패"));
      }
      pumpDirectPorts();
    };
    const disconnect = () => {
      retireSlot(slot);
      pumpDirectPorts();
    };
    port.onmessageerror = disconnect;
    port.addEventListener("close", disconnect);
    // A failed worker can disappear before it ever installs its handler.
    // Healthy workers keep draining the queue while this port starts.
    slot.timer = setTimeout(disconnect, 5_000);
    return slot;
  });
}

function postToMain(message: unknown, transfer?: Transferable[]): void {
  (self as unknown as Worker).postMessage(message, transfer ?? []);
}

function setupExternalJPEGHook(baseUrl: string, jpegliModule?: WebAssembly.Module): void {
  if (!localJpegli && jpegliModule) {
    localJpegli = new JpegliRunner(baseUrl, jpegliModule);
  }
  const enqueueJpegEncode = (
    bytes: Uint8Array,
    width: number,
    height: number,
    quality: number,
    chroma: number,
    photo?: PhotoSource,
  ): Promise<Uint8Array> => {
    if (directSlots.length > 0) {
      return new Promise<Uint8Array>((resolve, reject) => {
        const id = jpegReqSeq++;
        directQueue.push({
          id,
          bytes,
          width,
          height,
          quality,
          chroma,
          photo,
          byteCost: photo
            ? 4 * (photo.width * photo.height + width * height) + bytes.byteLength
            : Math.max(1, width * height * 4),
          resolve,
          reject,
        });
        pumpDirectPorts();
      });
    }

    if (photo) return Promise.reject(new Error("사진 워커 미연결"));
    return new Promise<Uint8Array>((resolve, reject) => {
      const reqId = jpegReqSeq++;
      // Keep a fallback copy for local worker encoding only if the main-thread pool fails;
      // copy into an owned buffer for zero-copy transfer without mutating Go WASM memory.
      const transferBuf = new Uint8Array(bytes.byteLength);
      transferBuf.set(bytes);
      pendingJpegReqs.set(reqId, {
        rgba: transferBuf.slice(),
        width,
        height,
        quality,
        chroma,
        resolve,
        reject,
      });
      try {
        postToMain(
          {
            type: "jpeg-encode-req",
            reqId,
            rgba: transferBuf.buffer,
            width,
            height,
            quality,
            chroma,
          },
          [transferBuf.buffer],
        );
      } catch (err) {
        // The request never left this worker: release its fallback RGBA copy
        // and callbacks now, since no reply will ever remove them.
        pendingJpegReqs.delete(reqId);
        throw err;
      }
    });
  };
  photoHook = (jpeg, srcWidth, srcHeight, width, height, quality, hash, requirePhoto, strip) => {
    if (directMaxInFlightBytes < 128 * 1024 * 1024 && srcWidth * srcHeight > 4_000_000) {
      return Promise.reject(new Error("사진 워커 메모리 한도 초과"));
    }
    return enqueueJpegEncode(jpeg, width, height, quality, CHROMA_420, { width: srcWidth, height: srcHeight, hash, requirePhoto, strip });
  };
  workerGlobal.__edupdfEncodeJPEGAsync = (rgba, width, height, quality) =>
    enqueueJpegEncode(rgba, width, height, quality, CHROMA_420);
  workerGlobal.__edupdfEncodeJPEG444Async = (rgba, width, height, quality) =>
    enqueueJpegEncode(rgba, width, height, quality, CHROMA_444);
}

async function ensureWasmReady(baseUrl: string, assets: Partial<EngineAssets>): Promise<EdupdfWasmAPI> {
  if (initPromise) return initPromise;
  cachedBaseUrl = baseUrl;
  initPromise = (async () => {
    if (assets.jpegliModule) setupExternalJPEGHook(baseUrl, assets.jpegliModule);

    if (!workerGlobal.Go) {
      const scriptText = assets.execText ?? await fetchExecText(baseUrl);
      (0, eval)(scriptText);
    }

    if (!workerGlobal.Go) {
      throw new Error("Go WASM 런타임 초기화에 실패했습니다.");
    }

    const go = new workerGlobal.Go();


    let readyResolve!: () => void;
    let readyReject!: (err: Error) => void;
    const readyPromise = new Promise<void>((resolve, reject) => {
      readyResolve = resolve;
      readyReject = reject;
    });
    pendingReadyReject = readyReject;
    workerGlobal.__edupdfWasmReady = () => {
      pendingReadyReject = null;
      readyResolve();
    };

    const instance = assets.wasmModule
      ? await WebAssembly.instantiate(assets.wasmModule, go.importObject)
      : (await WebAssembly.instantiate(await fetchWasmBytes(baseUrl), go.importObject)).instance;
    void go
      .run(instance)
      .catch((err) => {
        console.error("edupdf.wasm exited unexpectedly:", err);
      })
      .finally(() => {
        initPromise = null;
        workerGlobal.__edupdfWasm = undefined;
        workerGlobal.__edupdfWasmReady = undefined;
        const exitErr = new Error("로컬 PDF 엔진이 예기치 않게 종료되었습니다. 다시 시도해 주세요.");
        if (pendingReadyReject) {
          const rej = pendingReadyReject;
          pendingReadyReject = null;
          rej(exitErr);
        }
        for (const [jId, pending] of pendingJpegReqs.entries()) {
          pendingJpegReqs.delete(jId);
          pending.reject(exitErr);
        }
        for (const slot of [...directSlots]) retireSlot(slot);
        for (const reqId of Array.from(activeReqIds)) {
          activeReqIds.delete(reqId);
          postToMain({
            type: "response",
            id: reqId,
            ok: false,
            error: exitErr.message,
          });
        }
      });

    await readyPromise;
    if (!workerGlobal.__edupdfWasm) {
      throw new Error("Go WASM API가 등록되지 않았습니다.");
    }
    return workerGlobal.__edupdfWasm;
  })().catch((err) => {
    initPromise = null;
    throw err;
  });

  return initPromise;
}

async function resolveInputBytes(ref: InputRef): Promise<{ name: string; data: Uint8Array }> {
  if (ref.data) {
    return { name: ref.name, data: new Uint8Array(ref.data) };
  }
  if (ref.opfsKey) {
    const bytes = await readOPFSBytesInWorker(ref.opfsKey);
    if (bytes) {
      return { name: ref.name, data: bytes };
    }
  }
  throw new Error(`입력 파일 데이터를 읽을 수 없습니다: ${ref.name}`);
}

async function resolvePdfBytes(opfsKey?: string, buffer?: ArrayBuffer): Promise<Uint8Array> {
  if (buffer) return new Uint8Array(buffer);
  if (opfsKey) {
    const bytes = await readOPFSBytesInWorker(opfsKey);
    if (bytes) return bytes;
  }
  throw new Error("PDF 데이터를 찾을 수 없습니다.");
}

async function packPdfOutput(
  pdfBytes: Uint8Array,
  outOpfsKey: string | undefined,
  api: EdupdfWasmAPI,
  extra?: Record<string, unknown>,
): Promise<{ payload: Record<string, unknown>; transfer: Transferable[] }> {
  const heapSys = api.getHeapStats().sys;
  if (outOpfsKey) {
    const wrote = await writeOPFSBytesInWorker(outOpfsKey, pdfBytes);
    if (wrote) {
      return {
        payload: { opfsKey: outOpfsKey, heapSys, ...extra },
        transfer: [],
      };
    }
  }
  const copy = new Uint8Array(pdfBytes.byteLength);
  copy.set(pdfBytes);
  return {
    payload: { pdfBytes: copy.buffer, heapSys, ...extra },
    transfer: [copy.buffer],
  };
}

self.addEventListener("message", async (event: MessageEvent<IncomingMessage>) => {
  const msg = event.data;
  if (!msg) return;

  if (msg.type === "attach-jpeg-ports") {
    attachDirectPorts(msg.ports, msg.maxInFlightBytes);
    workerGlobal.__edupdfTranscodePhoto = msg.supportsPhotos && directSlots.length ? photoHook : undefined;
    return;
  }

  if (msg.type === "jpeg-encode-res") {
    const pending = pendingJpegReqs.get(msg.reqId);
    if (!pending) return;
    pendingJpegReqs.delete(msg.reqId);
    if (msg.ok && msg.jpeg) {
      pending.resolve(new Uint8Array(msg.jpeg));
      return;
    }
    if (localJpegli) {
      localJpegli
        .encodeRGBA(pending.rgba, pending.width, pending.height, pending.quality, pending.chroma)
        .then(pending.resolve)
        .catch(() => pending.reject(new Error(msg.error || "jpegli 인코딩 실패")));
    } else {
      pending.reject(new Error(msg.error || "jpegli 인코딩 실패"));
    }
    return;
  }

  const req = msg;
  const replyOk = (data: unknown, transfer?: Transferable[]) => {
    if (!activeReqIds.has(req.id)) return;
    // Post first: if posting throws (e.g. DataCloneError), the id is still
    // tracked, so the catch below sends exactly one failure reply for it.
    postToMain({ type: "response", id: req.id, ok: true, data }, transfer);
    activeReqIds.delete(req.id);
  };
  activeReqIds.add(req.id);
  try {
    if (req.type === "opfsDelete") {
      if (req.key) await removeOPFSFile(req.key);
      replyOk(null);
      return;
    }

    const baseUrl = req.baseUrl || cachedBaseUrl || self.location.href;
    if (req.type === "init") {
      initAssets = { execText: req.execText, wasmModule: req.wasmModule, jpegliModule: req.jpegliModule };
    }
    const api = await ensureWasmReady(baseUrl, initAssets);

    switch (req.type) {
      case "init": {
        replyOk({ heapSys: api.getHeapStats().sys });
        return;
      }
      case "inspect": {
        if (!req.data || !req.name) throw new Error("검사할 파일 데이터가 없습니다.");
        const bytes = new Uint8Array(req.data);
        const info = await api.inspectFile(req.name, bytes);
        let storedOpfs = false;
        if (req.opfsKey) {
          storedOpfs = await writeOPFSBytesInWorker(req.opfsKey, bytes);
        }
        replyOk({ info, storedOpfs, heapSys: api.getHeapStats().sys });
        return;
      }
      case "merge": {
        const inputs = await Promise.all((req.inputs ?? []).map(resolveInputBytes));
        const pdfBytes = await api.mergeInputs(inputs);
        const { payload, transfer } = await packPdfOutput(pdfBytes, req.outOpfsKey, api);
        replyOk(payload, transfer);
        return;
      }
      case "compress": {
        const inputs = await Promise.all((req.inputs ?? []).map(resolveInputBytes));
        const { pdfBytes, result } = await api.compressInputs(inputs, req.targetBytes ?? 0, (percent, message) => {
          postToMain({ type: "progress", id: req.id, percent, message });
        });
        const { payload, transfer } = await packPdfOutput(pdfBytes, req.outOpfsKey, api, { result });
        replyOk(payload, transfer);
        return;
      }
      case "planRaster": {
        const pdfBytes = await resolvePdfBytes(req.pdfOpfsKey, req.pdfBytes);
        const plan = await api.planRasterPages(pdfBytes, req.targetBytes ?? 0);
        replyOk({ plan, heapSys: api.getHeapStats().sys });
        return;
      }
      case "replacePages": {
        const srcBytes = await resolvePdfBytes(req.srcOpfsKey, req.srcPdfBytes);
        const reps = (req.reps ?? []).map((r) => ({
          pageNr: r.pageNr,
          jpegBytes: new Uint8Array(r.jpeg),
          dim: r.dim,
        }));
        const { pdfBytes, result } = await api.replacePagesWithJPEGs(
          srcBytes,
          reps,
          req.originalSize ?? srcBytes.byteLength,
          req.targetBytes ?? 0,
        );
        const { payload, transfer } = await packPdfOutput(pdfBytes, req.outOpfsKey, api, { result });
        replyOk(payload, transfer);
        return;
      }
      case "buildFromJpegs": {
        const pages = (req.jpegPages ?? []).map((b) => new Uint8Array(b));
        const { pdfBytes, result } = await api.buildPDFFromJPEGs(
          pages,
          req.pageDims ?? [],
          req.originalSize ?? 0,
          req.targetBytes ?? 0,
        );
        const { payload, transfer } = await packPdfOutput(pdfBytes, req.outOpfsKey, api, { result });
        replyOk(payload, transfer);
        return;
      }
      default:
        activeReqIds.delete(req.id);
    }
  } catch (err) {
    if (!activeReqIds.delete(req.id)) return;
    postToMain({
      type: "response",
      id: req.id,
      ok: false,
      error: err instanceof Error ? err.message : String(err),
    });
  } finally {
    if (req.type === "compress") {
      for (const slot of [...directSlots]) {
        if (!slot.lastPhoto) continue;
        slot.lastPhoto = undefined;
        try {
          slot.port.postMessage({ type: "clear" });
        } catch {
          retireSlot(slot);
        }
      }
    }
  }
});

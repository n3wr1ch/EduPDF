import { loadJpegliModule } from "./jpegliWasm";
import { sha256Hex } from "./sha256";

/**
 * SHA-256 (hex) of the engine assets this web build bundled, injected by
 * vite.config.ts: the decompressed edupdf.wasm (from edupdf.wasm.gz) and
 * wasm_exec.js. The engine keeps one URL across releases, so a previous
 * release's engine may still be fresh in the HTTP cache. Undefined outside a
 * web build (dev server, desktop build, CommonJS test harness), where only
 * the content checks apply.
 */
declare const __EDUPDF_ENGINE_ASSET_HASHES__: {
  engineWasm?: string;
  wasmExec?: string;
  jpegliWasm?: string;
} | undefined;

type EngineAssetHashKey = "engineWasm" | "wasmExec";

function bundledEngineAssetHash(key: EngineAssetHashKey): string | undefined {
  const hashes = typeof __EDUPDF_ENGINE_ASSET_HASHES__ !== "undefined" ? __EDUPDF_ENGINE_ASSET_HASHES__ : undefined;
  const value = hashes?.[key];
  return typeof value === "string" && value ? value : undefined;
}

/**
 * The asset differs from the one this build bundled even after it was
 * revalidated with the server (a stale release, a truncated or corrupted
 * body). The load fails instead of starting a worker with it.
 */
export class EngineAssetIntegrityError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "EngineAssetIntegrityError";
  }
}

/**
 * Engine asset URLs (wasm_exec.js, edupdf.wasm.gz, edupdf.wasm,
 * jpegli.wasm.gz) whose last load was rejected (HTTP error, truncated gzip,
 * compile error) or discarded unverified (the worker could not initialize
 * with them). A broken response may still be fresh in the browser's HTTP
 * cache, so the next request for them revalidates with the server
 * (cache: "no-cache"); they leave the set once a worker initialized with the
 * loaded assets (assetsVerified), so verified assets keep working offline.
 */
export const revalidatingEngineUrls = new Set<string>();

const engineFetchInit = (url: string, signal: AbortSignal | undefined, revalidate = false): RequestInit =>
  revalidate || revalidatingEngineUrls.has(url) ? { signal, cache: "no-cache" } : { signal };

/** Every engine asset URL one load may request, under baseUrl. */
export function engineAssetUrls(baseUrl: string) {
  return {
    execUrl: new URL("wasm/wasm_exec.js", baseUrl).href,
    gzUrl: new URL("wasm/edupdf.wasm.gz", baseUrl).href,
    rawUrl: new URL("wasm/edupdf.wasm", baseUrl).href,
    jpegliUrl: new URL("wasm/jpegli.wasm.gz", baseUrl).href,
  };
}

/**
 * A load whose assets were rejected (HTTP error, truncated gzip, compile
 * error) or discarded unverified (the worker could not initialize with them):
 * revalidate every engine URL of that load with the server next time.
 */
export function markEngineAssetsForRevalidation(baseUrl: string): void {
  for (const url of Object.values(engineAssetUrls(baseUrl))) revalidatingEngineUrls.add(url);
}

/**
 * A worker initialized with the loaded assets: their HTTP cache entries are
 * good again. jpegli is cleared only when it was loaded too.
 */
export function clearEngineAssetRevalidation(baseUrl: string, jpegliLoaded: boolean): void {
  const { execUrl, gzUrl, rawUrl, jpegliUrl } = engineAssetUrls(baseUrl);
  for (const url of [execUrl, gzUrl, rawUrl]) revalidatingEngineUrls.delete(url);
  if (jpegliLoaded) revalidatingEngineUrls.delete(jpegliUrl);
}

/** Abort a download only when no response or body chunk arrives for this long. */
export const ENGINE_ASSET_IDLE_TIMEOUT_MS = 60_000;

type ProgressFn = () => void;
/** Runs one network download inside the idle watchdog; the callback reports progress. */
type TrackDownload = <T>(download: (onProgress: ProgressFn) => Promise<T>) => Promise<T>;

const untracked: TrackDownload = download => download(() => {});

async function readResponseBytes(resp: Response, onProgress: ProgressFn): Promise<ArrayBuffer> {
  const reader = resp.body?.getReader?.();
  if (!reader) return resp.arrayBuffer();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (value?.byteLength) {
      chunks.push(value);
      total += value.byteLength;
    }
    onProgress();
  }
  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out.buffer;
}

async function download(url: string, signal: AbortSignal | undefined, onProgress: ProgressFn, revalidate = false) {
  const resp = await fetch(url, engineFetchInit(url, signal, revalidate));
  onProgress();
  if (!resp.ok) return { status: resp.status, bytes: undefined };
  return { status: resp.status, bytes: await readResponseBytes(resp, onProgress) };
}

/**
 * Downloads url and decodes the body (decode resolves undefined when it cannot,
 * so the caller may fall back), then compares the decoded bytes with the
 * SHA-256 this build bundled. A mismatch (typically a previous release still
 * fresh in the HTTP cache) is requested once more with cache "no-cache"; a
 * mismatch after that revalidation throws EngineAssetIntegrityError, so the
 * load fails and no worker is initialized with the wrong engine.
 */
async function downloadVerified(
  url: string,
  hashKey: EngineAssetHashKey,
  signal: AbortSignal | undefined,
  track: TrackDownload,
  decode: (raw: ArrayBuffer) => Promise<ArrayBuffer | undefined>,
): Promise<{ status: number; bytes: ArrayBuffer | undefined }> {
  const expected = bundledEngineAssetHash(hashKey);
  // A request that already bypassed the HTTP cache is not repeated.
  let revalidated = revalidatingEngineUrls.has(url);
  let revalidate = false;
  for (;;) {
    const { status, bytes: raw } = await track(onProgress => download(url, signal, onProgress, revalidate));
    if (!raw) return { status, bytes: undefined };
    const bytes = await decode(raw);
    if (!bytes || !expected || sha256Hex(new Uint8Array(bytes)) === expected) return { status, bytes };
    revalidatingEngineUrls.add(url);
    if (revalidated) {
      const name = url.slice(url.lastIndexOf("/") + 1);
      throw new EngineAssetIntegrityError(`${name}이(가) 이 웹 화면과 함께 배포된 엔진과 다릅니다(이전 배포본이거나 손상된 응답).`);
    }
    revalidated = true;
    revalidate = true;
  }
}

export async function fetchWasmBytes(
  baseUrl: string,
  signal?: AbortSignal,
  track: TrackDownload = untracked,
): Promise<ArrayBuffer> {
  const gzUrl = new URL("wasm/edupdf.wasm.gz", baseUrl).href;
  try {
    const { bytes } = await downloadVerified(gzUrl, "engineWasm", signal, track, async raw => {
      const head = new Uint8Array(raw, 0, Math.min(2, raw.byteLength));
      const isGzip = head.length >= 2 && head[0] === 0x1f && head[1] === 0x8b;
      if (!isGzip) {
        return raw;
      }
      if (typeof DecompressionStream === "undefined") return undefined;
      const ds = new DecompressionStream("gzip");
      return await new Response(new Blob([raw]).stream().pipeThrough(ds)).arrayBuffer();
    });
    if (bytes) return bytes;
  } catch (err) {
    // A revalidated engine that still differs from this build must not fall
    // back to another copy: the load fails.
    if (signal?.aborted || err instanceof EngineAssetIntegrityError) throw err;
    // Fall back to uncompressed edupdf.wasm (e.g. dev server).
  }

  const rawUrl = new URL("wasm/edupdf.wasm", baseUrl).href;
  const fallback = await downloadVerified(rawUrl, "engineWasm", signal, track, async raw => raw);
  if (!fallback.bytes) {
    throw new Error(`edupdf.wasm 로드 실패 (HTTP ${fallback.status})`);
  }
  return fallback.bytes;
}

export async function fetchExecText(
  baseUrl: string,
  signal?: AbortSignal,
  track: TrackDownload = untracked,
): Promise<string> {
  const url = new URL("wasm/wasm_exec.js", baseUrl).href;
  const { status, bytes } = await downloadVerified(url, "wasmExec", signal, track, async raw => raw);
  if (!bytes) throw new Error(`wasm_exec.js 로드 실패 (HTTP ${status})`);
  return new TextDecoder().decode(bytes);
}

export interface EngineAssets {
  execText: string;
  wasmModule: WebAssembly.Module;
  jpegliModule?: WebAssembly.Module;
}

export async function loadEngineAssets(
  baseUrl: string,
  controller: AbortController,
): Promise<EngineAssets> {
  const { signal } = controller;
  // The watchdog runs only while a download is active, and every response or
  // body chunk restarts it. Slow but progressing links finish; stalled bodies
  // are aborted. Decompression and compilation happen outside tracked spans.
  let active = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const restart = () => {
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
    if (active > 0 && !signal.aborted) {
      timer = setTimeout(() => {
        controller.abort(new DOMException("PDF 엔진 리소스 다운로드가 멈췄습니다.", "TimeoutError"));
      }, ENGINE_ASSET_IDLE_TIMEOUT_MS);
    }
  };
  const track: TrackDownload = async run => {
    active++;
    restart();
    try {
      return await run(restart);
    } finally {
      active--;
      restart();
    }
  };
  try {
    const [execText, wasmModule, jpegliModule] = await Promise.all([
      fetchExecText(baseUrl, signal, track),
      fetchWasmBytes(baseUrl, signal, track).then(bytes => WebAssembly.compile(bytes)),
      // jpegli reports each body chunk like the Go assets. Its compilation runs
      // after the tracked download; any failure falls back to Go's JPEG encoder.
      loadJpegliModule(baseUrl, signal, track, revalidatingEngineUrls).catch(() => undefined),
    ]);
    return { execText, wasmModule, jpegliModule };
  } catch (err) {
    controller.abort(); // A required asset failed. Stop the remaining downloads.
    markEngineAssetsForRevalidation(baseUrl);
    throw err;
  } finally {
    active = 0;
    restart();
  }
}

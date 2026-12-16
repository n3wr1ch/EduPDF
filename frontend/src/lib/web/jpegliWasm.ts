/**
 * Browser-native WebAssembly wrapper for Google's jpegli encoder (lib/jpegli.wasm.gz, SIMD128).
 * Uses a minimal 4-function wasi_snapshot_preview1 shim with zero external runtime dependencies.
 */

import { sha256Hex } from "./sha256";

export interface JpegliExports {
  memory: WebAssembly.Memory;
  _initialize: () => void;
  malloc: (size: number) => number;
  free: (ptr: number) => void;
  encode: (
    inPtr: number,
    width: number,
    height: number,
    colorspace: number,
    chroma: number,
    sizePtr: number,
    quality: number,
    progressiveLevel: number,
    optimizeCoding: number,
    adaptiveQuantization: number,
    standardQuantTables: number,
    fancyDownsampling: number,
    dctMethod: number,
  ) => number;
}

/**
 * SHA-256 (hex) of the decompressed jpegli.wasm this web build bundled,
 * injected by vite.config.ts (see engineAssets.ts). Undefined outside a web
 * build, where only the module checks apply.
 */
declare const __EDUPDF_ENGINE_ASSET_HASHES__: { jpegliWasm?: string } | undefined;

function bundledJpegliHash(): string | undefined {
  const hashes = typeof __EDUPDF_ENGINE_ASSET_HASHES__ !== "undefined" ? __EDUPDF_ENGINE_ASSET_HASHES__ : undefined;
  const value = hashes?.jpegliWasm;
  return typeof value === "string" && value ? value : undefined;
}

/** Every export encodeRGBAWithExports and instantiateJpegli use, with its kind. */
const REQUIRED_JPEGLI_EXPORTS: ReadonlyArray<readonly [string, WebAssembly.ImportExportKind]> = [
  ["memory", "memory"],
  ["_initialize", "function"],
  ["malloc", "function"],
  ["free", "function"],
  ["encode", "function"],
];

/**
 * Rejects a module that compiles but cannot encode (an empty or unrelated
 * WebAssembly file): without this check it would be committed as the encoder
 * and fail on every page only when _initialize or encode is first called.
 */
export function assertJpegliExports(mod: WebAssembly.Module): void {
  const kinds = new Map(WebAssembly.Module.exports(mod).map(e => [e.name, e.kind] as const));
  for (const [name, kind] of REQUIRED_JPEGLI_EXPORTS) {
    if (kinds.get(name) !== kind) {
      throw new Error(`jpegli.wasm에 인코더 export(${name}: ${kind})가 없습니다.`);
    }
  }
}

const JCS_GRAYSCALE = 1;
const JCS_RGB = 2; // Configured inside jpegli.wasm as JCS_EXT_RGBA (4 bytes/px).
export const CHROMA_444 = 0;
export const CHROMA_420 = 2;
const MAX_INSTANCE_MEMORY_BYTES = 64 * 1024 * 1024;

let cachedModulePromise: Promise<WebAssembly.Module> | null = null;
let simdSupported: boolean | null = null;

/** Runs a network download and reports each response or body chunk as progress. */
export type JpegliDownloadTracker = <T>(download: (onProgress: () => void) => Promise<T>) => Promise<T>;

const untrackedDownload: JpegliDownloadTracker = download => download(() => {});

async function readBodyWithProgress(response: Response, onProgress: () => void): Promise<ArrayBuffer> {
  const reader = response.body?.getReader?.();
  if (!reader) return response.arrayBuffer();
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

async function decompressGzip(raw: ArrayBuffer): Promise<ArrayBuffer> {
  if (!isGzipBytes(new Uint8Array(raw))) {
    return raw;
  }
  if (typeof DecompressionStream === "undefined") {
    throw new Error("이 브라우저는 gzip WASM 해제를 지원하지 않습니다.");
  }
  const ds = new DecompressionStream("gzip");
  return new Response(new Blob([raw]).stream().pipeThrough(ds)).arrayBuffer();
}

function isGzipBytes(bytes: Uint8Array): boolean {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
}

/**
 * Loads and compiles jpegli. Only the download runs inside `track`, so an idle
 * watchdog sees every body chunk; decompression and compilation run outside it.
 * `revalidating` (engineAssets.ts's revalidatingEngineUrls) lists URLs whose
 * last response was rejected: they are requested with cache "no-cache", a
 * failed load adds its URL and a compiled module removes it.
 */
export async function loadJpegliModule(
  baseUrl: string,
  signal?: AbortSignal,
  track: JpegliDownloadTracker = untrackedDownload,
  revalidating?: Set<string>,
): Promise<WebAssembly.Module> {
  if (!cachedModulePromise) {
    const downloadAndCompile = async (url: string): Promise<WebAssembly.Module> => {
      const fetchBytes = async (revalidate: boolean): Promise<Uint8Array> => {
        const raw = await track(async onProgress => {
          const resp = await fetch(url, revalidate || revalidating?.has(url) ? { signal, cache: "no-cache" } : { signal });
          onProgress();
          if (!resp.ok) {
            throw new Error(`jpegli.wasm.gz 로드 실패 (HTTP ${resp.status})`);
          }
          return readBodyWithProgress(resp, onProgress);
        });
        const buf = await decompressGzip(raw);
        const bytes = new Uint8Array(buf);
        if (isGzipBytes(bytes)) {
          throw new Error("이 브라우저는 gzip WASM 해제를 지원하지 않습니다.");
        }
        return bytes;
      };
      const expected = bundledJpegliHash();
      const alreadyRevalidating = !!revalidating?.has(url);
      let bytes = await fetchBytes(false);
      if (expected && sha256Hex(bytes) !== expected) {
        // A previous release (or a damaged body) still fresh in the HTTP cache:
        // ask the server once; a second mismatch fails like any broken asset.
        if (!alreadyRevalidating) bytes = await fetchBytes(true);
        if (alreadyRevalidating || sha256Hex(bytes) !== expected) {
          throw new Error("jpegli.wasm이 이 웹 화면과 함께 배포된 파일과 다릅니다(이전 배포본이거나 손상된 응답).");
        }
      }
      let mod: WebAssembly.Module;
      try {
        mod = await WebAssembly.compile(bytes);
      } catch (err) {
        simdSupported = false;
        throw err;
      }
      // A module that compiles but lacks the encoder is not committed; it does
      // not say anything about SIMD support either.
      assertJpegliExports(mod);
      simdSupported = true;
      return mod;
    };
    const loading = (async () => {
      const url = new URL("wasm/jpegli.wasm.gz", baseUrl).href;
      try {
        const mod = await downloadAndCompile(url);
        revalidating?.delete(url);
        return mod;
      } catch (err) {
        // A cached 404/5xx, truncated gzip or invalid module is refetched past the HTTP cache next time.
        revalidating?.add(url);
        throw err;
      }
    })();
    cachedModulePromise = loading;
    const invalidate = () => {
      if (cachedModulePromise === loading) cachedModulePromise = null;
    };
    signal?.addEventListener("abort", invalidate, { once: true });
    try {
      return await loading;
    } catch (err) {
      invalidate();
      throw err;
    } finally {
      signal?.removeEventListener("abort", invalidate);
    }
  }
  return cachedModulePromise;
}

export function isJpegliSimdKnownUnsupported(): boolean {
  return simdSupported === false;
}

export function createJpegliWasiImports(getMemory: () => WebAssembly.Memory | null): WebAssembly.Imports {
  return {
    wasi_snapshot_preview1: {
      fd_close: () => 0,
      fd_seek: () => 0,
      fd_write: (_fd: number, iovsPtr: number, iovsLen: number, nwrittenPtr: number) => {
        const mem = getMemory();
        if (mem) {
          const view = new DataView(mem.buffer);
          let written = 0;
          for (let i = 0; i < iovsLen; i++) {
            written += view.getUint32((iovsPtr >>> 0) + i * 8 + 4, true);
          }
          view.setUint32(nwrittenPtr >>> 0, written, true);
        }
        return 0;
      },
      proc_exit: (code: number) => {
        throw new Error(`jpegli proc_exit(${code})`);
      },
    },
  };
}

export async function instantiateJpegli(mod: WebAssembly.Module): Promise<JpegliExports> {
  let exportsRef: JpegliExports | null = null;
  const instance = await WebAssembly.instantiate(
    mod,
    createJpegliWasiImports(() => exportsRef?.memory ?? null),
  );
  exportsRef = instance.exports as unknown as JpegliExports;
  exportsRef._initialize();
  return exportsRef;
}

export function encodeRGBAWithExports(
  wasmExports: JpegliExports,
  rgba: Uint8Array,
  width: number,
  height: number,
  quality: number,
  chroma: number = CHROMA_420,
  neutral = false,
): Uint8Array {
  if (width <= 0 || height <= 0) {
    throw new Error("유효하지 않은 이미지 크기입니다.");
  }
  const expectedLen = width * height * 4;
  if (rgba.byteLength < expectedLen) {
    throw new Error(`RGBA 버퍼 크기가 부족합니다 (${rgba.byteLength} < ${expectedLen}).`);
  }
  const q = Math.max(1, Math.min(100, Math.round(quality)));
  let inPtr = 0;
  let sizePtr = 0;
  let outPtr = 0;

  try {
    // JPEGli's raw gray path reads blocks of eight rows, including the
    // bottom edge. Provide complete rows and extend the last image row.
    const gray = neutral && width % 8 === 0;
    const byteLength = gray ? width * Math.ceil(height / 8) * 8 : expectedLen;
    inPtr = wasmExports.malloc(byteLength) >>> 0;
    if (inPtr === 0) {
      throw new Error("jpegli 입력 메모리 할당 실패");
    }
    const dest = new Uint8Array(wasmExports.memory.buffer, inPtr, byteLength);
    if (gray) {
      const count = width * height;
      for (let i = 0; i < count; i++) dest[i] = rgba[4 * i];
      for (let i = count; i < byteLength; i += width) dest.copyWithin(i, count - width, count);
    } else {
      dest.set(rgba.subarray(0, expectedLen));
    }

    sizePtr = wasmExports.malloc(8) >>> 0;
    if (sizePtr === 0) {
      throw new Error("jpegli 크기 버퍼 할당 실패");
    }
    const sizeView = new DataView(wasmExports.memory.buffer);
    sizeView.setUint32(sizePtr, 0, true);
    sizeView.setUint32(sizePtr + 4, 0, true);

    outPtr =
      wasmExports.encode(
        inPtr,
        width,
        height,
        gray ? JCS_GRAYSCALE : JCS_RGB,
        chroma,
        sizePtr,
        q,
        0, // baseline sequential (SOF0)
        1, // optimize Huffman coding
        1, // adaptive quantization
        0, // jpegli psychovisual quant tables
        0, // fancy downsampling off (matches Go desktop)
        0, // DCTISlow
      ) >>> 0;

    if (outPtr === 0) {
      throw new Error("jpegli 인코딩 실패");
    }

    const outSize = new DataView(wasmExports.memory.buffer).getUint32(sizePtr, true);
    if (outSize === 0) {
      throw new Error("jpegli 출력 크기가 0입니다");
    }

    return new Uint8Array(wasmExports.memory.buffer, outPtr, outSize).slice();
  } finally {
    if (outPtr !== 0) wasmExports.free(outPtr);
    if (sizePtr !== 0) wasmExports.free(sizePtr);
    if (inPtr !== 0) wasmExports.free(inPtr);
  }
}

export class JpegliRunner {
  private readonly baseUrl: string;
  private mod: WebAssembly.Module | null = null;
  private instance: JpegliExports | null = null;

  constructor(baseUrl: string, mod?: WebAssembly.Module) {
    this.mod = mod ?? null;
    this.baseUrl = baseUrl;
  }

  async encodeRGBA(
    rgba: Uint8Array,
    width: number,
    height: number,
    quality: number,
    chroma: number = CHROMA_420,
    photo?: { neutral: boolean },
  ): Promise<Uint8Array> {
    if (!this.mod) {
      this.mod = await loadJpegliModule(this.baseUrl);
    }
    const reuseLimit = photo && width * height > 4_000_000 ? 128 * 1024 * 1024 : MAX_INSTANCE_MEMORY_BYTES;
    if (!this.instance || this.instance.memory.buffer.byteLength > reuseLimit) {
      this.instance = await instantiateJpegli(this.mod);
    }
    try {
      return encodeRGBAWithExports(this.instance, rgba, width, height, quality, chroma, photo?.neutral);
    } catch (err) {
      // Reset instance after any trap (e.g., proc_exit or OOM).
      this.instance = null;
      throw err;
    }
  }

  reset(): void {
    this.instance = null;
  }
}

/**
 * Browser-native WebAssembly wrapper for Google's jpegli encoder (lib/jpegli.wasm.gz, SIMD128).
 * Uses a minimal 4-function wasi_snapshot_preview1 shim with zero external runtime dependencies.
 */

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

const JCS_RGB = 2; // Configured inside jpegli.wasm as JCS_EXT_RGBA (4 bytes/px).
export const CHROMA_444 = 0;
export const CHROMA_420 = 2;
const MAX_INSTANCE_MEMORY_BYTES = 64 * 1024 * 1024;

let cachedModulePromise: Promise<WebAssembly.Module> | null = null;
let simdSupported: boolean | null = null;

async function decompressGzip(response: Response): Promise<ArrayBuffer> {
  if (typeof DecompressionStream !== "undefined" && response.body) {
    try {
      const ds = new DecompressionStream("gzip");
      return await new Response(response.body.pipeThrough(ds)).arrayBuffer();
    } catch {
      // Fall through if the server already transparently decompressed the stream.
    }
  }
  return response.arrayBuffer();
}

function isGzipBytes(bytes: Uint8Array): boolean {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
}

export async function loadJpegliModule(baseUrl: string): Promise<WebAssembly.Module> {
  if (!cachedModulePromise) {
    cachedModulePromise = (async () => {
      const url = new URL("wasm/jpegli.wasm.gz", baseUrl).href;
      const resp = await fetch(url);
      if (!resp.ok) {
        throw new Error(`jpegli.wasm.gz 로드 실패 (HTTP ${resp.status})`);
      }
      const buf = await decompressGzip(resp);
      const bytes = new Uint8Array(buf);
      if (isGzipBytes(bytes)) {
        throw new Error("이 브라우저는 gzip WASM 해제를 지원하지 않습니다.");
      }
      try {
        const mod = await WebAssembly.compile(bytes);
        simdSupported = true;
        return mod;
      } catch (err) {
        simdSupported = false;
        cachedModulePromise = null;
        throw err;
      }
    })();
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
    inPtr = wasmExports.malloc(expectedLen) >>> 0;
    if (inPtr === 0) {
      throw new Error("jpegli 입력 메모리 할당 실패");
    }
    new Uint8Array(wasmExports.memory.buffer, inPtr, expectedLen).set(rgba.subarray(0, expectedLen));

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
        JCS_RGB,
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

  constructor(baseUrl: string) {
    this.baseUrl = baseUrl;
  }

  async encodeRGBA(
    rgba: Uint8Array,
    width: number,
    height: number,
    quality: number,
    chroma: number = CHROMA_420,
  ): Promise<Uint8Array> {
    if (!this.mod) {
      this.mod = await loadJpegliModule(this.baseUrl);
    }
    if (!this.instance || this.instance.memory.buffer.byteLength > MAX_INSTANCE_MEMORY_BYTES) {
      this.instance = await instantiateJpegli(this.mod);
    }
    try {
      return encodeRGBAWithExports(this.instance, rgba, width, height, quality, chroma);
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

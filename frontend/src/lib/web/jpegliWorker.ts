import { CHROMA_420, JpegliRunner } from "./jpegliWasm";
import { PhotoDecoder, type PhotoSource } from "./photoDecoder";

interface EncodeRequest {
  type: "encode";
  id: number;
  baseUrl?: string;
  module?: WebAssembly.Module;
  rgba: ArrayBuffer;
  photo?: PhotoSource;
  width: number;
  height: number;
  quality: number;
  chroma?: number;
}

interface AttachPortRequest {
  type: "attach-port";
  port: MessagePort;
  photos?: WebAssembly.Module;
  baseUrl: string;
  module?: WebAssembly.Module;
}

type WorkerMessage = EncodeRequest | AttachPortRequest;

let runner: JpegliRunner | null = null;
let runnerBaseUrl = "";

async function handleEncode(
  msg: EncodeRequest,
  fallbackBaseUrl: string,
  fallbackModule: WebAssembly.Module | undefined,
  reply: (payload: unknown, transfer?: Transferable[]) => void,
  decoder?: PhotoDecoder,
): Promise<void> {
  try {
    const baseUrl = msg.baseUrl || fallbackBaseUrl;
    const mod = msg.module ?? fallbackModule;
    if (!runner || runnerBaseUrl !== baseUrl) {
      runnerBaseUrl = baseUrl;
      runner = new JpegliRunner(baseUrl, mod);
    }
    const input = new Uint8Array(msg.rgba);
    const decoded = msg.photo && decoder?.prepare(msg.photo, input, msg.width, msg.height);
    if (msg.photo && !decoded) {
      reply({ type: "result", id: msg.id, ok: false, decodeFallback: true, error: "Go 디코더로 재시도" });
      return;
    }
    const jpeg = await runner.encodeRGBA(
      decoded?.pixels ?? input,
      msg.width,
      msg.height,
      decoded ? Math.min(92, Math.max(32, msg.quality + decoded.offset)) : msg.quality,
      msg.chroma ?? CHROMA_420,
      decoded,
    );
    reply(
      { type: "result", id: msg.id, ok: true, jpeg: jpeg.buffer },
      [jpeg.buffer],
    );
  } catch (err) {
    reply({
      type: "result",
      id: msg.id,
      ok: false,
      error: err instanceof Error ? err.message : String(err),
    });
  }
}

self.addEventListener("message", async (event: MessageEvent<WorkerMessage>) => {
  const msg = event.data;
  if (!msg) return;

  if (msg.type === "attach-port") {
    const port = msg.port;
    const portBaseUrl = msg.baseUrl;
    const portModule = msg.module;
    const decoder = msg.photos ? new PhotoDecoder(msg.photos) : undefined;
    port.onmessage = (portEvent: MessageEvent<EncodeRequest | { type: "clear" }>) => {
      const req = portEvent.data;
      // Retain the scratch space only through this document. Repeatedly
      // replacing large Wasm heaps can outpace garbage collection.
      if (req?.type === "clear") {
        decoder?.clear();
        runner?.reset();
        return;
      }
      if (!req || req.type !== "encode") return;
      void handleEncode(req, portBaseUrl, portModule, (payload, transfer) => {
        port.postMessage(payload, transfer ?? []);
      }, decoder);
    };
    port.postMessage({ type: "ready" });
    return;
  }

  if (msg.type !== "encode") return;
  await handleEncode(msg, "", undefined, (payload, transfer) => {
    (self as unknown as Worker).postMessage(payload, transfer ?? []);
  });
});

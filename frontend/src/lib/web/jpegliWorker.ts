import { CHROMA_420, JpegliRunner } from "./jpegliWasm";

interface EncodeRequest {
  type: "encode";
  id: number;
  baseUrl: string;
  module?: WebAssembly.Module;
  rgba: ArrayBuffer;
  width: number;
  height: number;
  quality: number;
  chroma?: number;
}

type WorkerMessage = EncodeRequest;

let runner: JpegliRunner | null = null;
let runnerBaseUrl = "";

self.addEventListener("message", async (event: MessageEvent<WorkerMessage>) => {
  const msg = event.data;
  if (!msg || msg.type !== "encode") return;

  try {
    if (!runner || runnerBaseUrl !== msg.baseUrl) {
      runnerBaseUrl = msg.baseUrl;
      runner = new JpegliRunner(msg.baseUrl, msg.module);
    }
    const jpeg = await runner.encodeRGBA(
      new Uint8Array(msg.rgba),
      msg.width,
      msg.height,
      msg.quality,
      msg.chroma ?? CHROMA_420,
    );
    (self as unknown as Worker).postMessage(
      { type: "result", id: msg.id, ok: true, jpeg: jpeg.buffer },
      [jpeg.buffer],
    );
  } catch (err) {
    (self as unknown as Worker).postMessage({
      type: "result",
      id: msg.id,
      ok: false,
      error: err instanceof Error ? err.message : String(err),
    });
  }
});

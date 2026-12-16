// The identity is computed in Go from the actual stream, never the file name.
export interface PhotoSource {
  width: number;
  height: number;
  hash: string;
  requirePhoto: boolean;
  strip: boolean;
}

interface Codec {
  memory: WebAssembly.Memory;
  input(length: number): number;
  decode(width: number, height: number, requirePhoto: boolean, strip: boolean): number;
  neutral(): number;
  pixels(width: number, height: number): number;
}

export class PhotoDecoder {
  private codec?: Codec;
  private cached?: { key: string; offset: number };

  constructor(private readonly module: WebAssembly.Module) {}

  clear() {
    this.cached = undefined;
    this.codec = undefined;
  }

  prepare(photo: PhotoSource, input: Uint8Array, width: number, height: number) {
    try {
      const codec = this.codec ??= new WebAssembly.Instance(this.module).exports as unknown as Codec;
      const key = `${photo.hash}/${photo.width}/${photo.height}/${photo.requirePhoto}/${photo.strip}`;
      if (this.cached?.key !== key) {
        this.cached = undefined;
        const addr = codec.input(input.length);
        if (!addr) return;
        new Uint8Array(codec.memory.buffer, addr, input.length).set(input);
        const offset = codec.decode(photo.width, photo.height, photo.requirePhoto, photo.strip);
        if (offset < -4 || offset > 6) return;
        this.cached = { key, offset };
      }
      const addr = codec.pixels(width, height);
      if (!addr) return;
      return {
        pixels: new Uint8Array(codec.memory.buffer, addr, width * height * 4),
        offset: this.cached.offset,
        neutral: !!codec.neutral(),
      };
    } catch {
      this.clear(); // a failed allocation/trap invalidates the instance
      return;
    }
  }
}

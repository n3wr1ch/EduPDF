const assert = require("node:assert/strict");
const { existsSync, readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { gunzipSync } = require("node:zlib");
const { compileFunction } = require("node:vm");
const ts = require("typescript");

const src = readFileSync(join(__dirname, "../src/lib/web/jpegliWasm.ts"), "utf8");
const { outputText } = ts.transpileModule(src, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
});
const loadJpegliWasm = compileFunction(outputText, ["require", "exports"]);
const jpegliMod = {};
loadJpegliWasm(() => ({}), jpegliMod);

test("JpegliWasmEncodesRGBAToValidBaselineJPEG", async () => {
  const buildGz = join(__dirname, "../../build/wasm/jpegli.wasm.gz");
  const docsGz = join(__dirname, "../../docs/app/wasm/jpegli.wasm.gz");
  const gzPath = existsSync(buildGz) ? buildGz : docsGz;
  const wasmBytes = gunzipSync(readFileSync(gzPath));
  const compiled = await WebAssembly.compile(wasmBytes);
  const exports = await jpegliMod.instantiateJpegli(compiled);

  const width = 64;
  const height = 48;
  const rgba = new Uint8Array(width * height * 4);
  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      const idx = (y * width + x) * 4;
      rgba[idx] = (x * 4) & 0xff;
      rgba[idx + 1] = (y * 5) & 0xff;
      rgba[idx + 2] = 128;
      rgba[idx + 3] = 255;
    }
  }

  const jpeg = jpegliMod.encodeRGBAWithExports(exports, rgba, width, height, 82);
  assert.ok(jpeg instanceof Uint8Array);
  assert.ok(jpeg.byteLength > 200, `unexpectedly tiny JPEG: ${jpeg.byteLength} bytes`);
  assert.equal(jpeg[0], 0xff);
  assert.equal(jpeg[1], 0xd8);
  assert.equal(jpeg[jpeg.byteLength - 2], 0xff);
  assert.equal(jpeg[jpeg.byteLength - 1], 0xd9);

  const inspectJpegSOF = (bytes) => {
    let foundSOF0 = false;
    let foundSOF2 = false;
    let hv = [];
    let pos = 2;
    while (pos + 1 < bytes.byteLength) {
      if (bytes[pos] !== 0xff) {
        pos++;
        continue;
      }
      while (pos < bytes.byteLength && bytes[pos] === 0xff) pos++;
      if (pos >= bytes.byteLength) break;
      const marker = bytes[pos++];
      if (marker === 0xd9 || marker === 0xda) break; // EOI or SOS
      if (marker === 0x00 || (marker >= 0xd0 && marker <= 0xd8)) continue;
      if (pos + 1 >= bytes.byteLength) break;
      const segLen = (bytes[pos] << 8) | bytes[pos + 1];
      const payloadStart = pos + 2;
      if (marker === 0xc0 && payloadStart + 14 < bytes.byteLength) {
        foundSOF0 = true;
        hv = [bytes[payloadStart + 7], bytes[payloadStart + 10], bytes[payloadStart + 13]];
      } else if (marker === 0xc2) {
        foundSOF2 = true;
      }
      pos += segLen;
    }
    return { foundSOF0, foundSOF2, hv };
  };

  const sof420 = inspectJpegSOF(jpeg);
  assert.equal(sof420.foundSOF0, true, "expected baseline SOF0 marker");
  assert.equal(sof420.foundSOF2, false, "progressive SOF2 marker must not be present");
  assert.deepEqual(sof420.hv, [0x22, 0x11, 0x11], "expected 4:2:0 sampling factors");

  // Also verify 4:4:4 subsampling (chroma = CHROMA_444) emits 0x11, 0x11, 0x11.
  const jpeg444 = jpegliMod.encodeRGBAWithExports(exports, rgba, width, height, 90, jpegliMod.CHROMA_444);
  assert.equal(jpeg444[0], 0xff);
  assert.equal(jpeg444[1], 0xd8);
  const sof444 = inspectJpegSOF(jpeg444);
  assert.equal(sof444.foundSOF0, true, "expected baseline SOF0 marker for 4:4:4");
  assert.deepEqual(sof444.hv, [0x11, 0x11, 0x11], "expected 4:4:4 sampling factors");
});

const assert = require("node:assert/strict");
const test = require("node:test");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { compileFunction } = require("node:vm");
const ts = require("typescript");
const {gunzipSync} = require("node:zlib");
const photoBytes = readFileSync(join(__dirname, "../src/lib/web/photo.wasm"));
const jpegliModule = new WebAssembly.Module(gunzipSync(readFileSync(join(__dirname, "../../docs/app/wasm/jpegli.wasm.gz"))));

function load(name, mocks, globals = {}) {
  const source = readFileSync(join(__dirname, "../src/lib/web", name + ".ts"), "utf8");
  const { outputText } = ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  });
  const mod = {};
  compileFunction(outputText, ["require", "exports", ...Object.keys(globals)])(
    id => mocks[id], mod, ...Object.values(globals));
  return mod;
}

test("direct JPEG ports use distinct workers and reuse them on engine restart", () => {
  const workers = [], receivers = [];
  class Worker {
    constructor() { workers.push(this); }
    addEventListener() {}
    postMessage({port}) { receivers.push(this); port.close(); }
    terminate() {}
  }
  const {JpegliWorkerPool} = load("jpegliPool", {
    "./jpegliWorker?worker&inline": {default:Worker},
    "./jpegliWasm": {isJpegliSimdKnownUnsupported:()=>false},
  }, {Worker, __EDUPDF_PHOTO_WASM__: photoBytes.toString("base64"), navigator:{hardwareConcurrency:12, deviceMemory:8, userAgent:"desktop"}});
  const pool = new JpegliWorkerPool("http://localhost/");
  for (let i=0;i<2;i++) {
    receivers.length = 0;
    const {ports, supportsPhotos} = pool.createDirectPorts(jpegliModule);
    assert.equal(supportsPhotos, true);
    ports.forEach(port => port.close());
    assert.equal(ports.length, 6);
    assert.equal(new Set(receivers).size, 6);
    assert.equal(workers.length, 6);
  }
  pool.dispose();
});

test("real Rust JPEG decoder and SIMD resize preserve colors and isolate cached images", async () => {
  const jpegli = load("jpegliWasm", {});
  const enc = await jpegli.instantiateJpegli(jpegliModule);
  const {PhotoDecoder} = load("photoDecoder", {});
  const decoder = new PhotoDecoder(new WebAssembly.Module(photoBytes));
  const width = 129, height = 97;
  function jpeg(color) {
    const rgba = new Uint8Array(width*height*4);
    for (let i=0;i<rgba.length;i+=4) rgba.set([...color,255], i);
    return jpegli.encodeRGBAWithExports(enc, rgba, width, height, 95);
  }
  const red = jpeg([250,5,5]), blue = jpeg([5,5,250]), gray = jpeg([160,160,160]);
  const source = {width,height,hash:"R",requirePhoto:false};
  const full = decoder.prepare(source,red,width,height);
  assert.equal(full.neutral,false);
  assert.equal(full.pixels.length,width*height*4);
  for (const [w,h] of [[73,55],[4,3],[1,1]]) {
    const result = decoder.prepare(source,red,w,h);
    assert.equal(result.pixels.length,w*h*4);
    for (let i=0;i<result.pixels.length;i+=4) {
      assert.ok(result.pixels[i]>220 && result.pixels[i+2]<30);
      assert.equal(result.pixels[i+3],255);
    }
  }
  const other = decoder.prepare({...source,hash:"B"},blue,21,16);
  assert.ok(other.pixels[2]>220 && other.pixels[0]<30);
  assert.equal(decoder.prepare({...source,width:120},red,10,10),undefined);
  assert.equal(decoder.prepare({...source,hash:"G"},gray,25,21).neutral,true);
  assert.equal(decoder.prepare({...source,hash:"G",requirePhoto:true},gray,25,21),undefined);
  decoder.clear();
  assert.equal(decoder.prepare(source,red.slice(0,24),10,10),undefined);
  assert.equal(decoder.prepare(source,red,width+1,height),undefined);
  assert.ok(decoder.prepare(source,red,width,height));
});

test("JPEGli neutral input pads the last row and refuses a partial horizontal block", async () => {
  const jpegli = load("jpegliWasm", {});
  const enc = await jpegli.instantiateJpegli(jpegliModule);
  for (const width of [127,128]) {
    const height = 37;
    const image = new Uint8Array(width*height*4).fill(196);
    const bytes = jpegli.encodeRGBAWithExports(enc,image,width,height,85,2,true);
    const frame = Buffer.from(bytes).indexOf(Buffer.from([255,192]));
    assert.ok(frame>0);
    assert.equal(bytes[frame+9],width===128 ? 1 : 3);
    assert.equal(bytes[frame+6],height);
    assert.equal(bytes[frame+8],width);
  }
});

test("a silent photo worker releases its budget, ignores late results and falls back", async () => {
  let receive;
  const timers = new Set();
  const self = {
    location: {href:"https://example.test/app/"},
    addEventListener(type,fn) {if (type==="message") receive=fn;},
    postMessage() {},
    Go: class {
      run() {
        self.__edupdfWasm = {getHeapStats:()=>({sys:0})};
        self.__edupdfWasmReady();
        return new Promise(()=>{});
      }
    },
  };
  load("wasmWorker", {
    "./jpegliWasm": {JpegliRunner:class {}, CHROMA_420:2},
    "./engineAssets":{}, "./opfsStorage":{},
  }, {self, WebAssembly:{instantiate:async()=>({})},
    setTimeout(fn) {timers.add(fn);return fn;},
    clearTimeout(fn) {timers.delete(fn);}});
  await receive({data:{id:1,type:"init",wasmModule:{},jpegliModule:{}}});
  const port = () => ({
    messages:[], addEventListener(){}, close(){ this.closed=true; },
    postMessage(m) {this.messages.push(m);},
    reply(i,byte) {this.onmessage({data:{type:"result",id:this.messages[i].id,ok:true,jpeg:Uint8Array.of(byte).buffer}});},
  });
  const a=port(),b=port();
  await receive({data:{type:"attach-jpeg-ports",ports:[a,b],maxInFlightBytes:100,supportsPhotos:true}});
  const request = tag => self.__edupdfTranscodePhoto(Uint8Array.of(tag),4,4,4,4,80,String(tag),false);
  const stalled = request(1);
  assert.equal(a.messages.length + b.messages.length,0,"unresponsive ports must not receive uploads");
  a.onmessage({data:{type:"ready"}});
  b.onmessage({data:{type:"ready"}});
  const queued = request(2);
  assert.equal(a.messages.length,1);
  assert.equal(b.messages.length,0);
  const rejection = assert.rejects(stalled,/응답/);
  [...timers][0]();
  await rejection;
  assert.equal(a.closed,true);
  assert.equal(b.messages.length,1);
  a.reply(0,1);
  b.reply(0,2);
  assert.deepEqual([...(await queued)],[2]);
  assert.equal(timers.size,0);
  const broken = request(3);
  const last = request(4);
  const rejected = Promise.all([assert.rejects(broken,/응답/),assert.rejects(last,/응답/)]);
  b.onmessageerror();
  await rejected;
  assert.equal(self.__edupdfTranscodePhoto,undefined);
  assert.equal(timers.size,0);
});

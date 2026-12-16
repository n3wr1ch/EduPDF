import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import path from "path";
import { existsSync, readdirSync } from "node:fs";
import { gunzipSync } from "node:zlib";
import { readFile } from "node:fs/promises";
import { createHash } from "node:crypto";

function pdfjsAssets(): Plugin {
  const root = path.resolve(__dirname, "node_modules/pdfjs-dist");
  const assets = new Map<string, string>();
  for (const name of [
    "openjpeg.wasm",
    "openjpeg_nowasm_fallback.js",
    "qcms_bg.wasm",
    "LICENSE_OPENJPEG",
    "LICENSE_PDFJS_OPENJPEG",
    "LICENSE_QCMS",
    "LICENSE_PDFJS_QCMS",
  ]) {
    assets.set(`/pdfjs-wasm/${name}`, path.join(root, "wasm", name));
  }
  for (const [dir, prefix] of [["cmaps", "pdfjs-cmaps"], ["standard_fonts", "pdfjs-standard-fonts"]]) {
    const source = path.join(root, dir);
    for (const entry of readdirSync(source, { withFileTypes: true })) {
      if (entry.isFile()) assets.set(`/${prefix}/${entry.name}`, path.join(source, entry.name));
    }
  }
  assets.set("/pdfjs-cmaps/LICENSE_PDFJS", path.join(root, "LICENSE"));

  // Offline PDF.js workers read every CMap and standard font from one static
  // JSON map of data: URLs. It is fetched (abortable, progress-tracked) rather
  // than imported, so a stalled request can be cancelled and retried.
  const offlineAssetsUrl = "/pdfjs-wasm/pdfjs-offline-assets.json";
  const offlineNames = (dir: string, pattern: RegExp) =>
    readdirSync(path.join(root, dir), { withFileTypes: true })
      .filter(entry => entry.isFile() && pattern.test(entry.name))
      .map(entry => entry.name)
      .sort();
  // The exact entry list, compiled into the app so a JSON response missing any
  // of them is rejected before offline readiness is announced.
  const offlineManifest = {
    cMaps: offlineNames("cmaps", /\.bcmap$/),
    standardFonts: offlineNames("standard_fonts", /\.(?:pfb|ttf)$/),
  };
  let offlineAssetsJsonText: Promise<string> | undefined;
  const offlineAssetsJson = () => (offlineAssetsJsonText ??= buildOfflineAssetsJson());
  const buildOfflineAssetsJson = async () => {
    const dataUrls = async (dir: string, names: string[]) => {
      const out: Record<string, string> = {};
      for (const name of names) {
        out[name] = "data:application/octet-stream;base64," + (await readFile(path.join(root, dir, name))).toString("base64");
      }
      return out;
    };
    return JSON.stringify({
      cMapUrls: await dataUrls("cmaps", offlineManifest.cMaps),
      standardFontUrls: await dataUrls("standard_fonts", offlineManifest.standardFonts),
    });
  };

  // SHA-256 of every static PDF.js offline asset, compiled into the build so a
  // truncated, empty or stale response is refused before offline readiness.
  // Only for builds: the dev server serves (and may transform) the worker
  // module itself, so there only the content checks apply.
  const sha256 = (bytes: Buffer | string) => createHash("sha256").update(bytes).digest("hex");
  const offlineAssetHashes = async () => ({
    // rasterFallback.ts fetches the worker via new URL(..., import.meta.url); Vite emits it unchanged.
    worker: sha256(await readFile(path.join(root, "build", "pdf.worker.min.mjs"))),
    openjpegWasm: sha256(await readFile(path.join(root, "wasm", "openjpeg.wasm"))),
    qcmsWasm: sha256(await readFile(path.join(root, "wasm", "qcms_bg.wasm"))),
    openjpegFallback: sha256(await readFile(path.join(root, "wasm", "openjpeg_nowasm_fallback.js"))),
    offlineAssetsJson: sha256(await offlineAssetsJson()),
  });

  return {
    name: "pdfjs-assets",
    async config(_config, { command }) {
      const define: Record<string, string> = {
        __PDFJS_OFFLINE_ASSET_MANIFEST__: JSON.stringify(offlineManifest),
      };
      if (command === "build") {
        define.__PDFJS_OFFLINE_ASSET_HASHES__ = JSON.stringify(await offlineAssetHashes());
      }
      return { define };
    },
    async generateBundle() {
      for (const [url, file] of Array.from(assets)) {
        this.emitFile({ type: "asset", fileName: url.slice(1), source: await readFile(file) });
      }
      this.emitFile({ type: "asset", fileName: offlineAssetsUrl.slice(1), source: await offlineAssetsJson() });
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const reqPath = req.url?.split("?")[0] ?? "";
        if (reqPath === offlineAssetsUrl) {
          try {
            const json = await offlineAssetsJson();
            res.setHeader("Content-Type", "application/json; charset=utf-8");
            res.end(json);
          } catch (err) {
            next(err);
          }
          return;
        }
        const file = assets.get(reqPath);
        if (!file) return next();
        try {
          const bytes = await readFile(file);
          const contentType = file.endsWith(".wasm") ? "application/wasm"
            : file.endsWith(".js") ? "text/javascript"
            : /\.(?:bcmap|pfb|ttf)$/.test(file) ? "application/octet-stream" : "text/plain; charset=utf-8";
          res.setHeader("Content-Type", contentType);
          res.end(bytes);
        } catch (err) {
          next(err);
        }
      });
    },
  };
}

function wasmAssets(emitToBundle: boolean): Plugin {
  const wasmDir = path.resolve(__dirname, "../build/wasm");
  const files = [
    { name: "edupdf.wasm.gz", type: "application/gzip" },
    { name: "jpegli.wasm.gz", type: "application/gzip" },
    { name: "wasm_exec.js", type: "text/javascript; charset=utf-8" },
    { name: "LICENSE_JPEGLI.txt", type: "text/plain; charset=utf-8" },
  ];

  // SHA-256 of the engine assets this web build emits to docs/app/wasm (the
  // exact files of build/wasm), compiled into the bundle so a browser cannot
  // start with a previous release's engine still fresh in its HTTP cache: the
  // engine keeps one URL across releases. The .gz assets are hashed after
  // gunzipSync, matching the bytes the runtime decompresses and compiles.
  // Only for web builds; the dev server and the desktop build define nothing
  // and the runtime falls back to its content checks.
  const sha256 = (bytes: Buffer) => createHash("sha256").update(bytes).digest("hex");
  const engineAssetHashes = async () => {
    const read = (name: string) => readFile(path.join(wasmDir, name));
    return {
      engineWasm: sha256(gunzipSync(await read("edupdf.wasm.gz"))),
      wasmExec: sha256(await read("wasm_exec.js")),
      jpegliWasm: sha256(gunzipSync(await read("jpegli.wasm.gz"))),
    };
  };

  return {
    name: "edupdf-wasm-assets",
    async config(_config, { command }) {
      if (!emitToBundle && command === "build") return;
      // Wails emits an unused lazy web-backend chunk. Do not let it pull
      // the browser decoder into the Windows executable.
      const photo = await readFile(path.join(__dirname, "src/lib/web/photo.wasm"));
      if (!WebAssembly.validate(photo)) throw new Error("Invalid photo.wasm. Run scripts/build-photo-codec.sh.");
      const define: Record<string, string> = { __EDUPDF_PHOTO_WASM__: JSON.stringify(photo.toString("base64")) };
      if (command !== "build") return { define };
      for (const name of ["edupdf.wasm.gz", "wasm_exec.js", "jpegli.wasm.gz"]) {
        // generateBundle reports the missing artifact with build instructions.
        if (!existsSync(path.join(wasmDir, name))) return;
      }
      define.__EDUPDF_ENGINE_ASSET_HASHES__ = JSON.stringify(await engineAssetHashes());
      return { define };
    },
    async generateBundle() {
      if (!emitToBundle) return;
      for (const { name } of files) {
        const fullPath = path.join(wasmDir, name);
        if (!existsSync(fullPath)) {
          throw new Error(`Missing web WASM artifact: ${fullPath}. Run scripts/build-web.ps1 first.`);
        }
        this.emitFile({
          type: "asset",
          fileName: `wasm/${name}`,
          source: await readFile(fullPath),
        });
      }
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const reqPath = req.url?.split("?")[0] ?? "";
        // In development the app is served at /, outside the docs server.
        if (/^\/examples\/(seal|photo|scan)-before\.webp$/.test(reqPath)) {
          try {
            const image = await readFile(path.join(__dirname, "../docs", reqPath));
            res.setHeader("Content-Type", "image/webp");
            res.end(image);
          } catch (err) {
            next(err);
          }
          return;
        }
        if (!reqPath.startsWith("/wasm/")) return next();
        const fileName = reqPath.slice("/wasm/".length);
        const entry = files.find((f) => f.name === fileName);
        if (!entry) return next();
        const fullPath = path.join(wasmDir, entry.name);
        if (!existsSync(fullPath)) return next();
        try {
          res.setHeader("Content-Type", entry.type);
          res.end(await readFile(fullPath));
        } catch (err) {
          next(err);
        }
      });
    },
  };
}

export default defineConfig(({ mode }) => {
  const isWeb = mode === "web";
  return {
    base: isWeb ? "./" : "/",
    plugins: [react(), pdfjsAssets(), wasmAssets(isWeb)],
    resolve: {
      alias: [
        { find: "@", replacement: path.resolve(__dirname, "./src") },
        // The web build bundles backendWeb into the entry chunk instead of a
        // second dynamic chunk whose stalled request would block same-tab
        // retries; the desktop build keeps it out (backendWebEntry.ts).
        ...(isWeb
          ? [{ find: /^\.\/backendWebEntry$/, replacement: path.resolve(__dirname, "./src/lib/backendWebEntry.web.ts") }]
          : []),
      ],
    },
    build: isWeb
      ? {
          outDir: path.resolve(__dirname, "../docs/app"),
          emptyOutDir: true,
          // The landing page and embedded app share one local font request.
          rollupOptions: {
            output: {
              assetFileNames: asset => asset.names.includes("PretendardVariable.woff2")
                ? "assets/PretendardVariable.woff2"
                : "assets/[name]-[hash][extname]",
            },
          },
        }
      : undefined,
  };
});

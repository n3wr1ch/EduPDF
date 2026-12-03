import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import path from "path";
import { readdirSync } from "node:fs";
import { readFile } from "node:fs/promises";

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
  const cmapDir = path.join(root, "cmaps");
  for (const entry of readdirSync(cmapDir, { withFileTypes: true })) {
    if (entry.isFile()) assets.set(`/pdfjs-cmaps/${entry.name}`, path.join(cmapDir, entry.name));
  }
  assets.set("/pdfjs-cmaps/LICENSE_PDFJS", path.join(root, "LICENSE"));

  return {
    name: "pdfjs-assets",
    async generateBundle() {
      for (const [url, file] of assets) {
        this.emitFile({ type: "asset", fileName: url.slice(1), source: await readFile(file) });
      }
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const file = assets.get(req.url?.split("?")[0] ?? "");
        if (!file) return next();
        try {
          const bytes = await readFile(file);
          const contentType = file.endsWith(".wasm") ? "application/wasm"
            : file.endsWith(".js") ? "text/javascript"
            : file.endsWith(".bcmap") ? "application/octet-stream" : "text/plain; charset=utf-8";
          res.setHeader("Content-Type", contentType);
          res.end(bytes);
        } catch (err) {
          next(err);
        }
      });
    },
  };
}

export default defineConfig({
  plugins: [react(), pdfjsAssets()],
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
    },
  },
});

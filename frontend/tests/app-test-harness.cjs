const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { compileFunction } = require("node:vm");
const ts = require("typescript");

// Exercise App's drop, picker, and save handlers without a WebView or native dialogs.
function compileTS(relPath, importMeta = "({})") {
  const source = readFileSync(join(__dirname, relPath), "utf8").replace(/import\.meta/g, importMeta);
  const { outputText } = ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX, target: ts.ScriptTarget.ES2022 },
  });
  return compileFunction(outputText, ["require", "exports", "window"]);
}
const loadDesktopPanels = compileTS("../src/DesktopPanels.tsx");
const loadApp = compileTS("../src/App.tsx");
const loadBackend = compileTS("../src/lib/backend.ts");
const loadBackendDesktop = compileTS("../src/lib/backendDesktop.ts");
// backend.ts as built for the web (Vite mode "web"): getBackend() imports ./backendWeb.
const loadWebModeBackend = compileTS("../src/lib/backend.ts", '({ env: { MODE: "web" } })');
const loadBatchBudget = compileTS("../src/lib/batchBudget.ts");
const loadBatchRunner = compileTS("../src/lib/batchRunner.ts");
const loadZipStore = compileTS("../src/lib/zipStore.ts");

const batchBudgetExports = {};
loadBatchBudget(() => ({}), batchBudgetExports, {});
const batchRunnerExports = {};
loadBatchRunner(id => (id === "./batchBudget" ? batchBudgetExports : {}), batchRunnerExports, {});
const zipStoreExports = {};
loadZipStore(() => ({}), zipStoreExports, {});

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

function inspection(name, warnings = [], kind = "pdf") {
  return { files: [{ name, path: name, kind, size: 100, pageCount: 1 }], warnings };
}

// options.webBackendLoader: mount the web build, where each getBackend() load of
// ./backendWeb calls the loader (it may throw, like a failed chunk request).
function mount(ipcOverrides = {}, raster = {}, backendOverrides = {}, options = {}) {
  const hooks = [], pending = new Map(), savedInputs = [];
  let cursor, drop, saveDialog, saveDirDialog, nextSaveError = null;
  const hooksReact = {
    useState(initial) {
      const index = cursor++;
      if (!(index in hooks)) hooks[index] = typeof initial === "function" ? initial() : initial;
      return [hooks[index], next => {
        hooks[index] = typeof next === "function" ? next(hooks[index]) : next;
      }];
    },
    useRef(initial) { return hooks[cursor++] ??= { current: initial }; },
    useMemo(compute) { return compute(); },
    useEffect(effect) {
      const index = cursor++;
      if (!(index in hooks)) { hooks[index] = true; effect(); }
    },
  };
  function inspect(key) {
    const request = deferred();
    pending.set(key, request);
    return request.promise;
  }
  const ipc = {
    GetAppVersion: async () => "",
    InspectFilesWithWarnings: ([name]) => inspect(name),
    SelectPDFFilesWithWarnings: () => inspect("picker"),
    SelectSavePath() { saveDialog = deferred(); return saveDialog.promise; },
    SelectSaveDirectory() { saveDirDialog = deferred(); return saveDirDialog.promise; },
    PrepareBatchOutputDir: async (dir, _inputPaths, outputNames) => ({
      outputDir: dir,
      outputPaths: outputNames.map(name => `${dir}/${name}`),
      usedSubfolder: false,
    }),
    CommitGoCandidate: async path => ({
      outputPath: path,
      originalSize: 100,
      compressedSize: 90,
      pageCount: 1,
    }),
    PlanRasterPagesWithTarget: (path, targetBytes) =>
      ipcOverrides.PlanRasterPages
        ? ipcOverrides.PlanRasterPages(path)
        : Promise.resolve(null),
    async CompressAndMerge(inputs) {
      if (nextSaveError) {
        const err = nextSaveError;
        nextSaveError = null;
        throw err;
      }
      savedInputs.push(inputs);
      return { outputPath: "out.pdf", originalSize: 100, compressedSize: 90, pageCount: inputs.length };
    },
    ...ipcOverrides,
  };
  const jsx = (type, props) => ({ type, props });
  const winListeners = {};
  const winStub = { setTimeout() {}, addEventListener(type, fn) { winListeners[type] = fn; }, removeEventListener() {} };
  const runtimeStub = { OnFileDrop(fn) { drop = fn; }, EventsOn() {} };
  const backendDesktopExports = {};
  loadBackendDesktop(id => {
    if (id.endsWith("/go/main/App")) return ipc;
    if (id.endsWith("/runtime/runtime")) return runtimeStub;
    return {};
  }, backendDesktopExports, winStub);
  const desktop = backendDesktopExports.createDesktopBackend();
  backendDesktopExports.createDesktopBackend = () => ({ ...desktop, ...backendOverrides });
  const backendExports = {};
  (options.webBackendLoader ? loadWebModeBackend : loadBackend)(id => {
    if (id === "./backendDesktop") return backendDesktopExports;
    if (id === "./backendWeb" && options.webBackendLoader) return options.webBackendLoader();
    return {};
  }, backendExports, winStub);

  const panels = {};
  loadDesktopPanels(id => id === "react/jsx-runtime" ? { jsx, jsxs: jsx } : {}, panels, winStub);
  const app = {};
  loadApp(id => {
    if (id === "./DesktopPanels") return panels;
    if (id === "react") return hooksReact;
    if (id === "react/jsx-runtime") return { jsx, jsxs: jsx };
    if (id === "./lib/backend" || id.endsWith("/lib/backend")) return backendExports;
    if (id === "./lib/batchBudget" || id.endsWith("/lib/batchBudget")) return batchBudgetExports;
    if (id === "./lib/batchRunner" || id.endsWith("/lib/batchRunner")) return batchRunnerExports;
    if (id === "./lib/zipStore" || id.endsWith("/lib/zipStore")) return zipStoreExports;
    if (id.endsWith("/go/main/App")) return ipc;
    if (id.endsWith("/lib/rasterFallback")) return raster;
    if (id.endsWith("/runtime/runtime")) return runtimeStub;
    return {};
  }, app, winStub);

  function render() {
    cursor = 0;
    const elements = [];
    function visit(node) {
      if (Array.isArray(node)) return node.forEach(visit);
      if (!node?.props) return;
      if (node.type === panels.DesktopResult || node.type === panels.DesktopCapacity) return visit(node.type(node.props));
      elements.push(node);
      visit(node.props.children);
    }
    visit(app.default());
    return elements;
  }
  function click(label) {
    const element = render().find(({ props }) => props.onClick && [props.children].flat().includes(label));
    assert.ok(element, label);
    return element.props.onClick();
  }
  render();
  return {
    click,
    choose(name, value) {
      const radio = render().find(n => n.type === "input" && n.props.name === name && n.props.value === value);
      assert.ok(radio, name + " = " + value);
      radio.props.onChange();
    },
    outputPath: () => render().find(n => n.type === "span" && n.props.children?.[0] === "저장 위치: ")?.props.children[1],
    drop: (...paths) => drop(0, 0, paths),
    // A browser drop of File objects on the window (web build).
    webDrop: files => winListeners.drop({ dataTransfer: { files, types: ["Files"] }, preventDefault() {} }),
    finish: (key, value) => pending.get(key).resolve(value),
    fail: (key, err) => pending.get(key).reject(err),
    pick: () => click("파일 추가"),
    save: () => click(options.webBackendLoader || backendOverrides.isDesktop === false
      ? "10MB 미만으로 압축하기" : "PDF로 압축 저장"),
    closeSave: path => saveDialog.resolve(path),
    closeSaveDir: dir => saveDirDialog.resolve(dir),
    names: () => render().filter(n => n.type === "p" && typeof n.props.children === "string"
      && /\.(pdf|png)$/.test(n.props.children)).map(n => n.props.children),
    alert: () => render().find(n => n.props.role === "alert")?.props.children ?? "",
    failNextSave: err => { nextSaveError = err; },
    elements: () => render(),
    text: () => render().flatMap(n => [n.props.children].flat().filter(c => typeof c === "string")).join("\n"),
    savedInputs,
  };
}

async function ready(warnings = []) {
  const app = mount();
  const seed = app.drop("기존.pdf");
  app.finish("기존.pdf", inspection("기존.pdf", warnings));
  await seed;
  return app;
}

module.exports = { mount, ready, inspection, deferred };

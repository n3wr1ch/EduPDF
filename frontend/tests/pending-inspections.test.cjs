const assert = require("node:assert/strict");
const test = require("node:test");
const { mount, ready, inspection } = require("./app-test-harness.cjs");

test("CancelSaveKeepsDropOrderWhenInspectionsResolveInReverse", async () => {
  const app = await ready();
  const names = ["A.pdf", "B.pdf", "C.pdf"];
  const drops = names.map(name => app.drop(name));
  const saving = app.save();
  for (const i of [2, 1, 0]) {
    app.finish(names[i], inspection(names[i]));
    await drops[i];
  }
  app.closeSave("");
  await saving;
  const expected = ["기존.pdf", ...names];
  assert.deepEqual(app.names(), expected);
  assert.deepEqual(app.savedInputs, []);
  const retry = app.save();
  app.closeSave("out.pdf");
  await retry;
  assert.deepEqual(app.savedInputs, [expected]);
});

test("CancelSavePreservesWarningsFromAllDeferredInspections", async () => {
  const previousWarning = "지원하지 않는 파일 형식입니다 (기존.txt)";
  const app = await ready([previousWarning]);
  const first = app.drop("A.pdf", "D.txt", "E.txt");
  const second = app.pick();
  const saving = app.save();
  const warnings = ["지원하지 않는 파일 형식입니다 (D.txt)", "지원하지 않는 파일 형식입니다 (E.txt)"];
  app.finish("A.pdf", inspection("A.pdf", [...warnings, warnings[0]]));
  await first;
  app.finish("picker", inspection("B.pdf"));
  await second;
  app.closeSave("");
  await saving;
  assert.deepEqual(app.names(), ["기존.pdf", "A.pdf", "B.pdf"]);
  assert.equal(app.alert(), ["파일 3개를 제외했습니다.", previousWarning, ...warnings].join("\n"));
});

test("CancelSaveWaitsForEarlierPickerBeforeApplyingCompletedDrop", async () => {
  const app = await ready();
  const first = app.pick();
  const second = app.drop("B.pdf");
  const saving = app.save();
  app.finish("B.pdf", inspection("B.pdf"));
  await second;
  app.closeSave("");
  await saving;
  assert.deepEqual(app.names(), ["기존.pdf"]);
  app.finish("picker", inspection("A.pdf"));
  await first;
  assert.deepEqual(app.names(), ["기존.pdf", "A.pdf", "B.pdf"]);
});

test("CancelSaveShowsErrorsFromBothRejectedInspections", async () => {
  const app = await ready();
  const first = app.drop("A.pdf");
  const second = app.drop("B.pdf");
  const repeat = app.drop("C.pdf");
  const saving = app.save();
  app.fail("C.pdf", "A 검사 실패");
  app.fail("B.pdf", "B 검사 실패");
  app.fail("A.pdf", "A 검사 실패");
  await Promise.all([first, second, repeat]);
  app.closeSave("");
  await saving;
  assert.equal(app.alert(), "A 검사 실패\nB 검사 실패");
});

test("SuccessfulInspectionClearsStaleError", async () => {
  const app = await ready();
  const failed = app.drop("A.pdf");
  app.fail("A.pdf", "A 검사 실패");
  await failed;
  assert.equal(app.alert(), "A 검사 실패");
  const cancelled = app.pick();
  app.finish("picker", null);
  await cancelled;
  assert.equal(app.alert(), "A 검사 실패");
  const success = app.drop("B.pdf");
  app.finish("B.pdf", inspection("B.pdf"));
  await success;
  assert.deepEqual(app.names(), ["기존.pdf", "B.pdf"]);
  assert.equal(app.alert(), "");
});

test("FirstDropAfterSaveStartsWithOnlyNewJobWarnings", async t => {
  const oldWarning = "지원하지 않는 파일 형식입니다 (D.txt)";
  const newWarning = "지원하지 않는 파일 형식입니다 (E.txt)";
  for (const withExcluded of [false, true]) {
    await t.test(withExcluded ? "B.pdf + E.txt" : "B.pdf", async () => {
      const app = await ready([oldWarning]);
      const saving = app.save();
      assert.equal(app.alert(), "파일 1개를 제외했습니다.\n" + oldWarning);
      app.closeSave("out.pdf");
      await saving;
      const afterSave = app.alert();

      const rejected = app.drop("D.txt");
      app.finish("D.txt", { files: [], warnings: [oldWarning] });
      await rejected;
      assert.equal(app.alert(), "파일 1개를 제외했습니다.\n" + oldWarning);
      const drop = withExcluded ? app.drop("B.pdf", "E.txt") : app.drop("B.pdf");
      app.finish("B.pdf", inspection("B.pdf", withExcluded ? [newWarning] : []));
      await drop;
      assert.deepEqual(app.names(), ["B.pdf"]);
      assert.deepEqual({ afterSave, afterDrop: app.alert() }, {
        afterSave: "",
        afterDrop: withExcluded ? "파일 1개를 제외했습니다.\n" + newWarning : "",
      });
    });
  }
});

test("SameBasenameFromDifferentFoldersCountsAsTwoExcludedFiles", async t => {
  const message = "지원하지 않는 파일 형식입니다 (명단.txt)";
  for (const commonFolder of ["", "자료/"]) {
    await t.test(commonFolder || "직속 폴더", async () => {
      const app = await ready();
      const first = "/학년/1반/" + commonFolder + "명단.txt";
      const second = ("C:/학년/2반/" + commonFolder + "명단.txt").replaceAll("/", "\\");
      async function add(...paths) {
        const drop = app.drop("A.pdf", ...paths);
        app.finish("A.pdf", {
          ...inspection("A.pdf", paths.map(() => message)),
          excluded: paths.map(path => ({ path, message })),
        });
        await drop;
      }
      await add(first, first);
      assert.equal(app.alert(), "파일 1개를 제외했습니다.\n" + message);
      await add(second, first);
      const lines = app.alert().split("\n");
      assert.equal(lines[0], "파일 2개를 제외했습니다.");
      assert.equal(lines.length, 3);
      assert.ok(lines[1].includes("1반/" + commonFolder + "명단.txt"), lines[1]);
      assert.ok(lines[2].includes("2반/" + commonFolder + "명단.txt"), lines[2]);
      assert.doesNotMatch(app.alert(), /학년/);
    });
  }
});

test("RetryingCorrectedFileClearsOnlyItsExclusion", async () => {
  const app = mount();
  const invalidImage = "유효한 이미지 파일이 아닙니다 (B.png)";
  const unsupported = "지원하지 않는 파일 형식입니다 (C.txt)";
  const first = app.drop("A.pdf", "B.png", "C.txt");
  app.finish("A.pdf", {
    ...inspection("A.pdf", [invalidImage, unsupported]),
    excluded: [{ path: "B.png", message: invalidImage }, { path: "C.txt", message: unsupported }],
  });
  await first;
  assert.deepEqual(app.names(), ["A.pdf"]);
  assert.equal(app.alert(), ["파일 2개를 제외했습니다.", invalidImage, unsupported].join("\n"));

  const retry = app.drop("B.png");
  app.finish("B.png", inspection("B.png", [], "image"));
  await retry;
  assert.deepEqual(app.names(), ["A.pdf", "B.png"]);
  assert.equal(app.alert(), "파일 1개를 제외했습니다.\n" + unsupported);
});

test("FailedSaveKeepsCurrentJobExclusions", async () => {
  const unsupported = "지원하지 않는 파일 형식입니다 (B.txt)";
  const app = mount();
  const drop = app.drop("A.pdf", "B.txt");
  app.finish("A.pdf", {
    ...inspection("A.pdf", [unsupported]),
    excluded: [{ path: "B.txt", message: unsupported }],
  });
  await drop;
  assert.equal(app.alert(), "파일 1개를 제외했습니다.\n" + unsupported);

  app.failNextSave(new Error("디스크 쓰기 실패"));
  const failedSave = app.save();
  app.closeSave("out.pdf");
  await failedSave;
  assert.deepEqual(app.names(), ["A.pdf"]);
  assert.equal(
    app.alert(),
    "변환 중 오류가 발생했습니다: Error: 디스크 쓰기 실패\n파일 1개를 제외했습니다.\n" + unsupported,
  );

  const succeededSave = app.save();
  app.closeSave("out.pdf");
  await succeededSave;
  assert.equal(app.alert(), "");
});

test("SelectiveFallbackUsesSnapshotAndSavesOnlyFinalResult", async t => {
  const selectedCalls = ["prepare", "select", "saveSelected"];
  const fullCalls = ["prepare", "renderAll", "saveAll"];
  for (const [scenario, expected] of [
    ["selective saved", selectedCalls],
    ["over budget", [...selectedCalls, ...fullCalls]],
    ["selective save error", [...selectedCalls, ...fullCalls]],
    ["selective render error", ["prepare", "select", ...fullCalls]],
    ["plan error", fullCalls],
    ["full plan", fullCalls],
    ["final save error", [...selectedCalls, ...fullCalls, "discard"]],
  ]) {
    await t.test(scenario, async () => {
      const source = "기존.pdf"; // Saving over an input must still render the prepared snapshot.
      const plan = { mode: "selective", pages: [2, 4], pageCount: 5, pageBudgetBytes: 120000 };
      const native = { originalSize: 13000000, outputPath: "tmp/native.pdf", pageCount: 5, needsRasterFallback: true };
      const selected = { pages: ["jpg2", "jpg4"], pageDims: [{ widthPt: 500, heightPt: 700 }, { widthPt: 700, heightPt: 500 }], overTarget: true, pageNumbers: plan.pages };
      const full = { pages: ["1", "2", "3", "4", "5"], pageDims: Array(5).fill({ widthPt: 700, heightPt: 500 }) };
      const saved = { ...native, compressedSize: 4000000, needsRasterFallback: false, outputPath: source };
      const calls = [];
      let token = 0;
      const app = mount({
        async CompressAndMerge() { return native; },
        async PlanRasterPages(path) {
          calls.push(["plan", path]);
          if (scenario === "plan error") throw Error("분석 실패");
          return scenario === "full plan" ? { ...plan, mode: "full", pages: [] } : plan;
        },
        async PrepareMergedForRaster(inputs) {
          calls.push(["prepare", inputs]);
          return "snapshot/" + ++token;
        },
        async SaveSelectiveRasterPDF(...args) {
          calls.push(["saveSelected", ...args]);
          if (scenario === "selective save error") throw Error("선별 저장 실패");
          if (scenario === "selective saved") return { saved: true, result: { ...saved, engine: "selective-raster" } };
          return { saved: false, reason: "목표 초과" };
        },
        async SaveRasterizedPDF(...args) {
          calls.push(["saveAll", ...args]);
          if (scenario === "final save error") throw Error("전체 저장 실패");
          return { ...saved, engine: "webview-raster" };
        },
        async DiscardGoCandidate(path) { calls.push(["discard", path]); },
      }, {
        async rasterizeSelectedPages(url, pages, count, budget, progress, label) {
          calls.push(["select", url, pages, count, budget, label]);
          if (scenario === "selective render error") throw Error("페이지 수 불일치");
          return selected;
        },
        async rasterizePdfToJpegs(url, budget, progress, label) {
          calls.push(["renderAll", url, budget, label]);
          return full;
        },
      });
      const input = app.drop(source);
      app.finish(source, inspection(source));
      await input;
      const smallTarget = scenario === "over budget";
      if (smallTarget) app.click("품의 · 5MB");
      const saving = smallTarget ? app.click("품의용(5MB 미만) 압축 저장") : app.save();
      app.closeSave(source);
      await saving;

      const label = smallTarget ? "5MB" : "10MB";
      const safeBytes = smallTarget ? 4980736 : 9961472;
      assert.deepEqual(calls.map(call => call[0]), ["plan", ...expected]);
      let prepared = 0;
      for (const [method, ...args] of calls) {
        switch (method) {
          case "plan": case "discard": assert.deepEqual(args, [source]); break;
          case "prepare": assert.deepEqual(args, [[source]]); prepared++; break;
          case "select": assert.deepEqual(args, ["snapshot/" + prepared, plan.pages, 5, 120000, label]); break;
          case "saveSelected": assert.deepEqual(args, [plan.pages, selected.pages, selected.pageDims, source, safeBytes]); break;
          case "renderAll": assert.deepEqual(args, ["snapshot/" + prepared, smallTarget ? 4450000 : 9200000, label]); break;
          case "saveAll": assert.deepEqual(args, [full.pages, full.pageDims, source, native.originalSize, safeBytes]); break;
        }
      }
      if (scenario === "final save error") {
        assert.equal(app.outputPath(), undefined);
        assert.match(app.alert(), /전체 저장 실패/);
      } else {
        assert.equal(app.outputPath(), source);
        assert.equal(app.alert(), "");
      }
    });
  }
});

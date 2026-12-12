const assert = require("node:assert/strict");
const test = require("node:test");
const { mount, inspection, ready } = require("./app-test-harness.cjs");

for (const [mode, safe, limit] of [["general", 9_961_472, 10_000_000], ["poomui", 4_980_736, 5_000_000]]) {
  test(`Desktop uses an inclusive compression target and a strict attachment limit for ${mode}`, async () => {
    for (const bytes of [safe, safe + 1, limit - 1, limit, limit + 1]) {
      const app = mount({
        CompressAndMerge: async (_, outputPath, target) => {
          assert.equal(target, safe);
          return { originalSize: bytes, compressedSize: bytes, outputPath, pageCount: 1 };
        },
      });
      const task = app.drop("공문.pdf");
      const result = inspection("공문.pdf");
      result.files[0].size = bytes;
      app.finish("공문.pdf", result);
      await task;
      app.choose("limit", mode);
      if (bytes === safe) assert.match(app.text(), /이미 기준 미만/);
      else if (bytes < limit) assert.match(app.text(), /첨부 기준에 가깝습니다/);
      else assert.match(app.text(), bytes === limit ? /같은 크기/ : /기준보다/);
      const saving = app.save();
      app.closeSave("결과.pdf");
      await saving;
      const summary = app.elements().find(n => n.props.className === "result-summary");
      assert.equal(summary.props["data-caution"], bytes > safe);
      if (bytes === safe) assert.match(app.text(), /미만 충족/);
      else if (bytes < limit) assert.match(app.text(), /미만 · 확인 필요/);
      else assert.match(app.text(), /이상 · 분할 필요/);
      if (bytes === limit - 1) assert.ok(app.text().includes(bytes.toLocaleString("ko-KR") + " B"));
    }
  });
}

test("Desktop keeps exclusions visible in results and reuses the chosen merge order for a new target", async () => {
  const app = await ready(["암호가 설정된 PDF입니다."]);
  const task = app.drop("표지.pdf");
  app.finish("표지.pdf", inspection("표지.pdf"));
  await task;
  const rows = app.elements().filter(n => n.props.draggable === true);
  assert.equal(rows.length, 2);
  const drag = {
    currentTarget: { dataset: {} },
    preventDefault() {},
    dataTransfer: { types: ["text/plain"], setData() {} },
  };
  rows[1].props.onDragStart(drag);
  rows[0].props.onDrop(drag);
  const saving = app.save();
  app.closeSave("out.pdf");
  await saving;
  assert.deepEqual(app.savedInputs, [["표지.pdf", "기존.pdf"]]);
  assert.equal(app.alert(), "");
  assert.match(app.text(), /저장에서 제외했습니다/);
  app.click("설정 변경");
  app.choose("limit", "poomui");
  assert.deepEqual(app.names(), app.savedInputs[0]);
  app.choose("output", "separate");
  assert.ok(!app.elements().some(n => n.props.draggable || n.props.title === "위로 이동"));
});

test("Desktop hides input reuse after overwriting the source and reports a size increase", async () => {
  const app = mount({
    CompressAndMerge: async (_, outputPath) => ({ originalSize: 100, compressedSize: 120, outputPath, pageCount: 1 }),
  });
  const task = app.drop("A.pdf");
  app.finish("A.pdf", inspection("A.pdf"));
  await task;
  const saving = app.save();
  app.closeSave("a.pdf");
  await saving;
  assert.match(app.text(), /20% 증가/);
  assert.doesNotMatch(app.text(), /설정 변경/);
  app.click("새 작업");
  assert.deepEqual(app.names(), []);
});

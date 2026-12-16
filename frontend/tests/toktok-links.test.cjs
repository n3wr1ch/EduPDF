const assert = require("node:assert/strict");
const test = require("node:test");
const { mount, inspection } = require("./app-test-harness.cjs");

const pdfUrl = "https://pdf.toktoktools.com/";

async function addFile(app, name) {
  const pending = app.drop(name);
  app.finish(name, inspection(name));
  await pending;
}

test("Web completion screen omits the redundant bottom TalkTalk PDF banner while standalone start keeps its link", async () => {
  for (const [limit, bytes, pages] of [
    [10, 9_999_999, 3],
    [10, 10_000_000, 3],
    [5, 5_000_000, 3],
    [5, 5_000_001, 1],
  ]) {
    const app = mount({}, {}, {
      isDesktop: false,
      compressAndMerge: async (_, outputPath) => ({
        outputPath, originalSize: 15_000_000, compressedSize: bytes, pageCount: pages,
      }),
    });
    const link = () => app.elements().find(n => n.type === "a" && n.props.href === pdfUrl);
    assert.ok(link());
    assert.equal(link().props.target, "_blank");
    assert.equal(link().props.rel, "noopener noreferrer");
    await addFile(app, "비공개.pdf");
    assert.equal(link(), undefined);
    app.choose("limit", limit === 5 ? "poomui" : "general");
    const saving = app.click(`${limit}MB 미만으로 압축하기`);
    app.closeSave("비공개_결과.pdf");
    await saving;
    assert.equal(link(), undefined);
    assert.doesNotMatch(app.text(), /톡톡PDF/);
    assert.equal(app.text().includes(`첨부 용량 ${limit}MB 이상`), bytes >= limit * 1_000_000);
    assert.match(app.text(), /PDF 다운로드/);
  }
});

test("Separate web output omits the bottom TalkTalk PDF banner and keeps the ZIP download", async () => {
  const app = mount({}, {}, { isDesktop: false });
  await addFile(app, "A.pdf");
  await addFile(app, "B.pdf");
  app.choose("output", "separate");
  const saving = app.click("총합 10MB 미만으로 압축하기");
  app.closeSaveDir("output");
  await saving;
  assert.match(app.text(), /전체 ZIP 다운로드/);
  assert.doesNotMatch(app.text(), /톡톡PDF/);
  assert.equal(app.elements().some(n => n.type === "a" && n.props.href === pdfUrl), false);
});

test("Desktop opens only the requested public URL and keeps the saved result", async () => {
  const opened = [];
  const app = mount({}, {}, { openExternalUrl: url => opened.push(url) });
  await addFile(app, "비공개.pdf");
  const saving = app.save();
  app.closeSave("결과.pdf");
  await saving;
  assert.deepEqual(opened, []);
  app.click("톡톡툴즈");
  app.click("이미지로 저장하기");
  await Promise.resolve();
  assert.deepEqual(opened, ["https://toktoktools.com/", pdfUrl]);
  assert.match(app.text(), /저장 폴더 열기/);
  app.click("새 작업");
  assert.doesNotMatch(app.text(), /톡톡PDF/);
});

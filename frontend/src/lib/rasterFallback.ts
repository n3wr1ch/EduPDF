import { pdfjs } from 'react-pdf';

pdfjs.GlobalWorkerOptions.workerSrc = new URL(
  'pdfjs-dist/build/pdf.worker.min.mjs',
  import.meta.url,
).toString();

export type RasterProgressCallback = (percent: number, message: string) => void;

function estimateBase64Bytes(dataUrl: string): number {
  const commaIdx = dataUrl.indexOf(',');
  const b64Len = commaIdx >= 0 ? dataUrl.length - commaIdx - 1 : dataUrl.length;
  return Math.floor((b64Len * 3) / 4);
}

async function renderAllPages(
  pdfDoc: Awaited<ReturnType<typeof pdfjs.getDocument>['promise']>,
  dpi: number,
  quality: number,
  passLabel: string,
  basePercent: number,
  spanPercent: number,
  onProgress?: RasterProgressCallback,
): Promise<{ pages: string[]; totalBytes: number }> {
  const numPages = pdfDoc.numPages;
  const pages: string[] = [];
  let totalBytes = 0;
  const scale = dpi / 72;

  for (let i = 1; i <= numPages; i++) {
    onProgress?.(
      basePercent + Math.round((i / numPages) * spanPercent),
      `${passLabel} (${i}/${numPages}페이지, ${dpi} DPI)...`,
    );

    const page = await pdfDoc.getPage(i);
    const viewport = page.getViewport({ scale });
    const canvas = document.createElement('canvas');
    canvas.width = Math.max(1, Math.round(viewport.width));
    canvas.height = Math.max(1, Math.round(viewport.height));

    const ctx = canvas.getContext('2d');
    if (!ctx) {
      throw new Error('캔버스 컨텍스트를 생성할 수 없습니다.');
    }

    ctx.fillStyle = '#ffffff';
    ctx.fillRect(0, 0, canvas.width, canvas.height);

    await page.render({
      canvasContext: ctx,
      viewport,
      canvas,
    }).promise;

    const dataUrl = canvas.toDataURL('image/jpeg', quality);
    totalBytes += estimateBase64Bytes(dataUrl);
    pages.push(dataUrl);

    canvas.width = 0;
    canvas.height = 0;
    page.cleanup();
  }

  return { pages, totalBytes };
}

export async function rasterizePdfToJpegs(
  pdfUrl: string,
  targetBytes: number = 9_200_000,
  onProgress?: RasterProgressCallback,
  targetLabel: string = '10MB',
): Promise<string[]> {
  onProgress?.(10, '고강도 압축을 위해 PDF 페이지 분석 중...');
  const loadingTask = pdfjs.getDocument(pdfUrl);
  const pdfDoc = await loadingTask.promise;

  try {
    const pass1 = await renderAllPages(
      pdfDoc,
      120,
      0.68,
      '고강도 압축 1차 변환 중',
      15,
      40,
      onProgress,
    );

    if (pass1.totalBytes <= targetBytes) {
      return pass1.pages;
    }

    const ratio = Math.sqrt(targetBytes / pass1.totalBytes) * 0.9;
    const dpi2 = Math.max(55, Math.min(110, Math.round(120 * ratio)));
    const quality2 = Math.max(0.35, Math.min(0.60, Number((0.68 * ratio).toFixed(2))));

    const pass2 = await renderAllPages(
      pdfDoc,
      dpi2,
      quality2,
      `${targetLabel} 미만 맞춤 재압축 중`,
      55,
      32,
      onProgress,
    );

    return pass2.pages;
  } finally {
    await pdfDoc.destroy();
  }
}

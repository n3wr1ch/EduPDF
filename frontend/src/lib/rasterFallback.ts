import { pdfjs } from 'react-pdf';
import type { pdfcomp } from '../../wailsjs/go/models';

pdfjs.GlobalWorkerOptions.workerSrc = new URL(
  'pdfjs-dist/build/pdf.worker.min.mjs',
  import.meta.url,
).toString();

export const pdfDocumentOptions = {
  cMapUrl: new URL('/pdfjs-cmaps/', document.baseURI).href,
  cMapPacked: true,
  wasmUrl: new URL('/pdfjs-wasm/', document.baseURI).href,
  useWorkerFetch: true, // PDF.js initializes its ICC decoder only in worker-fetch mode.
  isEvalSupported: false,
};
export type RasterProgressCallback = (percent: number, message: string) => void;

export interface RasterizeResult {
  pages: string[];
  pageDims: pdfcomp.PageDim[];
  estimatedBytes: number;
  overTarget: boolean;
}

function estimateBase64Bytes(dataUrl: string): number {
  const length = dataUrl.length - dataUrl.indexOf(',') - 1;
  const padding = dataUrl.endsWith('==') ? 2 : dataUrl.endsWith('=') ? 1 : 0;
  return Math.floor(length * 3 / 4) - padding;
}

async function renderAllPages(
  pdfDoc: Awaited<ReturnType<typeof pdfjs.getDocument>['promise']>,
  dpi: number,
  quality: number,
  pass: number,
  targetLabel: string,
  onProgress?: RasterProgressCallback,
) {
  const pages: string[] = [];
  const pageDims: pdfcomp.PageDim[] = [];
  let estimatedBytes = 0;

  for (let i = 1; i <= pdfDoc.numPages; i++) {
    onProgress?.(
      15 + (pass - 1) * 18 + Math.round(i / pdfDoc.numPages * 18),
      `${targetLabel} 목표 ${pass}차 변환 중 (${i}/${pdfDoc.numPages}페이지, ${dpi} DPI)...`,
    );
    const page = await pdfDoc.getPage(i);
    const canvas = document.createElement('canvas');
    try {
      const base = page.getViewport({ scale: 1 });
      pageDims.push({ widthPt: base.width, heightPt: base.height });
      const viewport = page.getViewport({ scale: dpi / 72 });
      canvas.width = Math.max(1, Math.round(viewport.width));
      canvas.height = Math.max(1, Math.round(viewport.height));
      const ctx = canvas.getContext('2d');
      if (!ctx) throw new Error(`${i}페이지의 캔버스 컨텍스트를 생성할 수 없습니다.`);
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(0, 0, canvas.width, canvas.height);
      await page.render({ canvasContext: ctx, viewport, canvas }).promise;
      const dataUrl = canvas.toDataURL('image/jpeg', quality);
      if (!dataUrl || dataUrl.length < 32 || !dataUrl.startsWith('data:image/jpeg;base64,')) {
        throw new Error(`${i}페이지를 JPEG로 변환하지 못했습니다.`);
      }
      estimatedBytes += estimateBase64Bytes(dataUrl);
      pages.push(dataUrl);
    } finally {
      canvas.width = canvas.height = 0;
      page.cleanup();
    }
  }
  return { pages, pageDims, estimatedBytes };
}

export async function rasterizePdfToJpegs(
  pdfUrl: string,
  targetBytes: number = 9_200_000,
  onProgress?: RasterProgressCallback,
  targetLabel: string = '10MB',
): Promise<RasterizeResult> {
  onProgress?.(10, '고강도 압축을 위해 PDF 페이지 분석 중...');
  const task = pdfjs.getDocument({ url: pdfUrl, ...pdfDocumentOptions });
  try {
    const pdfDoc = await task.promise;
    let dpi = 120;
    let quality = 0.68;
    for (let pass = 1; ; pass++) {
      const result = await renderAllPages(pdfDoc, dpi, quality, pass, targetLabel, onProgress);
      const overTarget = result.estimatedBytes > targetBytes;
      if (!overTarget || pass === 4) return { ...result, overTarget };
      const ratio = Math.sqrt(targetBytes / result.estimatedBytes) * 0.92;
      const nextDpi = Math.max(40, Math.floor(dpi * ratio));
      const nextQuality = Math.max(0.25, quality * Math.max(0.65, ratio));
      if (nextDpi === dpi && nextQuality === quality) return { ...result, overTarget: true };
      result.pages.length = 0;
      dpi = nextDpi;
      quality = nextQuality;
    }
  } finally {
    await task.destroy();
  }
}

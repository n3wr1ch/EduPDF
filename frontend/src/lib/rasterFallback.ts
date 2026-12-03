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

export interface SelectiveRasterizeResult extends RasterizeResult {
  pageNumbers: number[];
}

function estimateBase64Bytes(dataUrl: string): number {
  const length = dataUrl.length - dataUrl.indexOf(',') - 1;
  const padding = dataUrl.endsWith('==') ? 2 : dataUrl.endsWith('=') ? 1 : 0;
  return Math.floor(length * 3 / 4) - padding;
}

type RasterDocument = Awaited<ReturnType<typeof pdfjs.getDocument>['promise']>;

async function renderPages(
  pdfDoc: RasterDocument,
  pageNumbers: number[],
  dpi: number,
  quality: number,
  pass: number,
  targetLabel: string,
  onProgress: RasterProgressCallback | undefined,
  progressBase: number,
  progressSpan: number,
  selective: boolean,
) {
  const pages: string[] = [];
  const pageDims: pdfcomp.PageDim[] = [];
  let estimatedBytes = 0;

  for (const [index, pageNumber] of pageNumbers.entries()) {
    const i = index + 1;
    onProgress?.(
      progressBase + Math.round(i / pageNumbers.length * progressSpan),
      selective
        ? `선별 고강도 변환 중 (${i}/${pageNumbers.length}, 원본 ${pageNumber}쪽, ${dpi} DPI)...`
        : `${targetLabel} 목표 ${pass}차 변환 중 (${i}/${pageNumbers.length}페이지, ${dpi} DPI)...`,
    );
    const page = await pdfDoc.getPage(pageNumber);
    const canvas = document.createElement('canvas');
    try {
      const base = page.getViewport({ scale: 1 });
      pageDims.push({ widthPt: base.width, heightPt: base.height });
      const viewport = page.getViewport({ scale: dpi / 72 });
      canvas.width = Math.max(1, Math.round(viewport.width));
      canvas.height = Math.max(1, Math.round(viewport.height));
      const ctx = canvas.getContext('2d');
      if (!ctx) throw new Error(`${pageNumber}페이지의 캔버스 컨텍스트를 생성할 수 없습니다.`);
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(0, 0, canvas.width, canvas.height);
      await page.render({ canvasContext: ctx, viewport, canvas }).promise;
      const dataUrl = canvas.toDataURL('image/jpeg', quality);
      if (!dataUrl || dataUrl.length < 32 || !dataUrl.startsWith('data:image/jpeg;base64,')) {
        throw new Error(`${pageNumber}페이지를 JPEG로 변환하지 못했습니다.`);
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

async function renderToBudget(
  pdfDoc: RasterDocument,
  pageNumbers: number[],
  targetBytes: number,
  targetLabel: string,
  onProgress: RasterProgressCallback | undefined,
  selective: boolean,
): Promise<RasterizeResult> {
  let dpi = selective ? 150 : 120;
  let quality = selective ? 0.72 : 0.68;
  const maxPasses = selective ? 3 : 4;
  for (let pass = 1; ; pass++) {
    const result = await renderPages(pdfDoc, pageNumbers, dpi, quality, pass, targetLabel,
      onProgress, 15 + (pass - 1) * 18, 18, selective);
    const overTarget = result.estimatedBytes > targetBytes;
    if (!overTarget || pass === maxPasses) return { ...result, overTarget };
    const ratio = Math.sqrt(targetBytes / result.estimatedBytes) * 0.92;
    const nextDpi = Math.max(selective ? 96 : 40, Math.floor(dpi * ratio));
    const nextQuality = Math.max(selective ? 0.4 : 0.25, quality * Math.max(0.65, ratio));
    if (nextDpi === dpi && nextQuality === quality) return { ...result, overTarget: true };
    result.pages.length = 0;
    dpi = nextDpi;
    quality = nextQuality;
  }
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
    const pageNumbers = Array.from({ length: pdfDoc.numPages }, (_, i) => i + 1);
    return await renderToBudget(pdfDoc, pageNumbers, targetBytes, targetLabel, onProgress, false);
  } finally {
    await task.destroy();
  }
}

export async function rasterizeSelectedPages(
  pdfUrl: string,
  pageNumbers: number[],
  expectedPageCount: number,
  budgetBytes: number,
  onProgress?: RasterProgressCallback,
  targetLabel = '10MB',
): Promise<SelectiveRasterizeResult> {
  const task = pdfjs.getDocument({ url: pdfUrl, ...pdfDocumentOptions });
  try {
    const pdfDoc = await task.promise;
    if (pdfDoc.numPages !== expectedPageCount) throw new Error('페이지 수 불일치');
    if (!pageNumbers.length || pageNumbers.some((nr, i) =>
      !Number.isInteger(nr) || nr < 1 || nr > expectedPageCount || (i > 0 && nr <= pageNumbers[i - 1]))) {
      throw new Error('선별 페이지 번호를 확인할 수 없습니다.');
    }
    const result = await renderToBudget(pdfDoc, pageNumbers, budgetBytes * 0.92, targetLabel, onProgress, true);
    return { ...result, pageNumbers };
  } finally {
    await task.destroy();
  }
}

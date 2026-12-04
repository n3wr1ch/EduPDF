import { pdfjs } from 'react-pdf';
import type { pdfcomp } from '../../wailsjs/go/models';

pdfjs.GlobalWorkerOptions.workerSrc = new URL(
  'pdfjs-dist/build/pdf.worker.min.mjs',
  import.meta.url,
).toString();

export const pdfDocumentOptions = {
  cMapUrl: new URL('pdfjs-cmaps/', document.baseURI).href,
  cMapPacked: true,
  wasmUrl: new URL('pdfjs-wasm/', document.baseURI).href,
  useWorkerFetch: true, // PDF.js initializes its ICC decoder only in worker-fetch mode.
  isEvalSupported: false,
};
export type RasterProgressCallback = (percent: number, message: string) => void;
export type RasterRGBAEncoder = (rgba: Uint8Array, width: number, height: number, quality: number) => Promise<Uint8Array>;

export interface RasterOptions {
  encodeRGBA?: RasterRGBAEncoder;
}

export interface RasterizeResult {
  pages: string[];
  rawPages?: Uint8Array[];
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

function bytesToJpegDataUrl(bytes: Uint8Array): string {
  let binary = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return 'data:image/jpeg;base64,' + btoa(binary);
}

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
  options?: RasterOptions,
) {
  const pages: string[] = [];
  const rawPages: Uint8Array[] | undefined = options?.encodeRGBA ? [] : undefined;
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

      let encodedBytes: Uint8Array | null = null;
      if (options?.encodeRGBA) {
        try {
          const imageData = ctx.getImageData(0, 0, canvas.width, canvas.height);
          const q = Math.max(1, Math.min(100, Math.round(quality * 100)));
          encodedBytes = await options.encodeRGBA(
            new Uint8Array(imageData.data.buffer, imageData.data.byteOffset, imageData.data.byteLength),
            canvas.width,
            canvas.height,
            q,
          );
        } catch {
          encodedBytes = null;
        }
      }

      if (encodedBytes && encodedBytes.byteLength > 0) {
        estimatedBytes += encodedBytes.byteLength;
        rawPages!.push(encodedBytes);
        pages.push(bytesToJpegDataUrl(encodedBytes));
      } else {
        const dataUrl = canvas.toDataURL('image/jpeg', quality);
        if (!dataUrl || dataUrl.length < 32 || !dataUrl.startsWith('data:image/jpeg;base64,')) {
          throw new Error(`${pageNumber}페이지를 JPEG로 변환하지 못했습니다.`);
        }
        estimatedBytes += estimateBase64Bytes(dataUrl);
        pages.push(dataUrl);
      }
    } finally {
      canvas.width = canvas.height = 0;
      page.cleanup();
    }
  }
  return { pages, rawPages, pageDims, estimatedBytes };
}

async function renderToBudget(
  pdfDoc: RasterDocument,
  pageNumbers: number[],
  targetBytes: number,
  targetLabel: string,
  onProgress: RasterProgressCallback | undefined,
  selective: boolean,
  options?: RasterOptions,
): Promise<RasterizeResult> {
  let dpi = selective ? 150 : 120;
  let quality = selective ? 0.72 : 0.68;
  const maxPasses = selective ? 3 : 4;
  for (let pass = 1; ; pass++) {
    const result = await renderPages(pdfDoc, pageNumbers, dpi, quality, pass, targetLabel,
      onProgress, 15 + (pass - 1) * 18, 18, selective, options);
    const overTarget = result.estimatedBytes > targetBytes;
    if (!overTarget || pass === maxPasses) return { ...result, overTarget };
    const ratio = Math.sqrt(targetBytes / result.estimatedBytes) * 0.92;
    const nextDpi = Math.max(selective ? 96 : 40, Math.floor(dpi * ratio));
    const nextQuality = Math.max(selective ? 0.4 : 0.25, quality * Math.max(0.65, ratio));
    if (nextDpi === dpi && nextQuality === quality) return { ...result, overTarget: true };
    result.pages.length = 0;
    if (result.rawPages) result.rawPages.length = 0;
    dpi = nextDpi;
    quality = nextQuality;
  }
}

export async function rasterizePdfToJpegs(
  pdfUrl: string,
  targetBytes: number = 9_200_000,
  onProgress?: RasterProgressCallback,
  targetLabel: string = '10MB',
  options?: RasterOptions,
): Promise<RasterizeResult> {
  onProgress?.(10, '고강도 압축을 위해 PDF 페이지 분석 중...');
  const task = pdfjs.getDocument({ url: pdfUrl, ...pdfDocumentOptions });
  try {
    const pdfDoc = await task.promise;
    const pageNumbers = Array.from({ length: pdfDoc.numPages }, (_, i) => i + 1);
    return await renderToBudget(pdfDoc, pageNumbers, targetBytes, targetLabel, onProgress, false, options);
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
  options?: RasterOptions,
): Promise<SelectiveRasterizeResult> {
  const task = pdfjs.getDocument({ url: pdfUrl, ...pdfDocumentOptions });
  try {
    const pdfDoc = await task.promise;
    if (pdfDoc.numPages !== expectedPageCount) throw new Error('페이지 수 불일치');
    if (!pageNumbers.length || pageNumbers.some((nr, i) =>
      !Number.isInteger(nr) || nr < 1 || nr > expectedPageCount || (i > 0 && nr <= pageNumbers[i - 1]))) {
      throw new Error('선별 페이지 번호를 확인할 수 없습니다.');
    }
    const result = await renderToBudget(pdfDoc, pageNumbers, budgetBytes * 0.92, targetLabel, onProgress, true, options);
    return { ...result, pageNumbers };
  } finally {
    await task.destroy();
  }
}

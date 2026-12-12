import { useState, useMemo, useRef, useEffect } from 'react';
import { Document, Page } from 'react-pdf';
import { pdfDocumentOptions } from './lib/rasterFallback';
import {
  Loader2,
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  ZoomIn,
  ZoomOut,
  RotateCcw,
  Link2,
} from 'lucide-react';
import 'react-pdf/dist/Page/AnnotationLayer.css';
import 'react-pdf/dist/Page/TextLayer.css';

interface PdfPreviewProps {
  originalUrl: string;
  compressedUrl: string;
}

const ZOOM_MIN = 0.75;
const ZOOM_MAX = 2.5;
const ZOOM_STEP = 0.25;
const DEFAULT_PANE_WIDTH = 380;

export function PdfPreview({ originalUrl, compressedUrl }: PdfPreviewProps) {
  return <PreviewPages key={JSON.stringify([originalUrl, compressedUrl])} originalUrl={originalUrl} compressedUrl={compressedUrl} />;
}

function PreviewPages({ originalUrl, compressedUrl }: PdfPreviewProps) {
  const options = useMemo(() => pdfDocumentOptions, []);
  const [numPages, setNumPages] = useState<number>();
  const [pageNumber, setPageNumber] = useState<number>(1);
  const [origLoaded, setOrigLoaded] = useState(false);
  const [compLoaded, setCompLoaded] = useState(false);
  const [origError, setOrigError] = useState<string | null>(null);
  const [compError, setCompError] = useState<string | null>(null);
  const [showResult, setShowResult] = useState(false);
  const [zoom, setZoom] = useState<number>(1);
  const [syncScroll, setSyncScroll] = useState<boolean>(true);
  const [paneWidth, setPaneWidth] = useState<number>(DEFAULT_PANE_WIDTH);

  const origPaneRef = useRef<HTMLDivElement | null>(null);
  const compPaneRef = useRef<HTMLDivElement | null>(null);
  const activeSyncRef = useRef<'orig' | 'comp' | null>(null);
  const syncTimerRef = useRef<number | null>(null);

  useEffect(() => {
    const el = origPaneRef.current;
    if (!el) return;
    const measure = () => {
      const next = Math.max(120, Math.floor(el.clientWidth - 20));
      if (next > 0) setPaneWidth(next);
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) {
        return;
      }
      if (e.altKey || e.ctrlKey || e.metaKey) return;
      if (e.key === 'ArrowLeft') {
        setPageNumber((prev) => Math.max(1, prev - 1));
      } else if (e.key === 'ArrowRight' && numPages) {
        setPageNumber((prev) => Math.min(numPages, prev + 1));
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [numPages]);

  useEffect(() => {
    if (origPaneRef.current) {
      origPaneRef.current.scrollTop = 0;
      origPaneRef.current.scrollLeft = 0;
    }
    if (compPaneRef.current) {
      compPaneRef.current.scrollTop = 0;
      compPaneRef.current.scrollLeft = 0;
    }
  }, [pageNumber]);

  useEffect(() => {
    return () => {
      if (syncTimerRef.current !== null) {
        if (typeof cancelAnimationFrame !== 'undefined') {
          cancelAnimationFrame(syncTimerRef.current);
        } else {
          window.clearTimeout?.(syncTimerRef.current);
        }
      }
    };
  }, []);

  const handlePaneScroll = (source: 'orig' | 'comp') => {
    if (!syncScroll) return;
    if (activeSyncRef.current && activeSyncRef.current !== source) return;
    const srcEl = source === 'orig' ? origPaneRef.current : compPaneRef.current;
    const dstEl = source === 'orig' ? compPaneRef.current : origPaneRef.current;
    if (!srcEl || !dstEl) return;

    activeSyncRef.current = source;

    const maxSrcY = srcEl.scrollHeight - srcEl.clientHeight;
    const maxDstY = dstEl.scrollHeight - dstEl.clientHeight;
    if (maxSrcY > 0 && maxDstY > 0) {
      dstEl.scrollTop = (srcEl.scrollTop / maxSrcY) * maxDstY;
    } else {
      dstEl.scrollTop = srcEl.scrollTop;
    }

    const maxSrcX = srcEl.scrollWidth - srcEl.clientWidth;
    const maxDstX = dstEl.scrollWidth - dstEl.clientWidth;
    if (maxSrcX > 0 && maxDstX > 0) {
      dstEl.scrollLeft = (srcEl.scrollLeft / maxSrcX) * maxDstX;
    } else {
      dstEl.scrollLeft = srcEl.scrollLeft;
    }

    if (syncTimerRef.current !== null) {
      if (typeof cancelAnimationFrame !== 'undefined') {
        cancelAnimationFrame(syncTimerRef.current);
      } else {
        window.clearTimeout?.(syncTimerRef.current);
      }
    }
    if (typeof requestAnimationFrame !== 'undefined') {
      syncTimerRef.current = requestAnimationFrame(() => {
        activeSyncRef.current = null;
        syncTimerRef.current = null;
      });
    } else {
      syncTimerRef.current = window.setTimeout(() => {
        activeSyncRef.current = null;
        syncTimerRef.current = null;
      }, 0);
    }
  };

  const pageWidth = Math.max(120, Math.round(paneWidth * zoom));
  const zoomPercent = Math.round(zoom * 100);

  return (
    <div className="flex flex-col w-full h-full min-h-0">
      <div className="flex flex-wrap items-center justify-between gap-2 mb-2.5 px-1 shrink-0">
        <div className="flex gap-1 sm:hidden">
          {['원본 PDF', '압축 후'].map((label, i) => (
            <button key={label} type="button" aria-pressed={showResult === (i === 1)}
              className="rounded-lg px-3 py-2 text-sm font-semibold text-slate-600 aria-pressed:bg-indigo-100 aria-pressed:text-indigo-800"
              onClick={() => setShowResult(i === 1)}>
              {label}
            </button>
          ))}
        </div>
        <div className="hidden sm:flex items-center gap-2">
          <span className="inline-flex items-center gap-1.5 text-xs font-semibold px-2.5 py-1 rounded-full bg-slate-200/80 text-slate-700">
            원본 PDF
          </span>
          <span className="text-slate-300 text-xs">vs</span>
          <span className="inline-flex items-center gap-1.5 text-xs font-semibold px-2.5 py-1 rounded-full bg-indigo-100 text-indigo-700">
            에듀PDF 최적화 결과
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            onClick={() => setSyncScroll((prev) => !prev)}
            aria-pressed={syncScroll}
            title="좌우 스크롤 동기화 켜기/끄기"
            className={`inline-flex items-center gap-1 px-2.5 py-1 rounded-lg text-xs font-medium border transition ${
              syncScroll
                ? 'bg-indigo-50 text-indigo-700 border-indigo-200'
                : 'bg-white text-slate-500 border-slate-200 hover:bg-slate-50'
            }`}
          >
            <Link2 className="w-3.5 h-3.5" />
            <span>스크롤 동기화</span>
          </button>

          <div className="inline-flex items-center bg-white border border-slate-200 rounded-lg shadow-xs overflow-hidden">
            <button
              type="button"
              onClick={() => setZoom((z) => Math.max(ZOOM_MIN, Math.round((z - ZOOM_STEP) * 100) / 100))}
              disabled={zoom <= ZOOM_MIN}
              title="축소"
              aria-label="축소"
              className="p-2.5 sm:p-1.5 text-slate-600 hover:bg-slate-50 disabled:opacity-40 transition"
            >
              <ZoomOut className="w-3.5 h-3.5" />
            </button>
            <button
              type="button"
              onClick={() => setZoom(1)}
              title="칸 너비에 맞춤 (100%)"
              className="px-2 py-2 sm:py-1 text-xs font-semibold text-slate-700 hover:bg-slate-50 tabular-nums border-x border-slate-200 min-w-[3.25rem]"
            >
              {zoomPercent}%
            </button>
            <button
              type="button"
              onClick={() => setZoom((z) => Math.min(ZOOM_MAX, Math.round((z + ZOOM_STEP) * 100) / 100))}
              disabled={zoom >= ZOOM_MAX}
              title="확대"
              aria-label="확대"
              className="p-2.5 sm:p-1.5 text-slate-600 hover:bg-slate-50 disabled:opacity-40 transition"
            >
              <ZoomIn className="w-3.5 h-3.5" />
            </button>
            {zoom !== 1 && (
              <button
                type="button"
                onClick={() => setZoom(1)}
                title="화면 맞춤으로 초기화"
                aria-label="화면 맞춤으로 초기화"
                className="p-2.5 sm:p-1.5 text-indigo-600 hover:bg-indigo-50 border-l border-slate-200 transition"
              >
                <RotateCcw className="w-3.5 h-3.5" />
              </button>
            )}
          </div>
        </div>
      </div>

      <div className="flex-1 min-h-0 grid grid-cols-1 grid-rows-1 sm:grid-cols-2 gap-3 sm:gap-4 overflow-hidden bg-slate-100/80 rounded-2xl p-2.5 sm:p-3 border border-slate-200/80">
        {/* Original */}
        <div
          ref={origPaneRef}
          onScroll={() => handlePaneScroll('orig')}
          className={`row-start-1 col-start-1 sm:col-auto ${showResult ? 'invisible sm:visible' : ''} relative min-h-0 min-w-0 overflow-auto custom-scrollbar bg-white rounded-xl shadow-sm border border-slate-200/60 p-2`}
        >
          {!origLoaded && !origError && (
            <div className="absolute inset-0 flex items-center justify-center bg-white/85 z-10">
              <Loader2 className="w-7 h-7 animate-spin text-slate-400" />
            </div>
          )}
          {origError ? (
            <div className="flex flex-col items-center justify-center h-full text-red-500 text-xs p-4 text-center gap-2">
              <AlertCircle className="w-5 h-5" />
              <span>원본 PDF를 불러오지 못했습니다: {origError}</span>
            </div>
          ) : (
            <div className="w-fit min-w-full flex justify-center">
              <Document
                options={options}
                file={originalUrl}
                onLoadSuccess={(doc) => {
                  setOrigLoaded(true);
                  setNumPages(doc.numPages);
                }}
                onLoadError={(err) => setOrigError(err.message)}
                loading={null}
              >
                <Page
                  pageNumber={pageNumber}
                  width={pageWidth}
                  renderTextLayer={false}
                  renderAnnotationLayer={false}
                />
              </Document>
            </div>
          )}
        </div>

        {/* Compressed */}
        <div
          ref={compPaneRef}
          onScroll={() => handlePaneScroll('comp')}
          className={`row-start-1 col-start-1 sm:col-auto ${!showResult ? 'invisible sm:visible' : ''} relative min-h-0 min-w-0 overflow-auto custom-scrollbar bg-white rounded-xl shadow-sm border border-indigo-200/70 p-2`}
        >
          {!compLoaded && !compError && (
            <div className="absolute inset-0 flex items-center justify-center bg-white/85 z-10">
              <Loader2 className="w-7 h-7 animate-spin text-indigo-500" />
            </div>
          )}
          {compError ? (
            <div className="flex flex-col items-center justify-center h-full text-red-500 text-xs p-4 text-center gap-2">
              <AlertCircle className="w-5 h-5" />
              <span>압축 PDF를 불러오지 못했습니다: {compError}</span>
            </div>
          ) : (
            <div className="w-fit min-w-full flex justify-center">
              <Document
                options={options}
                file={compressedUrl}
                onLoadSuccess={() => setCompLoaded(true)}
                onLoadError={(err) => setCompError(err.message)}
                loading={null}
              >
                <Page
                  pageNumber={pageNumber}
                  width={pageWidth}
                  renderTextLayer={false}
                  renderAnnotationLayer={false}
                />
              </Document>
            </div>
          )}
        </div>
      </div>

      {/* Pagination */}
      {numPages && numPages > 1 && (
        <div className="flex justify-center items-center gap-3 mt-2.5 shrink-0">
          <button
            type="button"
            disabled={pageNumber <= 1}
            onClick={() => setPageNumber((prev) => prev - 1)}
            className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium bg-white border border-slate-200 rounded-lg shadow-xs hover:bg-slate-50 disabled:opacity-40 transition"
          >
            <ChevronLeft className="w-3.5 h-3.5" />
            이전
          </button>
          <span className="text-xs font-semibold text-slate-600 tabular-nums px-2">
            {pageNumber} / {numPages} 페이지
          </span>
          <button
            type="button"
            disabled={pageNumber >= numPages}
            onClick={() => setPageNumber((prev) => prev + 1)}
            className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium bg-white border border-slate-200 rounded-lg shadow-xs hover:bg-slate-50 disabled:opacity-40 transition"
          >
            다음
            <ChevronRight className="w-3.5 h-3.5" />
          </button>
        </div>
      )}
    </div>
  );
}

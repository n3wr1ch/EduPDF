import { useState, useMemo } from 'react';
import { Document, Page } from 'react-pdf';
import { pdfDocumentOptions } from './lib/rasterFallback';
import { Loader2, AlertCircle, ChevronLeft, ChevronRight } from 'lucide-react';
import 'react-pdf/dist/Page/AnnotationLayer.css';
import 'react-pdf/dist/Page/TextLayer.css';

interface PdfPreviewProps {
  originalUrl: string;
  compressedUrl: string;
}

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

  return (
    <div className="flex flex-col w-full h-full">
      <div className="grid grid-cols-2 gap-4 mb-2.5 px-1">
        <div className="flex items-center justify-between">
          <span className="inline-flex items-center gap-1.5 text-xs font-semibold px-2.5 py-1 rounded-full bg-slate-200/80 text-slate-700">
            원본 PDF
          </span>
        </div>
        <div className="flex items-center justify-between">
          <span className="inline-flex items-center gap-1.5 text-xs font-semibold px-2.5 py-1 rounded-full bg-indigo-100 text-indigo-700">
            에듀PDF 최적화 결과
          </span>
        </div>
      </div>

      <div className="flex-1 grid grid-cols-2 gap-4 overflow-hidden bg-slate-100/80 rounded-2xl p-3 border border-slate-200/80">
        {/* Original */}
        <div className="relative flex flex-col items-center overflow-auto custom-scrollbar bg-white rounded-xl shadow-sm border border-slate-200/60 p-2">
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
                width={380}
                renderTextLayer={false}
                renderAnnotationLayer={false}
              />
            </Document>
          )}
        </div>

        {/* Compressed */}
        <div className="relative flex flex-col items-center overflow-auto custom-scrollbar bg-white rounded-xl shadow-sm border border-indigo-200/70 p-2">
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
            <Document
              options={options}
              file={compressedUrl}
              onLoadSuccess={() => setCompLoaded(true)}
              onLoadError={(err) => setCompError(err.message)}
              loading={null}
            >
              <Page
                pageNumber={pageNumber}
                width={380}
                renderTextLayer={false}
                renderAnnotationLayer={false}
              />
            </Document>
          )}
        </div>
      </div>

      {/* Pagination */}
      {numPages && numPages > 1 && (
        <div className="flex justify-center items-center gap-3 mt-3">
          <button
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

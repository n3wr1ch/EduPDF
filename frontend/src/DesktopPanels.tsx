import {
  AlertTriangle,
  ArrowRight,
  Check,
  Eye,
  FolderOpen,
  Loader2,
  RotateCcw,
  Settings2,
} from "lucide-react";
import type { CompressionOutcome, TargetPreset } from "./App";
import type { BatchFileOutcome } from "./lib/batchRunner";

interface SizeProps {
  preset: TargetPreset;
  formatSize: (bytes: number) => string;
}

// Two decimal places can round a file just under the limit up to "5 MB" or "10 MB".
export function displaySize(bytes: number, { preset, formatSize }: SizeProps) {
  if (bytes === preset.limitBytes) return formatSize(bytes);
  if (Math.abs(bytes - preset.limitBytes) < 5000 || Math.abs(bytes - preset.safeBytes) < 5000) {
    return `${bytes.toLocaleString("ko-KR")} B`;
  }
  return formatSize(bytes);
}

export function sizeChange(original: number, saved: number) {
  if (original <= 0 || original === saved) return "변화 없음";
  const percent = (Math.abs(saved - original) / original) * 100;
  const amount =
    percent < 0.05
      ? "0.1% 미만"
      : saved > 0 && saved < original && percent >= 99.95
        ? "99.9% 이상"
        : `${+percent.toFixed(1)}%`;
  return `${amount} ${saved > original ? "증가" : "감소"}`;
}

function safeTarget(preset: TargetPreset) {
  return (
    <span title={`${preset.safeLabel} (${preset.safeBytes.toLocaleString("ko-KR")} B)`}>
      약 {(preset.safeBytes / 1_000_000).toFixed(2)} MB
    </span>
  );
}

export function DesktopCapacity(props: SizeProps & { bytes: number; separate: boolean }) {
  const { bytes, preset, separate, formatSize } = props;
  const limit = preset.limitBytes;
  const scale = Math.max(limit * 1.12, bytes * 1.04);
  const percent = (n: number) => `${(n / scale) * 100}%`;
  const over = bytes >= limit;
  const near = bytes > preset.safeBytes && !over;

  return (
    <div className="desktop-capacity" role="status">
      <div className="capacity-title">
        <span>
          원본 합계 <strong>{displaySize(bytes, props)}</strong>
        </span>
        <b>
          {preset.label} · {preset.mode === "compact" ? "최소 용량" : `${separate ? "총합 " : ""}${preset.limitLabel} 미만`}
        </b>
      </div>
      <div className="capacity-track" aria-hidden="true">
        {over && <span className="excess" style={{ width: percent(bytes) }} />}
        <span style={{ width: percent(Math.min(bytes, limit)) }} />
        <i style={{ left: percent(limit) }} />
      </div>
      <p>
        {over && (
          <strong>
            {bytes === limit
              ? "첨부 기준과 같은 크기입니다."
              : `기준보다 ${formatSize(bytes - limit)} 큽니다.`}{" "}
          </strong>
        )}
        {near && <strong>첨부 기준에 가깝습니다. </strong>}
        {over || near ? (
          <>
            여유를 두고 {separate && "총합 "}
            {safeTarget(preset)}를 목표로 압축합니다.
          </>
        ) : preset.mode === "compact" ? (
          "이미 기준 미만이어도 읽기 좋은 수준에서 용량을 최대한 줄입니다."
        ) : (
          "이미 기준 미만입니다. 화질을 우선해 최적화합니다."
        )}
      </p>
    </div>
  );
}

interface ResultProps extends SizeProps {
  outcome: CompressionOutcome;
  previewBusy: boolean;
  onPreview: (item?: BatchFileOutcome) => void;
  onOpen: (path: string) => void;
  onReset: () => void;
  onEdit: () => void;
}

export function DesktopResult(props: ResultProps) {
  const { outcome, preset, onPreview, onOpen, previewBusy } = props;
  const batch = outcome.kind === "batch" ? outcome.result : null;
  const { original, saved, pages, path } =
    outcome.kind === "single"
      ? {
          original: outcome.result.originalSize,
          saved: outcome.result.compressedSize,
          pages: outcome.result.pageCount,
          path: outcome.result.outputPath,
        }
      : {
          original: outcome.result.totalOriginalSize,
          saved: outcome.result.totalCompressedSize,
          pages: outcome.result.totalPages,
          path: outcome.result.outputDir,
        };
  const over = saved >= preset.limitBytes;
  const needsCheck =
    !over &&
    (saved > preset.safeBytes || (outcome.kind === "single" && !!outcome.result.needsRasterFallback));
  const previewIcon = previewBusy ? <Loader2 className="animate-spin" /> : <Eye />;
  // An in-place save can replace the input. Don't offer to reuse stale file metadata.
  const overwritten =
    !batch &&
    outcome.inputPaths.some(
      (input) => input.replace(/\//g, "\\").toLowerCase() === path.replace(/\//g, "\\").toLowerCase(),
    );
  const count = batch?.items.length ?? 1;
  return (
    <section className={`desktop-result${batch ? " separate" : ""}`} aria-label="변환 결과">
      <div className="result-summary" role="status" data-caution={over || needsCheck}>
        {over || needsCheck ? <AlertTriangle /> : <Check />}
        <div>
          <h2>{count > 1 ? `PDF ${count}개를 저장했습니다` : "PDF를 저장했습니다"}</h2>
          <p>
            {preset.label} · {pages}쪽 ·{" "}
            {batch ? "개별 유지" : outcome.inputPaths.length > 1 ? "하나로 합치기" : "단일 파일"}
          </p>
        </div>
        <strong>
          {batch && "총합 "}
          {preset.limitLabel}
          {over ? " 이상 · 분할 필요" : needsCheck ? " 미만 · 확인 필요" : " 미만 충족"}
        </strong>
      </div>
      {(over || needsCheck || outcome.excludedCount > 0) && (
        <div role="status" className="result-note">
          {over && (
            <p>
              {batch
                ? "여러 번 나눠 첨부하거나 파일 용량을 더 줄여 주세요."
                : "첨부하려면 문서를 나누거나 용량을 더 줄여 주세요."}
            </p>
          )}
          {needsCheck && (
            <p>
              {saved > preset.safeBytes ? (
                <>첨부 기준 미만이지만 여유를 두고 설정한 목표({safeTarget(preset)})를 넘었습니다.</>
              ) : (
                "저장된 PDF의 용량과 화질을 확인해 주세요."
              )}
            </p>
          )}
          {outcome.excludedCount > 0 && (
            <p>불러오지 못한 파일 {outcome.excludedCount}개는 저장에서 제외했습니다.</p>
          )}
        </div>
      )}
      <div className="result-sizes">
        <div>
          원본{batch && " 합계"}
          <strong>{displaySize(original, props)}</strong>
        </div>
        <ArrowRight />
        <div>
          압축 후{batch && " 합계"}
          <strong>{displaySize(saved, props)}</strong>
        </div>
        <b data-reduced={saved < original}>{sizeChange(original, saved)}</b>
      </div>
      <div className="result-files">
        <div className="saved-path">
          <FolderOpen />
          <span title={path}>
            {batch ? "저장 폴더: " : "저장 위치: "}
            {path}
          </span>
          {batch?.usedSubfolder && <strong>원본 보호 · 새 폴더 저장</strong>}
        </div>
        {batch ? (
          <div className="saved-list custom-scrollbar">
            {batch.items.map((item) => (
              <div key={item.outputPath}>
                <div className="result-name">
                  <strong title={item.outputName}>{item.outputName}</strong>
                  <span>
                    {item.pageCount}쪽 · {displaySize(item.originalSize, props)} →{" "}
                    {displaySize(item.compressedSize, props)}
                  </span>
                </div>
                <button
                  type="button"
                  aria-label={`${item.outputName} 품질 비교`}
                  onClick={() => onPreview(item)}
                  disabled={previewBusy}
                >
                  {previewIcon}품질 비교
                </button>
                <button
                  type="button"
                  title="폴더에서 보기"
                  aria-label={`${item.outputName} 폴더에서 보기`}
                  onClick={() => onOpen(item.outputPath)}
                >
                  <FolderOpen />
                </button>
              </div>
            ))}
          </div>
        ) : (
          <p>첨부하기 전에 글씨와 직인이 잘 보이는지 확인하세요.</p>
        )}
      </div>
      <div className="desktop-actions">
        <button type="button" onClick={props.onReset}>
          <RotateCcw />새 작업
        </button>
        {!overwritten && (
          <button type="button" onClick={props.onEdit} disabled={previewBusy}>
            <Settings2 />
            설정 변경
          </button>
        )}
        {!batch && (
          <button type="button" onClick={() => onPreview()} disabled={previewBusy}>
            {previewIcon}품질 비교
          </button>
        )}
        <button type="button" className="save" onClick={() => onOpen(path)}>
          <FolderOpen />
          저장 폴더 열기
        </button>
      </div>
    </section>
  );
}

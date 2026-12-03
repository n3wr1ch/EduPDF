import {
  AlertCircle,
  ArrowRight,
  CheckCircle2,
  Download,
  ExternalLink,
  Loader2,
  RefreshCw,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { updater } from "../wailsjs/go/models";

export type UpdateStatus =
  | "idle"
  | "checking"
  | "up-to-date"
  | "available"
  | "updating"
  | "error";

export interface UpdateProgressState {
  stage: string;
  percent: number;
  downloaded: number;
  total: number;
  speedBps?: number;
  message: string;
}

interface UpdateDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  appVersion: string;
  status: UpdateStatus;
  updateInfo: updater.UpdateInfo | null;
  progress: UpdateProgressState;
  errorMsg: string | null;
  isCompressing: boolean;
  onCheckAgain: () => void;
  onStartUpdate: () => void;
  onOpenReleasePage: (url: string) => void;
}

function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return "0 B";
  const k = 1024;
  const sizes = ["B", "KB", "MB", "GB"];
  const i = Math.floor(Math.log(bytes) / Math.log(k));
  return `${parseFloat((bytes / Math.pow(k, i)).toFixed(2))} ${sizes[i]}`;
}

function formatSpeed(bps?: number): string {
  if (!bps || bps <= 0) return "";
  return `${formatBytes(bps)}/s`;
}

function formatDate(iso: string): string {
  if (!iso) return "";
  const parsed = new Date(iso);
  if (Number.isNaN(parsed.getTime())) return iso.slice(0, 10);
  return parsed.toISOString().slice(0, 10);
}

export function UpdateDialog({
  open,
  onOpenChange,
  appVersion,
  status,
  updateInfo,
  progress,
  errorMsg,
  isCompressing,
  onCheckAgain,
  onStartUpdate,
  onOpenReleasePage,
}: UpdateDialogProps) {
  const displayVersion = appVersion || updateInfo?.currentVersion || "1.0.0";
  const releaseUrl =
    updateInfo?.releaseUrl || "https://github.com/n3wr1ch/EduPDF/releases/latest";

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (status !== "updating") {
          onOpenChange(next);
        }
      }}
    >
      <DialogContent
        showCloseButton={status !== "updating"}
        className="sm:max-w-md rounded-2xl p-6"
      >
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2 text-base font-bold text-slate-900">
            에듀PDF 업데이트
            <span className="px-2 py-0.5 rounded-full text-[11px] font-semibold bg-slate-100 text-slate-600 tabular-nums">
              현재 v{displayVersion}
            </span>
          </DialogTitle>
          <DialogDescription className="text-xs text-slate-500">
            GitHub 공식 릴리스에서 최신 버전을 확인하고 안전하게 교체합니다.
          </DialogDescription>
        </DialogHeader>

        {status === "checking" && (
          <div className="py-8 flex flex-col items-center text-center">
            <div className="w-12 h-12 rounded-2xl bg-indigo-50 border border-indigo-100 flex items-center justify-center mb-3">
              <Loader2 className="w-6 h-6 animate-spin text-indigo-600" />
            </div>
            <p className="text-sm font-semibold text-slate-800">
              최신 버전을 확인하는 중...
            </p>
            <p className="text-xs text-slate-400 mt-1">잠시만 기다려 주세요</p>
          </div>
        )}

        {status === "up-to-date" && (
          <div className="py-4 flex flex-col items-center text-center">
            <div className="w-12 h-12 rounded-2xl bg-emerald-50 border border-emerald-200 text-emerald-600 flex items-center justify-center mb-3">
              <CheckCircle2 className="w-6 h-6" />
            </div>
            <p className="text-sm font-bold text-slate-900">
              현재 최신 버전(v{displayVersion})을 사용 중입니다.
            </p>
            <p className="text-xs text-slate-500 mt-1 mb-5">
              새로운 버전이 출시되면 앱 시작 시 자동으로 알려드립니다.
            </p>
            <div className="w-full flex gap-2">
              <Button
                variant="outline"
                className="flex-1 h-10 rounded-xl gap-1.5 text-xs font-semibold"
                onClick={onCheckAgain}
              >
                <RefreshCw className="w-3.5 h-3.5" />
                다시 확인
              </Button>
              <Button
                className="flex-1 h-10 rounded-xl text-xs font-semibold"
                onClick={() => onOpenChange(false)}
              >
                닫기
              </Button>
            </div>
          </div>
        )}

        {status === "available" && updateInfo && (
          <div className="flex flex-col gap-4 pt-1">
            <div className="flex items-center justify-between p-3.5 rounded-xl bg-indigo-50/70 border border-indigo-200/70">
              <div className="flex items-center gap-2 text-xs font-bold tabular-nums">
                <span className="text-slate-500">v{updateInfo.currentVersion}</span>
                <ArrowRight className="w-3.5 h-3.5 text-indigo-500" />
                <span className="text-indigo-700 text-sm">
                  v{updateInfo.latestVersion}
                </span>
              </div>
              <div className="text-[11px] text-slate-500 tabular-nums">
                {updateInfo.assetSize > 0 && formatBytes(updateInfo.assetSize)}
                {updateInfo.assetSize > 0 && updateInfo.publishedAt && " · "}
                {updateInfo.publishedAt && formatDate(updateInfo.publishedAt)}
              </div>
            </div>

            <div>
              <p className="text-[11px] font-semibold text-slate-500 mb-1.5">
                릴리스 노트
              </p>
              <div className="max-h-44 overflow-y-auto rounded-xl border border-slate-200 bg-slate-50/70 p-3 text-xs text-slate-700 whitespace-pre-wrap leading-relaxed custom-scrollbar">
                {updateInfo.releaseNotes ||
                  `${updateInfo.releaseName || `v${updateInfo.latestVersion}`} 안정화 및 개선 업데이트`}
              </div>
            </div>

            <p
              className={`text-[11px] ${
                isCompressing ? "text-amber-600 font-semibold" : "text-slate-500"
              }`}
            >
              {isCompressing
                ? "현재 PDF 변환이 진행 중입니다. 변환이 끝난 뒤 업데이트할 수 있습니다."
                : "업데이트 적용 시 실행 파일을 검증한 뒤 앱이 자동으로 재시작됩니다."}
            </p>

            <div className="flex flex-col gap-2">
              <Button
                className="w-full h-11 rounded-xl bg-gradient-to-r from-indigo-600 to-violet-600 hover:from-indigo-700 hover:to-violet-700 text-white shadow-md shadow-indigo-500/20 font-semibold gap-2"
                disabled={isCompressing}
                onClick={onStartUpdate}
              >
                <Download className="w-4 h-4" />
                지금 업데이트 및 재시작
              </Button>
              <div className="flex gap-2">
                <Button
                  variant="outline"
                  className="flex-1 h-9 rounded-xl text-xs font-medium gap-1.5"
                  onClick={() => onOpenReleasePage(releaseUrl)}
                >
                  <ExternalLink className="w-3.5 h-3.5" />
                  릴리스 페이지
                </Button>
                <Button
                  variant="ghost"
                  className="flex-1 h-9 rounded-xl text-xs font-medium text-slate-500"
                  onClick={() => onOpenChange(false)}
                >
                  나중에
                </Button>
              </div>
            </div>
          </div>
        )}

        {status === "updating" && (() => {
          const pct = Math.min(100, Math.max(0, progress.percent || 0));
          const isIndeterminate =
            progress.stage === "connecting" ||
            (progress.stage === "downloading" && progress.total <= 0 && progress.downloaded === 0);
          const speedText =
            progress.stage === "downloading" ? formatSpeed(progress.speedBps) : "";

          return (
            <div className="py-6 flex flex-col items-center text-center">
              <div className="w-12 h-12 rounded-2xl bg-indigo-50 border border-indigo-100 flex items-center justify-center mb-3">
                <Loader2 className="w-6 h-6 animate-spin text-indigo-600" />
              </div>
              <p className="text-2xl font-extrabold text-slate-900 tabular-nums">
                {isIndeterminate ? "연결 중..." : `${pct}%`}
              </p>
              <p className="text-xs font-medium text-slate-600 mt-1 mb-4">
                {progress.message || "업데이트를 준비하는 중..."}
              </p>
              <div className="w-full h-2.5 rounded-full bg-slate-200/80 overflow-hidden">
                {isIndeterminate ? (
                  <div className="h-full w-2/5 rounded-full bg-gradient-to-r from-indigo-500 via-violet-500 to-indigo-500 animate-pulse" />
                ) : (
                  <div
                    className="h-full rounded-full bg-gradient-to-r from-indigo-600 to-violet-600 transition-[width] duration-150 ease-out"
                    style={{ width: `${pct}%` }}
                  />
                )}
              </div>
              <div className="mt-2.5 min-h-[1rem] text-[11px] text-slate-500 tabular-nums">
                {progress.total > 0 ? (
                  <span>
                    {formatBytes(progress.downloaded)} / {formatBytes(progress.total)}
                    {speedText ? ` · ${speedText}` : ""}
                  </span>
                ) : progress.downloaded > 0 ? (
                  <span>
                    {formatBytes(progress.downloaded)} 내려받음
                    {speedText ? ` · ${speedText}` : ""}
                  </span>
                ) : null}
              </div>
              {(progress.stage === "connecting" || progress.stage === "applying") && (
                <p className="text-[11px] text-slate-400 mt-1.5">
                  네트워크 또는 보안 프로그램 검사로 잠시 대기할 수 있습니다
                </p>
              )}
            </div>
          );
        })()}

        {status === "error" && (
          <div className="py-2 flex flex-col gap-4">
            <div className="p-3.5 rounded-xl bg-red-50 border border-red-200 text-red-700 flex items-start gap-2.5 text-xs leading-relaxed">
              <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
              <span className="break-words">
                {errorMsg || "업데이트 확인 또는 적용 중 오류가 발생했습니다."}
              </span>
            </div>
            <div className="flex gap-2">
              <Button
                variant="outline"
                className="flex-1 h-10 rounded-xl text-xs font-semibold gap-1.5"
                onClick={onCheckAgain}
              >
                <RefreshCw className="w-3.5 h-3.5" />
                다시 시도
              </Button>
              <Button
                className="flex-1 h-10 rounded-xl text-xs font-semibold gap-1.5 bg-indigo-600 hover:bg-indigo-700 text-white"
                onClick={() => onOpenReleasePage(releaseUrl)}
              >
                <ExternalLink className="w-3.5 h-3.5" />
                브라우저에서 직접 다운로드
              </Button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

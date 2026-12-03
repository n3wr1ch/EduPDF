package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"edufine-10mb/internal/pdfcomp"
	"edufine-10mb/internal/updater"
)

// PreviewResponse holds preview URLs and compression statistics.
type PreviewResponse struct {
	OrigURL             string `json:"origUrl"`
	CompURL             string `json:"compUrl"`
	OrigSize            int64  `json:"origSize"`
	CompSize            int64  `json:"compSize"`
	TargetBytes         int64  `json:"targetBytes"`
	PageCount           int    `json:"pageCount"`
	Passes              int    `json:"passes"`
	UsedDPI             int    `json:"usedDPI"`
	UsedQuality         int    `json:"usedQuality"`
	NeedsRasterFallback bool   `json:"needsRasterFallback"`
}

// ProgressEvent is emitted to the frontend during compression.
type ProgressEvent struct {
	Percent int    `json:"percent"`
	Message string `json:"message"`
}

// App exposes PDF compression and file management methods to the Wails frontend.
type App struct {
	ctx               context.Context
	version           string
	mu                sync.Mutex
	tokens            map[string]string
	tempDirs          []string
	updateMu          sync.Mutex
	latestUpdate      *updater.UpdateInfo
	isUpdating        bool
	pendingRestartExe string
}

// NewApp creates a new App instance.
func NewApp(version string) *App {
	v := updater.NormalizeVersion(version)
	if v == "" {
		v = "1.0.0"
	}
	return &App{
		version: v,
		tokens:  make(map[string]string),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go updater.CleanupOldBinaryWithRetry("")
}

func (a *App) shutdown(_ context.Context) {
	a.mu.Lock()
	dirs := append([]string(nil), a.tempDirs...)
	a.tempDirs = nil
	a.tokens = make(map[string]string)
	a.mu.Unlock()

	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func (a *App) newTempDir(prefix string) (string, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.tempDirs = append(a.tempDirs, dir)
	a.mu.Unlock()
	return dir, nil
}

func (a *App) registerPDFToken(filePath string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])

	a.mu.Lock()
	a.tokens[token] = filePath
	a.mu.Unlock()

	return "/api/pdf/" + token
}

func (a *App) assetHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/pdf/") {
			http.NotFound(w, r)
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/pdf/"))

		a.mu.Lock()
		filePath, ok := a.tokens[token]
		a.mu.Unlock()
		if !ok || filePath == "" {
			http.NotFound(w, r)
			return
		}

		f, err := os.Open(filePath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()

		st, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, filepath.Base(filePath), st.ModTime(), f)
	})
}

// InspectFiles filters dropped/selected paths for valid PDFs or supported images and returns their metadata.
func (a *App) InspectFiles(paths []string) ([]pdfcomp.PDFFileInfo, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("추가할 파일이 없습니다")
	}

	infos := make([]pdfcomp.PDFFileInfo, 0, len(paths))
	var skipped int
	for _, p := range paths {
		if !pdfcomp.IsSupportedInputFile(p) {
			skipped++
			continue
		}
		info, err := pdfcomp.InspectFile(p)
		if err != nil {
			skipped++
			continue
		}
		infos = append(infos, info)
	}

	if len(infos) == 0 && skipped > 0 {
		return nil, fmt.Errorf("유효한 PDF 또는 이미지(JPG·PNG·WebP·BMP·TIFF) 파일만 추가할 수 있습니다")
	}
	return infos, nil
}

// SelectPDFFiles opens a native multi-file dialog for selecting PDF or image files.
func (a *App) SelectPDFFiles() ([]pdfcomp.PDFFileInfo, error) {
	paths, err := runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "PDF 또는 이미지 파일 선택 (여러 개 선택 가능)",
		Filters: []runtime.FileFilter{
			{
				DisplayName: "지원 파일 (PDF, 이미지)",
				Pattern:     "*.pdf;*.jpg;*.jpeg;*.png;*.webp;*.bmp;*.tif;*.tiff;*.gif",
			},
			{
				DisplayName: "PDF 파일 (*.pdf)",
				Pattern:     "*.pdf",
			},
			{
				DisplayName: "이미지 파일 (*.jpg, *.png, *.webp, *.bmp, *.tif)",
				Pattern:     "*.jpg;*.jpeg;*.png;*.webp;*.bmp;*.tif;*.tiff;*.gif",
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("파일 선택 대화상자 오류: %w", err)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	return a.InspectFiles(paths)
}

// SelectSavePath opens a native save dialog for the compressed PDF output.
func (a *App) SelectSavePath(defaultName string) (string, error) {
	if strings.TrimSpace(defaultName) == "" {
		defaultName = "에듀PDF_최적화.pdf"
	}
	selected, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		Title:           "에듀파인용 PDF 저장 위치",
		DefaultFilename: defaultName,
		Filters: []runtime.FileFilter{
			{
				DisplayName: "PDF 파일 (*.pdf)",
				Pattern:     "*.pdf",
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("저장 위치 선택 오류: %w", err)
	}
	if selected != "" && !strings.EqualFold(filepath.Ext(selected), ".pdf") {
		selected += ".pdf"
	}
	return selected, nil
}

// CompressAndMerge merges and optimizes inputPaths under targetBytes (defaults to 9.5 MB when <= 0).
func (a *App) CompressAndMerge(inputPaths []string, outputPath string, targetBytes int64) (*pdfcomp.CompressResult, error) {
	return pdfcomp.CompressAndMergeWithTarget(inputPaths, outputPath, targetBytes, func(percent int, message string) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "compress-progress", ProgressEvent{
				Percent: percent,
				Message: message,
			})
		}
	})
}

func (a *App) resolveOriginalPreviewPath(inputPaths []string) (string, int64, error) {
	var origSize int64
	for _, p := range inputPaths {
		st, err := os.Stat(p)
		if err != nil {
			return "", 0, fmt.Errorf("원본 파일을 찾을 수 없습니다 (%s): %w", p, err)
		}
		origSize += st.Size()
	}

	if len(inputPaths) == 1 && !pdfcomp.IsSupportedImageExt(inputPaths[0]) {
		return inputPaths[0], origSize, nil
	}

	dir, err := a.newTempDir("edupdf-orig-*")
	if err != nil {
		return "", 0, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}
	mergedOrig := filepath.Join(dir, "merged_orig.pdf")
	if err := pdfcomp.MergeFiles(inputPaths, mergedOrig); err != nil {
		return "", 0, fmt.Errorf("미리보기 원본 병합 실패: %w", err)
	}
	return mergedOrig, origSize, nil
}

// CreatePreview compresses to temp files and returns preview URLs and compression stats.
func (a *App) CreatePreview(inputPaths []string, targetBytes int64) (*PreviewResponse, error) {
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("미리보기할 PDF 파일이 없습니다")
	}

	origPath, _, err := a.resolveOriginalPreviewPath(inputPaths)
	if err != nil {
		return nil, err
	}

	dir, err := a.newTempDir("edupdf-preview-*")
	if err != nil {
		return nil, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}

	compPath := filepath.Join(dir, "preview_compressed.pdf")
	res, err := pdfcomp.CompressAndMergeWithTarget(inputPaths, compPath, targetBytes, func(percent int, message string) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "compress-progress", ProgressEvent{
				Percent: percent,
				Message: message,
			})
		}
	})
	if err != nil {
		return nil, err
	}

	return &PreviewResponse{
		OrigURL:             a.registerPDFToken(origPath),
		CompURL:             a.registerPDFToken(compPath),
		OrigSize:            res.OriginalSize,
		CompSize:            res.CompressedSize,
		TargetBytes:         res.TargetBytes,
		PageCount:           res.PageCount,
		Passes:              res.Passes,
		UsedDPI:             res.UsedDPI,
		UsedQuality:         res.UsedQuality,
		NeedsRasterFallback: res.NeedsRasterFallback,
	}, nil
}

// CreatePreviewFromSaved compares inputPaths against an already saved output PDF without re-compressing.
func (a *App) CreatePreviewFromSaved(inputPaths []string, savedOutputPath string, targetBytes int64) (*PreviewResponse, error) {
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("원본 PDF 파일이 없습니다")
	}
	if strings.TrimSpace(savedOutputPath) == "" {
		return nil, fmt.Errorf("저장된 PDF 경로가 비어 있습니다")
	}

	origPath, origSize, err := a.resolveOriginalPreviewPath(inputPaths)
	if err != nil {
		return nil, err
	}

	info, err := pdfcomp.InspectFile(savedOutputPath)
	if err != nil {
		return nil, fmt.Errorf("저장된 PDF 확인 실패: %w", err)
	}

	resolvedTarget := pdfcomp.ResolveTargetBytes(targetBytes)

	return &PreviewResponse{
		OrigURL:             a.registerPDFToken(origPath),
		CompURL:             a.registerPDFToken(savedOutputPath),
		OrigSize:            origSize,
		CompSize:            info.Size,
		TargetBytes:         resolvedTarget,
		PageCount:           info.PageCount,
		Passes:              0,
		UsedDPI:             0,
		UsedQuality:         0,
		NeedsRasterFallback: info.Size > resolvedTarget,
	}, nil
}

// PrepareMergedForRaster merges inputPaths (if >1) into a temporary PDF and returns its stream URL.
func (a *App) PrepareMergedForRaster(inputPaths []string) (string, error) {
	if len(inputPaths) == 0 {
		return "", fmt.Errorf("변환할 PDF 파일이 없습니다")
	}
	if len(inputPaths) == 1 && !pdfcomp.IsSupportedImageExt(inputPaths[0]) {
		return a.registerPDFToken(inputPaths[0]), nil
	}
	dir, err := a.newTempDir("edupdf-raster-src-*")
	if err != nil {
		return "", fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}
	mergedPath := filepath.Join(dir, "merged.pdf")
	if err := pdfcomp.MergeFiles(inputPaths, mergedPath); err != nil {
		return "", fmt.Errorf("PDF 병합 실패: %w", err)
	}
	return a.registerPDFToken(mergedPath), nil
}

// SaveRasterizedPDF builds a PDF from WebView-rendered JPEG pages.
func (a *App) SaveRasterizedPDF(jpegBase64Pages []string, outputPath string, originalSize int64, targetBytes int64) (*pdfcomp.CompressResult, error) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "compress-progress", ProgressEvent{
			Percent: 90,
			Message: "고강도 변환 페이지를 PDF로 조립 중...",
		})
	}
	res, err := pdfcomp.BuildPDFFromJPEGs(jpegBase64Pages, outputPath, originalSize)
	if err != nil {
		return nil, err
	}
	res.TargetBytes = pdfcomp.ResolveTargetBytes(targetBytes)
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "compress-progress", ProgressEvent{
			Percent: 100,
			Message: "에듀파인 최적화 완료",
		})
	}
	return res, nil
}

// OpenOutputFolder opens Windows Explorer highlighting the generated output file.
func (a *App) OpenOutputFolder(filePath string) error {
	cleaned := filepath.Clean(filePath)
	if _, err := os.Stat(cleaned); err == nil {
		return exec.Command("explorer.exe", "/select,"+cleaned).Start()
	}
	dir := filepath.Dir(cleaned)
	return exec.Command("explorer.exe", dir).Start()
}

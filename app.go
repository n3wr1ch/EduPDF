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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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

// Each document stream belongs to one operation, including tokens for user files.
type documentScope struct {
	dir          string
	tokens       []string
	candidateSeq uint64 // source snapshot associated with a prepared raster token
}

type inputSnapshot struct {
	dir           string
	inputs        []string
	snappedInputs []string
}

type goCandidate struct {
	inputSnapshot
	result *pdfcomp.CompressResult
	plan   *pdfcomp.RasterPagePlan
	seq    uint64
}

// SelectiveRasterResult reports whether the selected pages already fit the target.
type SelectiveRasterResult struct {
	Saved  bool                    `json:"saved"`
	Result *pdfcomp.CompressResult `json:"result,omitempty"`
	Reason string                  `json:"reason"`
}

type BatchOutputPlan struct {
	OutputDir     string   `json:"outputDir"`
	OutputPaths   []string `json:"outputPaths"`
	UsedSubfolder bool     `json:"usedSubfolder"`
}

type savedComparison struct {
	inputSnapshot
	output       string
	replacements map[string]string
	backupErr    error
}

// App exposes PDF compression and file management methods to the Wails frontend.
type App struct {
	ctx                 context.Context
	version             string
	mu                  sync.RWMutex
	tokens              map[string]string
	workMu              sync.Mutex // serializes document creation, replacement and cleanup
	preview             documentScope
	raster              documentScope
	pendingGoCandidates map[string]goCandidate
	candidateSeq        uint64
	saved               savedComparison
	updateMu            sync.Mutex
	latestUpdate        *updater.UpdateInfo
	isUpdating          bool
	pendingRestartExe   string
}

// NewApp creates a new App instance.
func NewApp(version string) *App {
	v := updater.NormalizeVersion(version)
	if v == "" {
		v = "1.0.0"
	}
	return &App{
		version:             v,
		tokens:              make(map[string]string),
		pendingGoCandidates: make(map[string]goCandidate),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go updater.CleanupOldBinaryWithRetry("")
	go removeStaleTempDirs(os.TempDir(), time.Now().Add(-24*time.Hour))
}

// Match only directories created by EduPDF's MkdirTemp calls.
var ownedTempName = regexp.MustCompile(`^edupdf-(?:(?:preview|orig|candidate|raster-src|raster|imgprep|comparison)-)?[0-9]+$`)

func newOwnedTempDir(pattern string) (string, error) {
	return pdfcomp.NewOwnedTempDir(pattern)
}

func tempOwnerActive(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, pdfcomp.TempOwnerMarker))
	if err != nil {
		// Older versions have no marker. Leave inaccessible directories alone.
		return !os.IsNotExist(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return err == nil && pid > 0 && processAlive(pid)
}

func removeStaleTempDirs(root string, cutoff time.Time) {
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if !entry.IsDir() || !ownedTempName.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) && !tempOwnerActive(dir) {
			_ = os.RemoveAll(dir)
		}
	}
}

func (a *App) shutdown(_ context.Context) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.clearScope(&a.preview)
	a.clearScope(&a.raster)
	for path := range a.pendingGoCandidates {
		a.discardCandidate(path)
	}
	if a.saved.dir != "" {
		_ = os.RemoveAll(a.saved.dir)
	}
	a.saved = savedComparison{}
}

func (a *App) clearScope(scope *documentScope) {
	a.mu.Lock()
	for _, token := range scope.tokens {
		delete(a.tokens, token)
	}
	a.mu.Unlock()
	if scope.dir != "" {
		_ = os.RemoveAll(scope.dir)
	}
	*scope = documentScope{}
}

func (scope *documentScope) ensureDir(prefix string) (string, error) {
	if scope.dir != "" {
		return scope.dir, nil
	}
	dir, err := newOwnedTempDir(prefix)
	if err == nil {
		scope.dir = dir
	}
	return dir, err
}

func (a *App) CleanupPreview() {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.clearScope(&a.preview)
}

func (a *App) registerPDFToken(scope *documentScope, filePath string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])

	a.mu.Lock()
	a.tokens[token] = filePath
	scope.tokens = append(scope.tokens, token)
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

		// Windows cannot remove an open PDF. Let in-flight reads finish before revoking its scope.
		a.mu.RLock()
		defer a.mu.RUnlock()
		filePath, ok := a.tokens[token]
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

type ExcludedFile struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type FileInspection struct {
	Files    []pdfcomp.PDFFileInfo `json:"files"`
	Warnings []string              `json:"warnings"`
	Excluded []ExcludedFile        `json:"excluded,omitempty"`
}

func (r *FileInspection) exclude(path, message string) {
	r.Warnings = append(r.Warnings, message)
	r.Excluded = append(r.Excluded, ExcludedFile{Path: filepath.Clean(path), Message: message})
}

// InspectFiles returns the metadata for valid PDFs and images.
func (a *App) InspectFiles(paths []string) ([]pdfcomp.PDFFileInfo, error) {
	result, err := a.InspectFilesWithWarnings(paths)
	if err != nil {
		return nil, err
	}
	return result.Files, nil
}

// InspectFilesWithWarnings also explains why individual paths were excluded.
func (a *App) InspectFilesWithWarnings(paths []string) (*FileInspection, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("추가할 파일이 없습니다")
	}

	result := &FileInspection{Files: make([]pdfcomp.PDFFileInfo, 0, len(paths)), Warnings: []string{}}
	var firstErr error
	for _, p := range paths {
		if !pdfcomp.IsSupportedInputFile(p) {
			result.exclude(p, fmt.Sprintf("지원하지 않는 파일 형식입니다 (%s)", filepath.Base(p)))
			continue
		}
		info, err := pdfcomp.InspectFile(p)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			result.exclude(p, err.Error())
			continue
		}
		result.Files = append(result.Files, info)
	}

	if len(result.Files) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("유효한 PDF 또는 이미지(JPG·PNG·WebP·BMP·TIFF·GIF) 파일만 추가할 수 있습니다")
	}
	return result, nil
}

// SelectPDFFiles opens a native multi-file dialog for selecting PDF or image files.
func (a *App) SelectPDFFiles() ([]pdfcomp.PDFFileInfo, error) {
	result, err := a.SelectPDFFilesWithWarnings()
	if err != nil || result == nil {
		return nil, err
	}
	return result.Files, nil
}

// SelectPDFFilesWithWarnings preserves exclusions for the file picker as well as drops.
func (a *App) SelectPDFFilesWithWarnings() (*FileInspection, error) {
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
				DisplayName: "이미지 파일 (*.jpg, *.png, *.webp, *.bmp, *.tif, *.tiff, *.gif)",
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
	return a.InspectFilesWithWarnings(paths)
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

func (a *App) SelectSaveDirectory() (string, error) {
	selected, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "개별 PDF 저장 폴더 선택",
	})
	if err != nil {
		return "", fmt.Errorf("저장 폴더 선택 오류: %w", err)
	}
	return selected, nil
}

const batchOutputSubfolderBase = "에듀PDF_최적화"

func sanitizeBatchOutputNames(outputNames []string) ([]string, error) {
	if len(outputNames) == 0 {
		return nil, fmt.Errorf("저장할 파일 이름이 없습니다")
	}
	used := make(map[string]struct{}, len(outputNames))
	result := make([]string, len(outputNames))
	for i, raw := range outputNames {
		name := strings.TrimSpace(raw)
		if name == "" || name == "." || name == ".." ||
			strings.ContainsAny(name, `/\`) ||
			strings.ContainsRune(name, '\x00') ||
			filepath.VolumeName(name) != "" ||
			filepath.Base(name) != name ||
			strings.EqualFold(name, ".pdf") {
			return nil, fmt.Errorf("올바르지 않은 출력 파일 이름입니다: %q", raw)
		}
		if !strings.EqualFold(filepath.Ext(name), ".pdf") {
			name += ".pdf"
		}
		key := strings.ToLower(name)
		if _, exists := used[key]; exists {
			ext := filepath.Ext(name)
			stem := strings.TrimSuffix(name, ext)
			for n := 2; ; n++ {
				candidate := fmt.Sprintf("%s (%d)%s", stem, n, ext)
				candKey := strings.ToLower(candidate)
				if _, taken := used[candKey]; !taken {
					name = candidate
					key = candKey
					break
				}
			}
		}
		used[key] = struct{}{}
		result[i] = name
	}
	return result, nil
}

func sameCleanedPath(a, b string) bool {
	if os.PathSeparator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func hasBatchOutputCollision(cleanDir string, inputPaths []string, names []string) bool {
	dirInfo, dirErr := os.Stat(cleanDir)
	type inputEntry struct {
		cleanPath string
		base      string
		dirInfo   os.FileInfo
	}
	inputs := make([]inputEntry, 0, len(inputPaths))
	for _, p := range inputPaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		cp := filepath.Clean(p)
		var inDirInfo os.FileInfo
		if dirErr == nil {
			inDirInfo, _ = os.Stat(filepath.Dir(cp))
		}
		inputs = append(inputs, inputEntry{
			cleanPath: cp,
			base:      filepath.Base(cp),
			dirInfo:   inDirInfo,
		})
	}
	for _, name := range names {
		cand := filepath.Join(cleanDir, name)
		for _, in := range inputs {
			if sameCleanedPath(cand, in.cleanPath) {
				return true
			}
			if dirErr == nil && in.dirInfo != nil && os.SameFile(dirInfo, in.dirInfo) && sameCleanedPath(name, in.base) {
				return true
			}
		}
		if _, err := os.Stat(cand); err == nil {
			return true
		}
	}
	return false
}

func chooseBatchSubfolder(cleanDir string) (string, error) {
	for n := 1; ; n++ {
		name := batchOutputSubfolderBase
		if n > 1 {
			name = fmt.Sprintf("%s (%d)", batchOutputSubfolderBase, n)
		}
		candidate := filepath.Join(cleanDir, name)
		_, err := os.Stat(candidate)
		if os.IsNotExist(err) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("출력 폴더 확인 실패: %w", err)
		}
	}
}

func (a *App) PrepareBatchOutputDir(dir string, inputPaths []string, outputNames []string) (*BatchOutputPlan, error) {
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir == "" {
		return nil, fmt.Errorf("저장 폴더 경로가 비어 있습니다")
	}
	names, err := sanitizeBatchOutputNames(outputNames)
	if err != nil {
		return nil, err
	}
	cleanDir := filepath.Clean(trimmedDir)
	st, err := os.Stat(cleanDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("저장 폴더 확인 실패: %w", err)
		}
		if err := os.MkdirAll(cleanDir, 0755); err != nil {
			return nil, fmt.Errorf("저장 폴더 생성 실패: %w", err)
		}
	} else if !st.IsDir() {
		return nil, fmt.Errorf("저장 위치가 폴더가 아닙니다: %s", cleanDir)
	}

	targetDir := cleanDir
	usedSubfolder := false
	if hasBatchOutputCollision(cleanDir, inputPaths, names) {
		subDir, err := chooseBatchSubfolder(cleanDir)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(subDir, 0755); err != nil {
			return nil, fmt.Errorf("출력 하위 폴더 생성 실패: %w", err)
		}
		targetDir = subDir
		usedSubfolder = true
	}

	outputPaths := make([]string, len(names))
	for i, name := range names {
		outputPaths[i] = filepath.Join(targetDir, name)
	}
	return &BatchOutputPlan{
		OutputDir:     targetDir,
		OutputPaths:   outputPaths,
		UsedSubfolder: usedSubfolder,
	}, nil
}

// CompressAndMerge merges and optimizes inputPaths under targetBytes (defaults to 9.5 MB when <= 0).
func (a *App) CompressAndMerge(inputPaths []string, outputPath string, targetBytes int64) (*pdfcomp.CompressResult, error) {
	if strings.TrimSpace(outputPath) == "" {
		return nil, fmt.Errorf("저장 경로가 비어 있습니다")
	}
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("입력 PDF 파일이 없습니다")
	}
	a.workMu.Lock()
	defer a.workMu.Unlock()
	path := filepath.Clean(outputPath)
	a.discardCandidate(path)
	dir, err := newOwnedTempDir("edupdf-candidate-*")
	if err != nil {
		return nil, err
	}
	keepPending := false
	defer func() {
		if !keepPending && dir != a.saved.dir {
			_ = os.RemoveAll(dir)
		}
	}()
	inputs := cleanInputPaths(inputPaths)
	snappedInputs := make([]string, len(inputs))
	for i, p := range inputPaths {
		snappedInputs[i] = filepath.Join(dir, "inputs", fmt.Sprintf("%04d", i), filepath.Base(p))
		if err := pdfcomp.CopyFileAtomic(p, snappedInputs[i]); err != nil {
			return nil, fmt.Errorf("입력 파일 복사 실패 (%s): %w", p, err)
		}
	}
	result, err := pdfcomp.CompressAndMergeWithTarget(snappedInputs, filepath.Join(dir, "native.pdf"), targetBytes, a.reportProgress)
	if err != nil {
		return nil, err
	}
	snapshot := inputSnapshot{dir: dir, inputs: inputs, snappedInputs: snappedInputs}
	if result.NeedsRasterFallback {
		a.candidateSeq++
		a.pendingGoCandidates[path] = goCandidate{
			inputSnapshot: snapshot, result: result, seq: a.candidateSeq,
		}
		keepPending = true
		pending := *result
		pending.OutputPath = path
		return &pending, nil
	}
	return a.saveCandidate(result, path, snapshot, result.TargetBytes)
}

func cleanInputPaths(paths []string) []string {
	cleaned := make([]string, len(paths))
	for i, path := range paths {
		cleaned[i] = filepath.Clean(path)
	}
	return cleaned
}

func (a *App) discardCandidate(path string) {
	if c, ok := a.pendingGoCandidates[path]; ok {
		if c.dir != a.saved.dir {
			_ = os.RemoveAll(c.dir)
		}
		delete(a.pendingGoCandidates, path)
	}
}

// DiscardGoCandidate cancels a fallback without replacing the user's destination.
func (a *App) DiscardGoCandidate(outputPath string) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.discardCandidate(filepath.Clean(outputPath))
	a.clearScope(&a.raster)
}

func (a *App) CommitGoCandidate(outputPath string) (*pdfcomp.CompressResult, error) {
	if strings.TrimSpace(outputPath) == "" {
		return nil, fmt.Errorf("저장 경로가 비어 있습니다")
	}
	a.workMu.Lock()
	defer a.workMu.Unlock()
	path := filepath.Clean(outputPath)
	candidate, ok := a.pendingGoCandidates[path]
	if !ok {
		return nil, fmt.Errorf("저장할 압축 후보가 없거나 이미 만료되었습니다")
	}
	result, err := a.saveCandidate(candidate.result, path, candidate.inputSnapshot, candidate.result.TargetBytes)
	if err != nil {
		return nil, err
	}
	if a.raster.candidateSeq == candidate.seq {
		a.clearScope(&a.raster)
	}
	a.discardCandidate(path)
	return result, nil
}

// Prefer the compression snapshot. Without one, back up inputs that the output replaces.
func originalForComparison(path string, snapshot inputSnapshot) (savedComparison, error) {
	saved := savedComparison{inputSnapshot: snapshot, output: path}
	if len(snapshot.snappedInputs) > 0 {
		saved.replacements = make(map[string]string, len(snapshot.inputs))
		for i, input := range snapshot.inputs {
			saved.replacements[input] = snapshot.snappedInputs[i]
		}
		return saved, nil
	}
	dst, err := os.Stat(path)
	if os.IsNotExist(err) {
		return saved, nil
	}
	if err != nil {
		return saved, err
	}
	var backup string
	for _, input := range snapshot.inputs {
		src, err := os.Stat(input)
		if err != nil {
			continue
		}
		if !os.SameFile(src, dst) {
			continue
		}
		if saved.dir == "" {
			dir, err := newOwnedTempDir("edupdf-comparison-*")
			if err != nil {
				return saved, err
			}
			saved.dir = dir
			saved.replacements = make(map[string]string)
			backup = filepath.Join(dir, "original"+filepath.Ext(input))
			if err := pdfcomp.CopyFileAtomic(input, backup); err != nil {
				return saved, err
			}
		}
		saved.replacements[input] = backup
	}
	return saved, nil
}

func (a *App) saveCandidate(result *pdfcomp.CompressResult, path string, snapshot inputSnapshot, target int64) (*pdfcomp.CompressResult, error) {
	saved, backupErr := originalForComparison(path, snapshot)
	if backupErr != nil {
		if saved.dir != "" {
			_ = os.RemoveAll(saved.dir)
		}
		saved = savedComparison{output: path, backupErr: backupErr}
	}
	if err := pdfcomp.CopyFileAtomic(result.OutputPath, path); err != nil {
		if saved.dir != "" && saved.dir != snapshot.dir {
			_ = os.RemoveAll(saved.dir)
		}
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if len(snapshot.snappedInputs) > 0 {
		_ = os.Remove(filepath.Join(snapshot.dir, "native.pdf"))
		_ = os.Remove(filepath.Join(snapshot.dir, "selective.pdf"))
	}
	if a.saved.dir != "" {
		a.mu.Lock() // Wait for any original-preview response streaming the previous snapshot.
		_ = os.RemoveAll(a.saved.dir)
		a.mu.Unlock()
	}
	a.saved = saved
	result.OutputPath = path
	result.CompressedSize = st.Size()
	result.TargetBytes = target
	result.NeedsRasterFallback = st.Size() > target
	return result, nil
}

func (a *App) reportProgress(percent int, message string) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "compress-progress", ProgressEvent{
			Percent: percent,
			Message: message,
		})
	}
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

	dir, err := a.preview.ensureDir("edupdf-preview-*")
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
func (a *App) CreatePreview(inputPaths []string, targetBytes int64) (response *PreviewResponse, err error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.clearScope(&a.preview)
	defer func() {
		if err != nil {
			a.clearScope(&a.preview)
		}
	}()
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("미리보기할 PDF 파일이 없습니다")
	}

	origPath, _, err := a.resolveOriginalPreviewPath(inputPaths)
	if err != nil {
		return nil, err
	}

	dir, err := a.preview.ensureDir("edupdf-preview-*")
	if err != nil {
		return nil, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}

	compPath := filepath.Join(dir, "preview_compressed.pdf")
	res, err := pdfcomp.CompressAndMergeWithTarget(inputPaths, compPath, targetBytes, a.reportProgress)
	if err != nil {
		return nil, err
	}

	return &PreviewResponse{
		OrigURL:             a.registerPDFToken(&a.preview, origPath),
		CompURL:             a.registerPDFToken(&a.preview, compPath),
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
func (a *App) CreatePreviewFromSaved(inputPaths []string, savedOutputPath string, targetBytes int64) (response *PreviewResponse, err error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.clearScope(&a.preview)
	defer func() {
		if err != nil {
			a.clearScope(&a.preview)
		}
	}()
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("원본 PDF 파일이 없습니다")
	}
	if strings.TrimSpace(savedOutputPath) == "" {
		return nil, fmt.Errorf("저장된 PDF 경로가 비어 있습니다")
	}

	if a.saved.output == filepath.Clean(savedOutputPath) {
		if a.saved.backupErr != nil {
			return nil, fmt.Errorf("저장 전 원본 사본을 만들 수 없어 품질을 비교할 수 없습니다: %w", a.saved.backupErr)
		}
		if len(a.saved.snappedInputs) > 0 && slices.Equal(cleanInputPaths(inputPaths), a.saved.inputs) {
			// Repeated paths have a distinct snapshot for each position in the merge.
			inputPaths = a.saved.snappedInputs
		} else {
			paths := slices.Clone(inputPaths)
			for i, path := range paths {
				if backup, ok := a.saved.replacements[filepath.Clean(path)]; ok {
					paths[i] = backup
				}
			}
			inputPaths = paths
		}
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
		OrigURL:             a.registerPDFToken(&a.preview, origPath),
		CompURL:             a.registerPDFToken(&a.preview, savedOutputPath),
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

// PrepareMergedForRaster streams the latest matching compression snapshot during fallback.
func (a *App) PrepareMergedForRaster(inputPaths []string) (string, error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.clearScope(&a.raster)
	if len(inputPaths) == 0 {
		return "", fmt.Errorf("변환할 PDF 파일이 없습니다")
	}
	inputs := cleanInputPaths(inputPaths)
	var latest goCandidate
	for _, candidate := range a.pendingGoCandidates {
		if candidate.seq > latest.seq && slices.Equal(candidate.inputs, inputs) {
			latest = candidate
		}
	}
	singlePDF := len(inputPaths) == 1 && !pdfcomp.IsSupportedImageExt(inputPaths[0])
	if latest.snappedInputs != nil {
		inputPaths = latest.snappedInputs
		a.raster.candidateSeq = latest.seq
	} else if singlePDF {
		return a.registerPDFToken(&a.raster, inputPaths[0]), nil
	}
	dir, err := a.raster.ensureDir("edupdf-raster-src-*")
	if err != nil {
		return "", fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}
	name := "merged.pdf"
	if singlePDF {
		name = "source.pdf"
	}
	rasterPath := filepath.Join(dir, name)
	// MergeFiles atomically copies a single PDF. The raster token then owns its source
	// independently of candidate replacement or cleanup.
	if err := pdfcomp.MergeFiles(inputPaths, rasterPath); err != nil {
		a.clearScope(&a.raster)
		return "", fmt.Errorf("PDF 병합 실패: %w", err)
	}
	return a.registerPDFToken(&a.raster, rasterPath), nil
}

func (a *App) rasterSnapshotMatches(candidate goCandidate) bool {
	return len(a.raster.tokens) == 0 || a.raster.candidateSeq == candidate.seq
}

// PlanRasterPages analyzes the pending native PDF before the WebView renders any pages.
func (a *App) PlanRasterPages(outputPath string) (*pdfcomp.RasterPagePlan, error) {
	return a.PlanRasterPagesWithTarget(outputPath, 0)
}

// PlanRasterPagesWithTarget analyzes the pending native PDF using targetBytes when > 0.
func (a *App) PlanRasterPagesWithTarget(outputPath string, targetBytes int64) (*pdfcomp.RasterPagePlan, error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	path := filepath.Clean(outputPath)
	candidate, ok := a.pendingGoCandidates[path]
	if !ok {
		return nil, fmt.Errorf("고강도 변환 대상이 만료되었습니다")
	}
	target := candidate.result.TargetBytes
	if targetBytes > 0 {
		target = pdfcomp.ResolveTargetBytes(targetBytes)
	}
	report, err := pdfcomp.AnalyzePageWeights(filepath.Join(candidate.dir, "native.pdf"))
	var plan pdfcomp.RasterPagePlan
	if err != nil {
		plan = pdfcomp.RasterPagePlan{
			Mode: "full", Pages: []int{}, PageCount: candidate.result.PageCount,
			NativeSize: candidate.result.CompressedSize, TargetBytes: target,
			Reason: fmt.Sprintf("페이지 분석 실패: %v", err),
		}
	} else {
		plan = pdfcomp.PlanRasterPages(report, target)
	}
	candidate.plan = &plan
	a.pendingGoCandidates[path] = candidate
	return &plan, nil
}

// SaveSelectiveRasterPDF replaces just the planned pages, preserving the source snapshot for fallback.
func (a *App) SaveSelectiveRasterPDF(pages []int, jpegBase64Pages []string, pageDims []pdfcomp.PageDim, outputPath string, targetBytes int64) (*SelectiveRasterResult, error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	defer a.clearScope(&a.raster)
	path := filepath.Clean(outputPath)
	candidate, ok := a.pendingGoCandidates[path]
	if !ok || candidate.plan == nil || candidate.plan.Mode != "selective" || !slices.Equal(candidate.plan.Pages, pages) || !a.rasterSnapshotMatches(candidate) {
		return nil, fmt.Errorf("고강도 변환 대상이 만료되었습니다")
	}
	target := pdfcomp.ResolveTargetBytes(targetBytes)
	if candidate.plan.PageCount != candidate.result.PageCount || target != candidate.plan.TargetBytes {
		return nil, fmt.Errorf("선별 변환 계획의 페이지 수 또는 목표 용량이 달라졌습니다")
	}
	if len(pages) != len(jpegBase64Pages) || len(pages) != len(pageDims) {
		return nil, fmt.Errorf("선별 페이지 수와 변환된 이미지 또는 페이지 크기 수가 다릅니다")
	}
	reps := make([]pdfcomp.PageReplacement, len(pages))
	for i, pageNr := range pages {
		data, err := pdfcomp.DecodeBase64JPEG(pageNr-1, jpegBase64Pages[i])
		if err != nil {
			return nil, err
		}
		reps[i] = pdfcomp.PageReplacement{PageNr: pageNr, JPEG: data, Dim: pageDims[i]}
	}
	bestPath := filepath.Join(candidate.dir, "selective.pdf")
	tempPath := bestPath
	if candidate.result.OutputPath == bestPath {
		// A retry must leave the previous best usable, even if writing fails halfway.
		tempPath = filepath.Join(candidate.dir, "selective-retry.pdf")
		defer os.Remove(tempPath)
	}
	result, err := pdfcomp.ReplacePagesWithJPEGs(filepath.Join(candidate.dir, "native.pdf"), tempPath, reps, candidate.result.OriginalSize, target)
	if err != nil {
		return nil, err
	}
	if result.PageCount != candidate.result.PageCount {
		return nil, fmt.Errorf("선별 변환 후 페이지 수가 달라 저장을 중단했습니다")
	}
	if result.CompressedSize <= target {
		result, err = a.saveCandidate(result, path, candidate.inputSnapshot, target)
		if err != nil {
			return nil, err
		}
		delete(a.pendingGoCandidates, path)
		a.reportProgress(100, "에듀파인 최적화 완료")
		return &SelectiveRasterResult{Saved: true, Result: result}, nil
	}
	if result.CompressedSize < candidate.result.CompressedSize {
		if tempPath != bestPath {
			if err := os.Rename(tempPath, bestPath); err != nil {
				return nil, err
			}
			result.OutputPath = bestPath
		}
		candidate.result = result
		a.pendingGoCandidates[path] = candidate
	}
	return &SelectiveRasterResult{Reason: "선별 변환 후에도 목표 초과"}, nil
}

// SaveRasterizedPDF builds a PDF from WebView-rendered JPEG pages.
func (a *App) SaveRasterizedPDF(jpegBase64Pages []string, pageDims []pdfcomp.PageDim, outputPath string, originalSize, targetBytes int64) (*pdfcomp.CompressResult, error) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	path := filepath.Clean(outputPath)
	defer a.clearScope(&a.raster)
	defer a.discardCandidate(path)
	candidate, pending := a.pendingGoCandidates[path]
	if pending {
		if !a.rasterSnapshotMatches(candidate) {
			return nil, fmt.Errorf("고강도 변환 원본이 달라 저장을 중단했습니다")
		}
		if len(jpegBase64Pages) != candidate.result.PageCount {
			return nil, fmt.Errorf("입력 파일의 페이지 수가 달라 저장을 중단했습니다 (압축 전 %d쪽, 래스터 변환 후 %d쪽)", candidate.result.PageCount, len(jpegBase64Pages))
		}
		originalSize = candidate.result.OriginalSize
	}
	a.reportProgress(90, "고강도 변환 페이지를 PDF로 조립 중...")
	dir, err := a.raster.ensureDir("edupdf-raster-*")
	if err != nil {
		return nil, err
	}
	target := pdfcomp.ResolveTargetBytes(targetBytes)
	result, err := pdfcomp.BuildPDFFromJPEGsWithOptions(jpegBase64Pages, pageDims, filepath.Join(dir, "rasterized.pdf"), originalSize, target)
	if err != nil {
		return nil, err
	}
	// Prefer the pending candidate on a tie. saveCandidate copies native.pdf or selective.pdf before removing it.
	if pending && candidate.result.CompressedSize <= result.CompressedSize {
		result = candidate.result
	}
	result, err = a.saveCandidate(result, path, candidate.inputSnapshot, target)
	if err == nil {
		a.reportProgress(100, "에듀파인 최적화 완료")
	}
	return result, err
}

// OpenOutputFolder opens Windows Explorer highlighting the generated output file or opening a folder.
func (a *App) OpenOutputFolder(filePath string) error {
	cleaned := filepath.Clean(filePath)
	if st, err := os.Stat(cleaned); err == nil {
		if st.IsDir() {
			return exec.Command("explorer.exe", cleaned).Start()
		}
		return exec.Command("explorer.exe", "/select,"+cleaned).Start()
	}
	dir := filepath.Dir(cleaned)
	return exec.Command("explorer.exe", dir).Start()
}

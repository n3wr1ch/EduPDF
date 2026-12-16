package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

const (
	// TargetEdufineBytes is 9.5 MB (safety margin below Edufine's 10 MB upload limit).
	TargetEdufineBytes int64 = 9_961_472

	// TargetPoomuiBytes is 4.75 MiB (safety margin below Edufine's 5 MB approval/품의 attachment limit, also < 5,000,000 bytes).
	TargetPoomuiBytes int64 = 4_980_736

	// TargetCompactMode requests aggressive compact compression without upward
	// quality refinement, capped at TargetPoomuiBytes.
	TargetCompactMode int64 = -2

	// TempOwnerMarker holds the PID of the process that owns a work directory.
	TempOwnerMarker = ".edupdf.pid"

	minImageBytesToProcess = 4096
	maxStreamDecodeBytes   = 256 * 1024 * 1024
	maxDecodedCacheBytes   = 256 << 20
	estimateMarginBytes    = 256 * 1024
	maxParallelWorkers     = 8
)

// NewOwnedTempDir creates a temporary work directory with a marker for startup cleanup.
func NewOwnedTempDir(pattern string) (string, error) {
	dir, err := os.MkdirTemp("", pattern)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, TempOwnerMarker), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// IsCompactMode reports whether targetBytes selects ultra-compact mode.
func IsCompactMode(targetBytes int64) bool {
	return targetBytes == TargetCompactMode
}

// ResolveTargetBytes normalizes a target byte budget; non-positive values default to TargetEdufineBytes.
func ResolveTargetBytes(targetBytes int64) int64 {
	if targetBytes == TargetCompactMode {
		return TargetPoomuiBytes
	}
	if targetBytes <= 0 {
		return TargetEdufineBytes
	}
	return targetBytes
}

func init() {
	api.DisableConfigDir()
}

// ProgressFunc reports compression progress (0-100) and a status message.
type ProgressFunc func(percent int, message string)

// PDFFileInfo describes basic metadata of an input PDF or image file.
type PDFFileInfo struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	PageCount int    `json:"pageCount"`
	Kind      string `json:"kind"`
}

// CompressResult summarizes the outcome of compression and merging.
type CompressResult struct {
	OutputPath          string `json:"outputPath"`
	OriginalSize        int64  `json:"originalSize"`
	CompressedSize      int64  `json:"compressedSize"`
	TargetBytes         int64  `json:"targetBytes"`
	PageCount           int    `json:"pageCount"`
	Passes              int    `json:"passes"`
	UsedDPI             int    `json:"usedDPI"`
	UsedQuality         int    `json:"usedQuality"`
	NeedsRasterFallback bool   `json:"needsRasterFallback"`
	Engine              string `json:"engine"`
}

type passSpec struct {
	DPI         int
	Quality     int
	TargetBytes int64
}

func newRelaxedConfig() *model.Configuration {
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Cmd = model.OPTIMIZE
	return conf
}

func reportProgress(fn ProgressFunc, percent int, msg string) {
	if fn != nil {
		fn(percent, msg)
	}
}

// InspectFile returns size, page count, and file kind for a PDF or supported image file.
func InspectFile(path string) (PDFFileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return PDFFileInfo{}, fmt.Errorf("파일 정보 확인 실패 (%s): %w", path, err)
	}
	if info.IsDir() {
		return PDFFileInfo{}, fmt.Errorf("폴더는 선택할 수 없습니다: %s", path)
	}

	if IsSupportedImageExt(path) {
		f, err := os.Open(path)
		if err != nil {
			return PDFFileInfo{}, fmt.Errorf("이미지 열기 실패 (%s): %w", filepath.Base(path), err)
		}
		defer f.Close()

		cfg, err := decodeImageConfigAny(f)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			return PDFFileInfo{}, fmt.Errorf("유효한 이미지 파일이 아닙니다 (%s)", filepath.Base(path))
		}

		if exceedsPixelLimit(cfg.Width, cfg.Height) {
			return PDFFileInfo{}, pixelLimitError(path)
		}
		return PDFFileInfo{
			Path:      filepath.Clean(path),
			Name:      filepath.Base(path),
			Size:      info.Size(),
			PageCount: 1,
			Kind:      "image",
		}, nil
	}

	if !strings.EqualFold(filepath.Ext(path), ".pdf") {
		return PDFFileInfo{}, fmt.Errorf("지원하지 않는 파일 형식입니다 (%s)", filepath.Base(path))
	}

	pageCount, err := countPagesRelaxed(path)
	if err != nil {
		return PDFFileInfo{}, fmt.Errorf("PDF 페이지 확인 실패 (%s): %w", filepath.Base(path), err)
	}

	return PDFFileInfo{
		Path:      filepath.Clean(path),
		Name:      filepath.Base(path),
		Size:      info.Size(),
		PageCount: pageCount,
		Kind:      "pdf",
	}, nil
}

func countPagesRelaxed(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	return countPagesReadSeekerRelaxed(f)
}

func countPagesBytesRelaxed(data []byte) (int, error) {
	return countPagesReadSeekerRelaxed(bytes.NewReader(data))
}

func passScheduleForTarget(targetBytes int64, compactMode bool) []passSpec {
	if compactMode {
		return []passSpec{
			{DPI: 120, Quality: 62, TargetBytes: targetBytes},
			{DPI: 95, Quality: 50, TargetBytes: targetBytes},
			{DPI: 75, Quality: 38, TargetBytes: targetBytes},
			{DPI: 60, Quality: 32, TargetBytes: targetBytes},
		}
	}
	passes := []passSpec{
		{DPI: 0, Quality: 85, TargetBytes: targetBytes},
		{DPI: 200, Quality: 82, TargetBytes: targetBytes},
		{DPI: 150, Quality: 74, TargetBytes: targetBytes},
		{DPI: 120, Quality: 62, TargetBytes: targetBytes},
		{DPI: 95, Quality: 50, TargetBytes: targetBytes},
		{DPI: 75, Quality: 38, TargetBytes: targetBytes},
	}
	if targetBytes <= TargetPoomuiBytes {
		passes = append(passes, passSpec{DPI: 60, Quality: 32, TargetBytes: targetBytes})
	}
	return passes
}

func minQualityForDPI(dpi int) int {
	switch {
	case dpi == 0:
		return 76
	case dpi >= 200:
		return 68
	case dpi >= 150:
		return 58
	case dpi >= 120:
		return 48
	case dpi >= 95:
		return 36
	default:
		return 30
	}
}

// CompressAndMerge merges inputPaths (if >1) and optimizes for Edufine (<= 9.5 MB).
func CompressAndMerge(inputPaths []string, outputPath string, onProgress ProgressFunc) (*CompressResult, error) {
	return CompressAndMergeWithTarget(inputPaths, outputPath, TargetEdufineBytes, onProgress)
}

// CompressAndMergeWithTarget merges inputPaths (if >1) and optimizes under targetBytes (defaults to TargetEdufineBytes when <= 0).
func CompressAndMergeWithTarget(inputPaths []string, outputPath string, targetBytes int64, onProgress ProgressFunc) (*CompressResult, error) {
	compactMode := IsCompactMode(targetBytes)
	targetBytes = ResolveTargetBytes(targetBytes)
	if len(inputPaths) == 0 {
		return nil, fmt.Errorf("입력 PDF 파일이 없습니다")
	}
	if strings.TrimSpace(outputPath) == "" {
		return nil, fmt.Errorf("저장 경로가 비어 있습니다")
	}

	var originalSize int64
	for _, p := range inputPaths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("입력 파일을 찾을 수 없습니다 (%s): %w", p, err)
		}
		originalSize += st.Size()
	}

	workDir, err := NewOwnedTempDir("edupdf-*")
	if err != nil {
		return nil, fmt.Errorf("임시 작업 폴더 생성 실패: %w", err)
	}
	defer os.RemoveAll(workDir)

	srcPath := inputPaths[0]
	singleImageInput := len(inputPaths) == 1 && IsSupportedImageExt(inputPaths[0])
	if singleImageInput {
		reportProgress(onProgress, 10, "이미지를 PDF 페이지로 변환 중...")
		convertedPath := filepath.Join(workDir, "input_image.pdf")
		if err := ConvertImageToA4PDF(inputPaths[0], convertedPath); err != nil {
			return nil, err
		}
		srcPath = convertedPath
	} else if len(inputPaths) > 1 {
		reportProgress(onProgress, 10, fmt.Sprintf("파일 %d개를 하나의 PDF로 병합 중...", len(inputPaths)))
		mergedPath := filepath.Join(workDir, "merged.pdf")
		if err := MergeFiles(inputPaths, mergedPath); err != nil {
			return nil, fmt.Errorf("파일 병합 실패: %w", err)
		}
		srcPath = mergedPath
	}

	srcStat, err := os.Stat(srcPath)
	if err != nil {
		return nil, fmt.Errorf("원본 확인 실패: %w", err)
	}

	var srcPageCount int
	best, passesRun := optimizePDFPasses(
		srcStat.Size(),
		targetBytes,
		compactMode,
		onProgress,
		func() (*model.Context, error) {
			c, err := readPDFContext(srcPath)
			if err == nil && c != nil && srcPageCount == 0 {
				srcPageCount = c.PageCount
			}
			return c, err
		},
		func(name string, ctx *model.Context) (int64, int, string, []byte, error) {
			out := filepath.Join(workDir, name)
			spWrite := startProf()
			if err := api.WriteContextFile(context.Background(), ctx, out); err != nil {
				spWrite.add(func(p *CompressProfile) *atomic.Int64 { return &p.WriteOutNs })
				return 0, 0, "", nil, err
			}
			spWrite.add(func(p *CompressProfile) *atomic.Int64 { return &p.WriteOutNs })
			st, err := os.Stat(out)
			if err != nil {
				return 0, 0, "", nil, err
			}
			return st.Size(), 0, out, nil, nil
		},
	)

	// Never produce a larger file than the merged/original PDF source.
	if best.path == "" || best.size > srcStat.Size() || (len(inputPaths) == 1 && !singleImageInput && best.size == srcStat.Size()) {
		best = passCandidate{path: srcPath, size: srcStat.Size()}
	}

	// Validate the winning candidate BEFORE copying to outputPath; fall back to srcPath on error or page-count mismatch.
	if best.path != srcPath {
		if pages, err := countPagesRelaxed(best.path); err != nil || (srcPageCount > 0 && pages != srcPageCount) {
			best = passCandidate{path: srcPath, size: srcStat.Size()}
		} else {
			best.pages = pages
		}
	}

	reportProgress(onProgress, 92, "최종 PDF 파일 저장 중...")
	if err := CopyFileAtomic(best.path, outputPath); err != nil {
		return nil, fmt.Errorf("결과 파일 저장 실패: %w", err)
	}

	pageCount := best.pages
	if pageCount <= 0 {
		pageCount, err = countPagesRelaxed(outputPath)
		if err != nil {
			return nil, fmt.Errorf("생성된 PDF 검증 실패: %w", err)
		}
	}

	finalStat, err := os.Stat(outputPath)
	if err != nil {
		return nil, err
	}

	needsFallback := finalStat.Size() > targetBytes
	reportProgress(onProgress, 100, "에듀파인 최적화 완료")

	return &CompressResult{
		OutputPath:          outputPath,
		OriginalSize:        originalSize,
		CompressedSize:      finalStat.Size(),
		TargetBytes:         targetBytes,
		PageCount:           pageCount,
		Passes:              passesRun,
		UsedDPI:             best.spec.DPI,
		UsedQuality:         best.spec.Quality,
		NeedsRasterFallback: needsFallback,
		Engine:              "go-native",
	}, nil
}

// MergeFiles converts any images to A4 PDFs and merges multiple inputs into outPath in exact order.
func MergeFiles(inputPaths []string, outPath string) error {
	if len(inputPaths) == 0 {
		return fmt.Errorf("병합할 파일이 없습니다")
	}

	hasImage := false
	for _, p := range inputPaths {
		if IsSupportedImageExt(p) {
			hasImage = true
			break
		}
	}

	if !hasImage && len(inputPaths) == 1 {
		return CopyFileAtomic(inputPaths[0], outPath)
	}

	resolvedPaths := inputPaths
	if hasImage {
		workDir, err := NewOwnedTempDir("edupdf-imgprep-*")
		if err != nil {
			return fmt.Errorf("임시 작업 폴더 생성 실패: %w", err)
		}
		defer os.RemoveAll(workDir)

		prepared, err := PrepareInputPDFs(inputPaths, workDir)
		if err != nil {
			return err
		}
		resolvedPaths = prepared
	}

	if len(resolvedPaths) == 1 {
		return CopyFileAtomic(resolvedPaths[0], outPath)
	}

	conf := newRelaxedConfig()
	conf.Cmd = model.MERGECREATE
	return mergePDFFiles(context.Background(), resolvedPaths, outPath, conf)
}

type imageDecodeMode uint8

const (
	decodeDCT imageDecodeMode = iota
	decodeFlateDCT
	decodeRawOrFlate
	decodeCCITT
)

type imageJob struct {
	objNr                 int
	origRawLen            int
	duplicate             bool
	duplicateKind         encodedKind
	w                     int
	h                     int
	displayWPt            float64
	displayHPt            float64
	hasDisplaySize        bool
	pageNr                int
	hasSMask              bool
	canResizeSMask        bool
	smaskObjNr            int
	smaskOrigLen          int
	smaskHash             [sha256.Size]byte
	smaskSD               types.StreamDict
	smaskDecoded          *image.Gray
	smaskDecodeTried      bool
	isStrip               bool
	stripForceColor       bool
	stripGroupMaxLongEdge int
	mode                  imageDecodeMode
	rawBytes              []byte
	rawHash               [sha256.Size]byte
	hasRawHash            bool
	webPhoto              bool // candidate for a worker, subject to JPEG and group checks
	isGray                bool
	colorComp             int
	decodeInverted        bool
	dctColorTransformZero bool
	ccittParms            ccittDecodeParms
	sdForDecode           types.StreamDict
	decodeTried           bool
	decodeOK              bool
	decodeFailed          bool
	decoded               image.Image
	decodedGray           bool
	visualGrayChecked     bool
	visualGray            bool
	bilevel               bilevelCache
	mrc                   mrcCache
	mrcEligible           bool
	contentAnalyzed       bool
	qualityOffset         int
}

var enableBilevelG4 = true
var enableMRC = true

type encodedKind uint8

const (
	kindJPEG encodedKind = iota
	kindG4
	kindMRC
)

type encodedImageResult struct {
	changed      bool
	kind         encodedKind
	jpegBytes    []byte
	maskG4       []byte
	maskW        int
	maskH        int
	newW         int
	newH         int
	isGray       bool
	sealPatches  []mrcSealPatch
	smaskChanged bool
	smaskBytes   []byte
	smaskW       int
	smaskH       int
}

func (r *encodedImageResult) payloadBytes() int64 {
	size := int64(len(r.jpegBytes))
	if r.kind == kindMRC {
		size += int64(len(r.maskG4)) + mrcFormOverhead
		for _, p := range r.sealPatches {
			size += int64(len(p.jpeg)) + 96
		}
	}
	if r.smaskChanged {
		size += int64(len(r.smaskBytes))
	}
	return size
}

type passCandidate struct {
	hasResult bool
	path      string
	data      []byte
	size      int64
	pages     int
	spec      passSpec
}

type contextWriterFunc func(name string, ctx *model.Context) (size int64, pages int, path string, data []byte, err error)

func optimizePDFPasses(
	srcSize int64,
	targetBytes int64,
	compactMode bool,
	onProgress ProgressFunc,
	openCtx func() (*model.Context, error),
	writeOut contextWriterFunc,
) (passCandidate, int) {
	if onProgress != nil {
		origProgress := onProgress
		var mu sync.Mutex
		highWater := 0
		onProgress = func(percent int, message string) {
			mu.Lock()
			if percent < highWater {
				percent = highWater
			} else {
				highWater = percent
			}
			origProgress(percent, message)
			mu.Unlock()
		}
	}

	margin := int64(estimateMarginBytes)
	if capMargin := targetBytes / 20; capMargin < margin {
		margin = capMargin
	}
	passes := passScheduleForTarget(targetBytes, compactMode)
	var best passCandidate
	passesRun := 0

	spOpen := startProf()
	ctx, err := openCtx()
	spOpen.add(func(p *CompressProfile) *atomic.Int64 { return &p.OpenCtxNs })
	if err != nil {
		return best, 0
	}

	spCollect := startProf()
	jobs, totalImageRawBytes, totalDecodedBytes, hasDuplicateCandidates := collectImageJobs(ctx)
	spCollect.add(func(p *CompressProfile) *atomic.Int64 { return &p.CollectJobsNs })
	defer func() {
		for i := range jobs {
			jobs[i].decoded = nil
			jobs[i].smaskDecoded = nil
			jobs[i].bilevel.g4 = nil
			jobs[i].mrc.bg = nil
			jobs[i].mrc.maskG4 = nil
			jobs[i].mrc.sealCrops = nil
			jobs[i].mrc.lastBgJPEG = nil
			jobs[i].mrc.lastSealPatches = nil
		}
	}()

	nonImageOverhead := srcSize - totalImageRawBytes
	if nonImageOverhead < 0 {
		nonImageOverhead = 0
	}
	cacheLimit := decodedCacheLimit()
	useDecodedCache := totalDecodedBytes <= cacheLimit
	ctxDirty := false
	writePass := func(name string, spec passSpec, results []encodedImageResult) (passCandidate, bool) {
		if ctxDirty {
			spOpen := startProf()
			ctx, err = openCtx()
			spOpen.add(func(p *CompressProfile) *atomic.Int64 { return &p.OpenCtxNs })
			if err != nil {
				return passCandidate{}, false
			}
		}
		ctxDirty = true // Optimization mutates the context even if the write fails.
		spApply := startProf()
		if err := applyEncodedResultsToContext(ctx, jobs, results); err != nil {
			spApply.add(func(p *CompressProfile) *atomic.Int64 { return &p.ApplyContextNs })
			return passCandidate{}, false
		}
		spApply.add(func(p *CompressProfile) *atomic.Int64 { return &p.ApplyContextNs })
		size, pages, path, data, err := writeOut(name, ctx)
		if err != nil {
			return passCandidate{}, false
		}
		nonImageOverhead = max(0, size-effectiveImageBytes(jobs, results))
		return passCandidate{hasResult: true, path: path, data: data, size: size, pages: pages, spec: spec}, true
	}

	if len(jobs) == 0 {
		passesRun = 1
		reportProgress(onProgress, 65, "PDF 구조 경량 최적화 중...")
		best, _ = writePass("pass_1.pdf", passes[0], nil)
		return best, passesRun
	}

	if runtime.GOOS == "js" && !compactMode && hasDuplicateCandidates &&
		srcSize > targetBytes && repeatedStripBytes(jobs) >= srcSize-targetBytes {
		// Repeated tiles can fit without another lossy JPEG generation.
		reportProgress(onProgress, 14, "중복 사진 조각 정리 중...")
		overhead := nonImageOverhead
		trial, ok := writePass("strips.pdf", passSpec{TargetBytes: targetBytes}, make([]encodedImageResult, len(jobs)))
		if ok && trial.size <= targetBytes {
			return trial, 1
		}
		// The next pass reopens the source. Discard the trial's accounting.
		nonImageOverhead = overhead
		for i := range jobs {
			jobs[i].duplicate = false
		}
	}
	if runtime.GOOS == "js" {
		for i := range jobs {
			if jobs[i].isStrip {
				reportProgress(onProgress, 15, "사진 조각 분석 중...")
				break
			}
		}
	}
	alignPageStripGroups(jobs, useDecodedCache)

	extendPureImageIfOver := func(curBest passCandidate, curPasses int) (passCandidate, int) {
		if !curBest.hasResult || curBest.size <= targetBytes {
			return curBest, curPasses
		}
		// Only extend the native ladder for genuine pure-image PDFs with realistic budgets.
		// Vector/font-heavy or masked PDFs still fall back cleanly to pdf.js.
		if targetBytes < 64<<10 || len(jobs) == 0 || totalImageRawBytes < srcSize*70/100 || nonImageOverhead >= targetBytes/3 {
			return curBest, curPasses
		}
		var extras []passSpec
		if curBest.spec.DPI == 0 || curBest.spec.DPI > 60 {
			extras = append(extras, passSpec{DPI: 60, Quality: 32, TargetBytes: targetBytes})
		}
		extras = append(extras,
			passSpec{DPI: 48, Quality: 28, TargetBytes: targetBytes},
			passSpec{DPI: 40, Quality: 25, TargetBytes: targetBytes},
		)
		for ei, extra := range extras {
			curPasses++
			extStart := 88 + ei
			extEnd := min(91, extStart+1)
			label := fmt.Sprintf("초고압축 단계 진행 중 (해상도 %d DPI · 품질 %d", extra.DPI, extra.Quality)
			reportProgress(onProgress, extStart, label+")...")
			onJobDone := makeThrottledImageProgress(onProgress, len(jobs), extStart, extEnd, label)
			results, _ := encodePassParallelWithProgress(jobs, extra, useDecodedCache, onJobDone)
			if measured, ok := writePass(fmt.Sprintf("pass_ext_%d.pdf", extra.DPI), extra, results); ok {
				if measured.size < curBest.size {
					curBest = measured
				}
				if curBest.size <= targetBytes {
					break
				}
			}
		}
		return curBest, curPasses
	}

	if !useDecodedCache && len(jobs) >= samplePlanMinJobs && nonImageOverhead <= targetBytes/2 {
		if sampledBest, sampledPasses, handled := optimizePDFPassesSampledWithCompact(
			jobs, passes, &nonImageOverhead, targetBytes, margin, compactMode, onProgress, writePass,
		); handled {
			return extendPureImageIfOver(sampledBest, sampledPasses)
		}
	}

	fitIdx := -1
	for idx, spec := range passes {
		passesRun = idx + 1
		passStartPct := 18 + int(float64(idx)/float64(len(passes))*68)
		passEndPct := 18 + int(float64(idx+1)/float64(len(passes))*68)
		var passLabel string
		if spec.DPI == 0 {
			passLabel = fmt.Sprintf("최적화 %d/%d단계 진행 중 (원본 해상도 보존 · 고화질 압축", idx+1, len(passes))
		} else {
			passLabel = fmt.Sprintf("최적화 %d/%d단계 진행 중 (해상도 %d DPI · 품질 %d", idx+1, len(passes), spec.DPI, spec.Quality)
		}
		reportProgress(onProgress, passStartPct, passLabel+")...")

		onJobDone := makeThrottledImageProgress(onProgress, len(jobs), passStartPct, passEndPct, passLabel)
		results, totalImgBytes := encodePassParallelWithProgress(jobs, spec, useDecodedCache, onJobDone)
		estimatedSize := nonImageOverhead + totalImgBytes
		isFinalPass := idx == len(passes)-1
		measureFirst := idx == 0 && (totalImgBytes <= targetBytes || nonImageOverhead > targetBytes/2 ||
			hasDuplicateCandidates || hasDuplicateEncodedResults(jobs, results))

		if estimatedSize-targetBytes > margin && !isFinalPass && !measureFirst {
			continue
		}

		measured, ok := writePass(fmt.Sprintf("pass_%d.pdf", idx+1), spec, results)
		if !ok {
			continue
		}
		if !best.hasResult || measured.size < best.size {
			best = measured
		}
		if best.size <= targetBytes {
			fitIdx = idx
			break
		}
	}
	if !compactMode && fitIdx > 0 && useDecodedCache && best.hasResult && best.size < targetBytes*95/100 {
		reportProgress(onProgress, 87, "목표 용량에 맞춰 이미지 품질 조정 중...")
		refine := func(dpi, lo, hi int, measureAll bool, seedQ int, seedSize int64) bool {
			found := false
			hasObs1 := seedSize > 0
			obs1Q, obs1Size := seedQ, seedSize
			hasObs2 := false
			var obs2Q int
			var obs2Size int64
			tried := make(map[int]bool, 4)
			recordObs := func(q int, sz int64) {
				if sz <= 0 {
					return
				}
				if !hasObs1 {
					hasObs1, obs1Q, obs1Size = true, q, sz
				} else if q != obs1Q {
					hasObs2, obs2Q, obs2Size = true, q, sz
				}
			}
			for step := 0; step < 4 && lo <= hi; step++ {
				mid := (lo + hi) / 2
				if hasObs1 && hasObs2 {
					if pred, ok := predictQualityForBudget(obs1Q, obs1Size, obs2Q, obs2Size, targetBytes, lo, hi); ok && !tried[pred] {
						mid = pred
					}
				}
				for tried[mid] && mid < hi {
					mid++
				}
				if tried[mid] {
					mid = (lo + hi) / 2
					if tried[mid] {
						break
					}
				}
				tried[mid] = true
				spec := passSpec{DPI: dpi, Quality: mid, TargetBytes: targetBytes}
				results, imgBytes := encodePassParallel(jobs, spec, true)
				estimate := nonImageOverhead + imgBytes
				if measureAll || estimate-targetBytes <= margin || hasDuplicateCandidates || hasDuplicateEncodedResults(jobs, results) {
					passesRun++
					name := fmt.Sprintf("pass_refine_%d_%d.pdf", dpi, mid)
					if measured, ok := writePass(name, spec, results); ok {
						recordObs(mid, measured.size)
						if measured.size <= targetBytes {
							best = measured
							found = true
							lo = mid + 1
							continue
						}
					}
				} else {
					recordObs(mid, estimate)
				}
				hi = mid - 1
			}
			return found
		}
		prev, fit := passes[fitIdx-1], passes[fitIdx]
		if !refine(prev.DPI, minQualityForDPI(prev.DPI), prev.Quality-1, false, 0, 0) && best.size < targetBytes*88/100 {
			refine(fit.DPI, fit.Quality+1, min(85, prev.Quality), true, fit.Quality, best.size)
		}
	}
	return extendPureImageIfOver(best, passesRun)
}

func readPDFContext(srcPath string) (*model.Context, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return readAndValidatePDF(context.Background(), f, newRelaxedConfig())
}

func readPDFContextBytes(data []byte) (*model.Context, error) {
	return readAndValidatePDF(context.Background(), bytes.NewReader(data), newRelaxedConfig())
}

func collectImageJobs(ctx *model.Context) ([]imageJob, int64, int64, bool) {
	maskCounts := collectMaskRefCounts(ctx)
	imageGroups := make(map[[sha256.Size]byte][]types.Dict)
	var jobs []imageJob
	var totalOrigRaw int64
	var totalDecoded int64
	var hasDuplicateCandidates bool

	for objNr, entry := range ctx.XRefTable.Table {
		if entry == nil || entry.Free || maskCounts[objNr] > 0 {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !isImageStream(sd) {
			continue
		}
		if len(sd.Raw) < minImageBytesToProcess {
			continue
		}
		if im := sd.BooleanEntry("ImageMask"); im != nil && *im {
			continue
		}
		// Color-key or stencil Mask depends on exact lossless pixel values.
		if sd.Dict.HasEntry("Mask") {
			continue
		}
		if sd.HasEntry("SMaskInData") {
			if v := sd.IntEntry("SMaskInData"); v != nil && *v != 0 {
				continue
			}
		}

		w, h, ok := resolveImageDimensions(ctx, &sd)
		if !ok || exceedsPixelLimit(w, h) || (w <= 64 && h <= 64) {
			continue
		}
		if smaskHasMatte(ctx, &sd) {
			continue
		}

		comp, isGray, ok := resolveColorComponents(ctx, &sd)
		if !ok {
			continue
		}
		decodeInverted, decodeOK := classifyDecodeArray(ctx, &sd, comp)
		if !decodeOK {
			continue
		}

		fpl := nonCryptFilters(&sd)
		mask, _ := sd.Dict.Find("SMask")
		job := imageJob{
			objNr:          objNr,
			origRawLen:     len(sd.Raw),
			w:              w,
			h:              h,
			hasSMask:       mask != nil && mask != types.Name("None"),
			isStrip:        isTiledStripImage(w, h),
			isGray:         isGray,
			colorComp:      comp,
			decodeInverted: decodeInverted,
		}

		switch {
		case len(fpl) == 1 && fpl[0].Name == "DCTDecode":
			job.mode = decodeDCT
			job.rawBytes = sd.Raw
			job.dctColorTransformZero = hasDCTColorTransformZero(ctx, &sd)
		case isFlateDCTPipeline(&sd):
			job.mode = decodeFlateDCT
			job.rawBytes = sd.Raw
			job.dctColorTransformZero = hasDCTColorTransformZero(ctx, &sd)
		case len(fpl) == 1 && fpl[0].Name == "CCITTFaxDecode":
			if !isGray || comp != 1 {
				continue
			}
			if obj, found := sd.Dict.Find("BitsPerComponent"); found {
				value, err := ctx.DereferenceInteger(obj)
				if err != nil || value == nil || *value != 1 {
					continue
				}
			}
			parms, ok := parseCCITTDecodeParms(ctx, &sd, &fpl[0], w, h)
			if !ok {
				continue
			}
			job.mode = decodeCCITT
			job.rawBytes = sd.Raw
			job.ccittParms = parms
		case len(fpl) == 0 || (len(fpl) == 1 && fpl[0].Name == "FlateDecode"):
			if obj, found := sd.Dict.Find("BitsPerComponent"); found {
				value, err := ctx.DereferenceInteger(obj)
				if err != nil || value == nil || *value != 8 {
					continue
				}
			}
			job.mode = decodeRawOrFlate
			sdCopy := sd
			sdCopy.Dict = sd.Dict.Clone().(types.Dict)
			sdCopy.Content = nil
			job.sdForDecode = sdCopy
		default:
			continue
		}

		if job.hasSMask && job.mode != decodeCCITT {
			if maskRef, isRef := mask.(types.IndirectRef); isRef {
				smaskNr := int(maskRef.ObjectNumber)
				if maskCounts[smaskNr] == 1 {
					if smaskSD, _, err := ctx.DereferenceStreamDict(maskRef); err == nil && smaskSD != nil && isImageStream(*smaskSD) {
						if canCoDownsampleSMask(ctx, smaskSD, w, h) {
							smaskCopy := *smaskSD
							smaskCopy.Dict = smaskSD.Dict.Clone().(types.Dict)
							smaskCopy.Content = nil
							job.canResizeSMask = true
							job.smaskObjNr = smaskNr
							job.smaskOrigLen = len(smaskSD.Raw)
							job.smaskHash = sha256.Sum256(smaskSD.Raw)
							job.smaskSD = smaskCopy
							totalOrigRaw += int64(job.smaskOrigLen)
						}
					}
				}
			}
		}

		// Thousands of small strips can outweigh all the large photos combined.
		if runtime.GOOS == "js" && (job.isStrip || len(sd.Raw) >= 128<<10) {
			job.rawHash = webImageDigest(sd.Raw)
		} else {
			job.rawHash = sha256.Sum256(sd.Raw)
		}
		job.hasRawHash = true
		if runtime.GOOS == "js" && sd.Dict["ColorSpace"] == types.Name("DeviceRGB") &&
			sd.Dict["BitsPerComponent"] == types.Integer(8) &&
			(job.mode != decodeFlateDCT || !sd.Dict.HasEntry("DecodeParms")) {
			job.webPhoto = canTranscodePhoto(&job)
		}

		// A potential match warrants measuring Q85. Only OptimizeContext
		// determines which image objects actually disappear from the output.
		if !hasDuplicateCandidates {
			dict := jpegBaseDict(sd.Dict)
			for _, other := range imageGroups[job.rawHash] {
				if equal, err := model.EqualObjects(context.Background(), other, dict, ctx.XRefTable, nil); err == nil && equal {
					hasDuplicateCandidates = true
					break
				}
			}
			imageGroups[job.rawHash] = append(imageGroups[job.rawHash], dict)
		}
		totalOrigRaw += int64(job.origRawLen)
		jobs = append(jobs, job)
	}

	if len(jobs) > 0 {
		spCTM := startProf()
		sizes, pages := collectImageDisplaySizesAndPages(ctx)
		spCTM.add(func(p *CompressProfile) *atomic.Int64 { return &p.DisplaySizesNs })
		var xobjectOnly map[int]bool
		for i := range jobs {
			job := &jobs[i]
			size, ok := sizes[job.objNr]
			job.displayWPt, job.displayHPt = size.wPt, size.hPt
			job.hasDisplaySize = ok
			job.pageNr = pages[job.objNr]
			if enableMRC && !job.isGray && job.scanResolutionEligible() {
				if xobjectOnly == nil {
					spXObj := startProf()
					xobjectOnly = collectImageXObjectOnlyRefs(ctx)
					spXObj.add(func(p *CompressProfile) *atomic.Int64 { return &p.XObjectRefsNs })
				}
				sd := ctx.Table[job.objNr].Object.(types.StreamDict)
				job.mrcEligible = mrcStructureEligible(job, sd.Dict, xobjectOnly[job.objNr])
			}
			totalDecoded += job.decodedBytes()
		}
	}
	return jobs, totalOrigRaw, totalDecoded, hasDuplicateCandidates
}

func (job *imageJob) sourceDPI() float64 {
	if !job.hasDisplaySize || job.displayWPt <= 0 || job.displayHPt <= 0 {
		return 0
	}
	return min(float64(job.w)*72/job.displayWPt, float64(job.h)*72/job.displayHPt)
}

func (job *imageJob) scanResolutionEligible() bool {
	dpi := job.sourceDPI()
	return !job.hasSMask && !job.isStrip && int64(job.w)*int64(job.h) <= 40_000_000 && dpi >= 200 && !math.IsInf(dpi, 0)
}

func (job *imageJob) decodedBytes() int64 {
	pixels := int64(job.w) * int64(job.h)
	if job.isGray {
		return pixels
	}
	return pixels * 4
}

func jpegBaseDict(source types.Dict) types.Dict {
	dict := source.Clone().(types.Dict)
	for _, key := range [...]string{"Interpolate", "DecodeParms", "Decode", "Intent", "ColorTransform", "Length"} {
		dict.Delete(key)
	}
	return dict
}

func decodeJobImage(job *imageJob) (image.Image, bool, bool) {
	switch job.mode {
	case decodeDCT:
		return decodeJPEGBytes(job.rawBytes, job.w, job.h, job.colorComp, job.decodeInverted, job.dctColorTransformZero)
	case decodeFlateDCT:
		jpegBytes, err := decompressZlib(job.rawBytes)
		if err != nil {
			return nil, false, false
		}
		return decodeJPEGBytes(jpegBytes, job.w, job.h, job.colorComp, job.decodeInverted, job.dctColorTransformZero)
	case decodeCCITT:
		img, ok := decodeCCITTImage(job.rawBytes, job.w, job.h, job.ccittParms, job.decodeInverted)
		if !ok {
			return nil, false, false
		}
		return img, true, true
	case decodeRawOrFlate:
		sdCopy := job.sdForDecode
		sdCopy.Content = nil
		if err := sdCopy.DecodeWithLimit(maxStreamDecodeBytes); err != nil {
			return nil, false, false
		}
		expected := job.w * job.h * job.colorComp
		if len(sdCopy.Content) < expected {
			return nil, false, false
		}
		if job.isGray {
			gray := image.NewGray(image.Rect(0, 0, job.w, job.h))
			copy(gray.Pix, sdCopy.Content[:expected])
			if job.decodeInverted {
				for i := range gray.Pix {
					gray.Pix[i] = 255 - gray.Pix[i]
				}
			}
			return gray, true, true
		}
		rgba := image.NewRGBA(image.Rect(0, 0, job.w, job.h))
		data := sdCopy.Content
		pix := rgba.Pix
		pixels := job.w * job.h
		if job.colorComp == 4 {
			for i := 0; i < pixels; i++ {
				srcIdx := i * 4
				dstIdx := i * 4
				c, m, y, k := data[srcIdx], data[srcIdx+1], data[srcIdx+2], data[srcIdx+3]
				if job.decodeInverted {
					c = 255 - c
					m = 255 - m
					y = 255 - y
					k = 255 - k
				}
				r, g, bl := color.CMYKToRGB(c, m, y, k)
				pix[dstIdx] = r
				pix[dstIdx+1] = g
				pix[dstIdx+2] = bl
				pix[dstIdx+3] = 255
			}
			return rgba, false, true
		}
		for i := 0; i < pixels; i++ {
			srcIdx := i * 3
			dstIdx := i * 4
			r, g, b := data[srcIdx], data[srcIdx+1], data[srcIdx+2]
			if job.decodeInverted {
				r = 255 - r
				g = 255 - g
				b = 255 - b
			}
			pix[dstIdx] = r
			pix[dstIdx+1] = g
			pix[dstIdx+2] = b
			pix[dstIdx+3] = 255
		}
		return rgba, false, true
	default:
		return nil, false, false
	}
}

func (job *imageJob) targetLongEdge(dpi int) int {
	if dpi <= 0 || (job.hasSMask && !job.canResizeSMask) {
		return 0
	}
	if job.isStrip && job.stripGroupMaxLongEdge > 0 {
		groupTarget := int(math.Round(11.69 * float64(dpi)))
		if groupTarget >= job.stripGroupMaxLongEdge {
			return 0
		}
		scale := float64(groupTarget) / float64(job.stripGroupMaxLongEdge)
		longEdge := max(job.w, job.h)
		desired := max(1, int(math.Round(float64(longEdge)*scale)))
		if desired >= longEdge {
			return 0
		}
		return desired
	}
	if !job.hasDisplaySize || job.isStrip || job.displayWPt <= 0 || job.displayHPt <= 0 {
		return int(math.Round(11.69 * float64(dpi)))
	}
	// Keep the larger scale so both axes have enough pixels, even for stretched images.
	targetW := max(1, math.Round(job.displayWPt/72*float64(dpi)))
	targetH := max(1, math.Round(job.displayHPt/72*float64(dpi)))
	scale := max(targetW/float64(job.w), targetH/float64(job.h))
	longEdge := max(job.w, job.h)
	desired := longEdge
	if scale < 1 {
		desired = max(1, int(math.Round(float64(longEdge)*scale)))
	}
	// Cap oversized placements at the long edge of an A3 sheet.
	displayLimit := int(math.Round(16.54 * float64(dpi)))
	desired = min(desired, displayLimit)
	if desired >= longEdge {
		return 0
	}
	return desired
}

func encodeOneJob(job *imageJob, spec passSpec, useDecodedCache bool) encodedImageResult {
	if p := activeProfile.Load(); p != nil {
		p.TotalJobEncodes.Add(1)
	}
	if job.decodeFailed {
		return encodedImageResult{}
	}
	if runtime.GOOS == "js" {
		if result, handled := tryWebPhoto(job, spec); handled {
			return result
		}
	}
	var img image.Image
	var isGray bool
	var ok bool

	if useDecodedCache && job.decodeTried {
		img, isGray, ok = job.decoded, job.decodedGray, job.decodeOK
	} else {
		spDecode := startProf()
		if spDecode.p != nil {
			spDecode.p.TotalImageDecodes.Add(1)
		}
		img, isGray, ok = decodeJobImage(job)
		if ok && !isGray {
			if job.stripForceColor {
				job.visualGrayChecked = true
				job.visualGray = false
			} else if job.visualGrayChecked {
				if job.visualGray {
					img = toGrayscaleImage(img)
					isGray = true
				}
			} else {
				img, isGray = convertIfVisuallyGrayscale(img)
				job.visualGrayChecked = true
				job.visualGray = isGray
			}
		}
		spDecode.add(func(p *CompressProfile) *atomic.Int64 { return &p.DecodeNs })
		if !ok {
			job.decodeFailed = true
		}
		if useDecodedCache {
			job.decoded, job.decodedGray, job.decodeOK = img, isGray, ok
			job.decodeTried = true
		}
	}
	if !ok {
		return encodedImageResult{}
	}

	if !job.contentAnalyzed {
		spAnalyze := startProf()
		job.qualityOffset = classifyImageQualityOffset(img, isGray)
		spAnalyze.add(func(p *CompressProfile) *atomic.Int64 { return &p.DecodeNs })
		job.contentAnalyzed = true
	}

	spResize := startProf()
	resized := resizeIfNeeded(img, job.targetLongEdge(spec.DPI), isGray, job.isStrip)
	spResize.add(func(p *CompressProfile) *atomic.Int64 { return &p.ResizeNs })
	bounds := resized.Bounds()
	newW, newH := bounds.Dx(), bounds.Dy()

	jpegQ := effectiveJobQuality(spec.Quality, job.qualityOffset)
	spJPEG := startProf()
	if spJPEG.p != nil {
		spJPEG.p.JpegEncodeCalls.Add(1)
	}
	jpegBytes, err := encodeJPEG(resized, jpegQ)
	spJPEG.add(func(p *CompressProfile) *atomic.Int64 { return &p.JpegEncodeNs })
	if err != nil {
		return encodedImageResult{}
	}

	if enableBilevelG4 && isGray && job.scanResolutionEligible() {
		maxMaskDPI := maskMaxDPIForPass(spec.TargetBytes, spec.DPI)
		effMaskDPI := min(job.sourceDPI(), maxMaskDPI)
		tierBit := maskTierBit(maxMaskDPI)
		needEval := !job.bilevel.tried || len(job.bilevel.g4) == 0 && job.bilevel.ok ||
			(job.bilevel.lastMaskDPI != effMaskDPI && (job.bilevel.failedTiers&tierBit == 0))
		if needEval {
			if gray, ok := img.(*image.Gray); ok {
				spBi := startProf()
				if spBi.p != nil {
					spBi.p.BilevelCalls.Add(1)
				}
				nb := prepareBilevelWithMaxDPI(gray, job.sourceDPI(), maxMaskDPI)
				nb.lastMaskDPI = effMaskDPI
				spBi.add(func(p *CompressProfile) *atomic.Int64 { return &p.BilevelNs })
				steppingDown := job.bilevel.ok && effMaskDPI < job.bilevel.lastMaskDPI
				if nb.ok && len(nb.g4) > 0 && (!steppingDown || len(nb.g4) < len(job.bilevel.g4)) {
					nb.qualified = job.bilevel.qualified
					nb.failedTiers = job.bilevel.failedTiers
					job.bilevel = nb
				} else {
					failed := job.bilevel.failedTiers | tierBit
					if job.bilevel.ok && len(job.bilevel.g4) > 0 {
						// Preserve previous valid higher-tier G4 when lower tier fails or is larger!
						job.bilevel.failedTiers = failed
					} else {
						nb.failedTiers = failed
						job.bilevel = nb
					}
				}
			}
		}
		b := &job.bilevel
		jpegFraction := 0.70
		if b.qualified || (spec.DPI > 0 && spec.DPI <= 150) {
			jpegFraction = 1
		}
		if b.ok && len(b.g4) > 0 && len(b.g4)+512 < job.origRawLen && float64(len(b.g4)) <= jpegFraction*float64(len(jpegBytes)) {
			b.qualified = true
			return encodedImageResult{changed: true, kind: kindG4, jpegBytes: b.g4, newW: b.w, newH: b.h, isGray: true}
		}
	}
	if enableMRC && !isGray && job.mrcEligible {
		spMRC := startProf()
		if spMRC.p != nil {
			spMRC.p.MrcCalls.Add(1)
		}
		r := job.encodeMRCForPass(img, job.sourceDPI(), spec, len(jpegBytes), useDecodedCache)
		spMRC.add(func(p *CompressProfile) *atomic.Int64 { return &p.MrcTotalNs })
		if r.changed {
			return r
		}
	}

	if job.canResizeSMask && (newW != job.w || newH != job.h) {
		smaskGray, smaskOK := decodeSMaskGray(job, useDecodedCache)
		if smaskOK {
			resizedMask := resampleGray(smaskGray, newW, newH, kernelBiLinear)
			if smaskCompressed, flateOK := compressGrayFlate(resizedMask); flateOK {
				if len(jpegBytes)+len(smaskCompressed) < job.origRawLen+job.smaskOrigLen {
					return encodedImageResult{
						changed:      true,
						jpegBytes:    jpegBytes,
						newW:         newW,
						newH:         newH,
						isGray:       isGray,
						smaskChanged: true,
						smaskBytes:   smaskCompressed,
						smaskW:       newW,
						smaskH:       newH,
					}
				}
				return encodedImageResult{}
			}
		}
	}

	if len(jpegBytes) >= job.origRawLen {
		return encodedImageResult{}
	}

	return encodedImageResult{
		changed:   true,
		jpegBytes: jpegBytes,
		newW:      newW,
		newH:      newH,
		isGray:    isGray,
	}
}

func decodedCacheLimit() int64 {
	if runtime.GOOS == "js" {
		return 64 << 20
	}
	return maxDecodedCacheBytes
}

func effectiveParallelWorkers(jobCount int) int {
	if jobCount <= 0 {
		return 0
	}
	workers := runtime.GOMAXPROCS(0)
	if runtime.GOOS == "js" && hasExternalJPEGEncoder() {
		workers = 6
	}
	if workers > maxParallelWorkers {
		workers = maxParallelWorkers
	}
	if workers > jobCount {
		workers = jobCount
	}
	return workers
}

func makeThrottledImageProgress(onProgress ProgressFunc, totalJobs, startPct, endPct int, passLabel string) func(done, total int) {
	if onProgress == nil || totalJobs <= 1 {
		return nil
	}
	var progressMu sync.Mutex
	lastEmit := time.Now()
	maxDone := 0
	return func(done, total int) {
		progressMu.Lock()
		if done > maxDone {
			maxDone = done
		} else {
			done = maxDone
		}
		now := time.Now()
		if done < total && now.Sub(lastEmit) < 200*time.Millisecond {
			progressMu.Unlock()
			return
		}
		lastEmit = now
		pct := startPct + int(float64(done)/float64(total)*float64(endPct-startPct))
		msg := fmt.Sprintf("%s · %d/%d 이미지)...", passLabel, done, total)
		reportProgress(onProgress, pct, msg)
		progressMu.Unlock()
	}
}

func encodePassParallel(jobs []imageJob, spec passSpec, useDecodedCache bool) ([]encodedImageResult, int64) {
	return encodePassParallelWithProgress(jobs, spec, useDecodedCache, nil)
}

func encodePassParallelWithProgress(jobs []imageJob, spec passSpec, useDecodedCache bool, onJobDone func(done, total int)) ([]encodedImageResult, int64) {
	return encodePassParallelWithEncoderAndProgress(jobs, spec, useDecodedCache, encodeOneJob, onJobDone)
}

func encodePassParallelWithEncoder(jobs []imageJob, spec passSpec, useDecodedCache bool, encode func(*imageJob, passSpec, bool) encodedImageResult) ([]encodedImageResult, int64) {
	return encodePassParallelWithEncoderAndProgress(jobs, spec, useDecodedCache, encode, nil)
}

type passDedupKey struct {
	rawHash               [sha256.Size]byte
	w, h                  int
	mode                  imageDecodeMode
	colorComp             int
	isGray                bool
	decodeInverted        bool
	dctColorTransformZero bool
	ccittParms            ccittDecodeParms
	targetLongEdge        int
	webPhoto              bool
	hasSMask              bool
	canResizeSMask        bool
	smaskHash             [sha256.Size]byte
	mrcEligible           bool
	scanEligible          bool
	isStrip               bool
	stripForceColor       bool
	stripGroupMaxLongEdge int
	stripQualityOffset    int
}

func encodePassParallelWithEncoderAndProgress(jobs []imageJob, spec passSpec, useDecodedCache bool, encode func(*imageJob, passSpec, bool) encodedImageResult, onJobDone func(done, total int)) ([]encodedImageResult, int64) {
	results := make([]encodedImageResult, len(jobs))
	total := len(jobs)

	leaders := make([]int, 0, len(jobs))
	followers := make([][]int, len(jobs))
	dedupLeaders := make(map[passDedupKey]int, len(jobs))
	for i := range jobs {
		j := &jobs[i]
		if !j.hasRawHash {
			leaders = append(leaders, i)
			continue
		}
		key := passDedupKey{
			webPhoto:              j.webPhoto,
			rawHash:               j.rawHash,
			w:                     j.w,
			h:                     j.h,
			mode:                  j.mode,
			colorComp:             j.colorComp,
			isGray:                j.isGray,
			decodeInverted:        j.decodeInverted,
			dctColorTransformZero: j.dctColorTransformZero,
			ccittParms:            j.ccittParms,
			targetLongEdge:        j.targetLongEdge(spec.DPI),
			hasSMask:              j.hasSMask,
			canResizeSMask:        j.canResizeSMask,
			smaskHash:             j.smaskHash,
			mrcEligible:           j.mrcEligible,
			scanEligible:          j.scanResolutionEligible(),
			isStrip:               j.isStrip,
			stripForceColor:       j.stripForceColor,
			stripGroupMaxLongEdge: j.stripGroupMaxLongEdge,
		}
		if runtime.GOOS == "js" && j.isStrip {
			// Identical source tiles may belong to groups with different quality.
			key.stripQualityOffset = j.qualityOffset
		}
		if leaderIdx, exists := dedupLeaders[key]; exists {
			followers[leaderIdx] = append(followers[leaderIdx], i)
		} else {
			dedupLeaders[key] = i
			leaders = append(leaders, i)
		}
	}

	workers := effectiveParallelWorkers(len(leaders))
	if workers <= 1 {
		done := 0
		for _, idx := range leaders {
			results[idx] = encode(&jobs[idx], spec, useDecodedCache)
			done += 1 + len(followers[idx])
			if onJobDone != nil {
				onJobDone(done, total)
			}
		}
	} else {
		// A job larger than the budget runs alone.
		limit := decodedCacheLimit()
		available := limit
		budget := sync.NewCond(&sync.Mutex{})
		var nextIdx atomic.Int64
		var completed atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for {
					pos := int(nextIdx.Add(1) - 1)
					if pos >= len(leaders) {
						return
					}
					idx := leaders[pos]
					weight := min(jobs[idx].parallelWorkBytes(spec.DPI), limit)
					budget.L.Lock()
					for weight > available {
						budget.Wait()
					}
					available -= weight
					budget.L.Unlock()
					func() {
						pw := profEnterWorker()
						defer func() {
							profLeaveWorker(pw)
							_ = recover()
							budget.L.Lock()
							available += weight
							budget.Broadcast()
							budget.L.Unlock()
							if onJobDone != nil {
								onJobDone(int(completed.Add(int64(1+len(followers[idx])))), total)
							}
						}()
						results[idx] = encode(&jobs[idx], spec, useDecodedCache)
					}()
				}
			}()
		}
		wg.Wait()
	}

	for _, idx := range leaders {
		for _, fIdx := range followers[idx] {
			results[fIdx] = results[idx]
		}
	}

	updatePassDuplicates(jobs, results)
	return results, effectiveImageBytes(jobs, results)
}

// pdfcpu discovers ordinary image duplicates on write. For MRC the shared
// layers are known exactly, even before deciding whether this pass fits.
func updatePassDuplicates(jobs []imageJob, results []encodedImageResult) {
	seen := make(map[mrcLayerKey]bool)
	for i := range jobs {
		job, r := &jobs[i], &results[i]
		if r.kind == kindMRC {
			key := r.mrcLayerKey()
			job.duplicate = seen[key]
			seen[key] = true
		} else if job.duplicateKind != r.kind {
			job.duplicate = false
		}
		job.duplicateKind = r.kind
	}
}

func hasDuplicateEncodedResults(jobs []imageJob, results []encodedImageResult) bool {
	if len(jobs) < 2 {
		return false
	}
	type imageKey struct {
		hash         [sha256.Size]byte
		maskHash     [sha256.Size]byte
		kind         encodedKind
		maskW, maskH int
		w, h         int
		isGray       bool
	}
	seen := make(map[imageKey]struct{})
	for i := range jobs {
		r := results[i]
		if !r.changed {
			continue
		}
		key := imageKey{hash: sha256.Sum256(r.jpegBytes), kind: r.kind, w: r.newW, h: r.newH, isGray: r.isGray}
		if r.kind == kindMRC {
			key.maskHash = sha256.Sum256(r.maskG4)
			key.maskW, key.maskH = r.maskW, r.maskH
		}
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
	}
	return false
}

func effectiveImageBytes(jobs []imageJob, results []encodedImageResult) int64 {
	var totalImgBytes int64
	for i := range jobs {
		if jobs[i].duplicate {
			continue
		}
		if results[i].changed {
			totalImgBytes += results[i].payloadBytes()
			if jobs[i].canResizeSMask && !results[i].smaskChanged {
				totalImgBytes += int64(jobs[i].smaskOrigLen)
			}
		} else {
			totalImgBytes += int64(jobs[i].origRawLen)
			if jobs[i].canResizeSMask {
				totalImgBytes += int64(jobs[i].smaskOrigLen)
			}
		}
	}
	return totalImgBytes
}

// setEncodedStream installs already encoded bytes without invoking pdfcpu's decoder or encoder.
func setEncodedStream(sd *types.StreamDict, raw []byte, filter string, parms types.Dict) {
	length := int64(len(raw))
	sd.Raw, sd.Content = raw, nil
	sd.StreamLength, sd.StreamLengthObjNr = &length, nil
	sd.FilterPipeline = []types.PDFFilter{{Name: filter, DecodeParms: parms}}
	sd.Update("Filter", types.Name(filter))
	sd.Update("Length", types.Integer(length))
	sd.Delete("DecodeParms")
	if parms != nil {
		sd.Update("DecodeParms", parms)
	}
}

func applyJPEG(sd types.StreamDict, r *encodedImageResult) types.StreamDict {
	sd.Dict = jpegBaseDict(sd.Dict)
	sd.Update("Width", types.Integer(r.newW))
	sd.Update("Height", types.Integer(r.newH))
	sd.Update("BitsPerComponent", types.Integer(8))
	if r.isGray {
		sd.Update("ColorSpace", types.Name("DeviceGray"))
	} else {
		sd.Update("ColorSpace", types.Name("DeviceRGB"))
	}
	setEncodedStream(&sd, r.jpegBytes, "DCTDecode", nil)
	return sd
}

func g4DecodeParms(w, h int) types.Dict {
	return types.Dict{
		"K": types.Integer(-1), "Columns": types.Integer(w), "Rows": types.Integer(h),
		"BlackIs1": types.Boolean(false), "EndOfBlock": types.Boolean(true),
	}
}

func applyG4(sd types.StreamDict, r *encodedImageResult) types.StreamDict {
	sd.Dict = jpegBaseDict(sd.Dict)
	for _, key := range []string{"ImageMask", "Mask", "SMask"} {
		sd.Delete(key)
	}
	sd.Update("Width", types.Integer(r.newW))
	sd.Update("Height", types.Integer(r.newH))
	sd.Update("BitsPerComponent", types.Integer(1))
	sd.Update("ColorSpace", types.Name("DeviceGray"))
	setEncodedStream(&sd, r.jpegBytes, "CCITTFaxDecode", g4DecodeParms(r.newW, r.newH))
	return sd
}

func applyEncodedResultsToContext(ctx *model.Context, jobs []imageJob, results []encodedImageResult) error {
	skipStreamObjs := make(map[int]bool, len(jobs))
	layers := make(map[mrcLayerKey]mrcLayerRefs)
	for i := range jobs {
		skipStreamObjs[jobs[i].objNr] = true
		r := &results[i]
		if !r.changed {
			continue
		}
		entry := ctx.Table[jobs[i].objNr]
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !isImageStream(sd) {
			continue
		}
		switch r.kind {
		case kindJPEG:
			if r.smaskChanged && jobs[i].canResizeSMask {
				mEntry := ctx.Table[jobs[i].smaskObjNr]
				if mEntry == nil || mEntry.Free {
					continue
				}
				mSD, ok := mEntry.Object.(types.StreamDict)
				if !ok || !isImageStream(mSD) {
					continue
				}
				mSD.Dict = jpegBaseDict(mSD.Dict)
				mSD.Update("Width", types.Integer(r.smaskW))
				mSD.Update("Height", types.Integer(r.smaskH))
				mSD.Update("BitsPerComponent", types.Integer(8))
				mSD.Update("ColorSpace", types.Name("DeviceGray"))
				setEncodedStream(&mSD, r.smaskBytes, "FlateDecode", nil)
				mEntry.Object = mSD
				skipStreamObjs[jobs[i].smaskObjNr] = true
			}
			entry.Object = applyJPEG(sd, r)
		case kindG4:
			entry.Object = applyG4(sd, r)
		case kindMRC:
			dup, err := applyMRC(ctx, jobs[i].objNr, r, layers)
			if err != nil {
				return err
			}
			jobs[i].duplicate = dup
		}
	}

	spSubset := startProf()
	subsetEmbeddedFonts(ctx)
	spSubset.add(func(p *CompressProfile) *atomic.Int64 { return &p.SubsetFontsNs })
	spPrune := startProf()
	pruneAndNormalizePDF(ctx, skipStreamObjs)
	spPrune.add(func(p *CompressProfile) *atomic.Int64 { return &p.PruneNs })

	c := context.Background()
	spOpt := startProf()
	if err := api.OptimizeContext(c, ctx); err != nil {
		spOpt.add(func(p *CompressProfile) *atomic.Int64 { return &p.OptimizeCtxNs })
		return err
	}
	spOpt.add(func(p *CompressProfile) *atomic.Int64 { return &p.OptimizeCtxNs })
	for i := range jobs {
		if results[i].kind != kindMRC {
			jobs[i].duplicate = ctx.Optimize != nil && ctx.Optimize.DuplicateImages[jobs[i].objNr] != nil
		}
	}
	return nil
}

func applyEncodedResultsAndWrite(ctx *model.Context, jobs []imageJob, results []encodedImageResult, outPath string) (int64, int, error) {
	if err := applyEncodedResultsToContext(ctx, jobs, results); err != nil {
		return 0, 0, err
	}

	if err := api.WriteContextFile(context.Background(), ctx, outPath); err != nil {
		return 0, 0, err
	}

	pages, err := countPagesRelaxed(outPath)
	if err != nil {
		return 0, 0, err
	}

	st, err := os.Stat(outPath)
	if err != nil {
		return 0, 0, err
	}

	return st.Size(), pages, nil
}

func canCoDownsampleSMask(ctx *model.Context, smaskSD *types.StreamDict, wantW, wantH int) bool {
	if smaskSD.Dict.HasEntry("Matte") || smaskSD.Dict.HasEntry("Mask") || smaskSD.Dict.HasEntry("SMask") {
		return false
	}
	if im := smaskSD.BooleanEntry("ImageMask"); im != nil && *im {
		return false
	}
	sw, sh, ok := resolveImageDimensions(ctx, smaskSD)
	if !ok || sw != wantW || sh != wantH || exceedsPixelLimit(sw, sh) {
		return false
	}
	comp, isGray, ok := resolveColorComponents(ctx, smaskSD)
	if !ok || !isGray || comp != 1 {
		return false
	}
	if obj, found := smaskSD.Dict.Find("BitsPerComponent"); found {
		value, err := ctx.DereferenceInteger(obj)
		if err != nil || value == nil || *value != 8 {
			return false
		}
	}
	inv, ok := classifyDecodeArray(ctx, smaskSD, 1)
	if !ok || inv {
		return false
	}
	fpl := nonCryptFilters(smaskSD)
	return len(fpl) == 0 || (len(fpl) == 1 && fpl[0].Name == "FlateDecode")
}

func decodeSMaskGray(job *imageJob, useDecodedCache bool) (*image.Gray, bool) {
	if useDecodedCache && job.smaskDecodeTried {
		return job.smaskDecoded, job.smaskDecoded != nil
	}
	sdCopy := job.smaskSD
	sdCopy.Content = nil
	if err := sdCopy.DecodeWithLimit(maxStreamDecodeBytes); err != nil {
		if useDecodedCache {
			job.smaskDecodeTried = true
		}
		return nil, false
	}
	expected := job.w * job.h
	if len(sdCopy.Content) < expected {
		if useDecodedCache {
			job.smaskDecodeTried = true
		}
		return nil, false
	}
	gray := image.NewGray(image.Rect(0, 0, job.w, job.h))
	copy(gray.Pix, sdCopy.Content[:expected])
	if useDecodedCache {
		job.smaskDecoded = gray
		job.smaskDecodeTried = true
	}
	return gray, true
}

func compressGrayFlate(gray *image.Gray) ([]byte, bool) {
	b := gray.Bounds()
	w, h := b.Dx(), b.Dy()
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	if err != nil {
		return nil, false
	}
	if b.Min == gray.Rect.Min && gray.Stride == w {
		if _, err := zw.Write(gray.Pix[:w*h]); err != nil {
			_ = zw.Close()
			return nil, false
		}
	} else {
		rowStart := gray.PixOffset(b.Min.X, b.Min.Y)
		for y := range h {
			if _, err := zw.Write(gray.Pix[rowStart+y*gray.Stride : rowStart+y*gray.Stride+w]); err != nil {
				_ = zw.Close()
				return nil, false
			}
		}
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func collectMaskRefCounts(ctx *model.Context) map[int]int {
	masks := make(map[int]int)
	for _, entry := range ctx.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		var dict types.Dict
		switch o := entry.Object.(type) {
		case types.StreamDict:
			dict = o.Dict
		case types.Dict:
			dict = o
		default:
			continue
		}
		for _, key := range []string{"SMask", "Mask"} {
			if ir := dict.IndirectRefEntry(key); ir != nil {
				masks[int(ir.ObjectNumber)]++
			}
		}
	}
	return masks
}

func isImageStream(sd types.StreamDict) bool {
	sub := sd.Subtype()
	return sub != nil && *sub == "Image"
}

func isTiledStripImage(w, h int) bool {
	return (w >= h*3 && h <= 360) || (h >= w*3 && w <= 360)
}

func nonCryptFilters(sd *types.StreamDict) []types.PDFFilter {
	fpl := sd.FilterPipeline
	if len(fpl) > 0 && fpl[0].Name == "Crypt" {
		return fpl[1:]
	}
	return fpl
}

func isFlateDCTPipeline(sd *types.StreamDict) bool {
	fpl := nonCryptFilters(sd)
	return len(fpl) == 2 && fpl[0].Name == "FlateDecode" && fpl[1].Name == "DCTDecode"
}

func decodeJPEGBytes(rawJPEG []byte, w, h, expectedComp int, decodeInverted bool, dctColorTransformZero bool) (image.Image, bool, bool) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(rawJPEG))
	if err != nil || cfg.Width != w || cfg.Height != h {
		return nil, false, false
	}
	checkRGB := expectedComp == 3
	configRGB := cfg.ColorModel == color.RGBAModel
	wantRGB := configRGB
	if checkRGB {
		preTransform, hasPreAdobe, _, hasPostAdobe := scanJPEGAdobeAPP14(rawJPEG)
		if hasPostAdobe {
			// PDF viewers can disagree on APP14 after the first scan. Keep the original DCT.
			return nil, false, false
		}
		if hasPreAdobe {
			wantRGB = preTransform == 0
		} else if dctColorTransformZero {
			wantRGB = true
		}
		if configRGB != wantRGB {
			return nil, false, false
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(rawJPEG))
	if err != nil {
		return nil, false, false
	}
	// Markers after the scan can change the color model after DecodeConfig returns.
	if _, rgb := img.(*image.RGBA); checkRGB && rgb != wantRGB {
		return nil, false, false
	}
	b := img.Bounds()
	if b.Dx() != w || b.Dy() != h {
		return nil, false, false
	}
	switch v := img.(type) {
	case *image.Gray:
		if expectedComp != 1 {
			return nil, false, false
		}
		if decodeInverted {
			return invertGrayImage(v), true, true
		}
		return v, true, true
	case *image.CMYK:
		if expectedComp != 4 {
			return nil, false, false
		}
		// Go's image/jpeg unconditionally applies Adobe's 255-v inversion to 4-comp CMYK/YCCK streams.
		// Therefore /Decode [1 0 1 0 1 0 1 0] cancels Go's inversion (invert=false), while
		// default /Decode [0 1 0 1 0 1 0 1] requires re-inverting back (invert=true).
		return cmykToRGBA(v, !decodeInverted), false, true
	default:
		if expectedComp != 3 {
			return nil, false, false
		}
		if decodeInverted {
			return invertColorImage(img), false, true
		}
		return img, false, true
	}
}

func resolveImageDimensions(ctx *model.Context, sd *types.StreamDict) (int, int, bool) {
	wObj, okW := sd.Dict.Find("Width")
	hObj, okH := sd.Dict.Find("Height")
	if !okW || !okH {
		return 0, 0, false
	}
	wVal, errW := ctx.DereferenceInteger(wObj)
	hVal, errH := ctx.DereferenceInteger(hObj)
	if errW != nil || errH != nil || wVal == nil || hVal == nil {
		return 0, 0, false
	}
	if *wVal <= 0 || *hVal <= 0 {
		return 0, 0, false
	}
	return int(*wVal), int(*hVal), true
}

func decompressZlib(raw []byte) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	var out bytes.Buffer
	_, err = io.Copy(&out, io.LimitReader(zr, maxStreamDecodeBytes+1))
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if err == io.ErrUnexpectedEOF && out.Len() == 0 {
		return nil, err
	}
	if int64(out.Len()) > maxStreamDecodeBytes {
		return nil, fmt.Errorf("decoded stream exceeds limit")
	}
	return out.Bytes(), nil
}

func resolveNamedColorSpace(name string) (int, bool, bool) {
	switch name {
	case "DeviceRGB":
		return 3, false, true
	case "DeviceGray":
		return 1, true, true
	case "DeviceCMYK":
		return 4, false, true
	default:
		return 0, false, false
	}
}

func resolveColorComponents(ctx *model.Context, sd *types.StreamDict) (comp int, isGray bool, ok bool) {
	csObj, found := sd.Dict.Find("ColorSpace")
	if !found || csObj == nil {
		return 0, false, false
	}

	deref, err := ctx.Dereference(csObj)
	if err != nil {
		return 0, false, false
	}

	switch cs := deref.(type) {
	case types.Name:
		return resolveNamedColorSpace(cs.Value())
	case types.Array:
		if len(cs) == 0 {
			return 0, false, false
		}
		csName, okName := cs[0].(types.Name)
		if !okName {
			return 0, false, false
		}
		if len(cs) == 1 {
			return resolveNamedColorSpace(csName.Value())
		}
		switch csName.Value() {
		case "CalGray":
			return 1, true, true
		case "CalRGB":
			return 3, false, true
		case "ICCBased":
			iccSD, _, err := ctx.DereferenceStreamDict(cs[1])
			if err != nil || iccSD == nil {
				return 0, false, false
			}
			nPtr := iccSD.IntEntry("N")
			if nPtr == nil {
				return 0, false, false
			}
			n := *nPtr
			if n != 1 && n != 3 && n != 4 {
				return 0, false, false
			}
			if rangeObj, hasRange := iccSD.Dict.Find("Range"); hasRange && rangeObj != nil {
				rangeArr, err := ctx.DereferenceArray(rangeObj)
				if err != nil || len(rangeArr) != n*2 {
					return 0, false, false
				}
				for i := 0; i < n; i++ {
					rMin, errMin := ctx.DereferenceNumber(rangeArr[i*2])
					rMax, errMax := ctx.DereferenceNumber(rangeArr[i*2+1])
					if errMin != nil || errMax != nil || math.Abs(rMin) >= 1e-4 || math.Abs(rMax-1) >= 1e-4 {
						return 0, false, false
					}
				}
			}
			return n, n == 1, true
		default:
			return 0, false, false
		}
	default:
		return 0, false, false
	}
}

func classifyDecodeArray(ctx *model.Context, sd *types.StreamDict, comp int) (inverted bool, supported bool) {
	decObj, found := sd.Dict.Find("Decode")
	if !found || decObj == nil {
		return false, true
	}
	arr, err := ctx.DereferenceArray(decObj)
	if err != nil || len(arr) != comp*2 {
		return false, false
	}
	allIdentity := true
	allInverted := true
	for i := 0; i < comp; i++ {
		dMin, errMin := ctx.DereferenceNumber(arr[i*2])
		dMax, errMax := ctx.DereferenceNumber(arr[i*2+1])
		if errMin != nil || errMax != nil {
			return false, false
		}
		if math.Abs(dMin) >= 1e-4 || math.Abs(dMax-1) >= 1e-4 {
			allIdentity = false
		}
		if math.Abs(dMin-1) >= 1e-4 || math.Abs(dMax) >= 1e-4 {
			allInverted = false
		}
	}
	if allIdentity {
		return false, true
	}
	if allInverted {
		return true, true
	}
	return false, false
}

func smaskHasMatte(ctx *model.Context, sd *types.StreamDict) bool {
	smObj, found := sd.Dict.Find("SMask")
	if !found || smObj == nil {
		return false
	}
	if name, ok := smObj.(types.Name); ok && name.Value() == "None" {
		return false
	}
	smSD, _, err := ctx.DereferenceStreamDict(smObj)
	if err != nil || smSD == nil {
		return true
	}
	return smSD.Dict.HasEntry("Matte")
}

func hasDCTColorTransformZero(ctx *model.Context, sd *types.StreamDict) bool {
	dctIdx := -1
	for i, f := range sd.FilterPipeline {
		if f.Name == "DCTDecode" {
			dctIdx = i
			if f.DecodeParms != nil {
				if ct := f.DecodeParms.IntEntry("ColorTransform"); ct != nil && *ct == 0 {
					return true
				}
			}
			break
		}
	}
	dpObj, found := sd.Dict.Find("DecodeParms")
	if !found || dpObj == nil {
		return false
	}
	if dpDict, err := ctx.DereferenceDict(dpObj); err == nil && dpDict != nil {
		if ct := dpDict.IntEntry("ColorTransform"); ct != nil && *ct == 0 {
			return true
		}
		return false
	}
	if dpArr, err := ctx.DereferenceArray(dpObj); err == nil && dctIdx >= 0 && dctIdx < len(dpArr) {
		if dpDict, err := ctx.DereferenceDict(dpArr[dctIdx]); err == nil && dpDict != nil {
			if ct := dpDict.IntEntry("ColorTransform"); ct != nil && *ct == 0 {
				return true
			}
		}
	}
	return false
}

// adobeAPP14ColorTransform returns the last complete Adobe transform before the first scan.
func adobeAPP14ColorTransform(data []byte) (transform byte, found bool) {
	transform, found, _, _ = scanJPEGAdobeAPP14(data)
	return transform, found
}

// scanJPEGAdobeAPP14 records the last Adobe transform on each side of the first SOS.
func scanJPEGAdobeAPP14(data []byte) (preTransform byte, hasPreAdobe bool, lastTransform byte, hasPostAdobe bool) {
	if !hasJPEGMagic(data) {
		return
	}
	afterSOS := false
	for pos := 2; pos < len(data); {
		// Both entropy data and stray bytes between segments end at the next
		// marker prefix. Skip fill, stuffed bytes and standalone markers below.
		n := bytes.IndexByte(data[pos:], 0xff)
		if n < 0 {
			break
		}
		pos += n
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 {
			break
		}
		if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if len(data)-pos < 2 {
			break
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || segLen > len(data)-pos {
			break
		}
		payload := data[pos+2 : pos+segLen]
		switch marker {
		case 0xDA:
			afterSOS = true
		case 0xEE:
			if segLen >= 14 && bytes.HasPrefix(payload, []byte("Adobe")) {
				if afterSOS {
					lastTransform, hasPostAdobe = payload[11], true
				} else {
					preTransform, hasPreAdobe = payload[11], true
				}
			}
		}
		pos += segLen
	}
	return
}

func invertGrayImage(src *image.Gray) *image.Gray {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		srcRow := (b.Min.Y+y-src.Rect.Min.Y)*src.Stride + (b.Min.X - src.Rect.Min.X)
		dstRow := y * dst.Stride
		for x := 0; x < w; x++ {
			dst.Pix[dstRow+x] = 255 - src.Pix[srcRow+x]
		}
	}
	return dst
}

func invertColorImage(src image.Image) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		dstRow := y * dst.Stride
		for x := 0; x < w; x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			di := dstRow + x*4
			dst.Pix[di] = 255 - uint8(r>>8)
			dst.Pix[di+1] = 255 - uint8(g>>8)
			dst.Pix[di+2] = 255 - uint8(bl>>8)
			dst.Pix[di+3] = uint8(a >> 8)
		}
	}
	return dst
}

func cmykToRGBA(src *image.CMYK, inverted bool) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(b)
	for y := 0; y < h; y++ {
		srcRow := y * src.Stride
		dstRow := y * dst.Stride
		for x := 0; x < w; x++ {
			si := srcRow + x*4
			di := dstRow + x*4
			c, m, yel, k := src.Pix[si], src.Pix[si+1], src.Pix[si+2], src.Pix[si+3]
			if inverted {
				c = 255 - c
				m = 255 - m
				yel = 255 - yel
				k = 255 - k
			}
			r, g, bl := color.CMYKToRGB(c, m, yel, k)
			dst.Pix[di] = r
			dst.Pix[di+1] = g
			dst.Pix[di+2] = bl
			dst.Pix[di+3] = 255
		}
	}
	return dst
}

func resizeDimensions(w, h, maxLongEdge int) (int, int) {
	longEdge := max(w, h)
	if maxLongEdge <= 0 || longEdge <= maxLongEdge {
		return w, h
	}
	scale := float64(maxLongEdge) / float64(longEdge)
	return max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale)))
}

func resizeIfNeeded(src image.Image, maxLongEdge int, isGray bool, isStrip bool) image.Image {
	b := src.Bounds()
	newW, newH := resizeDimensions(b.Dx(), b.Dy(), maxLongEdge)
	if newW == b.Dx() && newH == b.Dy() {
		return src
	}

	k := kernelCatmullRom
	if isStrip {
		k = kernelBiLinear
	}

	if isGray {
		return resampleGray(src, newW, newH, k)
	}
	return resampleRGBA(src, newW, newH, k)
}

type PageDim struct {
	WidthPt  float64 `json:"widthPt"`
	HeightPt float64 `json:"heightPt"`
}

// DecodeBase64JPEG accepts the data URL or bare base64 supplied by a WebView canvas.
// pageIndex is zero-based for consistency with indexing the supplied JPEG slices.
func DecodeBase64JPEG(pageIndex int, raw string) ([]byte, error) {
	if idx := strings.Index(raw, ","); idx != -1 && strings.HasPrefix(raw[:idx], "data:") {
		raw = raw[idx+1:]
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("페이지 %d 디코딩 실패: %w", pageIndex+1, err)
	}
	return data, nil
}

// BuildPDFFromJPEGs assembles base64-encoded JPEG pages into a multi-page PDF.
func BuildPDFFromJPEGs(jpegBase64Pages []string, outputPath string, originalSize int64) (*CompressResult, error) {
	return BuildPDFFromJPEGsWithOptions(jpegBase64Pages, nil, outputPath, originalSize, TargetEdufineBytes)
}

func buildJPEGPagesFromBytes(rawPages [][]byte, pageDims []PageDim) ([]jpegPDFPage, error) {
	pages := make([]jpegPDFPage, 0, len(rawPages))
	for i, imgBytes := range rawPages {
		page, err := newJPEGPDFPage(imgBytes)
		if err != nil {
			return nil, fmt.Errorf("페이지 %d JPEG 확인 실패: %w", i+1, err)
		}
		if i < len(pageDims) {
			d := pageDims[i]
			if d.WidthPt > 0 && d.HeightPt > 0 && !math.IsInf(d.WidthPt, 0) && !math.IsInf(d.HeightPt, 0) {
				page.dim = types.Dim{Width: d.WidthPt, Height: d.HeightPt}
			}
		}
		pages = append(pages, page)
	}
	return pages, nil
}

// BuildPDFFromJPEGsWithOptions preserves page sizes in points and measures the assembled PDF.
func BuildPDFFromJPEGsWithOptions(jpegBase64Pages []string, pageDims []PageDim, outputPath string, originalSize, targetBytes int64) (*CompressResult, error) {
	targetBytes = ResolveTargetBytes(targetBytes)
	if len(jpegBase64Pages) == 0 {
		return nil, fmt.Errorf("PDF로 변환할 이미지 페이지가 없습니다")
	}
	if strings.TrimSpace(outputPath) == "" {
		return nil, fmt.Errorf("저장 경로가 비어 있습니다")
	}

	workDir, err := NewOwnedTempDir("edupdf-raster-*")
	if err != nil {
		return nil, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}
	defer os.RemoveAll(workDir)

	rawPages := make([][]byte, 0, len(jpegBase64Pages))
	for i, raw := range jpegBase64Pages {
		imgBytes, err := DecodeBase64JPEG(i, raw)
		if err != nil {
			return nil, err
		}
		rawPages = append(rawPages, imgBytes)
	}
	pages, err := buildJPEGPagesFromBytes(rawPages, pageDims)
	if err != nil {
		return nil, err
	}
	tempOut := filepath.Join(workDir, "rasterized.pdf")
	if err := importJPEGPagesToPDF(pages, tempOut, 1); err != nil {
		return nil, fmt.Errorf("이미지 PDF 생성 실패: %w", err)
	}
	if err := CopyFileAtomic(tempOut, outputPath); err != nil {
		return nil, fmt.Errorf("결과 PDF 저장 실패: %w", err)
	}

	st, err := os.Stat(outputPath)
	if err != nil {
		return nil, err
	}

	return &CompressResult{
		OutputPath:          outputPath,
		OriginalSize:        originalSize,
		CompressedSize:      st.Size(),
		TargetBytes:         targetBytes,
		PageCount:           len(pages),
		Passes:              1,
		UsedDPI:             0,
		UsedQuality:         0,
		NeedsRasterFallback: st.Size() > targetBytes,
		Engine:              "webview-raster",
	}, nil
}

// CopyFileAtomic stages a copy next to dst before replacing it.
func CopyFileAtomic(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.CreateTemp(filepath.Dir(dst), ".edupdf-*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if st, err := os.Stat(dst); err == nil {
		perm = st.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

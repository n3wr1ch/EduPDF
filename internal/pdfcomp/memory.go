package pdfcomp

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

// MemoryInput represents an in-memory PDF or image file passed to the compression engine.
type MemoryInput struct {
	Name string
	Data []byte
}

// InspectBytes returns metadata (size, page count, and kind) for an in-memory PDF or image.
func InspectBytes(name string, data []byte) (PDFFileInfo, error) {
	base := filepath.Base(name)
	if IsSupportedImageExt(name) {
		cfg, err := decodeImageConfigBytes(data)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			return PDFFileInfo{}, fmt.Errorf("유효한 이미지 파일이 아닙니다 (%s)", base)
		}
		if exceedsPixelLimit(cfg.Width, cfg.Height) {
			return PDFFileInfo{}, pixelLimitError(name)
		}
		return PDFFileInfo{
			Path:      name,
			Name:      base,
			Size:      int64(len(data)),
			PageCount: 1,
			Kind:      "image",
		}, nil
	}

	if !strings.EqualFold(filepath.Ext(name), ".pdf") {
		return PDFFileInfo{}, fmt.Errorf("지원하지 않는 파일 형식입니다 (%s)", base)
	}

	pageCount, err := countPagesBytesRelaxed(data)
	if err != nil {
		return PDFFileInfo{}, fmt.Errorf("PDF 페이지 확인 실패 (%s): %w", base, err)
	}

	return PDFFileInfo{
		Path:      name,
		Name:      base,
		Size:      int64(len(data)),
		PageCount: pageCount,
		Kind:      "pdf",
	}, nil
}

// MergeBytes converts any image entries to A4 PDFs and merges all inputs in exact order in memory.
func MergeBytes(inputs []MemoryInput) ([]byte, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("병합할 파일이 없습니다")
	}

	if len(inputs) == 1 && !IsSupportedImageExt(inputs[0].Name) {
		return inputs[0].Data, nil
	}

	pdfSlices := make([][]byte, len(inputs))
	for i, in := range inputs {
		if IsSupportedImageExt(in.Name) {
			converted, err := ConvertImageBytesToA4PDF(in.Name, in.Data)
			if err != nil {
				return nil, err
			}
			pdfSlices[i] = converted
		} else {
			pdfSlices[i] = in.Data
		}
	}

	if len(pdfSlices) == 1 {
		return pdfSlices[0], nil
	}

	conf := newRelaxedConfig()
	conf.Cmd = model.MERGECREATE
	return mergePDFBuffers(context.Background(), pdfSlices, conf)
}

// CompressBytesWithTarget merges inputs (if >1) and optimizes under targetBytes entirely in memory.
func CompressBytesWithTarget(inputs []MemoryInput, targetBytes int64, onProgress ProgressFunc) ([]byte, *CompressResult, error) {
	compactMode := IsCompactMode(targetBytes)
	targetBytes = ResolveTargetBytes(targetBytes)
	if len(inputs) == 0 {
		return nil, nil, fmt.Errorf("입력 PDF 파일이 없습니다")
	}

	var originalSize int64
	for _, in := range inputs {
		originalSize += int64(len(in.Data))
	}

	srcBytes := inputs[0].Data
	singleImageInput := len(inputs) == 1 && IsSupportedImageExt(inputs[0].Name)
	if singleImageInput {
		reportProgress(onProgress, 10, "이미지를 PDF 페이지로 변환 중...")
		converted, err := ConvertImageBytesToA4PDF(inputs[0].Name, inputs[0].Data)
		if err != nil {
			return nil, nil, err
		}
		srcBytes = converted
	} else if len(inputs) > 1 {
		reportProgress(onProgress, 10, fmt.Sprintf("파일 %d개를 하나의 PDF로 병합 중...", len(inputs)))
		merged, err := MergeBytes(inputs)
		if err != nil {
			return nil, nil, fmt.Errorf("파일 병합 실패: %w", err)
		}
		srcBytes = merged
		if runtime.GOOS == "js" {
			reportProgress(onProgress, 12, "병합 완료 · PDF 이미지 확인 중...")
		}
	}

	srcSize := int64(len(srcBytes))
	var srcPageCount int
	best, passesRun := optimizePDFPasses(
		srcSize,
		targetBytes,
		compactMode,
		onProgress,
		func() (*model.Context, error) {
			c, err := readPDFContextBytes(srcBytes)
			if err == nil && c != nil && srcPageCount == 0 {
				srcPageCount = c.PageCount
			}
			return c, err
		},
		func(_ string, ctx *model.Context) (int64, int, string, []byte, error) {
			var out bytes.Buffer
			spWrite := startProf()
			if err := api.WriteContext(context.Background(), ctx, &out); err != nil {
				spWrite.add(func(p *CompressProfile) *atomic.Int64 { return &p.WriteOutNs })
				return 0, 0, "", nil, err
			}
			spWrite.add(func(p *CompressProfile) *atomic.Int64 { return &p.WriteOutNs })
			outBytes := out.Bytes()
			return int64(len(outBytes)), 0, "", outBytes, nil
		},
	)

	// Never produce a larger file than the merged/original PDF source.
	if !best.hasResult || best.size > srcSize || (len(inputs) == 1 && !singleImageInput && best.size == srcSize) {
		best = passCandidate{hasResult: true, data: srcBytes, size: srcSize}
	}

	// Validate candidate before returning; fall back to srcBytes on error or page-count mismatch.
	if len(best.data) > 0 && (len(srcBytes) == 0 || &best.data[0] != &srcBytes[0]) {
		if pages, err := countPagesBytesRelaxed(best.data); err != nil || (srcPageCount > 0 && pages != srcPageCount) {
			best = passCandidate{hasResult: true, data: srcBytes, size: srcSize}
		} else {
			best.pages = pages
		}
	}

	reportProgress(onProgress, 92, "최종 PDF 데이터 마무리 중...")
	pageCount := best.pages
	if pageCount <= 0 {
		var err error
		pageCount, err = countPagesBytesRelaxed(best.data)
		if err != nil {
			return nil, nil, fmt.Errorf("생성된 PDF 검증 실패: %w", err)
		}
	}

	engine := "go-native"
	if runtime.GOOS == "js" {
		engine = "go-wasm"
	}

	needsFallback := best.size > targetBytes
	reportProgress(onProgress, 100, "에듀파인 최적화 완료")

	return best.data, &CompressResult{
		OutputPath:          "",
		OriginalSize:        originalSize,
		CompressedSize:      best.size,
		TargetBytes:         targetBytes,
		PageCount:           pageCount,
		Passes:              passesRun,
		UsedDPI:             best.spec.DPI,
		UsedQuality:         best.spec.Quality,
		NeedsRasterFallback: needsFallback,
		Engine:              engine,
	}, nil
}

// PlanRasterPagesBytes plans selective or full raster fallback on an in-memory PDF buffer.
func PlanRasterPagesBytes(pdfBytes []byte, targetBytes int64) (*RasterPagePlan, error) {
	report, err := AnalyzePageWeightsBytes(pdfBytes)
	if err != nil {
		return nil, err
	}
	plan := PlanRasterPages(report, ResolveTargetBytes(targetBytes))
	return &plan, nil
}

// BuildPDFFromJPEGsBytes assembles raw JPEG pages into an in-memory PDF preserving page dimensions.
func BuildPDFFromJPEGsBytes(jpegPages [][]byte, pageDims []PageDim, originalSize, targetBytes int64) ([]byte, *CompressResult, error) {
	targetBytes = ResolveTargetBytes(targetBytes)
	if len(jpegPages) == 0 {
		return nil, nil, fmt.Errorf("PDF로 변환할 이미지 페이지가 없습니다")
	}

	pages, err := buildJPEGPagesFromBytes(jpegPages, pageDims)
	if err != nil {
		return nil, nil, err
	}
	outBytes, err := importJPEGPagesToBytes(pages, 1)
	if err != nil {
		return nil, nil, fmt.Errorf("이미지 PDF 생성 실패: %w", err)
	}

	outSize := int64(len(outBytes))
	return outBytes, &CompressResult{
		OutputPath:          "",
		OriginalSize:        originalSize,
		CompressedSize:      outSize,
		TargetBytes:         targetBytes,
		PageCount:           len(pages),
		Passes:              1,
		NeedsRasterFallback: outSize > targetBytes,
		Engine:              "webview-raster",
	}, nil
}

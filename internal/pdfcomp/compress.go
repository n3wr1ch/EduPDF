package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	xdraw "golang.org/x/image/draw"
)

const (
	// TargetEdufineBytes is 9.5 MB (safety margin below Edufine's 10 MB upload limit).
	TargetEdufineBytes int64 = 9_961_472

	minImageBytesToProcess = 4096
	maxStreamDecodeBytes   = 256 * 1024 * 1024
)

func init() {
	api.DisableConfigDir()
}

// ProgressFunc reports compression progress (0-100) and a status message.
type ProgressFunc func(percent int, message string)

// PDFFileInfo describes basic metadata of an input PDF file.
type PDFFileInfo struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	PageCount int    `json:"pageCount"`
}

// CompressResult summarizes the outcome of compression and merging.
type CompressResult struct {
	OutputPath          string `json:"outputPath"`
	OriginalSize        int64  `json:"originalSize"`
	CompressedSize      int64  `json:"compressedSize"`
	PageCount           int    `json:"pageCount"`
	Passes              int    `json:"passes"`
	UsedDPI             int    `json:"usedDPI"`
	UsedQuality         int    `json:"usedQuality"`
	NeedsRasterFallback bool   `json:"needsRasterFallback"`
	Engine              string `json:"engine"`
}

type passSpec struct {
	DPI     int
	Quality int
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

// InspectFile returns size and page count for a PDF file.
func InspectFile(path string) (PDFFileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return PDFFileInfo{}, fmt.Errorf("파일 정보 확인 실패 (%s): %w", path, err)
	}
	if info.IsDir() {
		return PDFFileInfo{}, fmt.Errorf("폴더는 선택할 수 없습니다: %s", path)
	}

	pageCount, err := countPagesRelaxed(path)
	if err != nil {
		return PDFFileInfo{}, fmt.Errorf("PDF 페이지 확인 실패 (%s): %w", filepath.Base(path), err)
	}

	return PDFFileInfo{
		Path:      path,
		Name:      filepath.Base(path),
		Size:      info.Size(),
		PageCount: pageCount,
	}, nil
}

func countPagesRelaxed(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	conf := newRelaxedConfig()
	return api.PageCount(context.Background(), f, conf)
}

func edufinePassSchedule() []passSpec {
	return []passSpec{
		{DPI: 0, Quality: 85},
		{DPI: 200, Quality: 82},
		{DPI: 150, Quality: 74},
		{DPI: 120, Quality: 62},
		{DPI: 95, Quality: 50},
		{DPI: 75, Quality: 38},
	}
}

// CompressAndMerge merges inputPaths (if >1) and optimizes for Edufine (<= 9.5 MB).
func CompressAndMerge(inputPaths []string, outputPath string, onProgress ProgressFunc) (*CompressResult, error) {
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

	workDir, err := os.MkdirTemp("", "edupdf-*")
	if err != nil {
		return nil, fmt.Errorf("임시 작업 폴더 생성 실패: %w", err)
	}
	defer os.RemoveAll(workDir)

	srcPath := inputPaths[0]
	if len(inputPaths) > 1 {
		reportProgress(onProgress, 10, fmt.Sprintf("PDF %d개 파일 병합 중...", len(inputPaths)))
		mergedPath := filepath.Join(workDir, "merged.pdf")
		if err := MergeFiles(inputPaths, mergedPath); err != nil {
			return nil, fmt.Errorf("PDF 병합 실패: %w", err)
		}
		srcPath = mergedPath
	}

	srcStat, err := os.Stat(srcPath)
	if err != nil {
		return nil, fmt.Errorf("원본 확인 실패: %w", err)
	}

	passes := edufinePassSchedule()
	bestPath := srcPath
	bestSize := srcStat.Size()
	bestDPI := 0
	bestQuality := 0
	hasBest := false
	passesRun := 0

	for idx, spec := range passes {
		passesRun = idx + 1
		pct := 18 + int(float64(idx+1)/float64(len(passes))*68)
		if spec.DPI == 0 {
			reportProgress(onProgress, pct, fmt.Sprintf("최적화 %d/%d단계 진행 중 (원본 해상도 보존 · 고화질 압축)...", idx+1, len(passes)))
		} else {
			reportProgress(onProgress, pct, fmt.Sprintf("최적화 %d/%d단계 진행 중 (해상도 %d DPI · 품질 %d)...", idx+1, len(passes), spec.DPI, spec.Quality))
		}

		passOut := filepath.Join(workDir, fmt.Sprintf("pass_%d.pdf", idx+1))
		if err := compressOnce(srcPath, passOut, spec); err != nil {
			continue
		}

		st, err := os.Stat(passOut)
		if err != nil {
			continue
		}

		if !hasBest || st.Size() < bestSize {
			bestPath = passOut
			bestSize = st.Size()
			bestDPI = spec.DPI
			bestQuality = spec.Quality
			hasBest = true
		}

		if bestSize <= TargetEdufineBytes {
			break
		}
	}

	// Never produce a larger file than the merged/original input.
	if len(inputPaths) == 1 && bestSize >= originalSize {
		bestPath = srcPath
		bestSize = originalSize
	} else if len(inputPaths) > 1 && srcStat.Size() < bestSize {
		bestPath = srcPath
		bestSize = srcStat.Size()
	}

	reportProgress(onProgress, 92, "최종 PDF 파일 저장 중...")
	if err := copyFileAtomic(bestPath, outputPath); err != nil {
		return nil, fmt.Errorf("결과 파일 저장 실패: %w", err)
	}

	pageCount, err := countPagesRelaxed(outputPath)
	if err != nil {
		return nil, fmt.Errorf("생성된 PDF 검증 실패: %w", err)
	}

	finalStat, err := os.Stat(outputPath)
	if err != nil {
		return nil, err
	}

	needsFallback := finalStat.Size() > TargetEdufineBytes
	reportProgress(onProgress, 100, "에듀파인 최적화 완료")

	return &CompressResult{
		OutputPath:          outputPath,
		OriginalSize:        originalSize,
		CompressedSize:      finalStat.Size(),
		PageCount:           pageCount,
		Passes:              passesRun,
		UsedDPI:             bestDPI,
		UsedQuality:         bestQuality,
		NeedsRasterFallback: needsFallback,
		Engine:              "go-native",
	}, nil
}

// MergeFiles merges multiple PDFs into outPath using relaxed validation.
func MergeFiles(inputPaths []string, outPath string) error {
	if len(inputPaths) == 0 {
		return fmt.Errorf("병합할 파일이 없습니다")
	}
	if len(inputPaths) == 1 {
		return copyFileAtomic(inputPaths[0], outPath)
	}
	conf := newRelaxedConfig()
	conf.Cmd = model.MERGECREATE
	return api.MergeCreateFile(context.Background(), inputPaths, outPath, false, conf)
}

func compressOnce(srcPath, outPath string, spec passSpec) error {
	c := context.Background()
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()

	conf := newRelaxedConfig()
	ctx, err := api.ReadAndValidate(c, f, conf)
	if err != nil {
		return err
	}

	maskObjNrs := collectMaskObjectNumbers(ctx)
	maxLongEdge := 0
	if spec.DPI > 0 {
		maxLongEdge = int(math.Round(11.69 * float64(spec.DPI)))
	}

	for objNr, entry := range ctx.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		if maskObjNrs[objNr] {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !isImageStream(sd) {
			continue
		}
		if updated, changed := recompressImageStream(ctx, &sd, maxLongEdge, spec); changed {
			entry.Object = updated
		}
	}

	if err := api.OptimizeContext(c, ctx); err != nil {
		return err
	}

	if err := api.WriteContextFile(c, ctx, outPath); err != nil {
		return err
	}

	if _, err := countPagesRelaxed(outPath); err != nil {
		return err
	}

	return nil
}

func collectMaskObjectNumbers(ctx *model.Context) map[int]bool {
	masks := make(map[int]bool)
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
				masks[int(ir.ObjectNumber)] = true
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

func recompressImageStream(ctx *model.Context, sd *types.StreamDict, maxLongEdge int, spec passSpec) (types.StreamDict, bool) {
	if len(sd.Raw) < minImageBytesToProcess {
		return *sd, false
	}
	if im := sd.BooleanEntry("ImageMask"); im != nil && *im {
		return *sd, false
	}
	// Color-key or stencil Mask depends on exact lossless pixel values.
	if sd.Dict.HasEntry("Mask") {
		return *sd, false
	}
	if sd.HasEntry("SMaskInData") {
		if v := sd.IntEntry("SMaskInData"); v != nil && *v != 0 {
			return *sd, false
		}
	}

	w, h, ok := resolveImageDimensions(ctx, sd)
	if !ok || (w <= 64 && h <= 64) {
		return *sd, false
	}

	img, isGray, ok := decodePDFImage(ctx, sd, w, h)
	if !ok {
		return *sd, false
	}

	hasSMask := sd.Dict.HasEntry("SMask")
	isStrip := isTiledStripImage(w, h)

	effectiveLongEdge := 0
	if maxLongEdge > 0 && !hasSMask {
		effectiveLongEdge = maxLongEdge
	}

	resized := resizeIfNeeded(img, effectiveLongEdge, isGray, isStrip)
	bounds := resized.Bounds()
	newW, newH := bounds.Dx(), bounds.Dy()

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: spec.Quality}); err != nil {
		return *sd, false
	}

	jpegBytes := buf.Bytes()
	if len(jpegBytes) >= len(sd.Raw) {
		return *sd, false
	}

	l := int64(len(jpegBytes))
	updated := *sd
	updated.Raw = jpegBytes
	updated.Content = nil
	updated.StreamLength = &l
	updated.StreamLengthObjNr = nil
	updated.FilterPipeline = []types.PDFFilter{{Name: "DCTDecode"}}

	newDict := updated.Dict.Clone().(types.Dict)
	newDict.Update("Filter", types.Name("DCTDecode"))
	newDict.Update("Width", types.Integer(newW))
	newDict.Update("Height", types.Integer(newH))
	newDict.Update("BitsPerComponent", types.Integer(8))
	if isGray {
		newDict.Update("ColorSpace", types.Name("DeviceGray"))
	} else {
		newDict.Update("ColorSpace", types.Name("DeviceRGB"))
	}
	newDict.Update("Length", types.Integer(l))
	newDict.Delete("DecodeParms")
	newDict.Delete("Decode")
	newDict.Delete("Intent")
	newDict.Delete("ColorTransform")
	newDict.Delete("Interpolate")
	updated.Dict = newDict

	return updated, true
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

func decodeJPEGImage(ctx *model.Context, sd *types.StreamDict, rawJPEG []byte, w, h int) (image.Image, bool, bool) {
	img, err := jpeg.Decode(bytes.NewReader(rawJPEG))
	if err != nil {
		return nil, false, false
	}
	b := img.Bounds()
	if b.Dx() != w || b.Dy() != h {
		return nil, false, false
	}
	switch v := img.(type) {
	case *image.Gray:
		return v, true, true
	case *image.CMYK:
		inverted := isCMYKDecodeInverted(ctx, sd)
		return cmykToRGBA(v, inverted), false, true
	default:
		return img, false, true
	}
}

func decodePDFImage(ctx *model.Context, sd *types.StreamDict, w, h int) (image.Image, bool, bool) {
	fpl := nonCryptFilters(sd)

	if len(fpl) == 1 && fpl[0].Name == "DCTDecode" {
		return decodeJPEGImage(ctx, sd, sd.Raw, w, h)
	}

	if isFlateDCTPipeline(sd) {
		jpegBytes, err := decompressZlib(sd.Raw)
		if err != nil {
			return nil, false, false
		}
		return decodeJPEGImage(ctx, sd, jpegBytes, w, h)
	}

	if len(fpl) == 0 || (len(fpl) == 1 && fpl[0].Name == "FlateDecode") {
		bpc := 8
		if bpcPtr := sd.IntEntry("BitsPerComponent"); bpcPtr != nil {
			bpc = *bpcPtr
		}
		if bpc != 8 {
			return nil, false, false
		}

		comp, isGray, ok := resolveColorComponents(ctx, sd)
		if !ok {
			return nil, false, false
		}

		sdCopy := *sd
		sdCopy.Content = nil
		if err := sdCopy.DecodeWithLimit(maxStreamDecodeBytes); err != nil {
			return nil, false, false
		}

		expected := w * h * comp
		if len(sdCopy.Content) < expected {
			return nil, false, false
		}

		if isGray {
			gray := image.NewGray(image.Rect(0, 0, w, h))
			copy(gray.Pix, sdCopy.Content[:expected])
			return gray, true, true
		}

		rgba := image.NewRGBA(image.Rect(0, 0, w, h))
		data := sdCopy.Content
		pix := rgba.Pix
		for i := 0; i < w*h; i++ {
			srcIdx := i * 3
			dstIdx := i * 4
			pix[dstIdx] = data[srcIdx]
			pix[dstIdx+1] = data[srcIdx+1]
			pix[dstIdx+2] = data[srcIdx+2]
			pix[dstIdx+3] = 255
		}
		return rgba, false, true
	}

	return nil, false, false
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
		switch cs.Value() {
		case "DeviceRGB":
			return 3, false, true
		case "DeviceGray":
			return 1, true, true
		default:
			return 0, false, false
		}
	case types.Array:
		if len(cs) < 2 {
			return 0, false, false
		}
		csName, okName := cs[0].(types.Name)
		if !okName || csName.Value() != "ICCBased" {
			return 0, false, false
		}
		ir, okRef := cs[1].(types.IndirectRef)
		if !okRef {
			return 0, false, false
		}
		iccSD, _, err := ctx.DereferenceStreamDict(ir)
		if err != nil || iccSD == nil {
			return 0, false, false
		}
		nPtr := iccSD.IntEntry("N")
		if nPtr == nil {
			return 0, false, false
		}
		switch *nPtr {
		case 1:
			return 1, true, true
		case 3:
			return 3, false, true
		default:
			return 0, false, false
		}
	default:
		return 0, false, false
	}
}

func isCMYKDecodeInverted(ctx *model.Context, sd *types.StreamDict) bool {
	decObj, found := sd.Dict.Find("Decode")
	if !found {
		return false
	}
	arr, err := ctx.DereferenceArray(decObj)
	if err != nil || len(arr) != 8 {
		return false
	}
	first, err := ctx.DereferenceNumber(arr[0])
	if err != nil {
		return false
	}
	return first > 0.5
}

func cmykToRGBA(src *image.CMYK, inverted bool) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := src.CMYKAt(x, y)
			if inverted {
				c.C = 255 - c.C
				c.M = 255 - c.M
				c.Y = 255 - c.Y
				c.K = 255 - c.K
			}
			r, g, bl := color.CMYKToRGB(c.C, c.M, c.Y, c.K)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: 255})
		}
	}
	return dst
}

func resizeIfNeeded(src image.Image, maxLongEdge int, isGray bool, isStrip bool) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	longEdge := w
	if h > longEdge {
		longEdge = h
	}
	if maxLongEdge <= 0 || longEdge <= maxLongEdge {
		return src
	}

	scale := float64(maxLongEdge) / float64(longEdge)
	newW := int(math.Round(float64(w) * scale))
	newH := int(math.Round(float64(h) * scale))
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}

	scaler := xdraw.CatmullRom
	if isStrip {
		scaler = xdraw.BiLinear
	}

	dstRect := image.Rect(0, 0, newW, newH)
	if isGray {
		dst := image.NewGray(dstRect)
		scaler.Scale(dst, dstRect, src, b, xdraw.Src, nil)
		return dst
	}
	dst := image.NewRGBA(dstRect)
	scaler.Scale(dst, dstRect, src, b, xdraw.Src, nil)
	return dst
}

// BuildPDFFromJPEGs assembles base64-encoded JPEG pages into a multi-page PDF.
func BuildPDFFromJPEGs(jpegBase64Pages []string, outputPath string, originalSize int64) (*CompressResult, error) {
	if len(jpegBase64Pages) == 0 {
		return nil, fmt.Errorf("PDF로 변환할 이미지 페이지가 없습니다")
	}
	if strings.TrimSpace(outputPath) == "" {
		return nil, fmt.Errorf("저장 경로가 비어 있습니다")
	}

	workDir, err := os.MkdirTemp("", "edupdf-raster-*")
	if err != nil {
		return nil, fmt.Errorf("임시 폴더 생성 실패: %w", err)
	}
	defer os.RemoveAll(workDir)

	jpgPaths := make([]string, 0, len(jpegBase64Pages))
	for i, raw := range jpegBase64Pages {
		payload := raw
		if idx := strings.Index(payload, ","); idx != -1 && strings.HasPrefix(payload[:idx], "data:") {
			payload = payload[idx+1:]
		}
		imgBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
		if err != nil {
			return nil, fmt.Errorf("페이지 %d 디코딩 실패: %w", i+1, err)
		}
		jpgPath := filepath.Join(workDir, fmt.Sprintf("page_%04d.jpg", i+1))
		if err := os.WriteFile(jpgPath, imgBytes, 0o600); err != nil {
			return nil, fmt.Errorf("임시 이미지 저장 실패: %w", err)
		}
		jpgPaths = append(jpgPaths, jpgPath)
	}

	tempOut := filepath.Join(workDir, "rasterized.pdf")
	imp := api.DefaultImportConfig()
	conf := newRelaxedConfig()
	conf.Cmd = model.IMPORTIMAGES

	if err := api.ImportImagesFile(context.Background(), jpgPaths, tempOut, imp, conf); err != nil {
		return nil, fmt.Errorf("이미지 PDF 생성 실패: %w", err)
	}

	if err := copyFileAtomic(tempOut, outputPath); err != nil {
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
		PageCount:           len(jpgPaths),
		Passes:              1,
		UsedDPI:             0,
		UsedQuality:         0,
		NeedsRasterFallback: false,
		Engine:              "webview-raster",
	}, nil
}

func copyFileAtomic(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

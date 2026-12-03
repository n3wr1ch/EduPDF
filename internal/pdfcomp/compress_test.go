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
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func makeScannedPageImage(seed uint32, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	state := seed*1664525 + 1013904223
	pix := img.Pix
	for y := 0; y < h; y++ {
		isTextBand := (y%48 >= 12 && y%48 <= 22) && y > 180 && y < h-180
		for x := 0; x < w; x++ {
			state = state*1664525 + 1013904223
			noise := uint8((state >> 24) & 0x3F)
			r := 215 + noise/2
			g := 212 + noise/2
			b := 206 + noise/2
			if isTextBand && x > 180 && x < w-180 && ((x/7+y/3)%5 != 0) {
				r = 35 + noise
				g = 40 + noise
				b = 48 + noise
			}
			idx := (y*w + x) * 4
			pix[idx] = r
			pix[idx+1] = g
			pix[idx+2] = b
			pix[idx+3] = 255
		}
	}
	return img
}

func buildLargeScannedPDF(t *testing.T, dir string, name string, pages int, w, h int) string {
	t.Helper()
	imgPaths := make([]string, 0, pages)
	for i := 0; i < pages; i++ {
		img := makeScannedPageImage(uint32(i+1), w, h)
		p := filepath.Join(dir, fmt.Sprintf("%s_page_%d.png", name, i+1))
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("create png: %v", err)
		}
		if err := png.Encode(f, img); err != nil {
			f.Close()
			t.Fatalf("encode png: %v", err)
		}
		f.Close()
		imgPaths = append(imgPaths, p)
	}

	outPDF := filepath.Join(dir, name+".pdf")
	imp := api.DefaultImportConfig()
	conf := newRelaxedConfig()
	if err := api.ImportImagesFile(context.Background(), imgPaths, outPDF, imp, conf); err != nil {
		t.Fatalf("import images to pdf: %v", err)
	}
	return outPDF
}

func TestCompressEdufineUnder10MB(t *testing.T) {
	dir := t.TempDir()
	inPDF := buildLargeScannedPDF(t, dir, "large_scan", 4, 2200, 3000)

	inStat, err := os.Stat(inPDF)
	if err != nil {
		t.Fatalf("stat input: %v", err)
	}
	if inStat.Size() <= 12*1024*1024 {
		t.Fatalf("expected test PDF > 12MB, got %d bytes", inStat.Size())
	}

	outPDF := filepath.Join(dir, "out_edufine.pdf")
	start := time.Now()
	res, err := CompressAndMerge([]string{inPDF}, outPDF, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CompressAndMerge failed: %v", err)
	}

	t.Logf("Edufine mode: %.2f MB -> %.2f MB (passes=%d, dpi=%d, q=%d, pages=%d, elapsed=%v)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.Passes, res.UsedDPI, res.UsedQuality, res.PageCount, elapsed)

	if res.PageCount != 4 {
		t.Fatalf("expected 4 pages, got %d", res.PageCount)
	}
	if res.CompressedSize > TargetEdufineBytes {
		t.Fatalf("expected compressed size <= %d, got %d", TargetEdufineBytes, res.CompressedSize)
	}
	if res.CompressedSize >= res.OriginalSize/2 {
		t.Fatalf("expected >50%% reduction, orig=%d comp=%d", res.OriginalSize, res.CompressedSize)
	}
	if res.NeedsRasterFallback {
		t.Fatalf("expected NeedsRasterFallback=false, got true")
	}
}

func TestCompressMultiPassParallel(t *testing.T) {
	dir := t.TempDir()
	inPDF := buildLargeScannedPDF(t, dir, "multi_pass_scan", 8, 2200, 3000)

	outPDF := filepath.Join(dir, "out_multipass.pdf")
	start := time.Now()
	res, err := CompressAndMerge([]string{inPDF}, outPDF, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CompressAndMerge multi-pass failed: %v", err)
	}

	t.Logf("Multi-pass parallel: %.2f MB -> %.2f MB (passes=%d, dpi=%d, q=%d, pages=%d, elapsed=%v)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.Passes, res.UsedDPI, res.UsedQuality, res.PageCount, elapsed)

	if res.PageCount != 8 {
		t.Fatalf("expected 8 pages, got %d", res.PageCount)
	}
	if res.Passes < 2 {
		t.Fatalf("expected multi-pass compression (passes >= 2), got %d", res.Passes)
	}
	if res.CompressedSize > TargetEdufineBytes {
		t.Fatalf("expected compressed size <= %d, got %d", TargetEdufineBytes, res.CompressedSize)
	}
	if res.NeedsRasterFallback {
		t.Fatalf("expected NeedsRasterFallback=false, got true")
	}
}

func TestCompressHorizontalStripsNoSeams(t *testing.T) {
	dir := t.TempDir()
	// Create 6 stacked 2000x100 horizontal strips (simulating HWP/Office photo tiling).
	stripPDFs := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		img := makeScannedPageImage(uint32(10+i), 2000, 100)
		p := filepath.Join(dir, fmt.Sprintf("strip_%d.png", i))
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("create strip png: %v", err)
		}
		if err := png.Encode(f, img); err != nil {
			f.Close()
			t.Fatalf("encode strip png: %v", err)
		}
		f.Close()

		pdfPath := filepath.Join(dir, fmt.Sprintf("strip_%d.pdf", i))
		if err := api.ImportImagesFile(context.Background(), []string{p}, pdfPath, api.DefaultImportConfig(), newRelaxedConfig()); err != nil {
			t.Fatalf("import strip: %v", err)
		}
		stripPDFs = append(stripPDFs, pdfPath)
	}

	mergedIn := filepath.Join(dir, "strips_merged.pdf")
	if err := MergeFiles(stripPDFs, mergedIn); err != nil {
		t.Fatalf("merge strips: %v", err)
	}

	// Inject /Interpolate true on all image dicts to verify it gets stripped.
	fIn, err := os.Open(mergedIn)
	if err != nil {
		t.Fatalf("open merged strips: %v", err)
	}
	ctxIn, err := api.ReadAndValidate(context.Background(), fIn, newRelaxedConfig())
	fIn.Close()
	if err != nil {
		t.Fatalf("read merged strips: %v", err)
	}
	for _, entry := range ctxIn.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
			sd.Dict.Update("Interpolate", types.Boolean(true))
			entry.Object = sd
		}
	}
	interpIn := filepath.Join(dir, "strips_with_interp.pdf")
	if err := api.WriteContextFile(context.Background(), ctxIn, interpIn); err != nil {
		t.Fatalf("write interp strips: %v", err)
	}

	outPDF := filepath.Join(dir, "strips_out.pdf")
	res, err := CompressAndMerge([]string{interpIn}, outPDF, nil)
	if err != nil {
		t.Fatalf("compress strips failed: %v", err)
	}

	t.Logf("Strips test: %.2f MB -> %.2f MB (passes=%d, dpi=%d, q=%d)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.Passes, res.UsedDPI, res.UsedQuality)

	if res.CompressedSize >= res.OriginalSize {
		t.Fatalf("expected compressed size < original: comp=%d orig=%d", res.CompressedSize, res.OriginalSize)
	}
	if res.CompressedSize > TargetEdufineBytes {
		t.Fatalf("expected <= %d bytes, got %d", TargetEdufineBytes, res.CompressedSize)
	}

	fOut, err := os.Open(outPDF)
	if err != nil {
		t.Fatalf("open outPDF: %v", err)
	}
	defer fOut.Close()
	ctxOut, err := api.ReadAndValidate(context.Background(), fOut, newRelaxedConfig())
	if err != nil {
		t.Fatalf("read outPDF: %v", err)
	}

	imgCount := 0
	for _, entry := range ctxOut.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		imgCount++
		w := sd.IntEntry("Width")
		h := sd.IntEntry("Height")
		if w == nil || h == nil || *w != 2000 || *h != 100 {
			t.Fatalf("strip dimensions altered: got %v x %v, want 2000 x 100", w, h)
		}
		if sd.Dict.HasEntry("Interpolate") {
			t.Fatalf("expected /Interpolate to be removed from image dict")
		}
	}
	if imgCount != 6 {
		t.Fatalf("expected 6 image strips, got %d", imgCount)
	}
}

func TestMergeTwoPDFs(t *testing.T) {
	dir := t.TempDir()
	pdf1 := buildLargeScannedPDF(t, dir, "part1", 2, 800, 1000)
	pdf2 := buildLargeScannedPDF(t, dir, "part2", 2, 800, 1000)

	outPDF := filepath.Join(dir, "merged.pdf")
	res, err := CompressAndMerge([]string{pdf1, pdf2}, outPDF, nil)
	if err != nil {
		t.Fatalf("merge+compress failed: %v", err)
	}
	if res.PageCount != 4 {
		t.Fatalf("expected 4 merged pages, got %d", res.PageCount)
	}
}

func TestBuildPDFFromJPEGs(t *testing.T) {
	dir := t.TempDir()
	var pages []string
	for i := 0; i < 2; i++ {
		img := image.NewRGBA(image.Rect(0, 0, 600, 800))
		for y := 0; y < 800; y++ {
			for x := 0; x < 600; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 200, A: 255})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
			t.Fatalf("jpeg encode: %v", err)
		}
		b64 := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
		pages = append(pages, b64)
	}

	outPDF := filepath.Join(dir, "from_jpegs.pdf")
	res, err := BuildPDFFromJPEGs(pages, outPDF, 500000)
	if err != nil {
		t.Fatalf("BuildPDFFromJPEGs failed: %v", err)
	}
	if res.PageCount != 2 {
		t.Fatalf("expected 2 pages, got %d", res.PageCount)
	}
	if res.CompressedSize <= 0 {
		t.Fatalf("expected positive output size")
	}
}

func TestCompressFlateDCTDualFilter(t *testing.T) {
	dir := t.TempDir()
	img := makeScannedPageImage(99, 1800, 900)
	jpgPath := filepath.Join(dir, "highq.jpg")
	jf, err := os.Create(jpgPath)
	if err != nil {
		t.Fatalf("create jpg: %v", err)
	}
	if err := jpeg.Encode(jf, img, &jpeg.Options{Quality: 98}); err != nil {
		jf.Close()
		t.Fatalf("encode jpg: %v", err)
	}
	jf.Close()

	basePDF := filepath.Join(dir, "base_jpg.pdf")
	if err := api.ImportImagesFile(context.Background(), []string{jpgPath}, basePDF, api.DefaultImportConfig(), newRelaxedConfig()); err != nil {
		t.Fatalf("import jpg: %v", err)
	}

	fIn, err := os.Open(basePDF)
	if err != nil {
		t.Fatalf("open base pdf: %v", err)
	}
	ctxIn, err := api.ReadAndValidate(context.Background(), fIn, newRelaxedConfig())
	fIn.Close()
	if err != nil {
		t.Fatalf("read base pdf: %v", err)
	}

	wrappedCount := 0
	for _, entry := range ctxIn.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		var zbuf bytes.Buffer
		zw := zlib.NewWriter(&zbuf)
		if _, err := zw.Write(sd.Raw); err != nil {
			t.Fatalf("zlib write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zlib close: %v", err)
		}
		zBytes := zbuf.Bytes()
		l := int64(len(zBytes))
		sd.Raw = zBytes
		sd.Content = nil
		sd.StreamLength = &l
		sd.StreamLengthObjNr = nil
		sd.FilterPipeline = []types.PDFFilter{
			{Name: "FlateDecode"},
			{Name: "DCTDecode"},
		}
		sd.Dict.Update("Filter", types.NewNameArray("FlateDecode", "DCTDecode"))
		sd.Dict.Update("Length", types.Integer(l))
		entry.Object = sd
		wrappedCount++
	}
	if wrappedCount != 1 {
		t.Fatalf("expected 1 image wrapped, got %d", wrappedCount)
	}

	dualIn := filepath.Join(dir, "dual_filter.pdf")
	if err := api.WriteContextFile(context.Background(), ctxIn, dualIn); err != nil {
		t.Fatalf("write dual filter pdf: %v", err)
	}

	outPDF := filepath.Join(dir, "dual_out.pdf")
	res, err := CompressAndMerge([]string{dualIn}, outPDF, nil)
	if err != nil {
		t.Fatalf("CompressAndMerge dual filter failed: %v", err)
	}
	t.Logf("Flate+DCT dual filter: %.2f KB -> %.2f KB (engine=%s)",
		float64(res.OriginalSize)/1024, float64(res.CompressedSize)/1024, res.Engine)

	if res.Engine != "go-native" {
		t.Fatalf("expected engine go-native, got %s", res.Engine)
	}
	if res.NeedsRasterFallback {
		t.Fatalf("expected NeedsRasterFallback=false")
	}
	if res.CompressedSize >= res.OriginalSize {
		t.Fatalf("expected size reduction: comp=%d orig=%d", res.CompressedSize, res.OriginalSize)
	}

	fOut, err := os.Open(outPDF)
	if err != nil {
		t.Fatalf("open dual_out: %v", err)
	}
	defer fOut.Close()
	ctxOut, err := api.ReadAndValidate(context.Background(), fOut, newRelaxedConfig())
	if err != nil {
		t.Fatalf("read dual_out: %v", err)
	}
	for _, entry := range ctxOut.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		if !sd.HasSoleFilterNamed("DCTDecode") {
			t.Fatalf("expected sole DCTDecode filter after compression, got %+v", sd.FilterPipeline)
		}
	}
}

func TestCompressFlateCMYK(t *testing.T) {
	dir := t.TempDir()
	const w, h = 1200, 800
	baseImg := makeScannedPageImage(55, w, h)
	pngPath := filepath.Join(dir, "base.png")
	pf, err := os.Create(pngPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(pf, baseImg); err != nil {
		pf.Close()
		t.Fatalf("encode png: %v", err)
	}
	pf.Close()

	basePDF := filepath.Join(dir, "base_cmyk.pdf")
	if err := api.ImportImagesFile(context.Background(), []string{pngPath}, basePDF, api.DefaultImportConfig(), newRelaxedConfig()); err != nil {
		t.Fatalf("import png: %v", err)
	}

	fIn, err := os.Open(basePDF)
	if err != nil {
		t.Fatalf("open base pdf: %v", err)
	}
	ctxIn, err := api.ReadAndValidate(context.Background(), fIn, newRelaxedConfig())
	fIn.Close()
	if err != nil {
		t.Fatalf("read base pdf: %v", err)
	}

	// Build raw 8-bit CMYK data: top half bright white with subtle noise, bottom half deep black with noise.
	rawCMYK := make([]byte, w*h*4)
	state := uint32(1234567)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			state = state*1664525 + 1013904223
			jitter := uint8((state >> 24) & 0x07)
			idx := (y*w + x) * 4
			if y < h/2 {
				rawCMYK[idx] = jitter
				rawCMYK[idx+1] = jitter
				rawCMYK[idx+2] = jitter
				rawCMYK[idx+3] = jitter
			} else {
				rawCMYK[idx] = jitter
				rawCMYK[idx+1] = jitter
				rawCMYK[idx+2] = jitter
				rawCMYK[idx+3] = 255 - jitter
			}
		}
	}

	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	if _, err := zw.Write(rawCMYK); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	zBytes := zbuf.Bytes()
	if len(zBytes) < minImageBytesToProcess {
		t.Fatalf("expected compressed CMYK stream >= %d, got %d", minImageBytesToProcess, len(zBytes))
	}

	replaced := 0
	for _, entry := range ctxIn.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		l := int64(len(zBytes))
		sd.Raw = zBytes
		sd.Content = nil
		sd.StreamLength = &l
		sd.StreamLengthObjNr = nil
		sd.FilterPipeline = []types.PDFFilter{{Name: "FlateDecode"}}
		sd.Dict.Update("Filter", types.Name("FlateDecode"))
		sd.Dict.Update("ColorSpace", types.Name("DeviceCMYK"))
		sd.Dict.Update("BitsPerComponent", types.Integer(8))
		sd.Dict.Update("Width", types.Integer(w))
		sd.Dict.Update("Height", types.Integer(h))
		sd.Dict.Update("Length", types.Integer(l))
		entry.Object = sd
		replaced++
	}
	if replaced != 1 {
		t.Fatalf("expected 1 image replaced, got %d", replaced)
	}

	cmykIn := filepath.Join(dir, "cmyk_flate.pdf")
	if err := api.WriteContextFile(context.Background(), ctxIn, cmykIn); err != nil {
		t.Fatalf("write cmyk pdf: %v", err)
	}

	outPDF := filepath.Join(dir, "cmyk_out.pdf")
	res, err := CompressAndMerge([]string{cmykIn}, outPDF, nil)
	if err != nil {
		t.Fatalf("CompressAndMerge cmyk failed: %v", err)
	}
	t.Logf("Flate CMYK: %.2f KB -> %.2f KB (engine=%s)",
		float64(res.OriginalSize)/1024, float64(res.CompressedSize)/1024, res.Engine)

	if res.Engine != "go-native" || res.NeedsRasterFallback {
		t.Fatalf("expected go-native without raster fallback, got engine=%s fallback=%v", res.Engine, res.NeedsRasterFallback)
	}
	if res.CompressedSize >= res.OriginalSize {
		t.Fatalf("expected size reduction: comp=%d orig=%d", res.CompressedSize, res.OriginalSize)
	}

	fOut, err := os.Open(outPDF)
	if err != nil {
		t.Fatalf("open cmyk_out: %v", err)
	}
	defer fOut.Close()
	ctxOut, err := api.ReadAndValidate(context.Background(), fOut, newRelaxedConfig())
	if err != nil {
		t.Fatalf("read cmyk_out: %v", err)
	}
	for _, entry := range ctxOut.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		if !sd.HasSoleFilterNamed("DCTDecode") {
			t.Fatalf("expected DCTDecode after compression, got %+v", sd.FilterPipeline)
		}
		decodedImg, err := jpeg.Decode(bytes.NewReader(sd.Raw))
		if err != nil {
			t.Fatalf("decode output jpeg: %v", err)
		}
		topR, topG, topB, _ := decodedImg.At(w/2, h/4).RGBA()
		botR, botG, botB, _ := decodedImg.At(w/2, 3*h/4).RGBA()
		if uint8(topR>>8) < 225 || uint8(topG>>8) < 225 || uint8(topB>>8) < 225 {
			t.Fatalf("expected bright white top half, got RGB=(%d,%d,%d)", topR>>8, topG>>8, topB>>8)
		}
		if uint8(botR>>8) > 30 || uint8(botG>>8) > 30 || uint8(botB>>8) > 30 {
			t.Fatalf("expected dark bottom half, got RGB=(%d,%d,%d)", botR>>8, botG>>8, botB>>8)
		}
	}
}

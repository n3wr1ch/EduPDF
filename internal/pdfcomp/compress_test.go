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
	"math/bits"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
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

func build4CompAdobeJPEG(w, h int, adobeTransform byte, topVal, botVal [4]byte) []byte {
	var buf bytes.Buffer
	// SOI
	buf.Write([]byte{0xFF, 0xD8})

	// APP14 Adobe marker (length = 14)
	buf.Write([]byte{
		0xFF, 0xEE, 0x00, 0x0E,
		'A', 'd', 'o', 'b', 'e',
		0x00, 0x64, // version = 100
		0x00, 0x00, // flags0
		0x00, 0x00, // flags1
		adobeTransform,
	})

	// COM segment (~8KB incompressible) so origRawLen > minImageBytesToProcess even after Flate.
	pad := make([]byte, 8192)
	padState := uint32(13579)
	for i := range pad {
		padState = padState*1664525 + 1013904223
		pad[i] = byte(padState >> 24)
	}
	comLen := uint16(len(pad) + 2)
	buf.Write([]byte{0xFF, 0xFE, byte(comLen >> 8), byte(comLen)})
	buf.Write(pad)

	// DQT: table 0, 8-bit precision, all 1s
	buf.Write([]byte{0xFF, 0xDB, 0x00, 0x43, 0x00})
	for i := 0; i < 64; i++ {
		buf.WriteByte(0x01)
	}

	// SOF0: 4 components, no subsampling (hv = 0x11)
	buf.Write([]byte{
		0xFF, 0xC0, 0x00, 0x14,
		0x08,
		byte(h >> 8), byte(h),
		byte(w >> 8), byte(w),
		0x04,
		0x01, 0x11, 0x00,
		0x02, 0x11, 0x00,
		0x03, 0x11, 0x00,
		0x04, 0x11, 0x00,
	})

	// DHT DC table 0: 12 codes of length 4 for categories 0..11
	buf.Write([]byte{0xFF, 0xC4, 0x00, 0x1F, 0x00})
	buf.Write([]byte{0, 0, 0, 12, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	for s := byte(0); s < 12; s++ {
		buf.WriteByte(s)
	}

	// DHT AC table 0: 1 code of length 1 for EOB (0x00)
	buf.Write([]byte{0xFF, 0xC4, 0x00, 0x14, 0x10})
	buf.Write([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	buf.WriteByte(0x00)

	// SOS
	buf.Write([]byte{
		0xFF, 0xDA, 0x00, 0x0E,
		0x04,
		0x01, 0x00,
		0x02, 0x00,
		0x03, 0x00,
		0x04, 0x00,
		0x00, 0x3F, 0x00,
	})

	var bitAcc uint32
	var bitCount uint8
	writeBits := func(val uint32, n uint8) {
		for i := int(n) - 1; i >= 0; i-- {
			bitAcc = (bitAcc << 1) | ((val >> uint(i)) & 1)
			bitCount++
			if bitCount == 8 {
				b := byte(bitAcc)
				buf.WriteByte(b)
				if b == 0xFF {
					buf.WriteByte(0x00)
				}
				bitAcc = 0
				bitCount = 0
			}
		}
	}

	var prevDC [4]int
	blocksX := w / 8
	blocksY := h / 8
	for by := 0; by < blocksY; by++ {
		vals := topVal
		if by >= blocksY/2 {
			vals = botVal
		}
		for bx := 0; bx < blocksX; bx++ {
			for c := 0; c < 4; c++ {
				dc := (int(vals[c]) - 128) * 8
				diff := dc - prevDC[c]
				prevDC[c] = dc

				if diff == 0 {
					writeBits(0, 4) // category 0
				} else {
					absDiff := diff
					if absDiff < 0 {
						absDiff = -absDiff
					}
					s := uint8(bits.Len(uint(absDiff)))
					writeBits(uint32(s), 4)
					if diff > 0 {
						writeBits(uint32(diff), s)
					} else {
						writeBits(uint32((1<<s-1)+diff), s)
					}
				}
				// AC EOB (1-bit code 0)
				writeBits(0, 1)
			}
		}
	}

	if bitCount > 0 {
		padBits := 8 - bitCount
		writeBits((1<<padBits)-1, padBits)
	}

	// EOI
	buf.Write([]byte{0xFF, 0xD9})
	return buf.Bytes()
}

func makeSingleImageTestPDF(t *testing.T, dir, name string, w, h int, modify func(sd *types.StreamDict, ctx *model.Context)) string {
	t.Helper()
	baseImg := makeScannedPageImage(77, w, h)
	pngPath := filepath.Join(dir, name+"_base.png")
	pf, err := os.Create(pngPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(pf, baseImg); err != nil {
		pf.Close()
		t.Fatalf("encode png: %v", err)
	}
	pf.Close()

	basePDF := filepath.Join(dir, name+"_base.pdf")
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

	var targetObjs []int
	for objNr, entry := range ctxIn.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		targetObjs = append(targetObjs, objNr)
	}
	for _, objNr := range targetObjs {
		entry := ctxIn.XRefTable.Table[objNr]
		sd := entry.Object.(types.StreamDict)
		modify(&sd, ctxIn)
		entry.Object = sd
	}
	if len(targetObjs) != 1 {
		t.Fatalf("expected 1 image replaced, got %d", len(targetObjs))
	}

	outIn := filepath.Join(dir, name+"_in.pdf")
	if err := api.WriteContextFile(context.Background(), ctxIn, outIn); err != nil {
		t.Fatalf("write modified pdf: %v", err)
	}
	return outIn
}

func verifyTopWhiteBottomBlackOutput(t *testing.T, outPDF string, wantW, wantH int, wantGray bool) {
	t.Helper()
	fOut, err := os.Open(outPDF)
	if err != nil {
		t.Fatalf("open output pdf: %v", err)
	}
	defer fOut.Close()

	ctxOut, err := api.ReadAndValidate(context.Background(), fOut, newRelaxedConfig())
	if err != nil {
		t.Fatalf("read output pdf: %v", err)
	}

	foundImg := 0
	for _, entry := range ctxOut.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		foundImg++
		if !sd.HasSoleFilterNamed("DCTDecode") {
			t.Fatalf("expected DCTDecode after compression, got %+v", sd.FilterPipeline)
		}
		if sd.Dict.HasEntry("Decode") {
			t.Fatalf("expected /Decode to be removed after compression")
		}
		csName, _ := sd.Dict["ColorSpace"].(types.Name)
		wantCS := "DeviceRGB"
		if wantGray {
			wantCS = "DeviceGray"
		}
		if csName.Value() != wantCS {
			t.Fatalf("expected ColorSpace %s, got %v", wantCS, sd.Dict["ColorSpace"])
		}

		decodedImg, err := jpeg.Decode(bytes.NewReader(sd.Raw))
		if err != nil {
			t.Fatalf("decode output jpeg: %v", err)
		}
		topR, topG, topB, _ := decodedImg.At(wantW/2, wantH/4).RGBA()
		botR, botG, botB, _ := decodedImg.At(wantW/2, 3*wantH/4).RGBA()
		if uint8(topR>>8) < 225 || uint8(topG>>8) < 225 || uint8(topB>>8) < 225 {
			t.Fatalf("expected bright white top half, got RGB=(%d,%d,%d)", topR>>8, topG>>8, topB>>8)
		}
		if uint8(botR>>8) > 30 || uint8(botG>>8) > 30 || uint8(botB>>8) > 30 {
			t.Fatalf("expected dark bottom half, got RGB=(%d,%d,%d)", botR>>8, botG>>8, botB>>8)
		}
	}
	if foundImg != 1 {
		t.Fatalf("expected 1 image in output pdf, got %d", foundImg)
	}
}

func TestCompressDCTCMYKWithAdobeDecode(t *testing.T) {
	const w, h = 128, 128

	cases := []struct {
		name           string
		adobeTransform byte
		topVal         [4]byte
		botVal         [4]byte
		withDecode10   bool
		dualFlateDCT   bool
	}{
		{
			name:           "CMYK_APP14_0_WithDecode10",
			adobeTransform: 0,
			topVal:         [4]byte{255, 255, 255, 255}, // Adobe-inverted CMYK white
			botVal:         [4]byte{255, 255, 255, 0},   // Adobe-inverted CMYK black
			withDecode10:   true,
		},
		{
			name:           "CMYK_APP14_0_WithoutDecode",
			adobeTransform: 0,
			topVal:         [4]byte{0, 0, 0, 0},   // standard CMYK white
			botVal:         [4]byte{0, 0, 0, 255}, // standard CMYK black
			withDecode10:   false,
		},
		{
			name:           "YCCK_APP14_2_WithDecode10",
			adobeTransform: 2,
			// Adobe YCCK white: Y=0, Cb=128, Cr=128 -> YCbCr(0,128,128)->RGB(0,0,0)->inv CMY(255,255,255), K=255
			// Adobe YCCK black: Y=0, Cb=128, Cr=128, K=0
			topVal:       [4]byte{0, 128, 128, 255},
			botVal:       [4]byte{0, 128, 128, 0},
			withDecode10: true,
		},
		{
			name:           "YCCK_APP14_2_WithoutDecode",
			adobeTransform: 2,
			// Non-inverted YCCK white: Y=255, Cb=128, Cr=128 -> YCbCr(255,128,128)->RGB(255,255,255)->inv CMY(0,0,0), K=0
			// Non-inverted YCCK black: Y=255, Cb=128, Cr=128, K=255
			topVal:       [4]byte{255, 128, 128, 0},
			botVal:       [4]byte{255, 128, 128, 255},
			withDecode10: false,
		},
		{
			name:           "FlateDCT_CMYK_WithDecode10",
			adobeTransform: 0,
			topVal:         [4]byte{255, 255, 255, 255},
			botVal:         [4]byte{255, 255, 255, 0},
			withDecode10:   true,
			dualFlateDCT:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			jpgBytes := build4CompAdobeJPEG(w, h, tc.adobeTransform, tc.topVal, tc.botVal)

			inPDF := makeSingleImageTestPDF(t, dir, tc.name, w, h, func(sd *types.StreamDict, _ *model.Context) {
				raw := jpgBytes
				if tc.dualFlateDCT {
					var zbuf bytes.Buffer
					zw := zlib.NewWriter(&zbuf)
					if _, err := zw.Write(jpgBytes); err != nil {
						t.Fatalf("zlib write: %v", err)
					}
					if err := zw.Close(); err != nil {
						t.Fatalf("zlib close: %v", err)
					}
					raw = zbuf.Bytes()
					sd.FilterPipeline = []types.PDFFilter{
						{Name: "FlateDecode"},
						{Name: "DCTDecode"},
					}
					sd.Dict.Update("Filter", types.NewNameArray("FlateDecode", "DCTDecode"))
				} else {
					sd.FilterPipeline = []types.PDFFilter{{Name: "DCTDecode"}}
					sd.Dict.Update("Filter", types.Name("DCTDecode"))
				}
				l := int64(len(raw))
				sd.Raw = raw
				sd.Content = nil
				sd.StreamLength = &l
				sd.StreamLengthObjNr = nil
				sd.Dict.Update("ColorSpace", types.Name("DeviceCMYK"))
				sd.Dict.Update("BitsPerComponent", types.Integer(8))
				sd.Dict.Update("Width", types.Integer(w))
				sd.Dict.Update("Height", types.Integer(h))
				sd.Dict.Update("Length", types.Integer(l))
				if tc.withDecode10 {
					sd.Dict.Update("Decode", types.NewIntegerArray(1, 0, 1, 0, 1, 0, 1, 0))
				} else {
					sd.Dict.Delete("Decode")
				}
			})

			outPDF := filepath.Join(dir, tc.name+"_out.pdf")
			res, err := CompressAndMerge([]string{inPDF}, outPDF, nil)
			if err != nil {
				t.Fatalf("CompressAndMerge failed: %v", err)
			}
			if res.CompressedSize >= res.OriginalSize {
				t.Fatalf("expected size reduction: comp=%d orig=%d", res.CompressedSize, res.OriginalSize)
			}
			verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, false)
		})
	}
}

func TestCompressFlateCMYKInvertedDecode(t *testing.T) {
	dir := t.TempDir()
	const w, h = 1200, 800

	rawCMYK := make([]byte, w*h*4)
	state := uint32(7654321)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			state = state*1664525 + 1013904223
			jitter := uint8((state >> 24) & 0x07)
			idx := (y*w + x) * 4
			if y < h/2 {
				// Inverted CMYK white: [255,255,255,255] minus jitter
				rawCMYK[idx] = 255 - jitter
				rawCMYK[idx+1] = 255 - jitter
				rawCMYK[idx+2] = 255 - jitter
				rawCMYK[idx+3] = 255 - jitter
			} else {
				// Inverted CMYK black: [255,255,255,0]
				rawCMYK[idx] = 255 - jitter
				rawCMYK[idx+1] = 255 - jitter
				rawCMYK[idx+2] = 255 - jitter
				rawCMYK[idx+3] = jitter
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

	inPDF := makeSingleImageTestPDF(t, dir, "flate_cmyk_inv", w, h, func(sd *types.StreamDict, _ *model.Context) {
		l := int64(len(zBytes))
		sd.Raw = zBytes
		sd.Content = nil
		sd.StreamLength = &l
		sd.StreamLengthObjNr = nil
		sd.FilterPipeline = []types.PDFFilter{{Name: "FlateDecode"}}
		sd.Dict.Update("Filter", types.Name("FlateDecode"))
		sd.Dict.Update("ColorSpace", types.Name("DeviceCMYK"))
		sd.Dict.Update("Decode", types.NewIntegerArray(1, 0, 1, 0, 1, 0, 1, 0))
		sd.Dict.Update("BitsPerComponent", types.Integer(8))
		sd.Dict.Update("Width", types.Integer(w))
		sd.Dict.Update("Height", types.Integer(h))
		sd.Dict.Update("Length", types.Integer(l))
	})

	outPDF := filepath.Join(dir, "flate_cmyk_inv_out.pdf")
	if _, err := CompressAndMerge([]string{inPDF}, outPDF, nil); err != nil {
		t.Fatalf("CompressAndMerge failed: %v", err)
	}
	verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, false)
}

func TestCompressGrayAndRGBInvertedDecode(t *testing.T) {
	t.Run("FlateDeviceGrayWithDecode10", func(t *testing.T) {
		dir := t.TempDir()
		const w, h = 1200, 800
		rawGray := make([]byte, w*h)
		state := uint32(99991)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				state = state*1664525 + 1013904223
				jitter := uint8((state >> 24) & 0x07)
				if y < h/2 {
					rawGray[y*w+x] = jitter // inverted white -> 0
				} else {
					rawGray[y*w+x] = 255 - jitter // inverted black -> 255
				}
			}
		}
		var zbuf bytes.Buffer
		zw := zlib.NewWriter(&zbuf)
		if _, err := zw.Write(rawGray); err != nil {
			t.Fatalf("zlib write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zlib close: %v", err)
		}
		zBytes := zbuf.Bytes()

		inPDF := makeSingleImageTestPDF(t, dir, "flate_gray_inv", w, h, func(sd *types.StreamDict, _ *model.Context) {
			l := int64(len(zBytes))
			sd.Raw = zBytes
			sd.Content = nil
			sd.StreamLength = &l
			sd.StreamLengthObjNr = nil
			sd.FilterPipeline = []types.PDFFilter{{Name: "FlateDecode"}}
			sd.Dict.Update("Filter", types.Name("FlateDecode"))
			sd.Dict.Update("ColorSpace", types.Name("DeviceGray"))
			sd.Dict.Update("Decode", types.NewIntegerArray(1, 0))
			sd.Dict.Update("BitsPerComponent", types.Integer(8))
			sd.Dict.Update("Width", types.Integer(w))
			sd.Dict.Update("Height", types.Integer(h))
			sd.Dict.Update("Length", types.Integer(l))
		})

		outPDF := filepath.Join(dir, "flate_gray_inv_out.pdf")
		if _, err := CompressAndMerge([]string{inPDF}, outPDF, nil); err != nil {
			t.Fatalf("CompressAndMerge failed: %v", err)
		}
		verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, true)
	})

	t.Run("DCTDeviceGrayWithDecode10", func(t *testing.T) {
		dir := t.TempDir()
		const w, h = 400, 400
		gray := image.NewGray(image.Rect(0, 0, w, h))
		state := uint32(424242)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				state = state*1664525 + 1013904223
				jitter := uint8((state >> 24) & 0x07)
				if y < h/2 {
					gray.SetGray(x, y, color.Gray{Y: jitter}) // inverted white
				} else {
					gray.SetGray(x, y, color.Gray{Y: 255 - jitter}) // inverted black
				}
			}
		}
		var jbuf bytes.Buffer
		if err := jpeg.Encode(&jbuf, gray, &jpeg.Options{Quality: 98}); err != nil {
			t.Fatalf("jpeg encode: %v", err)
		}
		// Pad with a COM marker after SOI so origRawLen > minImageBytesToProcess and re-encoding is smaller.
		raw := jbuf.Bytes()
		pad := make([]byte, 8192)
		for i := range pad {
			pad[i] = 'G'
		}
		var padded bytes.Buffer
		padded.Write(raw[:2])
		comLen := uint16(len(pad) + 2)
		padded.Write([]byte{0xFF, 0xFE, byte(comLen >> 8), byte(comLen)})
		padded.Write(pad)
		padded.Write(raw[2:])
		jpgBytes := padded.Bytes()

		inPDF := makeSingleImageTestPDF(t, dir, "dct_gray_inv", w, h, func(sd *types.StreamDict, _ *model.Context) {
			l := int64(len(jpgBytes))
			sd.Raw = jpgBytes
			sd.Content = nil
			sd.StreamLength = &l
			sd.StreamLengthObjNr = nil
			sd.FilterPipeline = []types.PDFFilter{{Name: "DCTDecode"}}
			sd.Dict.Update("Filter", types.Name("DCTDecode"))
			sd.Dict.Update("ColorSpace", types.Name("DeviceGray"))
			sd.Dict.Update("Decode", types.NewIntegerArray(1, 0))
			sd.Dict.Update("BitsPerComponent", types.Integer(8))
			sd.Dict.Update("Width", types.Integer(w))
			sd.Dict.Update("Height", types.Integer(h))
			sd.Dict.Update("Length", types.Integer(l))
		})

		outPDF := filepath.Join(dir, "dct_gray_inv_out.pdf")
		if _, err := CompressAndMerge([]string{inPDF}, outPDF, nil); err != nil {
			t.Fatalf("CompressAndMerge failed: %v", err)
		}
		verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, true)
	})
}

func TestSkipUnsupportedDCTColorSpaceAndSMaskMatte(t *testing.T) {
	t.Run("SkipLabDCTColorSpace", func(t *testing.T) {
		dir := t.TempDir()
		const w, h = 256, 256
		img := makeScannedPageImage(15, w, h)
		var jbuf bytes.Buffer
		if err := jpeg.Encode(&jbuf, img, &jpeg.Options{Quality: 98}); err != nil {
			t.Fatalf("jpeg encode: %v", err)
		}
		jpgBytes := jbuf.Bytes()

		inPDF := makeSingleImageTestPDF(t, dir, "lab_dct", w, h, func(sd *types.StreamDict, _ *model.Context) {
			l := int64(len(jpgBytes))
			sd.Raw = jpgBytes
			sd.Content = nil
			sd.StreamLength = &l
			sd.StreamLengthObjNr = nil
			sd.FilterPipeline = []types.PDFFilter{{Name: "DCTDecode"}}
			sd.Dict.Update("Filter", types.Name("DCTDecode"))
			sd.Dict.Update("ColorSpace", types.Array{
				types.Name("Lab"),
				types.Dict{"WhitePoint": types.NewNumberArray(0.9505, 1.0, 1.0890)},
			})
			sd.Dict.Update("BitsPerComponent", types.Integer(8))
			sd.Dict.Update("Width", types.Integer(w))
			sd.Dict.Update("Height", types.Integer(h))
			sd.Dict.Update("Length", types.Integer(l))
		})

		fIn, err := os.Open(inPDF)
		if err != nil {
			t.Fatalf("open inPDF: %v", err)
		}
		ctx, err := api.ReadAndValidate(context.Background(), fIn, newRelaxedConfig())
		fIn.Close()
		if err != nil {
			t.Fatalf("read inPDF: %v", err)
		}
		jobs, _, _ := collectImageJobs(ctx)
		if len(jobs) != 0 {
			t.Fatalf("expected Lab DCT image to be skipped, got %d job(s)", len(jobs))
		}
	})

	t.Run("SkipSMaskWithMatte", func(t *testing.T) {
		dir := t.TempDir()
		const w, h = 128, 128
		jpgBytes := build4CompAdobeJPEG(w, h, 0, [4]byte{255, 255, 255, 255}, [4]byte{255, 255, 255, 0})

		inPDF := makeSingleImageTestPDF(t, dir, "smask_matte", w, h, func(sd *types.StreamDict, ctx *model.Context) {
			smRaw := bytes.Repeat([]byte{255}, w*h)
			var zbuf bytes.Buffer
			zw := zlib.NewWriter(&zbuf)
			_, _ = zw.Write(smRaw)
			_ = zw.Close()
			smZ := zbuf.Bytes()
			smLen := int64(len(smZ))
			smSD := types.StreamDict{
				Dict: types.Dict{
					"Type":             types.Name("XObject"),
					"Subtype":          types.Name("Image"),
					"Width":            types.Integer(w),
					"Height":           types.Integer(h),
					"BitsPerComponent": types.Integer(8),
					"ColorSpace":       types.Name("DeviceGray"),
					"Filter":           types.Name("FlateDecode"),
					"Matte":            types.NewNumberArray(0, 0, 0, 0),
					"Length":           types.Integer(smLen),
				},
				Raw:            smZ,
				StreamLength:   &smLen,
				FilterPipeline: []types.PDFFilter{{Name: "FlateDecode"}},
			}
			smRef, err := ctx.IndRefForNewObject(smSD)
			if err != nil {
				t.Fatalf("create SMask object: %v", err)
			}

			l := int64(len(jpgBytes))
			sd.Raw = jpgBytes
			sd.Content = nil
			sd.StreamLength = &l
			sd.StreamLengthObjNr = nil
			sd.FilterPipeline = []types.PDFFilter{{Name: "DCTDecode"}}
			sd.Dict.Update("Filter", types.Name("DCTDecode"))
			sd.Dict.Update("ColorSpace", types.Name("DeviceCMYK"))
			sd.Dict.Update("Decode", types.NewIntegerArray(1, 0, 1, 0, 1, 0, 1, 0))
			sd.Dict.Update("SMask", *smRef)
			sd.Dict.Update("BitsPerComponent", types.Integer(8))
			sd.Dict.Update("Width", types.Integer(w))
			sd.Dict.Update("Height", types.Integer(h))
			sd.Dict.Update("Length", types.Integer(l))
		})

		fIn, err := os.Open(inPDF)
		if err != nil {
			t.Fatalf("open inPDF: %v", err)
		}
		ctx, err := api.ReadAndValidate(context.Background(), fIn, newRelaxedConfig())
		fIn.Close()
		if err != nil {
			t.Fatalf("read inPDF: %v", err)
		}
		jobs, _, _ := collectImageJobs(ctx)
		if len(jobs) != 0 {
			t.Fatalf("expected SMask with /Matte image to be skipped, got %d job(s)", len(jobs))
		}
	})
}

func TestResolveTargetBytes(t *testing.T) {
	if got := ResolveTargetBytes(0); got != TargetEdufineBytes {
		t.Fatalf("ResolveTargetBytes(0) = %d, want %d", got, TargetEdufineBytes)
	}
	if got := ResolveTargetBytes(-1); got != TargetEdufineBytes {
		t.Fatalf("ResolveTargetBytes(-1) = %d, want %d", got, TargetEdufineBytes)
	}
	if got := ResolveTargetBytes(TargetPoomuiBytes); got != TargetPoomuiBytes {
		t.Fatalf("ResolveTargetBytes(TargetPoomuiBytes) = %d, want %d", got, TargetPoomuiBytes)
	}
}

func TestCompressPoomuiUnder5MB(t *testing.T) {
	dir := t.TempDir()
	inPDF := buildLargeScannedPDF(t, dir, "poomui_scan", 4, 2200, 3000)

	inStat, err := os.Stat(inPDF)
	if err != nil {
		t.Fatalf("stat input: %v", err)
	}
	if inStat.Size() <= 8*1024*1024 {
		t.Fatalf("expected test PDF > 8MB, got %d bytes", inStat.Size())
	}

	outPDF := filepath.Join(dir, "out_poomui.pdf")
	res, err := CompressAndMergeWithTarget([]string{inPDF}, outPDF, TargetPoomuiBytes, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget failed: %v", err)
	}

	t.Logf("Poomui mode: %.2f MB -> %.2f MB (passes=%d, dpi=%d, q=%d, pages=%d)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.Passes, res.UsedDPI, res.UsedQuality, res.PageCount)

	if res.PageCount != 4 {
		t.Fatalf("expected 4 pages, got %d", res.PageCount)
	}
	if res.TargetBytes != TargetPoomuiBytes {
		t.Fatalf("expected TargetBytes=%d, got %d", TargetPoomuiBytes, res.TargetBytes)
	}
	if res.CompressedSize > TargetPoomuiBytes {
		t.Fatalf("expected compressed size <= %d, got %d", TargetPoomuiBytes, res.CompressedSize)
	}
	if res.CompressedSize >= 5*1024*1024 {
		t.Fatalf("expected compressed size < 5MB, got %d", res.CompressedSize)
	}
	if res.NeedsRasterFallback {
		t.Fatalf("expected NeedsRasterFallback=false, got true")
	}
}

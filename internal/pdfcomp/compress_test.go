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
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"golang.org/x/image/ccitt"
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

type adobeCMYKTestCase struct {
	name           string
	adobeTransform byte
	topVal         [4]byte
	botVal         [4]byte
	withDecode10   bool
	dualFlateDCT   bool
}

func TestCompressDCTCMYKWithAdobeDecode(t *testing.T) {
	cases := []adobeCMYKTestCase{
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
		t.Run(tc.name, func(t *testing.T) { verifyNeutralAdobeCMYK(t, tc) })
	}
}

func TestCompressNeutralAdobeCMYKBecomesGray(t *testing.T) {
	verifyNeutralAdobeCMYK(t, adobeCMYKTestCase{
		name: "neutral_adobe_cmyk", withDecode10: true,
		topVal: [4]byte{255, 255, 255, 240}, botVal: [4]byte{255, 255, 255, 16},
	})
}

func verifyNeutralAdobeCMYK(t *testing.T, tc adobeCMYKTestCase) {
	t.Helper()
	const w, h = 128, 128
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
	verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, true)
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
	verifyTopWhiteBottomBlackOutput(t, outPDF, w, h, true)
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
		jobs, _, _, _ := collectImageJobs(ctx)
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
		jobs, _, _, _ := collectImageJobs(ctx)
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

func TestRasterFallbackA4Dimensions(t *testing.T) {
	dir := t.TempDir()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, makeScannedPageImage(42, 180, 120), nil); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "page.pdf")
	if _, err := BuildPDFFromJPEGs([]string{base64.StdEncoding.EncodeToString(b.Bytes())}, out, 0); err != nil {
		t.Fatal(err)
	}
	dims, err := api.PageDimsFile(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	a4 := types.PaperSize["A4"]
	if dims[0].Width != a4.Height || dims[0].Height != a4.Width {
		t.Fatalf("got %v want A4 landscape", dims)
	}
}

func TestCopyAtomicProtectsSiblingAndCleansFailure(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst+".tmp", []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CopyFileAtomic(src, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst + ".tmp"); string(got) != "mine" {
		t.Error("overwrote or removed sibling")
	}
	blocked := filepath.Join(dir, "directory")
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := CopyFileAtomic(src, blocked); err == nil {
		t.Fatal("expected rename failure")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("rename left temporary file: %v", entries)
	}
}

func TestCopyFileAtomicKeepsReadablePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	if err := os.WriteFile(src, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		existing bool
		want     os.FileMode
	}{{"new", false, 0o644}, {"existing", true, 0o640}} {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(dir, tc.name+".pdf")
			if tc.existing {
				if err := os.WriteFile(dst, []byte("original"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dst, tc.want); err != nil {
					t.Fatal(err)
				}
			}
			if err := CopyFileAtomic(src, dst); err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if got := st.Mode().Perm(); got != tc.want {
				t.Errorf("permissions = %#o, want %#o", got, tc.want)
			}
		})
	}
}

func TestCollectImagesChecksDimensionsMaskAndIndirectDepth(t *testing.T) {
	p := buildLargeScannedPDF(t, t.TempDir(), "scan", 1, 240, 240)
	for _, tc := range []string{"pixels", "none", "indirect1"} {
		t.Run(tc, func(t *testing.T) {
			ctx, err := readPDFContext(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range ctx.Table {
				sd, ok := entry.Object.(types.StreamDict)
				if !ok || !sd.Image() {
					continue
				}
				switch tc {
				case "pixels":
					sd.Dict.Update("Width", types.Integer(1000001))
				case "none":
					sd.Dict.Update("SMask", types.Name("None"))
				case "indirect1":
					ref, err := ctx.IndRefForNewObject(types.Integer(1))
					if err != nil {
						t.Fatal(err)
					}
					sd.Dict.Update("BitsPerComponent", *ref)
				}
			}
			jobs, _, _, _ := collectImageJobs(ctx)
			if tc == "none" {
				if len(jobs) != 1 || jobs[0].hasSMask {
					t.Error("SMask None treated as mask")
				}
			} else if len(jobs) != 0 {
				t.Errorf("unexpected %d jobs", len(jobs))
			}
		})
	}
}

func TestSmallBudgetUsesSeventhPass(t *testing.T) {
	dir := t.TempDir()
	p := buildLargeScannedPDF(t, dir, "scan", 1, 240, 240)
	r, err := CompressAndMergeWithTarget([]string{p}, filepath.Join(dir, "out.pdf"), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Passes != 7 {
		t.Fatalf("got %d passes, want 7", r.Passes)
	}
}

func TestMinQualityForDPI(t *testing.T) {
	for _, tc := range []struct{ dpi, want int }{
		{0, 76}, {201, 68}, {200, 68}, {199, 58}, {150, 58},
		{149, 48}, {120, 48}, {119, 36}, {95, 36}, {94, 30}, {60, 30},
	} {
		if got := minQualityForDPI(tc.dpi); got != tc.want {
			t.Errorf("%d DPI: minimum quality = %d, want %d", tc.dpi, got, tc.want)
		}
	}
}

func TestBinarySearchRefinesQualityToUseTargetBudget(t *testing.T) {
	dir := t.TempDir()
	var pngData, pdfData bytes.Buffer
	if err := png.Encode(&pngData, makeScannedPageImage(83, 1000, 1000)); err != nil {
		t.Fatal(err)
	}
	// A four-inch square scan needs 800 pixels at 200 DPI or 600 at 150 DPI.
	imp := api.DefaultImportConfig()
	imp.Pos, imp.Scale = types.Center, 1
	imp.PageDim = &types.Dim{Width: 288, Height: 288}
	if err := api.ImportImages(context.Background(), nil, &pdfData, []io.Reader{&pngData}, imp, newRelaxedConfig()); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "scan.pdf")
	if err := os.WriteFile(in, pdfData.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	// Use actual candidate PDF sizes so metadata and encoder versions don't set the budget.
	measure := func(t *testing.T, dpi, quality int) (int64, []byte) {
		t.Helper()
		ctx, err := readPDFContext(in)
		if err != nil {
			t.Fatal(err)
		}
		jobs, _, _, _ := collectImageJobs(ctx)
		encoded, _ := encodePassParallel(jobs, passSpec{DPI: dpi, Quality: quality}, false)
		if len(encoded) != 1 || !encoded[0].changed {
			t.Fatalf("fixture must produce one JPEG at %d DPI Q%d", dpi, quality)
		}
		size, _, err := applyEncodedResultsAndWrite(ctx, jobs, encoded, filepath.Join(dir, "measured.pdf"))
		if err != nil {
			t.Fatal(err)
		}
		return size, encoded[0].jpegBytes
	}
	high, _ := measure(t, 200, 82)
	coarse, _ := measure(t, 150, 74)
	run := func(t *testing.T, target int64, dpi, quality int, wantJPEG []byte) {
		t.Helper()
		if high <= target || coarse*100 >= target*88 {
			t.Fatalf("unexpected coarse sizes: 200 DPI Q82=%d, 150 DPI Q74=%d, target=%d", high, coarse, target)
		}
		out := filepath.Join(t.TempDir(), "result.pdf")
		r, err := CompressAndMergeWithTarget([]string{in}, out, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.CompressedSize <= coarse || r.CompressedSize > target || r.UsedDPI != dpi || r.UsedQuality != quality || r.NeedsRasterFallback {
			t.Fatalf("coarse=%d, target=%d, want %d DPI Q%d, got %+v", coarse, target, dpi, quality, r)
		}
		ctx, err := readPDFContext(out)
		if err != nil {
			t.Fatal(err)
		}
		jobs, _, _, _ := collectImageJobs(ctx)
		if len(jobs) != 1 || jobs[0].w != 4*dpi || jobs[0].h != 4*dpi || !bytes.Equal(jobs[0].rawBytes, wantJPEG) {
			t.Fatalf("output PDF does not contain the winning %d DPI Q%d JPEG", dpi, quality)
		}
		t.Logf("200 DPI Q82=%d, 150 DPI Q74=%d, target=%d, saved=%d at %d DPI Q%d", high, coarse, target, r.CompressedSize, dpi, quality)
	}
	t.Run("previous DPI", func(t *testing.T) {
		fit, wantJPEG := measure(t, 200, 76)
		miss, _ := measure(t, 200, 77)
		target := (fit + miss) / 2
		if fit >= target || miss <= target || coarse*4 > target*3 {
			t.Fatalf("fixture needs Q76 <= target < Q77 and coarse <= 75%%: sizes %d, %d, %d", fit, miss, coarse)
		}
		run(t, target, 200, 76, wantJPEG)
	})
	t.Run("same DPI", func(t *testing.T) {
		fit, wantJPEG := measure(t, 150, 82)
		floor, _ := measure(t, 200, 68)
		target := (fit + floor) / 2
		if fit >= target || floor <= target {
			t.Fatalf("fixture needs 150 DPI Q82=%d to fit below the 200 DPI Q68 floor=%d", fit, floor)
		}
		run(t, target, 150, 82, wantJPEG)
	})
}

func TestMRCEligibilityKeepsDecodedCacheDecision(t *testing.T) {
	const pages, w, h = 6, 2480, 3508
	dir := t.TempDir()
	photos := make([]jpegPDFPage, pages)
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	var seed uint32 = 42
	for y := range h {
		for x := range w {
			seed = seed*1664525 + 1013904223
			img.Y[y*img.YStride+x] = byte(24+80*x/w+80*y/h) + byte(seed>>27)
		}
	}
	for i := range photos {
		for j := range img.Cb {
			img.Cb[j], img.Cr[j] = 96, byte(145+6*i)
		}
		page, err := newJPEGPDFPage(stdJPEGBytes(t, img, 95))
		if err != nil {
			t.Fatal(err)
		}
		page.dim = types.Dim{Width: w * 72.0 / 300, Height: h * 72.0 / 300}
		photos[i] = page
	}
	in := filepath.Join(dir, "photos.pdf")
	if err := importJPEGPagesToPDF(photos, in, 1); err != nil {
		t.Fatal(err)
	}

	old := enableMRC
	t.Cleanup(func() { enableMRC = old })
	ctx := scanOutputContext(t, in)
	for _, enabled := range []bool{false, true} {
		enableMRC = enabled
		jobs, _, decoded, _ := collectImageJobs(ctx)
		if len(jobs) != pages {
			t.Fatalf("got %d image jobs, want %d distinct photos", len(jobs), pages)
		}
		for _, job := range jobs {
			if job.mrcEligible != enabled {
				t.Fatalf("MRC %t: photo %d eligibility = %t", enabled, job.objNr, job.mrcEligible)
			}
		}
		t.Logf("MRC %t: decoded cache = %d bytes (limit %d)", enabled, decoded, maxDecodedCacheBytes)
		if decoded != pages*w*h*4 || decoded > maxDecodedCacheBytes {
			t.Errorf("MRC %t: decoded cache = %d, want %d within budget", enabled, decoded, pages*w*h*4)
		}
	}

	enableMRC = false
	first := measureDuplicateImagePass(t, dir, in, passSpec{Quality: 85}, pages, pages)
	target := first * 9 / 10
	var baseline *CompressResult
	for _, enabled := range []bool{false, true} {
		enableMRC = enabled
		refined := false
		res, err := CompressAndMergeWithTarget([]string{in}, filepath.Join(dir, fmt.Sprintf("mrc-%t.pdf", enabled)), target, func(percent int, _ string) {
			if percent == 87 {
				refined = true
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("MRC %t: Q85=%d target=%d refined=%t passes=%d quality=%d size=%d", enabled, first, target, refined, res.Passes, res.UsedQuality, res.CompressedSize)
		if !refined || res.NeedsRasterFallback {
			t.Errorf("MRC %t: expected a fitting later pass with enough headroom to refine", enabled)
		}
		if baseline != nil && (res.Passes != baseline.Passes || res.UsedQuality != baseline.UsedQuality || res.CompressedSize != baseline.CompressedSize) {
			t.Errorf("MRC changed photo compression: disabled %+v, enabled %+v", baseline, res)
		}
		baseline = res
	}
}

func TestOriginalCandidateHasNoLossySettings(t *testing.T) {
	dir := t.TempDir()
	// This minimal page is smaller than a pdfcpu rewrite, independent of its timestamp.
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 1 /Kids [3 0 R] >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 99 99] /Resources << >> >>"}
	var offsets []int
	for i, obj := range objects {
		offsets = append(offsets, pdf.Len())
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := pdf.Len()
	pdf.WriteString("xref\n0 4\n0000000000 65535 f \n")
	for _, pos := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", pos)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size 4 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	p := filepath.Join(dir, "tiny.pdf")
	if err := os.WriteFile(p, pdf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := CompressAndMerge([]string{p}, filepath.Join(dir, "out.pdf"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.OriginalSize != r.CompressedSize || r.UsedQuality != 0 || r.UsedDPI != 0 {
		t.Fatalf("expected unchanged PDF with zero settings: %+v", r)
	}
}

func duplicateImagesPDF(t *testing.T, dir string, pages int) string {
	t.Helper()
	p := buildLargeScannedPDF(t, dir, "repeated", pages, 400, 500)
	ctx, err := readPDFContext(p)
	if err != nil {
		t.Fatal(err)
	}
	var first *types.StreamDict
	for _, entry := range ctx.Table {
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		if first == nil {
			first = &sd
		} else {
			entry.Object = *first
		}
	}
	p = filepath.Join(dir, "duplicates.pdf")
	if err := api.WriteContextFile(context.Background(), ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func measureDuplicateImagePass(t *testing.T, dir, p string, spec passSpec, inputImages, writtenImages int) int64 {
	t.Helper()
	ctx, err := readPDFContext(p)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != inputImages {
		t.Fatalf("fixture has %d jobs, want %d", len(jobs), inputImages)
	}
	encoded, _ := encodePassParallel(jobs, spec, false)
	var encodedBytes int64
	for _, result := range encoded {
		encodedBytes += int64(len(result.jpegBytes))
	}
	out := filepath.Join(dir, fmt.Sprintf("measured-%d.pdf", spec.Quality))
	measured, _, err := applyEncodedResultsAndWrite(ctx, jobs, encoded, out)
	if err != nil {
		t.Fatal(err)
	}
	if inputImages == 3 && writtenImages == 1 && encodedBytes < 2*(measured+500) {
		t.Fatalf("fixture not duplicated: encoded %d measured %d", encodedBytes, measured)
	}
	written, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, entry := range written.Table {
		if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
			count++
		}
	}
	if count != writtenImages {
		t.Fatalf("Q%d wrote %d image objects, want %d", spec.Quality, count, writtenImages)
	}
	return measured
}

func TestDuplicateImagesMeasureHighQualityPass(t *testing.T) {
	dir := t.TempDir()
	p := duplicateImagesPDF(t, dir, 3)
	target := measureDuplicateImagePass(t, dir, p, passSpec{Quality: 85}, 3, 1) + 500
	r, err := CompressAndMergeWithTarget([]string{p}, filepath.Join(dir, "out.pdf"), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Passes != 1 || r.UsedQuality != 85 || r.CompressedSize > target {
		t.Fatalf("Q85 fits %d, got %+v", target, r)
	}
}

func samePixelsDifferentFlatePDF(t *testing.T, dir string) string {
	t.Helper()
	ctx, err := readPDFContext(duplicateImagesPDF(t, dir, 2))
	if err != nil {
		t.Fatal(err)
	}
	// Repack only one copy of the scan with an uncompressed Deflate block.
	// Both streams still use FlateDecode and expand to the same pixel data.
	for _, entry := range ctx.Table {
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !sd.Image() || !sd.HasSoleFilterNamed("FlateDecode") {
			continue
		}
		pixels, err := decompressZlib(sd.Raw)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw, err := zlib.NewWriterLevel(&buf, zlib.NoCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write(pixels); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(sd.Raw, buf.Bytes()) {
			t.Fatal("fixture needs distinct Flate streams")
		}
		sd.Dict = sd.Dict.Clone().(types.Dict)
		sd.Raw = buf.Bytes()
		sd.Content = nil
		length := int64(buf.Len())
		sd.StreamLength = &length
		sd.StreamLengthObjNr = nil
		sd.Update("Length", types.Integer(length))
		entry.Object = sd
		p := filepath.Join(dir, "same-pixels.pdf")
		if err := api.WriteContextFile(context.Background(), ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Fatal("fixture needs a Flate image")
	return ""
}

func TestEquivalentFlateStreamsKeepFittingQ85(t *testing.T) {
	dir := t.TempDir()
	p := samePixelsDifferentFlatePDF(t, dir)
	q85 := measureDuplicateImagePass(t, dir, p, passSpec{Quality: 85}, 2, 1)
	target := q85 + 500
	r, err := CompressAndMergeWithTarget([]string{p}, filepath.Join(dir, "out.pdf"), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Q85=%d target=%d saved=%d quality=%d passes=%d", q85, target, r.CompressedSize, r.UsedQuality, r.Passes)
	if r.Passes != 1 || r.UsedQuality != 85 || r.UsedDPI != 0 || r.PageCount != 2 || r.CompressedSize > target {
		t.Fatalf("fitting Q85 should preserve both pages in one pass, got %+v", r)
	}
}

func TestSamePixelsDifferentFlateMeasureQ82(t *testing.T) {
	dir := t.TempDir()
	checkFittingQ82(t, dir, samePixelsDifferentFlatePDF(t, dir), 2, 1)
}

func TestDuplicateImagesMeasureSecondPassWhenFirstMisses(t *testing.T) {
	dir := t.TempDir()
	p := duplicateImagesPDF(t, dir, 3)
	checkFittingQ82(t, dir, p, 3, 1)
}

func checkFittingQ82(t *testing.T, dir, p string, inputImages, writtenImages int) {
	t.Helper()
	q85 := measureDuplicateImagePass(t, dir, p, passSpec{Quality: 85}, inputImages, writtenImages)
	q82 := measureDuplicateImagePass(t, dir, p, passSpec{DPI: 200, Quality: 82}, inputImages, writtenImages)
	target := q82 + 200
	if q85 <= target {
		t.Fatalf("fixture needs Q85 over target: Q85=%d Q82=%d target=%d", q85, q82, target)
	}
	r, err := CompressAndMergeWithTarget([]string{p}, filepath.Join(dir, "out.pdf"), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Q85=%d Q82=%d target=%d saved=%d quality=%d passes=%d", q85, q82, target, r.CompressedSize, r.UsedQuality, r.Passes)
	if r.UsedQuality != 82 || r.UsedDPI != 200 || r.Passes != 2 || r.CompressedSize > target {
		t.Fatalf("Q82 fits target, got %+v", r)
	}
}

func TestDuplicateImagesWithExplicitDefaultInterpolateKeepQ82(t *testing.T) {
	dir := t.TempDir()
	ctx, err := readPDFContext(duplicateImagesPDF(t, dir, 2))
	if err != nil {
		t.Fatal(err)
	}
	explicit := false
	for _, entry := range ctx.Table {
		if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
			sd.Dict = sd.Dict.Clone().(types.Dict)
			sd.Delete("Interpolate")
			if explicit {
				sd.Update("Interpolate", types.Boolean(false))
			}
			explicit = true
			entry.Object = sd
		}
	}
	p := filepath.Join(dir, "default-interpolate.pdf")
	if err := api.WriteContextFile(context.Background(), ctx, p); err != nil {
		t.Fatal(err)
	}
	checkFittingQ82(t, dir, p, 2, 1)
}

func TestDuplicateOnlyInAnnotationDoesNotSkipFittingPass(t *testing.T) {
	dir := t.TempDir()
	p := buildLargeScannedPDF(t, dir, "annot", 1, 500, 3000)
	ctx, err := readPDFContext(p)
	if err != nil {
		t.Fatal(err)
	}
	var duplicate *types.IndirectRef
	for _, entry := range ctx.Table {
		if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
			duplicate, err = ctx.IndRefForNewObject(sd.Clone())
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if duplicate == nil {
		t.Fatal("fixture needs a page image")
	}
	form := types.NewStreamDict(types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"),
		"BBox":      types.NewNumberArray(0, 0, 100, 100),
		"Resources": types.Dict{"XObject": types.Dict{"Im0": *duplicate}},
	}, 0, nil, nil, nil)
	form.Content = []byte("q 100 0 0 100 0 0 cm /Im0 Do Q")
	if err := form.Encode(); err != nil {
		t.Fatal(err)
	}
	appearance, err := ctx.IndRefForNewObject(form)
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := ctx.IndRefForNewObject(types.Dict{
		"Type": types.Name("Annot"), "Subtype": types.Name("Stamp"),
		"Rect": types.NewNumberArray(0, 0, 100, 100), "AP": types.Dict{"N": *appearance},
	})
	if err != nil {
		t.Fatal(err)
	}
	page.Update("Annots", types.Array{*stamp})
	p = filepath.Join(dir, "annot-duplicate.pdf")
	if err := api.WriteContextFile(context.Background(), ctx, p); err != nil {
		t.Fatal(err)
	}
	checkFittingQ82(t, dir, p, 2, 2)
}

type waitingImage struct {
	image.Image
	entered chan<- struct{}
	release <-chan struct{}
	once    sync.Once
}

func (img *waitingImage) Bounds() image.Rectangle {
	img.once.Do(func() { img.entered <- struct{}{}; <-img.release })
	return img.Image.Bounds()
}

func TestParallelPassLimitsDecodedBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		jobs := make([]imageJob, 2)
		for i := range jobs {
			jobs[i] = imageJob{w: 7000, h: 6000, decodeTried: true, decodeOK: true, decoded: &waitingImage{Image: image.NewGray(image.Rect(0, 0, 10, 10)), entered: entered, release: release}}
		}
		go encodePassParallel(jobs, passSpec{Quality: 85}, true)
		synctest.Wait()
		if n := len(entered); n != 1 {
			t.Errorf("%d simultaneous 168 MB image jobs, want 1", n)
		}
		close(release)
	})
}

func TestScanResizeReservesExclusiveWorkerForOversizedScratch(t *testing.T) {
	// Streaming separable resampling keeps scratch memory bounded so 600 DPI gray
	// and 300 DPI color scans no longer serialize all workers to 1 thread.
	scan := imageJob{w: 5000, h: 6000, isGray: true, hasDisplaySize: true, displayWPt: 600, displayHPt: 720}
	weight := scan.parallelWorkBytes(0)
	wantScan := scan.decodedBytes() + resamplerWorkBytes(5000, 6000, 2500, 3000, true, false)
	if weight != wantScan {
		t.Fatalf("600 DPI scan worker weight = %d, want %d", weight, wantScan)
	}
	if maxDecodedCacheBytes/weight < 4 {
		t.Fatalf("expected >=4 concurrent 600 DPI gray workers in %d budget, got weight=%d", maxDecodedCacheBytes, weight)
	}
	// A 120 DPI color image resized to 60 DPI accounts for its destination + ring buffer.
	photo := imageJob{w: 1000, h: 1200, hasDisplaySize: true, displayWPt: 600, displayHPt: 720}
	wantPhoto := photo.decodedBytes() + resamplerWorkBytes(1000, 1200, 500, 600, false, false)
	if got := photo.parallelWorkBytes(60); got != wantPhoto {
		t.Errorf("60 DPI JPEG worker weight = %d, want %d", got, wantPhoto)
	}
	if got, want := photo.parallelWorkBytes(0), photo.decodedBytes(); got != want {
		t.Errorf("full-resolution JPEG worker weight = %d, want %d", got, want)
	}
}

func TestRasterMixedPageDimsAndMeasuredTarget(t *testing.T) {
	dir := t.TempDir()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, makeScannedPageImage(2, 120, 80), nil); err != nil {
		t.Fatal(err)
	}
	jpg := base64.StdEncoding.EncodeToString(b.Bytes())
	dims := []PageDim{{612, 792}, {612, 792}, {842.5, 595.25}, {-1, 0}, {612, 792}}
	pages := []string{jpg, jpg, jpg, jpg, jpg}
	out := filepath.Join(dir, "mixed.pdf")
	r, err := BuildPDFFromJPEGsWithOptions(pages, dims, out, 94321, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.PageDimsFile(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(dims) {
		t.Fatalf("got %d pages", len(got))
	}
	a4 := types.PaperSize["A4"]
	dims[3] = PageDim{a4.Height, a4.Width}
	for i, want := range dims {
		if got[i].Width != want.WidthPt || got[i].Height != want.HeightPt {
			t.Errorf("page %d got %v want %v", i+1, got[i], want)
		}
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if r.TargetBytes != 1 || !r.NeedsRasterFallback || r.CompressedSize != st.Size() || r.OriginalSize != 94321 {
		t.Fatalf("incorrect final statistics: %+v", r)
	}
}

func TestRasterMixedPageDimsDoNotCreatePartBookmarks(t *testing.T) {
	dir := t.TempDir()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, makeScannedPageImage(2, 120, 80), nil); err != nil {
		t.Fatal(err)
	}
	jpg := base64.StdEncoding.EncodeToString(b.Bytes())
	dims := []PageDim{{612, 792}, {792, 612}}
	out := filepath.Join(dir, "mixed-nobookmark.pdf")
	if _, err := BuildPDFFromJPEGsWithOptions([]string{jpg, jpg}, dims, out, 50000, 9_961_472); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bookmarks, err := api.Bookmarks(context.Background(), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(bookmarks) != 0 {
		t.Fatalf("expected 0 bookmarks on mixed raster output, got %+v", bookmarks)
	}
}

const scanTestW, scanTestH = 800, 900

// The logical ink mask is calculated from the strokes before either scanner
// noise or the PDF's optional reverse Decode array is applied.
func documentScanGray() (*image.Gray, []byte) {
	gray := image.NewGray(image.Rect(0, 0, scanTestW, scanTestH))
	ink := bytes.Repeat([]byte{0xff}, scanTestW*scanTestH/8)
	var state uint32 = 42
	for y := 0; y < scanTestH; y++ {
		for x := 0; x < scanTestW; x++ {
			state = 1664525*state + 1013904223
			noise := byte(state >> 28)
			v := 240 + noise
			row, col := (y-32)%32, (x-32)%17
			if x >= 32 && x < 752 && y >= 32 && y < 736 && row < 17 &&
				(col < 3 || (row < 3 || row >= 8 && row < 11) && col < 12) {
				v = 8 + noise
				ink[(y*scanTestW+x)/8] &^= 0x80 >> uint(x%8)
			}
			gray.Pix[y*gray.Stride+x] = v
		}
	}
	return gray, ink
}

func makeDocumentScanPDF(t *testing.T, dir string, seal, inverted bool, pages int, sealColor ...color.RGBA) (string, []int, []byte) {
	t.Helper()
	gray, ink := documentScanGray()
	cs, pixels := "DeviceGray", gray.Pix
	if seal {
		cs, pixels = "DeviceRGB", make([]byte, len(gray.Pix)*3)
		for i, v := range gray.Pix {
			x, y := i%scanTestW, i/scanTestW
			r, g, b := v, v, v
			// Both colored marks are below the text, on paper with a base value of 240.
			noise := v - 240
			dist2 := (x-680)*(x-680) + (y-810)*(y-810)
			switch {
			case dist2 >= 42*42 && dist2 <= 45*45:
				r, g, b = 200+noise, 16, 30
				if len(sealColor) > 0 {
					r, g, b = sealColor[0].R, sealColor[0].G, sealColor[0].B
				}
			case y >= 768 && y < 784 && x >= 64 && x < 450:
				r, g, b = 250, 245, 60+noise
			}
			pixels[3*i], pixels[3*i+1], pixels[3*i+2] = r, g, b
		}
	} else if inverted {
		for i, v := range pixels {
			pixels[i] = 255 - v
		}
	}
	path, objects := writeDocumentScanPDF(t, dir, pixels, cs, inverted, pages)
	return path, objects, ink
}

func writeDocumentScanPDF(t *testing.T, dir string, pixels []byte, cs string, inverted bool, pages int) (string, []int) {
	t.Helper()
	// A 192 × 216 pt page displays the 800 × 900 scan at exactly 300 DPI.
	ctx, err := pdfcpu.CreateContextWithXRefTable(newRelaxedConfig(), &types.Dim{Width: 192, Height: 216})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := ctx.Pages()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := ctx.DereferenceDict(*parent)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := ctx.NewStreamDictForBuf(pixels)
	if err != nil {
		t.Fatal(err)
	}
	sd.InsertName("Type", "XObject")
	sd.InsertName("Subtype", "Image")
	sd.InsertName("ColorSpace", cs)
	sd.InsertInt("BitsPerComponent", 8)
	sd.InsertInt("Width", scanTestW)
	sd.InsertInt("Height", scanTestH)
	if inverted {
		sd.Update("Decode", types.NewIntegerArray(1, 0))
	}
	if err := sd.Encode(); err != nil {
		t.Fatal(err)
	}
	content := ctmTestStream(t, ctx, "q 192 0 0 216 0 0 cm /Scan Do Q", nil)
	var objects []int
	for range pages {
		// Deliberately use distinct source objects, even on identical pages.
		imageRef, err := ctx.IndRefForNewObject(sd.Clone())
		if err != nil {
			t.Fatal(err)
		}
		objects = append(objects, imageRef.ObjectNumber.Value())
		pageRef, err := ctx.IndRefForNewObject(types.Dict{
			"Type": types.Name("Page"), "Parent": *parent,
			"MediaBox":  types.NewIntegerArray(0, 0, 192, 216),
			"Resources": types.Dict{"XObject": types.Dict{"Scan": *imageRef}}, "Contents": content,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := model.AppendPageTree(pageRef, 1, tree); err != nil {
			t.Fatal(err)
		}
		ctx.PageCount++
	}
	path := filepath.Join(dir, "scan.pdf")
	if err := api.WriteContextFile(context.Background(), ctx, path); err != nil {
		t.Fatal(err)
	}
	return path, objects
}

func compressDocumentScan(t *testing.T, path, name string) *CompressResult {
	t.Helper()
	out, err := CompressAndMergeWithTarget([]string{path}, filepath.Join(filepath.Dir(path), name), TargetEdufineBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func scanOutputContext(t *testing.T, path string) *model.Context {
	t.Helper()
	ctx, err := readPDFContext(path)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func scanOutputStream(t *testing.T, ctx *model.Context, nr int) types.StreamDict {
	t.Helper()
	sd, _, err := ctx.DereferenceStreamDict(*types.NewIndirectRef(nr, 0))
	if err != nil || sd == nil {
		t.Fatalf("expected stream object %d: %v", nr, err)
	}
	return *sd
}

func checkScanG4(t *testing.T, sd types.StreamDict, mask bool) []byte {
	t.Helper()
	if !sd.HasSoleFilterNamed("CCITTFaxDecode") || sd.Dict["Width"] != types.Integer(scanTestW) ||
		sd.Dict["Height"] != types.Integer(scanTestH) || sd.Dict["BitsPerComponent"] != types.Integer(1) || sd.HasEntry("Decode") {
		t.Fatalf("invalid 1-bit image dictionary: %s", sd.Dict)
	}
	parms := sd.FilterPipeline[0].DecodeParms
	if parms["K"] != types.Integer(-1) || parms["Columns"] != types.Integer(scanTestW) || parms["Rows"] != types.Integer(scanTestH) ||
		parms["BlackIs1"] != types.Boolean(false) || parms["EndOfBlock"] != types.Boolean(true) {
		t.Fatalf("incorrect CCITT parameters: %s", parms)
	}
	if mask {
		if sd.Dict["ImageMask"] != types.Boolean(true) || sd.HasEntry("ColorSpace") {
			t.Fatalf("incorrect stencil dictionary: %s", sd.Dict)
		}
	} else if sd.Dict["ColorSpace"] != types.Name("DeviceGray") || sd.HasEntry("ImageMask") {
		t.Fatalf("incorrect grayscale dictionary: %s", sd.Dict)
	}
	pixels, err := io.ReadAll(ccitt.NewReader(bytes.NewReader(sd.Raw), ccitt.MSB, ccitt.Group4, scanTestW, scanTestH, nil))
	if err != nil || len(pixels) != scanTestW*scanTestH/8 {
		t.Fatalf("G4 decode returned %d bytes: %v", len(pixels), err)
	}
	return pixels
}

func TestCompressBilevelScanUsesCCITT(t *testing.T) {
	path, images, want := makeDocumentScanPDF(t, t.TempDir(), false, false, 1)
	out := compressDocumentScan(t, path, "g4.pdf")
	sd := scanOutputStream(t, scanOutputContext(t, out.OutputPath), images[0])
	if !bytes.Equal(checkScanG4(t, sd, false), want) {
		t.Fatal("CCITT round-trip differs from ink mask")
	}
	old := enableBilevelG4
	t.Cleanup(func() { enableBilevelG4 = old })
	enableBilevelG4 = false
	baseline := compressDocumentScan(t, path, "jpeg.pdf")
	jpegImage := scanOutputStream(t, scanOutputContext(t, baseline.OutputPath), images[0])
	if !jpegImage.HasSoleFilterNamed("DCTDecode") || 10*out.CompressedSize >= 7*baseline.CompressedSize {
		t.Fatalf("G4 %d bytes, JPEG-only %d bytes (filter %v)", out.CompressedSize, baseline.CompressedSize, jpegImage.FilterPipeline)
	}
	t.Logf("G4 %d bytes, JPEG-only %d bytes, %.1f%%", out.CompressedSize, baseline.CompressedSize, 100*float64(out.CompressedSize)/float64(baseline.CompressedSize))
}

func TestCompressBilevelInvertedDecodeSource(t *testing.T) {
	path, images, want := makeDocumentScanPDF(t, t.TempDir(), false, true, 1)
	out := compressDocumentScan(t, path, "g4.pdf")
	g4 := scanOutputStream(t, scanOutputContext(t, out.OutputPath), images[0])
	if !bytes.Equal(checkScanG4(t, g4, false), want) {
		t.Fatal("inverted source did not reproduce black ink and white paper")
	}
}

func scanFormLayerRefs(t *testing.T, ctx *model.Context, imageNr int) (int, int) {
	t.Helper()
	form := scanOutputStream(t, ctx, imageNr)
	if form.Dict["Subtype"] != types.Name("Form") || form.ArrayEntry("BBox").PDFString() != "[0 0 1 1]" ||
		form.ArrayEntry("Matrix").PDFString() != "[1 0 0 1 0 0]" {
		t.Fatalf("original image %d was not replaced with a unit Form: %s", imageNr, form.Dict)
	}
	res, err := ctx.DereferenceDict(form.Dict["Resources"])
	if err != nil {
		t.Fatal(err)
	}
	layers, err := ctx.DereferenceDict(res["XObject"])
	if err != nil {
		t.Fatal(err)
	}
	b, okB := layers["B"].(types.IndirectRef)
	m, okM := layers["M"].(types.IndirectRef)
	if !okB || !okM {
		t.Fatalf("Form requires B and M references: %s", layers)
	}
	return b.ObjectNumber.Value(), m.ObjectNumber.Value()
}

func TestCompressMRCSealScan(t *testing.T) {
	path, images, ink := makeDocumentScanPDF(t, t.TempDir(), true, false, 1)
	out := compressDocumentScan(t, path, "mrc.pdf")
	ctx := scanOutputContext(t, out.OutputPath)
	bgNr, maskNr := scanFormLayerRefs(t, ctx, images[0])
	bg := scanOutputStream(t, ctx, bgNr)
	if !bg.HasSoleFilterNamed("DCTDecode") || bg.Dict["Interpolate"] != types.Boolean(true) || bg.Dict["ColorSpace"] != types.Name("DeviceRGB") {
		t.Fatalf("invalid background dictionary: %s", bg.Dict)
	}
	picture, err := jpeg.Decode(bytes.NewReader(bg.Raw))
	if err != nil {
		t.Fatal(err)
	}
	if size := picture.Bounds().Size(); size != image.Pt(scanTestW/2, scanTestH/2) {
		t.Fatalf("150 DPI background dimensions %v", size)
	}
	red := color.RGBAModel.Convert(picture.At(361, 405)).(color.RGBA)
	yellow := color.RGBAModel.Convert(picture.At(75, 388)).(color.RGBA)
	if int(red.R)-int(red.G) < 50 || int(yellow.G)-int(yellow.B) < 80 {
		t.Fatalf("background lost the red seal or yellow highlight: %v, %v", red, yellow)
	}
	if !bytes.Equal(checkScanG4(t, scanOutputStream(t, ctx, maskNr), true), ink) {
		t.Fatal("Form stencil differs from ink mask")
	}
	old := enableMRC
	t.Cleanup(func() { enableMRC = old })
	enableMRC = false
	baseline := compressDocumentScan(t, path, "jpeg.pdf")
	jpegImage := scanOutputStream(t, scanOutputContext(t, baseline.OutputPath), images[0])
	if !jpegImage.HasSoleFilterNamed("DCTDecode") || 4*out.CompressedSize > 3*baseline.CompressedSize {
		t.Fatalf("MRC %d bytes, JPEG-only %d bytes (filter %v)", out.CompressedSize, baseline.CompressedSize, jpegImage.FilterPipeline)
	}
	t.Logf("MRC %d bytes, JPEG-only %d bytes, %.1f%%", out.CompressedSize, baseline.CompressedSize, 100*float64(out.CompressedSize)/float64(baseline.CompressedSize))
}

func TestCompressMRCDuplicatePages(t *testing.T) {
	dir := t.TempDir()
	path, _, _ := makeDocumentScanPDF(t, dir, true, false, 3)
	ctx := scanOutputContext(t, path)
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 3 {
		t.Fatalf("fixture should contain 3 independent image objects, got %d", len(jobs))
	}
	results, _ := encodePassParallel(jobs, passSpec{Quality: 85}, true)
	for i, r := range results {
		if r.kind != kindMRC {
			t.Fatalf("page %d is not a split scan", i+1)
		}
	}
	if !hasDuplicateEncodedResults(jobs, results) {
		t.Fatal("identical MRC layers should trigger first-pass measurement")
	}
	out := filepath.Join(dir, "mrc.pdf")
	_, pages, err := applyEncodedResultsAndWrite(ctx, jobs, results, out)
	if err != nil || pages != 3 {
		t.Fatalf("write produced %d pages: %v", pages, err)
	}
	if got, want := effectiveImageBytes(jobs, results), results[0].payloadBytes(); got != want {
		t.Fatalf("effective image payload %d, want one layer pair (%d)", got, want)
	}
	written := scanOutputContext(t, out)
	var bg, mask int
	for pageNr := 1; pageNr <= pages; pageNr++ {
		_, _, attrs, err := written.PageDict(context.Background(), pageNr, false)
		if err != nil {
			t.Fatal(err)
		}
		xobjects, err := written.DereferenceDict(attrs.Resources["XObject"])
		if err != nil {
			t.Fatal(err)
		}
		scan, ok := xobjects["Scan"].(types.IndirectRef)
		if !ok {
			t.Fatalf("page %d does not reference its scan", pageNr)
		}
		b, m := scanFormLayerRefs(t, written, scan.ObjectNumber.Value())
		if pageNr > 1 && (bg != b || mask != m) {
			t.Fatalf("page %d refers to different layers: (%d,%d) vs (%d,%d)", pageNr, bg, mask, b, m)
		}
		bg, mask = b, m
	}
	count := 0
	for _, entry := range written.Table {
		if entry != nil && !entry.Free {
			if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
				count++
			}
		}
	}
	wantImages := 2 + len(results[0].sealPatches)
	if count != wantImages {
		t.Fatalf("output contains %d images, want %d (1 background + 1 mask + %d seal patches)", count, wantImages, len(results[0].sealPatches))
	}
	t.Logf("3 image jobs share %d image objects, effective payload %d bytes", wantImages, effectiveImageBytes(jobs, results))
}

func TestCompressOutputRecompressIdempotent(t *testing.T) {
	for _, c := range []struct {
		name string
		seal bool
	}{{"bilevel", false}, {"MRC", true}} {
		t.Run(c.name, func(t *testing.T) {
			path, images, _ := makeDocumentScanPDF(t, t.TempDir(), c.seal, false, 1)
			first := compressDocumentScan(t, path, "first.pdf")
			firstCtx := scanOutputContext(t, first.OutputPath)
			faxNr := images[0]
			if c.seal {
				bgNr, maskNr := scanFormLayerRefs(t, firstCtx, images[0])
				faxNr = maskNr
				bg := scanOutputStream(t, firstCtx, bgNr)
				sizes := collectImageDisplaySizes(firstCtx)
				size, ok := sizes[bgNr]
				w, h, valid := resolveImageDimensions(firstCtx, &bg)
				job := imageJob{w: w, h: h, displayWPt: size.wPt, displayHPt: size.hPt, hasDisplaySize: ok}
				if !valid || !ok || job.targetLongEdge(200) != 0 {
					t.Fatalf("background placement %v and dimensions %dx%d require downsampling at 200 DPI", size, w, h)
				}
			}
			before := scanOutputStream(t, firstCtx, faxNr)
			checkScanG4(t, before, c.seal)
			second := compressDocumentScan(t, first.OutputPath, "second.pdf")
			after := scanOutputStream(t, scanOutputContext(t, second.OutputPath), faxNr)
			if !after.HasSoleFilterNamed("CCITTFaxDecode") || !bytes.Equal(before.Raw, after.Raw) || second.CompressedSize > first.CompressedSize {
				t.Fatalf("recompression changed CCITT data or grew output: %d -> %d bytes", first.CompressedSize, second.CompressedSize)
			}
			t.Logf("%d -> %d bytes, CCITT stream identical", first.CompressedSize, second.CompressedSize)
		})
	}
}

func TestMRCDuplicateAccountingTracksPassChanges(t *testing.T) {
	jobs := make([]imageJob, 2)
	scan := encodedImageResult{kind: kindMRC, changed: true, jpegBytes: []byte{1, 2}, maskG4: []byte{3}, newW: 2, newH: 2, maskW: 4, maskH: 4}
	results := []encodedImageResult{scan, scan}
	check := func(want int64) {
		t.Helper()
		updatePassDuplicates(jobs, results)
		if got := effectiveImageBytes(jobs, results); got != want {
			t.Fatalf("effective payload %d, want %d", got, want)
		}
	}
	check(scan.payloadBytes())
	results[1].maskG4 = []byte{4}
	check(2 * scan.payloadBytes())
	results[1] = scan
	check(scan.payloadBytes())
	results[1] = encodedImageResult{changed: true, kind: kindJPEG, jpegBytes: []byte{7, 8}}
	check(scan.payloadBytes() + 2)
}

func TestCompactModeSkipsUpwardRefine(t *testing.T) {
	if !IsCompactMode(TargetCompactMode) || IsCompactMode(-1) || IsCompactMode(0) {
		t.Fatal("IsCompactMode mismatch")
	}
	if got := ResolveTargetBytes(TargetCompactMode); got != TargetPoomuiBytes {
		t.Fatalf("ResolveTargetBytes(TargetCompactMode) = %d, want %d", got, TargetPoomuiBytes)
	}

	dir := t.TempDir()
	var pngData, pdfData bytes.Buffer
	img := jpegScanColor(1400, 1800)
	if err := png.Encode(&pngData, img); err != nil {
		t.Fatal(err)
	}
	imp := api.DefaultImportConfig()
	imp.Pos, imp.Scale = types.Center, 1
	imp.PageDim = types.PaperSize["A4"]
	readers := []io.Reader{bytes.NewReader(pngData.Bytes()), bytes.NewReader(pngData.Bytes())}
	if err := api.ImportImages(context.Background(), nil, &pdfData, readers, imp, newRelaxedConfig()); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "compact-in.pdf")
	if err := os.WriteFile(in, pdfData.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "compact-out.pdf")
	r, err := CompressAndMergeWithTarget([]string{in}, out, TargetCompactMode, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Passes != 1 || r.UsedDPI != 120 || r.UsedQuality != 62 {
		t.Fatalf("expected single 120 DPI Q62 compact pass without upward refine, got %+v", r)
	}
	if r.NeedsRasterFallback || r.CompressedSize > TargetPoomuiBytes || r.CompressedSize >= r.OriginalSize/2 {
		t.Fatalf("expected strong compact reduction without fallback, got %+v", r)
	}
}

func TestDuplicateImagesEncodeOnce(t *testing.T) {
	dir := t.TempDir()
	p := duplicateImagesPDF(t, dir, 4)
	ctx, err := readPDFContext(p)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _, _, hasDup := collectImageJobs(ctx)
	if !hasDup || len(jobs) != 4 {
		t.Fatalf("expected 4 duplicate jobs, got len=%d hasDup=%t", len(jobs), hasDup)
	}
	var calls atomic.Int32
	results, _ := encodePassParallelWithEncoder(jobs, passSpec{DPI: 150, Quality: 74}, true, func(j *imageJob, sp passSpec, c bool) encodedImageResult {
		calls.Add(1)
		return encodeOneJob(j, sp, c)
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 encoder invocation for 4 identical images, got %d", got)
	}
	for i, r := range results {
		if !r.changed || len(r.jpegBytes) == 0 {
			t.Fatalf("job %d missing result: %+v", i, r)
		}
	}
}

func TestSMaskCoDownsample(t *testing.T) {
	makeSMaskStream := func(t *testing.T, ctx *model.Context, w, h int) types.IndirectRef {
		t.Helper()
		raw := make([]byte, w*h)
		for y := range h {
			for x := range w {
				raw[y*w+x] = uint8((x + y) & 0xff)
			}
		}
		var zbuf bytes.Buffer
		zw, err := zlib.NewWriterLevel(&zbuf, zlib.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		sd := types.StreamDict{
			Dict: types.Dict{
				"Type":             types.Name("XObject"),
				"Subtype":          types.Name("Image"),
				"ColorSpace":       types.Name("DeviceGray"),
				"Width":            types.Integer(w),
				"Height":           types.Integer(h),
				"BitsPerComponent": types.Integer(8),
			},
		}
		setEncodedStream(&sd, zbuf.Bytes(), "FlateDecode", nil)
		ref, err := ctx.IndRefForNewObject(sd)
		if err != nil {
			t.Fatal(err)
		}
		return *ref
	}

	t.Run("unshared matching SMask is co-downsampled", func(t *testing.T) {
		dir := t.TempDir()
		base := buildLargeScannedPDF(t, dir, "smask", 1, 1200, 1200)
		ctx, err := readPDFContext(base)
		if err != nil {
			t.Fatal(err)
		}
		page, _, _, err := ctx.PageDict(context.Background(), 1, false)
		if err != nil {
			t.Fatal(err)
		}
		var imgNr int
		for nr, entry := range ctx.Table {
			if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
				imgNr = nr
				break
			}
		}
		if imgNr == 0 {
			t.Fatal("missing image")
		}
		maskRef := makeSMaskStream(t, ctx, 1200, 1200)
		imgSD := ctx.Table[imgNr].Object.(types.StreamDict)
		imgSD.Update("SMask", maskRef)
		ctx.Table[imgNr].Object = imgSD
		page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))
		page.Update("Resources", types.Dict{"XObject": types.Dict{"Scan": *types.NewIndirectRef(imgNr, 0)}})

		jobs, _, _, _ := collectImageJobs(ctx)
		if len(jobs) != 1 || !jobs[0].canResizeSMask {
			t.Fatalf("expected 1 job with canResizeSMask=true, got %+v", jobs)
		}
		results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, true)
		if !results[0].changed || !results[0].smaskChanged || results[0].smaskW != 150 || results[0].smaskH != 150 {
			t.Fatalf("expected 150x150 SMask co-downsample, got %+v", results[0])
		}
		out := filepath.Join(dir, "out-smask.pdf")
		if _, _, err := applyEncodedResultsAndWrite(ctx, jobs, results, out); err != nil {
			t.Fatal(err)
		}
		written := scanOutputContext(t, out)
		for _, entry := range written.Table {
			if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
				if ref, ok := sd.Dict["SMask"].(types.IndirectRef); ok {
					msd, _, err := written.DereferenceStreamDict(ref)
					if err != nil || msd == nil {
						t.Fatalf("unreadable SMask: %v", err)
					}
					mw, mh, okDim := resolveImageDimensions(written, msd)
					if !okDim || mw != 150 || mh != 150 {
						t.Fatalf("written SMask dimensions = %dx%d, want 150x150", mw, mh)
					}
					return
				}
			}
		}
		t.Fatal("written PDF missing SMask reference")
	})

	t.Run("shared SMask stays untouched", func(t *testing.T) {
		dir := t.TempDir()
		base := buildLargeScannedPDF(t, dir, "smask-shared", 1, 1200, 1200)
		ctx, err := readPDFContext(base)
		if err != nil {
			t.Fatal(err)
		}
		var imgNr int
		for nr, entry := range ctx.Table {
			if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
				imgNr = nr
				break
			}
		}
		maskRef := makeSMaskStream(t, ctx, 1200, 1200)
		imgSD := ctx.Table[imgNr].Object.(types.StreamDict)
		imgSD.Update("SMask", maskRef)
		ctx.Table[imgNr].Object = imgSD
		cloneSD := imgSD.Clone().(types.StreamDict)
		cloneRef, err := ctx.IndRefForNewObject(cloneSD)
		if err != nil {
			t.Fatal(err)
		}
		page, _, _, err := ctx.PageDict(context.Background(), 1, false)
		if err != nil {
			t.Fatal(err)
		}
		page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Im0 Do /Im1 Do Q", nil))
		page.Update("Resources", types.Dict{"XObject": types.Dict{"Im0": *types.NewIndirectRef(imgNr, 0), "Im1": *cloneRef}})

		jobs, _, _, _ := collectImageJobs(ctx)
		if len(jobs) != 2 {
			t.Fatalf("expected 2 jobs, got %d", len(jobs))
		}
		for _, j := range jobs {
			if j.canResizeSMask {
				t.Fatalf("shared SMask must not be resized: %+v", j)
			}
		}
	})
}

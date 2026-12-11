package pdfcomp

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestHWPPageStripGroupSharesGrayQualityAndScale(t *testing.T) {
	// Build 4 strips on the SAME page:
	// - Strip 0 & 1: vivid color (2000x100)
	// - Strip 2: visually grayscale RGB (2000x100)
	// - Strip 3: visually grayscale RGB with narrower width (1500x80)
	makeColorStrip := func(w, h int) []byte {
		img := makeProfilePhoto(1, w, h)
		var buf bytes.Buffer
		_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92})
		return buf.Bytes()
	}
	makeGrayRGBStrip := func(w, h int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				v := uint8(180 + (x+y)%40)
				img.SetRGBA(x, y, color.RGBA{v, v, v, 255})
			}
		}
		var buf bytes.Buffer
		_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92})
		return buf.Bytes()
	}

	c0 := makeColorStrip(2000, 100)
	c1 := makeColorStrip(2000, 100)
	g2 := makeGrayRGBStrip(2000, 100)
	g3 := makeGrayRGBStrip(1500, 80)

	jobs := []imageJob{
		{objNr: 1, origRawLen: len(c0), w: 2000, h: 100, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: c0},
		{objNr: 2, origRawLen: len(c1), w: 2000, h: 100, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: c1},
		{objNr: 3, origRawLen: len(g2), w: 2000, h: 100, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: g2},
		{objNr: 4, origRawLen: len(g3), w: 1500, h: 80, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: g3},
	}

	alignPageStripGroups(jobs, false)

	// 1) Gray strips must inherit stripForceColor=true because sibling strips on page 1 are color.
	for i := range jobs {
		if !jobs[i].stripForceColor {
			t.Fatalf("strip %d expected stripForceColor=true", i)
		}
		if jobs[i].qualityOffset != jobs[0].qualityOffset {
			t.Fatalf("strip %d qualityOffset=%d != strip 0 qualityOffset=%d", i, jobs[i].qualityOffset, jobs[0].qualityOffset)
		}
		if jobs[i].stripGroupMaxLongEdge != 2000 {
			t.Fatalf("strip %d stripGroupMaxLongEdge=%d, want 2000", i, jobs[i].stripGroupMaxLongEdge)
		}
	}

	// 2) Uniform scale ratio at 120 DPI: 11.69*120 = 1403; scale = 1403/2000 = 0.7015.
	// Strip 3 (1500px) must scale by the exact same ratio (~1052px), NOT stay 1500px!
	e0 := jobs[0].targetLongEdge(120)
	e3 := jobs[3].targetLongEdge(120)
	if e0 != 1403 {
		t.Fatalf("strip 0 targetLongEdge(120) = %d, want 1403", e0)
	}
	if e3 < 1050 || e3 > 1054 {
		t.Fatalf("strip 3 targetLongEdge(120) = %d, want ~1052 (same scale ratio as strip 0)", e3)
	}

	// 3) Encoding strip 2 must keep it RGB (not grayscale).
	res2 := encodeOneJob(&jobs[2], passSpec{DPI: 120, Quality: 74}, false)
	if res2.changed && res2.isGray {
		t.Fatalf("strip 2 converted to grayscale despite color sibling strips on the same page")
	}
}

func TestPoomui5MBMRCMaskDPIScaling(t *testing.T) {
	if got := maskMaxDPIForPass(TargetPoomuiBytes, 0); got != 300 {
		t.Fatalf("5MB pass 0 mask DPI = %v, want 300", got)
	}
	if got := maskMaxDPIForPass(TargetPoomuiBytes, 120); got != 200 {
		t.Fatalf("5MB pass 120 mask DPI = %v, want 200", got)
	}
	if got := maskMaxDPIForPass(TargetPoomuiBytes, 95); got != 200 {
		t.Fatalf("5MB pass 95 mask DPI = %v, want 200", got)
	}
	if got := maskMaxDPIForPass(TargetPoomuiBytes, 75); got != 150 {
		t.Fatalf("5MB pass 75 mask DPI = %v, want 150", got)
	}
	if got := maskMaxDPIForPass(TargetPoomuiBytes, 60); got != 150 {
		t.Fatalf("5MB pass 60 mask DPI = %v, want 150", got)
	}

	img := makeProfileColorScanWithSeal(19, 2480, 3508)
	var rawBuf bytes.Buffer
	_ = jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 92})
	job := imageJob{
		objNr:          1,
		origRawLen:     rawBuf.Len(),
		w:              2480,
		h:              3508,
		displayWPt:     595.28,
		displayHPt:     841.89,
		hasDisplaySize: true,
		colorComp:      3,
		mrcEligible:    true,
	}

	r300 := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 0, Quality: 85, TargetBytes: TargetPoomuiBytes}, rawBuf.Len()*2, false)
	r200 := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 120, Quality: 62, TargetBytes: TargetPoomuiBytes}, rawBuf.Len()*2, false)
	r150 := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 60, Quality: 32, TargetBytes: TargetPoomuiBytes}, rawBuf.Len()*2, false)

	if !r300.changed || !r200.changed || !r150.changed {
		t.Fatalf("expected MRC outputs at 300/200/150 tiers: %v %v %v", r300.changed, r200.changed, r150.changed)
	}
	if !(r300.maskW > r200.maskW && r200.maskW > r150.maskW) {
		t.Fatalf("expected decreasing mask widths 300>200>150, got %d, %d, %d", r300.maskW, r200.maskW, r150.maskW)
	}
	if !(len(r300.maskG4) > len(r200.maskG4) && len(r200.maskG4) > len(r150.maskG4)) {
		t.Fatalf("expected decreasing G4 mask bytes 300>200>150, got %d, %d, %d", len(r300.maskG4), len(r200.maskG4), len(r150.maskG4))
	}
}

func TestCCITTG4NativeDecodeAndCompress(t *testing.T) {
	// Build a high-res 600 DPI 1-bit CCITT G4 bitmap (4960x7016 would be slow; use 2400x3400 drawn at 288x408 pt = 600 DPI).
	const w, h = 2400, 3400
	stride := (w + 7) / 8
	bits := make([]byte, h*stride)
	for i := range bits {
		bits[i] = 0xFF // white background
	}
	// Draw crisp black text-like strokes across the page so G4 stream is > minImageBytesToProcess (4096 B).
	for y := 200; y < h-200; y++ {
		if y%60 < 22 {
			row := bits[y*stride : (y+1)*stride]
			for x := 200; x < w-200; x++ {
				if ((x/10 + y/5) % 3) != 0 {
					row[x/8] &^= 0x80 >> uint(x%8)
				}
			}
		}
	}
	g4Raw := encodeG4(bits, w, h, stride)
	if len(g4Raw) < minImageBytesToProcess {
		t.Fatalf("test G4 stream too small (%d B)", len(g4Raw))
	}

	// Verify polarity decoding for both BlackIs1=false and BlackIs1=true.
	grayDefault, ok := decodeCCITTImage(g4Raw, w, h, ccittDecodeParms{subFormat: 1 /* Group4 */, blackIs1: false}, false)
	if !ok {
		t.Fatalf("decodeCCITTImage failed")
	}
	if grayDefault.GrayAt(10, 10).Y != 255 {
		t.Fatalf("expected white (255) margin for BlackIs1=false, got %d", grayDefault.GrayAt(10, 10).Y)
	}
	grayBlackIs1, ok := decodeCCITTImage(g4Raw, w, h, ccittDecodeParms{subFormat: 1 /* Group4 */, blackIs1: true}, false)
	if !ok || grayBlackIs1.GrayAt(10, 10).Y != 0 {
		t.Fatalf("expected inverted margin (0) for BlackIs1=true")
	}

	// Embed the 600 DPI CCITT G4 stream inside a real PDF and compress natively!
	dir := t.TempDir()
	basePDF := filepath.Join(dir, "base.pdf")
	buildProfilePDF(t, basePDF, 1, 80, func(int) image.Image { return image.NewGray(image.Rect(0, 0, 100, 100)) })
	ctx, err := readPDFContext(basePDF)
	if err != nil {
		t.Fatal(err)
	}
	// Replace the single image stream with our 600 DPI CCITT G4 image.
	replaced := false
	for nr, entry := range ctx.Table {
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || !isImageStream(sd) {
			continue
		}
		sd.Dict = jpegBaseDict(sd.Dict)
		sd.Update("Width", types.Integer(w))
		sd.Update("Height", types.Integer(h))
		sd.Update("BitsPerComponent", types.Integer(1))
		sd.Update("ColorSpace", types.Name("DeviceGray"))
		setEncodedStream(&sd, g4Raw, "CCITTFaxDecode", g4DecodeParms(w, h))
		entry.Object = sd
		ctx.Table[nr] = entry
		replaced = true
		break
	}
	if !replaced {
		t.Fatal("failed to replace image stream with CCITT G4")
	}
	// Adjust page content to draw at 288x408 pt (600 DPI).
	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	contentRef, err := ctx.StreamDictIndRef([]byte("q 288 0 0 408 0 0 cm /Im0 Do Q"))
	if err != nil {
		t.Fatal(err)
	}
	pageDict["Contents"] = *contentRef
	ccittPDF := filepath.Join(dir, "ccitt600.pdf")
	if err := api.WriteContextFile(context.Background(), ctx, ccittPDF); err != nil {
		t.Fatal(err)
	}

	// Verify collectImageJobs discovers decodeCCITT.
	ctx2, err := readPDFContext(ccittPDF)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _, _, _ := collectImageJobs(ctx2)
	if len(jobs) != 1 || jobs[0].mode != decodeCCITT {
		t.Fatalf("expected 1 decodeCCITT job, got %d (mode=%v)", len(jobs), func() imageDecodeMode {
			if len(jobs) > 0 {
				return jobs[0].mode
			}
			return 255
		}())
	}

	// Compress with tight budget forcing 600 DPI -> <=300 DPI native G4 downsampling!
	inStat, _ := os.Stat(ccittPDF)
	outPDF := filepath.Join(dir, "out_ccitt.pdf")
	target := max(int64(8192), inStat.Size()*75/100)
	res, err := CompressAndMergeWithTarget([]string{ccittPDF}, outPDF, target, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget on CCITT PDF failed: %v", err)
	}
	t.Logf("CCITT 600 DPI: %d B -> %d B (target=%d B, fallback=%v)", res.OriginalSize, res.CompressedSize, target, res.NeedsRasterFallback)
	if res.CompressedSize >= res.OriginalSize {
		t.Fatalf("expected CCITT 600 DPI PDF to shrink natively: %d -> %d", res.OriginalSize, res.CompressedSize)
	}
}

func TestPureImageNativeLadderExtension(t *testing.T) {
	dir := t.TempDir()
	// 8 pages of 150 DPI photos (~8MB orig); set a tight 140 KiB target (> 64 KiB floor)
	// that cannot fit at 60 DPI Q32 but CAN fit at 48/40 DPI natively without pdf.js fallback!
	inPDF := filepath.Join(dir, "tight_photo.pdf")
	buildProfilePDF(t, inPDF, 8, 90, func(i int) image.Image {
		return makeProfilePhoto(uint64(i+900), 1240, 1754)
	})
	outPDF := filepath.Join(dir, "out_ext.pdf")
	target := int64(220 << 10) // 220 KiB
	res, err := CompressAndMergeWithTarget([]string{inPDF}, outPDF, target, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget: %v", err)
	}
	t.Logf("Pure-image extended ladder: %.2fMB -> %.1fKB (target=%.1fKB, dpi=%d, q=%d, fallback=%v)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/1024,
		float64(target)/1024,
		res.UsedDPI, res.UsedQuality, res.NeedsRasterFallback)
	if res.UsedDPI > 48 && res.CompressedSize > target {
		t.Fatalf("expected extended native ladder to try <=48 DPI, got dpi=%d size=%d", res.UsedDPI, res.CompressedSize)
	}
	if res.CompressedSize > target {
		t.Fatalf("expected extended native ladder to fit %d bytes, got %d bytes", target, res.CompressedSize)
	}
	if res.NeedsRasterFallback {
		t.Fatalf("expected NeedsRasterFallback=false after native ladder extension")
	}
}

func TestCCITTNonBooleanBlackIs1Rejected(t *testing.T) {
	ctx, err := readPDFContextBytes(buildMinimalPDFObjects([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 1 /Kids [3 0 R] /MediaBox [0 0 100 100] >>",
		"<< /Type /Page /Parent 2 0 R >>",
	}))
	if err != nil {
		t.Fatal(err)
	}
	sd := types.StreamDict{
		Dict: types.Dict{
			"DecodeParms": types.Dict{
				"K":        types.Integer(-1),
				"Columns":  types.Integer(128),
				"Rows":     types.Integer(64),
				"BlackIs1": types.Integer(1), // non-standard integer instead of Boolean
			},
		},
	}
	if _, ok := parseCCITTDecodeParms(ctx, &sd, nil, 128, 64); ok {
		t.Fatalf("expected non-boolean BlackIs1=1 to be rejected so polarity is never inverted")
	}
	// Negative Rows must also be rejected.
	sdNeg := types.StreamDict{
		Dict: types.Dict{
			"DecodeParms": types.Dict{
				"K":       types.Integer(-1),
				"Columns": types.Integer(128),
				"Rows":    types.Integer(-1),
			},
		},
	}
	if _, ok := parseCCITTDecodeParms(ctx, &sdNeg, nil, 128, 64); ok {
		t.Fatalf("expected negative Rows to be rejected")
	}
}

func TestBilevelLowerTierFailurePreservesPreviousValidG4(t *testing.T) {
	// 600 DPI hairline strokes (3px high with glyph hash gaps): succeeds at 200 DPI, fails at 150 DPI.
	const w, h = 2480, 3508
	gray := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		inLine := y > h/12 && y < h*11/12 && (y%44 >= 19 && y%44 <= 21)
		for x := range w {
			v := uint8(242)
			if inLine && x > w/10 && x < w*9/10 {
				glyphHash := ((x/6 + 5) * 2654435761) ^ ((y / 4) * 2246822519)
				if (x%13 < 9) && (glyphHash&3 != 0) {
					v = 26
				}
			}
			gray.Pix[y*gray.Stride+x] = v
		}
	}
	if probe150 := prepareBilevelWithMaxDPI(gray, 600, 150); probe150.ok {
		t.Fatalf("expected synthetic hairline scan to fail at 150 DPI tier")
	}
	var jpgBuf bytes.Buffer
	_ = jpeg.Encode(&jpgBuf, gray, &jpeg.Options{Quality: 92})
	job := imageJob{
		objNr:          1,
		origRawLen:     max(1<<20, jpgBuf.Len()*4),
		w:              w,
		h:              h,
		displayWPt:     297.64, // 600 DPI
		displayHPt:     420.96,
		hasDisplaySize: true,
		isGray:         true,
		colorComp:      1,
		decodeTried:    true,
		decodeOK:       true,
		decoded:        gray,
		decodedGray:    true,
	}

	r200 := encodeOneJob(&job, passSpec{DPI: 120, Quality: 62, TargetBytes: TargetPoomuiBytes}, true)
	if !r200.changed || r200.kind != kindG4 || !job.bilevel.ok {
		t.Fatalf("expected 200-DPI tier G4 to succeed, got kind=%d ok=%v", r200.kind, job.bilevel.ok)
	}
	prevG4Len := len(job.bilevel.g4)

	// Step down to 75 DPI (150-DPI mask tier): even if 150 tier fails, previous valid G4 MUST be preserved!
	_ = encodeOneJob(&job, passSpec{DPI: 75, Quality: 38, TargetBytes: TargetPoomuiBytes}, true)
	if !job.bilevel.ok || len(job.bilevel.g4) != prevG4Len {
		t.Fatalf("lower-tier failure overwrote valid previous G4 cache: ok=%v len=%d want=%d",
			job.bilevel.ok, len(job.bilevel.g4), prevG4Len)
	}
}

func TestMRC5MB120To95InvalidatesBgFactor(t *testing.T) {
	img := makeProfileColorScanWithSeal(23, 2480, 3508)
	var rawBuf bytes.Buffer
	_ = jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 92})
	job := imageJob{
		objNr:          1,
		origRawLen:     rawBuf.Len(),
		w:              2480,
		h:              3508,
		displayWPt:     595.28,
		displayHPt:     841.89,
		hasDisplaySize: true,
		colorComp:      3,
		mrcEligible:    true,
	}

	// 5MB 120 DPI pass -> mask 200 DPI, bgDPI 150 -> factor 2 -> bg 1240x1754
	r120 := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 120, Quality: 62, TargetBytes: TargetPoomuiBytes}, rawBuf.Len()*2, true)
	if !r120.changed || r120.kind != kindMRC {
		t.Fatalf("expected MRC at 120 DPI")
	}
	// 5MB 95 DPI pass -> mask stays 200 DPI, bgDPI drops 150 -> 100 -> factor 3 -> bg must shrink!
	r95 := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 95, Quality: 50, TargetBytes: TargetPoomuiBytes}, rawBuf.Len()*2, true)
	if !r95.changed || r95.kind != kindMRC {
		t.Fatalf("expected MRC at 95 DPI")
	}
	if r95.newW >= r120.newW || r95.newH >= r120.newH {
		t.Fatalf("expected 95-DPI cached MRC bg to shrink from 120-DPI bg (%dx%d), still got %dx%d",
			r120.newW, r120.newH, r95.newW, r95.newH)
	}
}

func TestHWPStripGroupIsolatesNarrowBannerFromWidePhotoTile(t *testing.T) {
	makeStrip := func(w, h int) []byte {
		img := makeProfilePhoto(2, w, h)
		var buf bytes.Buffer
		_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
		return buf.Bytes()
	}
	w1 := makeStrip(3000, 120)
	w2 := makeStrip(3000, 120)
	bar := makeStrip(900, 80)

	jobs := []imageJob{
		{objNr: 1, origRawLen: len(w1), w: 3000, h: 120, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: w1},
		{objNr: 2, origRawLen: len(w2), w: 3000, h: 120, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: w2},
		{objNr: 3, origRawLen: len(bar), w: 900, h: 80, isStrip: true, pageNr: 1, colorComp: 3, mode: decodeDCT, rawBytes: bar},
	}
	alignPageStripGroups(jobs, false)

	if jobs[0].stripGroupMaxLongEdge != 3000 || jobs[1].stripGroupMaxLongEdge != 3000 {
		t.Fatalf("expected wide tiles to group together")
	}
	if jobs[2].stripGroupMaxLongEdge != 0 {
		t.Fatalf("narrow 900px bar must not inherit 3000px tile group scale, got %d", jobs[2].stripGroupMaxLongEdge)
	}
	// At 120 DPI (cap 1403), 900px bar must NOT be shrunk to 421px.
	if got := jobs[2].targetLongEdge(120); got < 900 && got != 0 {
		t.Fatalf("900px bar unexpectedly shrunk to %d", got)
	}
}

func TestPageIndexRejectsIntermediateCountMismatch(t *testing.T) {
	// Intermediate node obj#3 claims Count=99 instead of 2 -> collectPageIndex must fail so callers fall back.
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 2 /Kids [3 0 R] /MediaBox [0 0 600 800] >>",
		"<< /Type /Pages /Parent 2 0 R /Count 99 /Kids [4 0 R 5 0 R] >>",
		"<< /Type /Page /Parent 3 0 R >>",
		"<< /Type /Page /Parent 3 0 R >>",
	}
	ctx, err := readPDFContextBytes(buildMinimalPDFObjects(objects))
	if err != nil {
		t.Fatalf("readPDFContextBytes: %v", err)
	}
	if _, err := collectPageIndex(ctx); err == nil {
		t.Fatalf("expected collectPageIndex to reject intermediate /Count mismatch")
	}
}

func TestSamplePlanByteMassMedianHandlesSizeCliff(t *testing.T) {
	// 280 small 30KB images + 8 large 4MB images: byte-mass median must pick a 4MB rep for the top stratum.
	jobs := make([]imageJob, 0, 288)
	for i := range 280 {
		jobs = append(jobs, imageJob{
			objNr:      i + 1,
			origRawLen: 30_000,
			w:          600,
			h:          800,
			colorComp:  3,
			mode:       decodeDCT,
			rawBytes:   []byte{byte(i), byte(i >> 8), 1},
		})
	}
	for i := range 8 {
		jobs = append(jobs, imageJob{
			objNr:      1000 + i,
			origRawLen: 4_000_000,
			w:          2400,
			h:          3200,
			colorComp:  3,
			mode:       decodeDCT,
			rawBytes:   []byte{byte(i), 0xFF, 2},
		})
	}
	plan, ok := buildStratifiedSample(jobs)
	if !ok {
		t.Fatalf("expected sample plan")
	}
	last := plan.strata[len(plan.strata)-1]
	if last.repOrigLen != 4_000_000 {
		t.Fatalf("expected byte-mass median to pick 4MB representative in cliff stratum, got %d", last.repOrigLen)
	}
}

func TestResetSampleCachesNeverProducesEmptyG4OrMRCMask(t *testing.T) {
	// 1) Grayscale G4 scan
	gray := makeProfileGrayScan(5, 2480, 3508)
	var grayJpg bytes.Buffer
	_ = jpeg.Encode(&grayJpg, gray, &jpeg.Options{Quality: 92})
	grayJobs := []imageJob{{
		objNr: 1, origRawLen: max(1<<20, grayJpg.Len()*4),
		w: 2480, h: 3508, displayWPt: 595.28, displayHPt: 841.89, hasDisplaySize: true,
		isGray: true, colorComp: 1, mode: decodeDCT, rawBytes: grayJpg.Bytes(),
	}}
	r1 := encodeOneJob(&grayJobs[0], passSpec{DPI: 0, Quality: 85}, false)
	if !r1.changed || r1.kind != kindG4 || len(r1.jpegBytes) == 0 {
		t.Fatalf("expected valid G4 before reset, got changed=%v kind=%d len=%d", r1.changed, r1.kind, len(r1.jpegBytes))
	}
	// Simulate WASM clearSampleDecodedCache (resetEncoded=true) and re-encode on correction pass!
	resetSampleCaches(grayJobs, []int{0}, true)
	r2 := encodeOneJob(&grayJobs[0], passSpec{DPI: 120, Quality: 62}, false)
	if !r2.changed || r2.kind != kindG4 || len(r2.jpegBytes) == 0 {
		t.Fatalf("expected non-empty G4 after WASM cache reset, got changed=%v kind=%d len=%d", r2.changed, r2.kind, len(r2.jpegBytes))
	}

	// 2) Color MRC scan
	colorImg := makeProfileColorScanWithSeal(6, 2480, 3508)
	var colorJpg bytes.Buffer
	_ = jpeg.Encode(&colorJpg, colorImg, &jpeg.Options{Quality: 92})
	mrcJobs := []imageJob{{
		objNr: 2, origRawLen: max(1<<20, colorJpg.Len()*4),
		w: 2480, h: 3508, displayWPt: 595.28, displayHPt: 841.89, hasDisplaySize: true,
		colorComp: 3, mrcEligible: true, mode: decodeDCT, rawBytes: colorJpg.Bytes(),
	}}
	m1 := encodeOneJob(&mrcJobs[0], passSpec{DPI: 0, Quality: 85}, false)
	if !m1.changed || m1.kind != kindMRC || len(m1.maskG4) == 0 {
		t.Fatalf("expected valid MRC before reset, got changed=%v kind=%d maskLen=%d", m1.changed, m1.kind, len(m1.maskG4))
	}
	resetSampleCaches(mrcJobs, []int{0}, true)
	m2 := encodeOneJob(&mrcJobs[0], passSpec{DPI: 120, Quality: 62}, false)
	if !m2.changed || m2.kind != kindMRC || len(m2.maskG4) == 0 || len(m2.jpegBytes) == 0 {
		t.Fatalf("expected non-empty MRC mask & bg after WASM cache reset, got changed=%v kind=%d maskLen=%d bgLen=%d",
			m2.changed, m2.kind, len(m2.maskG4), len(m2.jpegBytes))
	}
}

func TestSelectSampleDecodedCacheRespectsBudget(t *testing.T) {
	// Mixed sizes: 4 x 8MB + 1 x 40MB under 64MB limit.
	jobs := []imageJob{
		{w: 1024, h: 2048}, // 8 MiB
		{w: 1024, h: 2048}, // 8 MiB
		{w: 1024, h: 2048}, // 8 MiB
		{w: 1024, h: 2048}, // 8 MiB
		{w: 2560, h: 4096}, // 40 MiB
	}
	indices := []int{0, 1, 2, 3, 4}
	// On WASM, zero decoded bitmaps are retained.
	keepWasm, keptWasm := selectSampleDecodedCache(jobs, indices, 64<<20, true)
	if keptWasm != 0 {
		t.Fatalf("expected 0 retained bytes on WASM, got %d", keptWasm)
	}
	for i, k := range keepWasm {
		if k {
			t.Fatalf("expected keepWasm[%d]=false", i)
		}
	}
	// On native with 64 MiB simulated limit: kept + max non-kept (40 MiB) must stay <= 64 MiB -> kept <= 24 MiB!
	_, keptNative := selectSampleDecodedCache(jobs, indices, 64<<20, false)
	if keptNative+(40<<20) > (64<<20) {
		t.Fatalf("keptNative (%d) + largest non-kept (40MiB) exceeded 64MiB limit", keptNative)
	}
}

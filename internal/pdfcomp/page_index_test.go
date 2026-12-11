package pdfcomp

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"path/filepath"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestCollectPageIndexMatchesPageDict(t *testing.T) {
	// Build a multi-level page tree with inherited MediaBox, CropBox, Rotate, and Resources,
	// where sibling subtrees override different attributes.
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Count 3 /Kids [3 0 R 4 0 R] /MediaBox [0 0 600 800] /Rotate 0 /Resources << /ExtGState << /Root 9 0 R >> >> >>",
		"<< /Type /Pages /Parent 2 0 R /Count 2 /Kids [5 0 R 6 0 R] /CropBox [10 20 590 780] /Rotate 90 >>",
		"<< /Type /Pages /Parent 2 0 R /Count 1 /Kids [7 0 R] /MediaBox [0 0 500 700] >>",
		"<< /Type /Page /Parent 3 0 R >>",
		"<< /Type /Page /Parent 3 0 R /Rotate 180 /Resources << /ExtGState << /Leaf 9 0 R >> >> >>",
		"<< /Type /Page /Parent 4 0 R >>",
		"<< /Type /ExtGState >>",
		"<< /Type /ExtGState >>",
	}
	pdfBytes := buildMinimalPDFObjects(objects)
	ctx, err := readPDFContextBytes(pdfBytes)
	if err != nil {
		t.Fatalf("readPDFContextBytes: %v", err)
	}

	idx, err := collectPageIndex(ctx)
	if err != nil {
		t.Fatalf("collectPageIndex failed: %v", err)
	}
	if len(idx) != 3 {
		t.Fatalf("expected 3 indexed pages, got %d", len(idx))
	}

	for p := 1; p <= 3; p++ {
		wantDict, wantRef, wantAttrs, err := ctx.PageDict(context.Background(), p, false)
		if err != nil {
			t.Fatalf("ctx.PageDict(%d): %v", p, err)
		}
		got := idx[p-1]
		if got.pageNr != p {
			t.Fatalf("page %d: got pageNr=%d", p, got.pageNr)
		}
		if got.ref != *wantRef {
			t.Fatalf("page %d: ref mismatch got=%v want=%v", p, got.ref, *wantRef)
		}
		if got.attrs.Rotate != wantAttrs.Rotate {
			t.Fatalf("page %d: rotate mismatch got=%d want=%d", p, got.attrs.Rotate, wantAttrs.Rotate)
		}
		if (got.attrs.MediaBox == nil) != (wantAttrs.MediaBox == nil) ||
			(got.attrs.MediaBox != nil && *got.attrs.MediaBox != *wantAttrs.MediaBox) {
			t.Fatalf("page %d: MediaBox mismatch got=%v want=%v", p, got.attrs.MediaBox, wantAttrs.MediaBox)
		}
		if (got.attrs.CropBox == nil) != (wantAttrs.CropBox == nil) ||
			(got.attrs.CropBox != nil && *got.attrs.CropBox != *wantAttrs.CropBox) {
			t.Fatalf("page %d: CropBox mismatch got=%v want=%v", p, got.attrs.CropBox, wantAttrs.CropBox)
		}
		if len(got.attrs.Resources) != len(wantAttrs.Resources) {
			t.Fatalf("page %d: Resources len mismatch got=%d want=%d", p, len(got.attrs.Resources), len(wantAttrs.Resources))
		}
		if len(got.dict) != len(wantDict) {
			t.Fatalf("page %d: dict len mismatch got=%d want=%d", p, len(got.dict), len(wantDict))
		}
	}
	// Verify sibling subtree 4 did NOT inherit CropBox or Rotate=90 from subtree 3.
	if idx[2].attrs.CropBox != nil {
		t.Fatalf("page 3 should not inherit sibling CropBox, got %v", idx[2].attrs.CropBox)
	}
	if idx[2].attrs.Rotate != 0 {
		t.Fatalf("page 3 should inherit root Rotate=0, got %d", idx[2].attrs.Rotate)
	}
}

func TestMRCClampReuseSkipsRecomputationWithoutDecodedCache(t *testing.T) {
	img := makeProfileColorScanWithSeal(7, 2480, 3508)
	var rawBuf bytes.Buffer
	if err := jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("encode test scan: %v", err)
	}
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

	// Pass at Q=50 -> bgQ=45, patchQ=82
	prof1 := &CompressProfile{}
	restore1 := setActiveProfile(prof1)
	r50 := job.encodeMRC(img, job.sourceDPI(), 50, rawBuf.Len()*2, false)
	restore1()
	if !r50.changed || r50.kind != kindMRC {
		t.Fatalf("expected MRC result at Q=50")
	}
	if prof1.JpegEncodeCalls.Load() == 0 {
		t.Fatalf("expected JPEG encode calls on first MRC Q=50")
	}

	// Pass at Q=38 and Q=32 -> same clamped bgQ=45, patchQ=82: must reuse cached JPEGs with 0 JPEG calls!
	prof2 := &CompressProfile{}
	restore2 := setActiveProfile(prof2)
	r38 := job.encodeMRC(img, job.sourceDPI(), 38, rawBuf.Len()*2, false)
	r32 := job.encodeMRC(img, job.sourceDPI(), 32, rawBuf.Len()*2, false)
	restore2()
	if !r38.changed || !r32.changed {
		t.Fatalf("expected cached MRC results at Q=38 and Q=32")
	}
	if prof2.JpegEncodeCalls.Load() != 0 {
		t.Fatalf("expected 0 JPEG encode calls on clamped Q=38/Q=32 reuse, got %d", prof2.JpegEncodeCalls.Load())
	}
	if !bytes.Equal(r50.jpegBytes, r38.jpegBytes) || !bytes.Equal(r50.jpegBytes, r32.jpegBytes) {
		t.Fatalf("expected identical reused bg JPEG bytes across Q=50/38/32")
	}
}

func TestStickyDecodeFailureAndVisualGrayMetadata(t *testing.T) {
	// 1) Corrupt DCT stream fails once and never retries even when useDecodedCache=false.
	badJob := imageJob{
		objNr:      1,
		origRawLen: 5000,
		w:          200,
		h:          200,
		mode:       decodeDCT,
		rawBytes:   []byte("not a valid jpeg"),
	}
	prof := &CompressProfile{}
	restore := setActiveProfile(prof)
	_ = encodeOneJob(&badJob, passSpec{DPI: 0, Quality: 85}, false)
	_ = encodeOneJob(&badJob, passSpec{DPI: 150, Quality: 74}, false)
	restore()
	if !badJob.decodeFailed {
		t.Fatalf("expected decodeFailed to be set")
	}
	if prof.TotalImageDecodes.Load() != 1 {
		t.Fatalf("expected exactly 1 decode attempt across 2 passes, got %d", prof.TotalImageDecodes.Load())
	}

	// 2) Visually grayscale RGB image sets visualGrayChecked=true, visualGray=true across passes.
	grayImg := makeProfileGrayScan(3, 400, 400)
	rgbImg := image.NewRGBA(grayImg.Bounds())
	for y := range 400 {
		for x := range 400 {
			v := grayImg.GrayAt(x, y).Y
			off := y*rgbImg.Stride + x*4
			rgbImg.Pix[off] = v
			rgbImg.Pix[off+1] = v
			rgbImg.Pix[off+2] = v
			rgbImg.Pix[off+3] = 255
		}
	}
	var rgbBuf bytes.Buffer
	if err := jpeg.Encode(&rgbBuf, rgbImg, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode rgb gray: %v", err)
	}
	grayJob := imageJob{
		objNr:      2,
		origRawLen: rgbBuf.Len(),
		w:          400,
		h:          400,
		colorComp:  3,
		mode:       decodeDCT,
		rawBytes:   rgbBuf.Bytes(),
	}
	r1 := encodeOneJob(&grayJob, passSpec{DPI: 0, Quality: 85}, false)
	if !grayJob.visualGrayChecked || !grayJob.visualGray {
		t.Fatalf("expected visualGrayChecked=true, visualGray=true")
	}
	r2 := encodeOneJob(&grayJob, passSpec{DPI: 0, Quality: 60}, false)
	if !r2.changed || !r2.isGray || (r1.changed && !r1.isGray) {
		t.Fatalf("expected grayscale result preserved across passes")
	}
}

func TestImageLevelProgressIsMonotonic(t *testing.T) {
	dir := t.TempDir()
	inPDF := filepath.Join(dir, "progress.pdf")
	buildProfilePDF(t, inPDF, 4, 92, func(i int) image.Image { return makeProfilePhoto(uint64(i), 800, 1100) })
	outPDF := filepath.Join(dir, "out.pdf")

	var percents []int
	_, err := CompressAndMergeWithTarget([]string{inPDF}, outPDF, TargetEdufineBytes, func(pct int, msg string) {
		percents = append(percents, pct)
	})
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget: %v", err)
	}
	if len(percents) < 2 {
		t.Fatalf("expected progress callbacks, got %d", len(percents))
	}
	for i := 1; i < len(percents); i++ {
		if percents[i] < percents[i-1] {
			t.Fatalf("progress went backwards: %v", percents)
		}
	}
}

func buildMinimalPDFObjects(objects []string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	// Ensure types import stays used if needed by future tests
	_ = types.Dict{}
	return buf.Bytes()
}

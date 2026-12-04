package pdfcomp

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func encodeTestPNGBytes(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode failed: %v", err)
	}
	return buf.Bytes()
}

func TestMemoryInspectConvertMergeCompressParity(t *testing.T) {
	dir := t.TempDir()
	img1 := encodeTestPNGBytes(t, jpegScanColor(900, 1200))
	img2 := encodeTestPNGBytes(t, jpegScanColor(800, 1000))

	info1, err := InspectBytes("page1.png", img1)
	if err != nil {
		t.Fatalf("InspectBytes image failed: %v", err)
	}
	if info1.Kind != "image" || info1.PageCount != 1 || info1.Size != int64(len(img1)) {
		t.Fatalf("unexpected image info: %+v", info1)
	}

	pdf1, err := ConvertImageBytesToA4PDF("page1.png", img1)
	if err != nil {
		t.Fatalf("ConvertImageBytesToA4PDF failed: %v", err)
	}
	pdfInfo, err := InspectBytes("page1.pdf", pdf1)
	if err != nil {
		t.Fatalf("InspectBytes pdf failed: %v", err)
	}
	if pdfInfo.Kind != "pdf" || pdfInfo.PageCount != 1 {
		t.Fatalf("unexpected pdf info: %+v", pdfInfo)
	}

	mergedBytes, err := MergeBytes([]MemoryInput{
		{Name: "page1.pdf", Data: pdf1},
		{Name: "page2.png", Data: img2},
	})
	if err != nil {
		t.Fatalf("MergeBytes failed: %v", err)
	}
	mergedInfo, err := InspectBytes("merged.pdf", mergedBytes)
	if err != nil {
		t.Fatalf("InspectBytes merged failed: %v", err)
	}
	if mergedInfo.PageCount != 2 {
		t.Fatalf("merged PageCount = %d, want 2", mergedInfo.PageCount)
	}

	var seenProgress bool
	outBytes, memRes, err := CompressBytesWithTarget([]MemoryInput{
		{Name: "page1.pdf", Data: pdf1},
		{Name: "page2.png", Data: img2},
	}, TargetEdufineBytes, func(pct int, _ string) {
		if pct > 0 {
			seenProgress = true
		}
	})
	if err != nil {
		t.Fatalf("CompressBytesWithTarget failed: %v", err)
	}
	if !seenProgress || memRes.PageCount != 2 || len(outBytes) == 0 || int64(len(outBytes)) != memRes.CompressedSize {
		t.Fatalf("unexpected memory compress result: res=%+v, bytes=%d, seenProgress=%t", memRes, len(outBytes), seenProgress)
	}

	p1 := filepath.Join(dir, "page1.pdf")
	p2 := filepath.Join(dir, "page2.png")
	outFile := filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(p1, pdf1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, img2, 0o600); err != nil {
		t.Fatal(err)
	}
	fileRes, err := CompressAndMergeWithTarget([]string{p1, p2}, outFile, TargetEdufineBytes, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget failed: %v", err)
	}
	if fileRes.PageCount != memRes.PageCount || fileRes.NeedsRasterFallback != memRes.NeedsRasterFallback {
		t.Fatalf("parity mismatch: file=%+v, mem=%+v", fileRes, memRes)
	}
}

func TestMemoryRasterPlanReplaceAndBuild(t *testing.T) {
	imgBytes := encodeTestPNGBytes(t, jpegScanColor(600, 800))
	jpgBytes, err := encodeJPEG(jpegScanColor(600, 800), 80)
	if err != nil {
		t.Fatalf("encodeJPEG failed: %v", err)
	}

	builtBytes, builtRes, err := BuildPDFFromJPEGsBytes(
		[][]byte{jpgBytes, jpgBytes},
		[]PageDim{{WidthPt: 595, HeightPt: 842}, {WidthPt: 595, HeightPt: 842}},
		int64(len(imgBytes)*2),
		TargetEdufineBytes,
	)
	if err != nil {
		t.Fatalf("BuildPDFFromJPEGsBytes failed: %v", err)
	}
	if builtRes.PageCount != 2 || len(builtBytes) == 0 {
		t.Fatalf("unexpected BuildPDFFromJPEGsBytes result: %+v", builtRes)
	}

	plan, err := PlanRasterPagesBytes(builtBytes, 1000)
	if err != nil {
		t.Fatalf("PlanRasterPagesBytes failed: %v", err)
	}
	if plan.PageCount != 2 {
		t.Fatalf("plan.PageCount = %d, want 2", plan.PageCount)
	}

	smallJPG, err := encodeJPEG(jpegScanColor(300, 400), 50)
	if err != nil {
		t.Fatalf("encodeJPEG failed: %v", err)
	}
	replacedBytes, repRes, err := ReplacePagesWithJPEGsBytes(
		builtBytes,
		[]PageReplacement{{PageNr: 1, JPEG: smallJPG, Dim: PageDim{WidthPt: 595, HeightPt: 842}}},
		int64(len(builtBytes)),
		TargetEdufineBytes,
	)
	if err != nil {
		t.Fatalf("ReplacePagesWithJPEGsBytes failed: %v", err)
	}
	if repRes.PageCount != 2 || len(replacedBytes) == 0 {
		t.Fatalf("unexpected ReplacePagesWithJPEGsBytes result: %+v", repRes)
	}
}

package pdfcomp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

type squareBEPDFOptions struct {
	headerVersion   string
	catalogVersion  string
	pageCount       int
	includeSquiggly bool
	imageJPEG       []byte
	imageW          int
	imageH          int
}

func buildSquareBEPDFBytes(t *testing.T, opts squareBEPDFOptions) []byte {
	t.Helper()
	if opts.headerVersion == "" {
		opts.headerVersion = "1.4"
	}
	if opts.pageCount <= 0 {
		opts.pageCount = 1
	}

	var objects []string
	addObj := func(body string) int {
		objects = append(objects, body)
		return len(objects)
	}

	// Reserve object IDs 1 (Catalog) and 2 (Pages) first.
	objects = append(objects, "", "")
	catalogID, pagesID := 1, 2

	imageObjID := 0
	if len(opts.imageJPEG) > 0 {
		stream := fmt.Sprintf(
			"<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n%s\nendstream",
			opts.imageW, opts.imageH, len(opts.imageJPEG), string(opts.imageJPEG),
		)
		imageObjID = addObj(stream)
	}

	pageIDs := make([]int, 0, opts.pageCount)
	for p := 0; p < opts.pageCount; p++ {
		var contentStr string
		var resStr string
		if imageObjID > 0 {
			contentStr = "q\n595 0 0 842 0 0 cm\n/Im0 Do\nQ\n"
			resStr = fmt.Sprintf("/Resources << /XObject << /Im0 %d 0 R >> >> ", imageObjID)
		} else {
			contentStr = "q\nQ\n"
			resStr = "/Resources << >> "
		}
		contentID := addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(contentStr), contentStr))

		annotRefs := make([]string, 0, 2)
		if p == 0 && opts.includeSquiggly {
			squigglyID := addObj("<< /Type /Annot /Subtype /Squiggly /Rect [10 10 100 30] /QuadPoints [10 30 100 30 10 10 100 10] >>")
			annotRefs = append(annotRefs, fmt.Sprintf("%d 0 R", squigglyID))
		}
		if p == 0 {
			squareID := addObj("<< /Type /Annot /Subtype /Square /Rect [50 500 500 540] /C [1 1 1] /IC [1 1 1] /BE << /S /S >> /BS << /W 1 /S /S >> >>")
			annotRefs = append(annotRefs, fmt.Sprintf("%d 0 R", squareID))
		}

		annotsEntry := ""
		if len(annotRefs) > 0 {
			annotsEntry = fmt.Sprintf("/Annots [%s] ", strings.Join(annotRefs, " "))
		}
		pageID := addObj(fmt.Sprintf(
			"<< /Type /Page /Parent %d 0 R /MediaBox [0 0 595 842] %s%s/Contents %d 0 R >>",
			pagesID, resStr, annotsEntry, contentID,
		))
		pageIDs = append(pageIDs, pageID)
	}

	kids := make([]string, len(pageIDs))
	for i, id := range pageIDs {
		kids[i] = fmt.Sprintf("%d 0 R", id)
	}
	objects[pagesID-1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pageIDs))

	versionEntry := ""
	if opts.catalogVersion != "" {
		versionEntry = fmt.Sprintf(" /Version /%s", opts.catalogVersion)
	}
	objects[catalogID-1] = fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R%s >>", pagesID, versionEntry)

	var buf bytes.Buffer
	buf.WriteString("%PDF-" + opts.headerVersion + "\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objects)+1)
	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, catalogID, xrefOffset)
	return buf.Bytes()
}

func makeLargeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := uint8((x*7 + y*13 + (x^y)*3) % 255)
			img.SetRGBA(x, y, color.RGBA{R: v, G: 255 - v, B: uint8((x * y) % 251), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildMinimalPlainPDFBytes(t *testing.T) []byte {
	t.Helper()
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << >> /Contents 4 0 R >>",
		"<< /Length 4 >>\nstream\nq\nQ\nendstream",
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, body := range objects {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}

func assertHasSquareBEAnnotation(t *testing.T, ctx *model.Context) {
	t.Helper()
	foundSquareWithBE := false
	for _, entry := range ctx.XRefTable.Table {
		if entry == nil || entry.Free {
			continue
		}
		d, ok := entry.Object.(types.Dict)
		if !ok {
			continue
		}
		if st := d.NameEntry("Subtype"); st != nil && *st == "Square" && d.HasEntry("BE") {
			foundSquareWithBE = true
			break
		}
	}
	if !foundSquareWithBE {
		t.Fatalf("expected output PDF to preserve Square annotation with BE entry")
	}
}

func TestSquareBEInPDF14ReproducesRawPDFCPUFailureAndSucceedsViaHelpers(t *testing.T) {
	dir := t.TempDir()
	pdfBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion: "1.4",
		pageCount:     2,
	})
	pdfPath := filepath.Join(dir, "square_be_14.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Confirm raw pdfcpu PageCount reproduces the exact user error.
	if _, rawErr := api.PageCount(context.Background(), bytes.NewReader(pdfBytes), newRelaxedConfig()); rawErr == nil {
		t.Fatalf("expected raw api.PageCount to fail on PDF 1.4 with Square BE")
	} else if !errors.Is(rawErr, model.ErrVersionTooLow) || !strings.Contains(rawErr.Error(), "dict=Square entry=BE") {
		t.Fatalf("unexpected raw pdfcpu error: %v", rawErr)
	}

	// InspectFile & InspectBytes succeed with accurate PageCount.
	fileInfo, err := InspectFile(pdfPath)
	if err != nil {
		t.Fatalf("InspectFile failed: %v", err)
	}
	if fileInfo.PageCount != 2 || fileInfo.Kind != "pdf" {
		t.Fatalf("unexpected InspectFile info: %+v", fileInfo)
	}

	memInfo, err := InspectBytes("square_be_14.pdf", pdfBytes)
	if err != nil {
		t.Fatalf("InspectBytes failed: %v", err)
	}
	if memInfo.PageCount != 2 || memInfo.Kind != "pdf" {
		t.Fatalf("unexpected InspectBytes info: %+v", memInfo)
	}
}

func TestSquareBECompressPreservesAnnotationInOriginalAndReencodedPaths(t *testing.T) {
	dir := t.TempDir()

	// 1. Small PDF (stays original / minimal rewrite)
	smallBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion: "1.4",
		pageCount:     1,
	})
	smallIn := filepath.Join(dir, "small.pdf")
	smallOut := filepath.Join(dir, "small_out.pdf")
	if err := os.WriteFile(smallIn, smallBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	resSmall, err := CompressAndMergeWithTarget([]string{smallIn}, smallOut, TargetEdufineBytes, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget(small) failed: %v", err)
	}
	if resSmall.PageCount != 1 {
		t.Fatalf("got %d pages, want 1", resSmall.PageCount)
	}
	ctxSmall, err := readPDFContext(smallOut)
	if err != nil {
		t.Fatalf("readPDFContext(smallOut) failed: %v", err)
	}
	assertHasSquareBEAnnotation(t, ctxSmall)

	// 2. Large PDF with embedded JPEG that triggers re-encoding passes
	jpegData := makeLargeTestJPEG(t, 1200, 1600)
	largeBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion: "1.4",
		pageCount:     1,
		imageJPEG:     jpegData,
		imageW:        1200,
		imageH:        1600,
	})
	largeIn := filepath.Join(dir, "large.pdf")
	largeOut := filepath.Join(dir, "large_out.pdf")
	if err := os.WriteFile(largeIn, largeBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	resLarge, err := CompressAndMergeWithTarget([]string{largeIn}, largeOut, 50_000, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget(large) failed: %v", err)
	}
	if resLarge.PageCount != 1 || resLarge.Passes == 0 {
		t.Fatalf("unexpected large compress result: %+v", resLarge)
	}
	ctxLarge, err := readPDFContext(largeOut)
	if err != nil {
		t.Fatalf("readPDFContext(largeOut) failed: %v", err)
	}
	assertHasSquareBEAnnotation(t, ctxLarge)

	outMem, resMem, err := CompressBytesWithTarget([]MemoryInput{{Name: "large.pdf", Data: largeBytes}}, 50_000, nil)
	if err != nil {
		t.Fatalf("CompressBytesWithTarget(large) failed: %v", err)
	}
	if resMem.PageCount != 1 {
		t.Fatalf("got %d pages, want 1", resMem.PageCount)
	}
	ctxMem, err := readPDFContextBytes(outMem)
	if err != nil {
		t.Fatalf("readPDFContextBytes(outMem) failed: %v", err)
	}
	assertHasSquareBEAnnotation(t, ctxMem)
}

func TestSquareBEMergeFilesAndMergeBytesBothOrders(t *testing.T) {
	dir := t.TempDir()
	beBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion: "1.4",
		pageCount:     1,
	})
	plainBytes := buildMinimalPlainPDFBytes(t)

	bePath := filepath.Join(dir, "be.pdf")
	plainPath := filepath.Join(dir, "plain.pdf")
	if err := os.WriteFile(bePath, beBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plainPath, plainBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		paths  []string
		inputs []MemoryInput
	}{
		{
			name:   "square_be_first",
			paths:  []string{bePath, plainPath},
			inputs: []MemoryInput{{Name: "be.pdf", Data: beBytes}, {Name: "plain.pdf", Data: plainBytes}},
		},
		{
			name:   "square_be_second",
			paths:  []string{plainPath, bePath},
			inputs: []MemoryInput{{Name: "plain.pdf", Data: plainBytes}, {Name: "be.pdf", Data: beBytes}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outFile := filepath.Join(dir, tc.name+".pdf")
			if err := MergeFiles(tc.paths, outFile); err != nil {
				t.Fatalf("MergeFiles failed: %v", err)
			}
			info, err := InspectFile(outFile)
			if err != nil {
				t.Fatalf("InspectFile(merged) failed: %v", err)
			}
			if info.PageCount != 2 {
				t.Fatalf("MergeFiles got %d pages, want 2", info.PageCount)
			}
			ctxFile, err := readPDFContext(outFile)
			if err != nil {
				t.Fatalf("readPDFContext(merged) failed: %v", err)
			}
			assertHasSquareBEAnnotation(t, ctxFile)

			mergedBytes, err := MergeBytes(tc.inputs)
			if err != nil {
				t.Fatalf("MergeBytes failed: %v", err)
			}
			memInfo, err := InspectBytes("merged.pdf", mergedBytes)
			if err != nil {
				t.Fatalf("InspectBytes(merged) failed: %v", err)
			}
			if memInfo.PageCount != 2 {
				t.Fatalf("MergeBytes got %d pages, want 2", memInfo.PageCount)
			}
			ctxMem, err := readPDFContextBytes(mergedBytes)
			if err != nil {
				t.Fatalf("readPDFContextBytes(merged) failed: %v", err)
			}
			assertHasSquareBEAnnotation(t, ctxMem)
		})
	}
}

func TestSquareBEPageWeightAndReplacePagesWithJPEGs(t *testing.T) {
	dir := t.TempDir()
	pdfBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion: "1.4",
		pageCount:     2,
	})
	inPath := filepath.Join(dir, "in.pdf")
	outPath := filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(inPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	reportFile, err := AnalyzePageWeights(inPath)
	if err != nil {
		t.Fatalf("AnalyzePageWeights failed: %v", err)
	}
	if reportFile.PageCount != 2 {
		t.Fatalf("AnalyzePageWeights got %d pages, want 2", reportFile.PageCount)
	}

	reportBytes, err := AnalyzePageWeightsBytes(pdfBytes)
	if err != nil {
		t.Fatalf("AnalyzePageWeightsBytes failed: %v", err)
	}
	if reportBytes.PageCount != 2 {
		t.Fatalf("AnalyzePageWeightsBytes got %d pages, want 2", reportBytes.PageCount)
	}

	repJPEG := makeLargeTestJPEG(t, 200, 300)
	reps := []PageReplacement{{
		PageNr: 2,
		JPEG:   repJPEG,
		Dim:    PageDim{WidthPt: 595, HeightPt: 842},
	}}
	resFile, err := ReplacePagesWithJPEGs(inPath, outPath, reps, int64(len(pdfBytes)), TargetEdufineBytes)
	if err != nil {
		t.Fatalf("ReplacePagesWithJPEGs failed: %v", err)
	}
	if resFile.PageCount != 2 {
		t.Fatalf("ReplacePagesWithJPEGs got %d pages, want 2", resFile.PageCount)
	}

	outBytes, resBytes, err := ReplacePagesWithJPEGsBytes(pdfBytes, reps, int64(len(pdfBytes)), TargetEdufineBytes)
	if err != nil {
		t.Fatalf("ReplacePagesWithJPEGsBytes failed: %v", err)
	}
	if resBytes.PageCount != 2 || len(outBytes) == 0 {
		t.Fatalf("unexpected ReplacePagesWithJPEGsBytes result: %+v", resBytes)
	}
}

func TestSquareBECatalogVersionAndMultiStepEscalation(t *testing.T) {
	// Catalog /Version /1.4 overriding header must not block escalation to 1.5.
	cat14Bytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion:  "1.4",
		catalogVersion: "1.4",
		pageCount:      1,
	})
	infoCat, err := InspectBytes("cat14.pdf", cat14Bytes)
	if err != nil {
		t.Fatalf("InspectBytes(cat14) failed: %v", err)
	}
	if infoCat.PageCount != 1 {
		t.Fatalf("got %d pages, want 1", infoCat.PageCount)
	}

	// PDF 1.3 containing a 1.4-only Squiggly annot + 1.5-only Square/BE annot.
	multiBytes := buildSquareBEPDFBytes(t, squareBEPDFOptions{
		headerVersion:   "1.3",
		pageCount:       1,
		includeSquiggly: true,
	})
	if _, rawErr := api.PageCount(context.Background(), bytes.NewReader(multiBytes), newRelaxedConfig()); rawErr == nil {
		t.Fatalf("expected raw api.PageCount to fail on PDF 1.3 multi-step document")
	}
	infoMulti, err := InspectBytes("multi.pdf", multiBytes)
	if err != nil {
		t.Fatalf("InspectBytes(multi) failed: %v", err)
	}
	if infoMulti.PageCount != 1 {
		t.Fatalf("got %d pages, want 1", infoMulti.PageCount)
	}
}

func TestInspectRejectsCorruptPDF(t *testing.T) {
	corrupt := []byte("%PDF-1.4\nnot a valid pdf body\n%%EOF\n")
	if _, err := InspectBytes("corrupt.pdf", corrupt); err == nil {
		t.Fatalf("expected InspectBytes to reject corrupt PDF")
	}

	dir := t.TempDir()
	corruptPath := filepath.Join(dir, "corrupt.pdf")
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectFile(corruptPath); err == nil {
		t.Fatalf("expected InspectFile to reject corrupt PDF")
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"edufine-10mb/internal/pdfcomp"
	"github.com/pdfcpu/pdfcpu/pkg/api"
)

func rasterPage(t *testing.T, size int) string {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewGray(image.Rect(0, 0, size, size))
	for i := range img.Pix {
		img.Pix[i] = byte(i*37 + i/size)
	}
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func samplePDF(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "input.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 40)}, p, 0); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMergeSnapshotsPreserveAttachmentBookmarkTitles(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	titles := []string{"견적서.pdf", "산출내역.pdf"}
	var inputs []string
	for _, title := range titles {
		path := filepath.Join(dir, title)
		if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 40)}, path, 0); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, path)
	}
	out := filepath.Join(dir, "merged.pdf")
	if _, err := a.CompressAndMerge(inputs, out, 9_961_472); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bookmarks, err := api.Bookmarks(t.Context(), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(bookmarks) != len(titles) {
		t.Fatalf("got %d top-level bookmarks, want %d", len(bookmarks), len(titles))
	}
	for i, bookmark := range bookmarks {
		if bookmark.Title != titles[i] || bookmark.PageFrom != i+1 {
			t.Errorf("bookmark %d = %q on page %d, want %q on page %d", i, bookmark.Title, bookmark.PageFrom, titles[i], i+1)
		}
	}
}

func TestCompressErrorNamesUserFileNotSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "사진.png")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	// Keep the full IHDR and only the first byte of the IDAT payload.
	idat := bytes.Index(buf.Bytes(), []byte("IDAT"))
	if idat < 0 {
		t.Fatal("missing IDAT in test PNG")
	}
	if err := os.WriteFile(path, buf.Bytes()[:idat+5], 0600); err != nil {
		t.Fatal(err)
	}
	pdf := samplePDF(t, dir)
	for _, tc := range []struct {
		name   string
		inputs []string
	}{
		{"image", []string{path}},
		{"PDF and image", []string{pdf, path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewApp("")
			defer a.shutdown(nil)
			_, err := a.CompressAndMerge(tc.inputs, filepath.Join(dir, "out.pdf"), 9_961_472)
			if err == nil || !strings.Contains(err.Error(), "사진.png") || strings.Contains(err.Error(), "0000.png") || strings.Contains(err.Error(), "0001.png") {
				t.Fatalf("expected an error naming 사진.png without a snapshot filename, got %v", err)
			}
		})
	}
}

func TestInspectFilesSurfacesPixelLimitError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large-scan.gif")
	// GIF logical screen dimensions are 10,001 by 10,000; only the header is inspected.
	if err := os.WriteFile(path, []byte("GIF89a\x11\x27\x10\x27\x00\x00\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	a := NewApp("")
	_, err := a.InspectFiles([]string{"unsupported.txt", path})
	if err == nil || !strings.Contains(err.Error(), "100000000 픽셀") || !strings.Contains(err.Error(), filepath.Base(path)) {
		t.Fatalf("expected the pixel limit and the excluded filename, got %v", err)
	}
	valid := samplePDF(t, t.TempDir())
	result, err := a.InspectFilesWithWarnings([]string{valid, path})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != 1 || result.Files[0].Path != valid {
		t.Fatalf("expected the valid PDF to be retained, got %+v", result.Files)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "100000000 픽셀") || !strings.Contains(result.Warnings[0], filepath.Base(path)) {
		t.Fatalf("expected an exclusion warning for the scan, got %v", result.Warnings)
	}
}

func TestFallbackKeepsOriginalUntilSelection(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, dir)
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	inputs := []string{p, p}
	res, err := a.CompressAndMerge(inputs, p, 1)
	if err != nil || !res.NeedsRasterFallback {
		t.Fatalf("expected fallback: %v %v", res, err)
	}
	after, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("fallback overwrote input before rasterization")
	}
}

func TestRasterSelectsSmallerMeasuredPDF(t *testing.T) {
	dir := t.TempDir()
	p := samplePDF(t, dir)
	a := NewApp("")
	defer a.shutdown(nil)
	out := filepath.Join(dir, "out.pdf")
	goRes, err := a.CompressAndMerge([]string{p}, out, 1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.SaveRasterizedPDF([]string{rasterPage(t, 600)}, nil, out, goRes.OriginalSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if res.Engine != "go-native" || res.CompressedSize != goRes.CompressedSize || res.CompressedSize != st.Size() || !res.NeedsRasterFallback || res.TargetBytes != 1 {
		t.Fatalf("Go candidate %d; saved %+v", goRes.CompressedSize, res)
	}
}

func TestPreviewReplacementRevokesOnlyOldTokens(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, t.TempDir())
	preview := func() *PreviewResponse {
		r, err := a.CreatePreview([]string{p}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := preview()
	raster, err := a.PrepareMergedForRaster([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	next := preview()
	for url, want := range map[string]int{first.OrigURL: 404, first.CompURL: 404, next.CompURL: 200, raster: 200} {
		w := httptest.NewRecorder()
		a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != want {
			t.Errorf("token got %d want %d", w.Code, want)
		}
	}
}

func TestInspectFilesListsGIF(t *testing.T) {
	_, err := NewApp("").InspectFiles([]string{"not-supported.txt"})
	if err == nil || !strings.Contains(err.Error(), "GIF") {
		t.Fatalf("missing GIF: %v", err)
	}
}

func TestInspectFilesWithWarningsReturnsPathsForSameBasename(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "A.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 40)}, valid, 0); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "1반", "명단.txt")
	second := filepath.Join(dir, "2반", "명단.txt")
	uncleanFirst := filepath.Dir(first) + string(filepath.Separator) + "." + string(filepath.Separator) + filepath.Base(first)
	result, err := NewApp("").InspectFilesWithWarnings([]string{uncleanFirst, second, valid})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != 1 || result.Files[0].Path != valid {
		t.Fatalf("valid input = %+v, want %q", result.Files, valid)
	}
	// Check the JSON contract consumed by Wails, including the legacy warnings.
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Warnings []string                         `json:"warnings"`
		Excluded []struct{ Path, Message string } `json:"excluded"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Excluded) != 2 || len(response.Warnings) != 2 {
		t.Fatalf("expected two exclusions with their legacy warnings, got %s", data)
	}
	for i, wantPath := range []string{first, second} {
		entry := response.Excluded[i]
		if entry.Path != wantPath || entry.Message != "지원하지 않는 파일 형식입니다 (명단.txt)" || response.Warnings[i] != entry.Message {
			t.Errorf("entry %d = %+v, warning = %q, want path %q and matching message", i, entry, response.Warnings[i], wantPath)
		}
	}
}

func TestStartupRemovesStaleTemporaryDirectories(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, root)
	}
	old := filepath.Join(root, "edupdf-preview-12345")
	fresh := filepath.Join(root, "edupdf-preview-54321")
	unrelated := filepath.Join(root, "another-app")
	for _, p := range []string{old, fresh, unrelated} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-25 * time.Hour)
	for _, p := range []string{old, unrelated} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	a := NewApp("")
	a.startup(context.Background())
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(old); os.IsNotExist(err) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("stale preview directory retained")
	}
	for _, p := range []string{fresh, unrelated} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartupSweepPreservesLiveComparison(t *testing.T) {
	if args := flag.Args(); len(args) == 2 && args[0] == "sweep" {
		removeStaleTempDirs(args[1], time.Now().Add(-24*time.Hour))
		return
	}
	root := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, root)
	}
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, root)
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	inputs := []string{p, p}
	if _, err := a.CompressAndMerge(inputs, p, 0); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(a.saved.dir, old, old); err != nil {
		t.Fatal(err)
	}
	// A second process performs the same sweep as an app starting up.
	sweeper := exec.Command(os.Args[0], "-test.run=^TestStartupSweepPreservesLiveComparison$", "--", "sweep", root)
	if output, err := sweeper.CombinedOutput(); err != nil {
		t.Fatalf("second process: %v, %s", err, output)
	}
	backup, err := os.ReadFile(a.saved.replacements[p])
	if err != nil || !bytes.Equal(backup, before) {
		t.Fatalf("live comparison backup lost after sweep: %v", err)
	}
	if _, err := a.CreatePreviewFromSaved(inputs, p, 0); err != nil {
		t.Fatalf("cannot preview saved original: %v", err)
	}
	marker := filepath.Join(a.saved.dir, ".edupdf.pid")
	data, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("comparison owner = %q, %v", data, err)
	}
	// Old directories can be reclaimed once their recorded owner has exited.
	if err := os.WriteFile(marker, []byte(strconv.Itoa(sweeper.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	removeStaleTempDirs(root, time.Now().Add(-24*time.Hour))
	if _, err := os.Stat(a.saved.dir); !os.IsNotExist(err) {
		t.Fatalf("stale comparison with exited owner retained: %v", err)
	}
}

func TestStartupSweepPreservesActiveCompressionWorkDir(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, root)
	}
	first := samplePDF(t, root)
	second := filepath.Join(root, "second.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 64)}, second, 0); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "out.pdf")
	swept := false
	_, err := pdfcomp.CompressAndMergeWithTarget([]string{first, second}, out, 0, func(percent int, _ string) {
		if percent != 92 {
			return
		}
		dirs, err := filepath.Glob(filepath.Join(root, "edupdf-[0-9]*"))
		if err != nil || len(dirs) != 1 {
			t.Fatalf("expected one compression work directory, got %v, %v", dirs, err)
		}
		now := time.Now()
		old := now.Add(-25 * time.Hour)
		if err := os.Chtimes(dirs[0], old, old); err != nil {
			t.Fatal(err)
		}
		removeStaleTempDirs(root, now.Add(-24*time.Hour))
		swept = true
		if _, err := os.Stat(dirs[0]); err != nil {
			t.Errorf("active compression work directory lost during sweep: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("compression failed: %v", err)
	}
	if !swept {
		t.Fatal("expected a startup sweep before the final save")
	}
	info, err := pdfcomp.InspectFile(out)
	if err != nil || info.PageCount != 2 {
		t.Fatalf("expected a two-page output PDF, got %d pages, %v", info.PageCount, err)
	}
}

func TestFallbackRejectsPageCountMismatch(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, dir)
	inputs := []string{p, p}
	out := filepath.Join(dir, "out.pdf")
	before := []byte("previous output")
	if err := os.WriteFile(out, before, 0600); err != nil {
		t.Fatal(err)
	}
	native, err := a.CompressAndMerge(inputs, out, 1)
	if err != nil || !native.NeedsRasterFallback || native.PageCount != 2 {
		t.Fatalf("expected two-page pending candidate: %+v, %v", native, err)
	}
	if _, err := a.PrepareMergedForRaster(inputs); err != nil {
		t.Fatal(err)
	}
	result, err := a.SaveRasterizedPDF([]string{rasterPage(t, 10)}, nil, out, 0, 1)
	if err == nil || !strings.Contains(err.Error(), "페이지") {
		t.Errorf("expected a page count error, got result %+v, error %v", result, err)
	}
	after, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(after, before) {
		t.Errorf("destination changed on page mismatch: %v", err)
	}
	if _, ok := a.pendingGoCandidates[out]; ok || a.raster.dir != "" {
		t.Error("page mismatch retained temporary resources")
	}
}

func splitOrBlankPage(t *testing.T, size int, patterned bool) string {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, size, size))
	for i := range img.Pix {
		if !patterned || i%size >= size/2 {
			img.Pix[i] = 255
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func sameSizePatternedAndBlankPDFs(t *testing.T, input string) (original, blank []byte) {
	t.Helper()
	makePDF := func(path string, patterned bool) []byte {
		if _, err := pdfcomp.BuildPDFFromJPEGs([]string{splitOrBlankPage(t, 512, patterned)}, path, 0); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	original = makePDF(input, true)
	blank = makePDF(filepath.Join(filepath.Dir(input), "B.pdf"), false)
	// Pad before startxref so every referenced object stays at its original offset.
	start := bytes.LastIndex(blank, []byte("startxref"))
	if start < 0 || len(blank) > len(original) {
		t.Fatal("cannot pad the blank PDF to the original size")
	}
	blank = bytes.Join([][]byte{blank[:start], bytes.Repeat([]byte(" "), len(original)-len(blank)), blank[start:]}, nil)
	return original, blank
}

func TestFallbackDoesNotSaveReplacementDocumentWithSamePageCount(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	input := filepath.Join(dir, "A.pdf")
	original, blank := sameSizePatternedAndBlankPDFs(t, input)
	dst := filepath.Join(dir, "out.pdf")
	inputs := []string{input}
	native, err := a.CompressAndMerge(inputs, dst, 1)
	if err != nil || !native.NeedsRasterFallback || native.PageCount != 1 {
		t.Fatalf("expected one-page fallback: %+v, %v", native, err)
	}
	if err := os.WriteFile(input, blank, 0600); err != nil {
		t.Fatal(err)
	}
	if info, err := pdfcomp.InspectFile(input); err != nil || info.PageCount != 1 || info.Size != native.OriginalSize {
		t.Fatalf("replacement must have the original page count and size: %+v, %v", info, err)
	}
	url, err := a.PrepareMergedForRaster(inputs)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original) {
		t.Errorf("fallback stream did not return the original patterned PDF (HTTP %d, served replacement: %t)", w.Code, bytes.Equal(w.Body.Bytes(), blank))
	}

	result, err := a.SaveRasterizedPDF([]string{splitOrBlankPage(t, 32, true)}, nil, dst, native.OriginalSize, 1)
	if err != nil || result.Engine != "webview-raster" {
		t.Fatalf("expected the smaller raster PDF to be saved: %+v, %v", result, err)
	}
	saved, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	images, err := api.ExtractImagesRaw(t.Context(), saved, nil, nil)
	if err != nil || len(images) != 1 || len(images[0]) != 1 {
		t.Fatalf("expected one page with one image: %v, %v", images, err)
	}
	for _, resource := range images[0] {
		img, err := jpeg.Decode(resource)
		if err != nil {
			t.Fatal(err)
		}
		left, _, _, _ := img.At(8, 16).RGBA()
		right, _, _, _ := img.At(24, 16).RGBA()
		if left >= 0x2000 || right <= 0xe000 {
			t.Fatalf("saved page lost the black-left/white-right pattern: %d, %d", left, right)
		}
	}
}

func TestSavedQualityComparisonUsesCompressionSnapshot(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	input := filepath.Join(dir, "A.pdf")
	original, blank := sameSizePatternedAndBlankPDFs(t, input)
	inputs := []string{input}
	dst := filepath.Join(dir, "out.pdf")
	native, err := a.CompressAndMerge(inputs, dst, 1)
	if err != nil || !native.NeedsRasterFallback || native.PageCount != 1 {
		t.Fatalf("expected one-page fallback: %+v, %v", native, err)
	}
	if err := os.WriteFile(input, blank, 0600); err != nil {
		t.Fatal(err)
	}
	if info, err := pdfcomp.InspectFile(input); err != nil || info.PageCount != 1 || info.Size != native.OriginalSize {
		t.Fatalf("replacement must have the original page count and size: %+v, %v", info, err)
	}
	if _, err := a.PrepareMergedForRaster(inputs); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveRasterizedPDF([]string{splitOrBlankPage(t, 32, true)}, nil, dst, native.OriginalSize, 1); err != nil {
		t.Fatal(err)
	}
	preview, err := a.CreatePreviewFromSaved(inputs, dst, 1)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", preview.OrigURL, nil))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original) {
		t.Fatalf("saved comparison did not return the original patterned PDF (HTTP %d, served replacement: %t)", w.Code, bytes.Equal(w.Body.Bytes(), blank))
	}
}

func TestSavedPreviewAfterInputOverwriteUsesOriginalPages(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, t.TempDir())
	alias := filepath.Dir(p) + string(os.PathSeparator) + "." + string(os.PathSeparator) + filepath.Base(p)
	inputs := []string{alias, p}
	original, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.CompressAndMerge(inputs, p, 0)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := a.CreatePreviewFromSaved(inputs, r.OutputPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	path := a.tokens[strings.TrimPrefix(preview.OrigURL, "/api/pdf/")]
	a.mu.Unlock()
	info, err := pdfcomp.InspectFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if preview.OrigSize != original.Size()*2 || info.PageCount != 2 {
		t.Fatalf("preview got %d pages, %d original bytes; want 2, %d", info.PageCount, preview.OrigSize, original.Size()*2)
	}
}

func TestRasterTokenKeepsLatestMatchingCandidateSnapshot(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	input := samplePDF(t, dir)
	for i, out := range []string{"first.pdf", "latest.pdf"} {
		if i == 1 {
			if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 80)}, input, 0); err != nil {
				t.Fatal(err)
			}
		}
		result, err := a.CompressAndMerge([]string{input}, filepath.Join(dir, out), 1)
		if err != nil || !result.NeedsRasterFallback {
			t.Fatalf("expected a pending candidate for %s: %+v, %v", out, result, err)
		}
	}
	want, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(input); err != nil {
		t.Fatal(err)
	}
	alias := dir + string(os.PathSeparator) + "." + string(os.PathSeparator) + filepath.Base(input)
	url, err := a.PrepareMergedForRaster([]string{alias})
	if err != nil {
		t.Fatal(err)
	}
	// Replacing the pending output releases the candidate while its raster URL remains live.
	other := samplePDF(t, t.TempDir())
	if _, err := a.CompressAndMerge([]string{other}, filepath.Join(dir, "latest.pdf"), 1); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("raster token lost the latest matching snapshot (HTTP %d)", w.Code)
	}
}

func TestFallbackCancelErrorAndReplacementCleanResources(t *testing.T) {
	for _, action := range []string{"discard", "invalid JPEG", "replace pending"} {
		t.Run(action, func(t *testing.T) {
			a := NewApp("")
			defer a.shutdown(nil)
			p := samplePDF(t, t.TempDir())
			inputs := []string{p, p}
			before, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.CompressAndMerge(inputs, p, 1); err != nil {
				t.Fatal(err)
			}
			old := a.pendingGoCandidates[p].dir
			if action == "replace pending" {
				if _, err := a.CompressAndMerge(inputs, p, 1); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(old); !os.IsNotExist(err) {
					t.Fatalf("replaced candidate still exists: %v", err)
				}
			}
			url, err := a.PrepareMergedForRaster(inputs)
			if err != nil {
				t.Fatal(err)
			}
			dir := a.raster.dir
			if action == "invalid JPEG" {
				if _, err := a.SaveRasterizedPDF([]string{"invalid", "invalid"}, nil, p, 1, 1); err == nil {
					t.Fatal("expected raster assembly error")
				}
			} else {
				a.DiscardGoCandidate(p)
			}
			if len(a.pendingGoCandidates) != 0 {
				t.Fatal("candidate retained")
			}
			for _, path := range []string{old, dir} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("retained %s", path)
				}
			}
			w := httptest.NewRecorder()
			a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
			if w.Code != 404 {
				t.Errorf("raster token returned %d", w.Code)
			}
			after, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("original not preserved")
			}
		})
	}
}

func TestSmallerRasterWinsEvenWhenOverTarget(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)
	p := filepath.Join(dir, "large.pdf")
	out := filepath.Join(dir, "out.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 600)}, p, 0); err != nil {
		t.Fatal(err)
	}
	for _, target := range []int64{1, 6000} {
		native, err := a.CompressAndMerge([]string{p}, out, target)
		if err != nil || !native.NeedsRasterFallback {
			t.Fatalf("expected pending candidate: %+v %v", native, err)
		}
		result, err := a.SaveRasterizedPDF([]string{rasterPage(t, 40)}, nil, out, 0, target)
		if err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if result.Engine != "webview-raster" || result.CompressedSize >= native.CompressedSize || result.CompressedSize != st.Size() || result.NeedsRasterFallback != (target == 1) {
			t.Fatalf("target %d, got %+v", target, result)
		}
	}
}

func TestSaveSucceedsWhenUnrelatedInputVanished(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	first := samplePDF(t, t.TempDir())
	second := samplePDF(t, t.TempDir())
	inputs := []string{first, second}
	out := samplePDF(t, t.TempDir())
	native, err := a.CompressAndMerge(inputs, out, 1)
	if err != nil || !native.NeedsRasterFallback || native.PageCount != 2 {
		t.Fatalf("expected a pending two-page candidate: %+v, %v", native, err)
	}
	if _, err := a.PrepareMergedForRaster(inputs); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	result, err := a.SaveRasterizedPDF([]string{rasterPage(t, 100), rasterPage(t, 120)}, nil, out, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	info, err := pdfcomp.InspectFile(out)
	if err != nil || info.PageCount != 2 || info.Size != result.CompressedSize {
		t.Fatalf("saved PDF %+v, result %+v, inspection error %v", info, result, err)
	}
}

func TestSaveSucceedsWhenComparisonBackupFails(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	out := samplePDF(t, t.TempDir())
	rendered := filepath.Join(t.TempDir(), "rendered.pdf")
	candidate, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 100)}, rendered, 0)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(rendered)
	if err != nil {
		t.Fatal(err)
	}
	// A regular file cannot hold a comparison directory. The output directory stays writable.
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, rendered)
	}
	result, err := a.saveCandidate(candidate, out, inputSnapshot{inputs: []string{out}}, 1000000)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(want, got) || result.CompressedSize != int64(len(want)) {
		t.Fatalf("saved bytes differ from candidate or incorrect size: %v", err)
	}
	if _, err := a.CreatePreviewFromSaved([]string{out}, out, result.TargetBytes); err == nil {
		t.Fatal("preview used the overwritten output as the original after backup failed")
	}
}

type pausedPDFResponse struct {
	*httptest.ResponseRecorder
	resume  <-chan struct{}
	writing chan<- struct{}
}

func (w pausedPDFResponse) Write(b []byte) (int, error) {
	w.writing <- struct{}{}
	<-w.resume
	return w.ResponseRecorder.Write(b)
}

func TestPreviewCleanupWaitsForOpenPDF(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	p := samplePDF(t, t.TempDir())
	preview, err := a.CreatePreview([]string{p}, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := a.preview.dir
	writing := make(chan struct{}, 1)
	resume := make(chan struct{})
	w := pausedPDFResponse{httptest.NewRecorder(), resume, writing}
	go a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", preview.CompURL, nil))
	<-writing
	done := make(chan struct{})
	go func() { a.CleanupPreview(); close(done) }()
	select {
	case <-done:
		t.Error("cleanup completed during active PDF read")
	case <-time.After(25 * time.Millisecond):
	}
	close(resume)
	<-done
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("preview directory retained after close")
	}
	if len(a.tokens) != 0 {
		t.Fatal("closed preview tokens retained")
	}
}

func TestRasterMergesSnappedImagesAfterOriginalsAreRemoved(t *testing.T) {
	for _, withPDF := range []bool{false, true} {
		name := "image"
		if withPDF {
			name = "PDF and image"
		}
		t.Run(name, func(t *testing.T) {
			a := NewApp("")
			defer a.shutdown(nil)
			dir := t.TempDir()
			imagePath := filepath.Join(dir, "page.JPG")
			page, err := base64.StdEncoding.DecodeString(rasterPage(t, 40))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(imagePath, page, 0600); err != nil {
				t.Fatal(err)
			}
			inputs := []string{imagePath}
			if withPDF {
				inputs = append(inputs, samplePDF(t, dir))
			}
			result, err := a.CompressAndMerge(inputs, filepath.Join(dir, "out.pdf"), 1)
			if err != nil || !result.NeedsRasterFallback {
				t.Fatalf("expected pending raster fallback: %+v, %v", result, err)
			}
			for _, input := range inputs {
				if err := os.Remove(input); err != nil {
					t.Fatal(err)
				}
			}
			url, err := a.PrepareMergedForRaster(inputs)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
			count, err := api.PageCount(t.Context(), bytes.NewReader(w.Body.Bytes()), nil)
			if w.Code != 200 || err != nil || count != len(inputs) {
				t.Fatalf("merged snapshots: HTTP %d, %d pages, %v", w.Code, count, err)
			}
		})
	}
}

func TestCompressLongInputBasenameToShortOutput(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)
	dir := t.TempDir()
	longName := strings.Repeat("a", 251) + ".pdf"
	longPath := filepath.Join(dir, longName)
	if err := os.Rename(samplePDF(t, dir), longPath); err != nil {
		t.Fatal(err)
	}
	dotLongPath := dir + string(filepath.Separator) + "." + string(filepath.Separator) + longName
	dotBadPath := dir + string(filepath.Separator) + "." + string(filepath.Separator) + "bad.txt"
	insp, err := a.InspectFilesWithWarnings([]string{dotLongPath, dotBadPath})
	if err != nil {
		t.Fatal(err)
	}
	if len(insp.Files) != 1 || insp.Files[0].Path != longPath {
		t.Fatalf("expected clean path %q, got %+v", longPath, insp.Files)
	}
	if len(insp.Excluded) != 1 || insp.Excluded[0].Path != filepath.Join(dir, "bad.txt") {
		t.Fatalf("expected clean excluded path, got %+v", insp.Excluded)
	}
	out := filepath.Join(t.TempDir(), "out.pdf")
	res, err := a.CompressAndMerge([]string{longPath}, out, 9_961_472)
	if err != nil {
		t.Fatalf("long input basename failed: %v", err)
	}
	info, err := pdfcomp.InspectFile(out)
	if err != nil || info.PageCount != 1 || info.Size != res.CompressedSize {
		t.Fatalf("unexpected output info=%+v res=%+v err=%v", info, res, err)
	}
}

// Page one has an expensive vector content stream which native image passes cannot shrink.
func pendingVectorPages(t *testing.T, target int64, heavyBytes int) (*App, string, []byte, *pdfcomp.RasterPagePlan) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	path := filepath.Join(dir, "input.pdf")
	var b bytes.Buffer
	b.WriteString("%PDF-1.5\n")
	offsets := []int{0}
	object := func(contents string) {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offsets)-1, contents)
	}
	object("<< /Type /Catalog /Pages 2 0 R >>")
	object("<< /Type /Pages /Count 2 /Kids [3 0 R 4 0 R] /MediaBox [0 0 144 144] /Resources << >> >>")
	object("<< /Type /Page /Parent 2 0 R /Contents 5 0 R >>")
	object("<< /Type /Page /Parent 2 0 R /Contents 6 0 R >>")
	// Generate high-entropy printable ASCII PDF comment lines so Flate compression stays > heavyBytes.
	var vecBuf strings.Builder
	vecBuf.Grow(heavyBytes*3/2 + 64)
	var state uint64 = 0x9e3779b97f4a7c15
	lineBuf := make([]byte, 128)
	lineBuf[0] = '%'
	lineBuf[127] = '\n'
	for vecBuf.Len() < heavyBytes*3/2 {
		for i := 1; i < 127; i++ {
			state ^= state << 13
			state ^= state >> 7
			state ^= state << 17
			lineBuf[i] = byte(0x20 + state%95)
		}
		vecBuf.Write(lineBuf)
	}
	vecBuf.WriteString("1 1 20 20 re f\n")
	vector := vecBuf.String()
	object(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(vector), vector))
	object("<< /Length 4 >>\nstream\nq Q\nendstream")
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	a := NewApp("")
	t.Cleanup(func() { a.shutdown(nil) })
	result, err := a.CompressAndMerge([]string{path}, path, target)
	if err != nil || !result.NeedsRasterFallback {
		t.Fatalf("expected pending vector PDF for target %d, got %+v, %v", target, result, err)
	}
	plan, err := a.PlanRasterPages(path)
	if err != nil || plan.Mode != "selective" || len(plan.Pages) != 1 || plan.Pages[0] != 1 || plan.PageCount != 2 {
		t.Fatalf("expected first of two pages to be selected, got %+v, %v", plan, err)
	}
	return a, path, b.Bytes(), plan
}

func TestSelectiveRasterSavesWithOriginalSnapshot(t *testing.T) {
	for _, target := range []int64{4_980_736, 9_961_472} {
		t.Run(strconv.FormatInt(target, 10), func(t *testing.T) {
			a, path, original, plan := pendingVectorPages(t, target, int(target)+300_000)
			inputs := []string{path}
			if _, err := a.PrepareMergedForRaster(inputs); err != nil {
				t.Fatal(err)
			}
			dims := []pdfcomp.PageDim{{WidthPt: 144, HeightPt: 144}}
			res, err := a.SaveSelectiveRasterPDF(plan.Pages, []string{"data:image/jpeg;base64," + rasterPage(t, 24)}, dims, path, target)
			if err != nil || !res.Saved || res.Result == nil || res.Result.Engine != "selective-raster" ||
				res.Result.OutputPath != path || res.Result.NeedsRasterFallback || res.Result.PageCount != 2 {
				t.Fatalf("selective save: %+v, %v", res, err)
			}
			if len(a.pendingGoCandidates) != 0 || len(a.raster.tokens) != 0 {
				t.Fatal("successful save retained pending resources")
			}
			for _, name := range []string{"native.pdf", "selective.pdf"} {
				if _, err := os.Stat(filepath.Join(a.saved.dir, name)); !os.IsNotExist(err) {
					t.Fatalf("saved comparison retained %s: %v", name, err)
				}
			}
			preview, err := a.CreatePreviewFromSaved(inputs, path, target)
			if err != nil || preview.PageCount != 2 || preview.CompSize != res.Result.CompressedSize {
				t.Fatalf("saved preview: %+v, %v", preview, err)
			}
			w := httptest.NewRecorder()
			a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", preview.OrigURL, nil))
			if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original) {
				t.Fatal("saved preview did not serve the original snapshot")
			}
		})
	}
}

func TestSelectiveRasterKeepsBestUntilFullSave(t *testing.T) {
	const target = 200_000
	a, path, original, plan := pendingVectorPages(t, target, 800_000)
	dims := []pdfcomp.PageDim{{WidthPt: 144, HeightPt: 144}}
	modTime := time.Unix(1600000000, 0)
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	var firstSize int64
	for _, size := range []int{900, 1200} {
		if _, err := a.PrepareMergedForRaster([]string{path}); err != nil {
			t.Fatal(err)
		}
		res, err := a.SaveSelectiveRasterPDF(plan.Pages, []string{rasterPage(t, size)}, dims, path, target)
		if err != nil || res.Saved || res.Result != nil || res.Reason == "" || a.raster.dir != "" || a.saved.output != "" {
			t.Fatalf("unexpected over-target state: %+v, %v", res, err)
		}
		actual, err := os.ReadFile(path)
		st, statErr := os.Stat(path)
		if err != nil || statErr != nil || !bytes.Equal(actual, original) || !st.ModTime().Equal(modTime) {
			t.Fatal("selective attempt overwrote the destination")
		}
		candidate := a.pendingGoCandidates[path].result
		if candidate.Engine != "selective-raster" || candidate.CompressedSize >= plan.NativeSize {
			t.Fatalf("failed to retain smaller selective result: %+v", candidate)
		}
		if firstSize != 0 && candidate.CompressedSize != firstSize {
			t.Fatalf("larger retry replaced the %d-byte result with %d bytes", firstSize, candidate.CompressedSize)
		}
		firstSize = candidate.CompressedSize
	}
	best := a.pendingGoCandidates[path].result
	want, err := os.ReadFile(best.OutputPath)
	if err != nil || int64(len(want)) != best.CompressedSize {
		t.Fatalf("retained candidate size = %d, want %d, %v", len(want), best.CompressedSize, err)
	}
	large := rasterPage(t, 1400)
	full, err := a.SaveRasterizedPDF([]string{large, large}, nil, path, 0, target)
	if err != nil || full.Engine != "selective-raster" || !full.NeedsRasterFallback {
		t.Fatalf("full fallback did not choose smaller selective result: %+v, %v", full, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("destination differs from the retained selective result")
	}
}

func TestSelectiveRasterFailuresPreserveCandidate(t *testing.T) {
	const target = 200_000
	a, path, original, plan := pendingVectorPages(t, target, 600_000)
	dims := []pdfcomp.PageDim{{WidthPt: 144, HeightPt: 144}}
	for _, tc := range []struct {
		pages []int
		jpegs []string
	}{
		{[]int{2}, []string{rasterPage(t, 32)}},
		{plan.Pages, nil},
		{plan.Pages, []string{"not base64"}},
		{plan.Pages, []string{"YQ=="}},
	} {
		url, err := a.PrepareMergedForRaster([]string{path})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.SaveSelectiveRasterPDF(tc.pages, tc.jpegs, dims, path, target); err == nil {
			t.Fatal("invalid selective result was accepted")
		}
		w := httptest.NewRecorder()
		a.assetHandler().ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != 404 || a.pendingGoCandidates[path].result == nil || a.saved.output != "" {
			t.Fatal("validation error left a live token or changed candidate state")
		}
	}
	candidateDir := a.pendingGoCandidates[path].dir
	// A destination write failure must preserve both the native PDF and the original snapshot.
	backup := path + ".original"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSelectiveRasterPDF(plan.Pages, []string{rasterPage(t, 24)}, dims, path, target); err == nil {
		t.Fatal("saving over a directory succeeded")
	}
	for _, file := range []string{filepath.Join(candidateDir, "native.pdf"), a.pendingGoCandidates[path].snappedInputs[0]} {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("lost candidate file on copy failure: %v", err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CompressAndMerge([]string{path}, path, target); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSelectiveRasterPDF(plan.Pages, []string{rasterPage(t, 24)}, dims, path, target); err == nil {
		t.Fatal("superseded plan could overwrite the destination")
	}
	if _, err := os.Stat(candidateDir); !os.IsNotExist(err) {
		t.Fatal("superseded candidate was not removed")
	}
	candidateDir = a.pendingGoCandidates[path].dir
	if err := os.Remove(filepath.Join(candidateDir, "native.pdf")); err != nil {
		t.Fatal(err)
	}
	full, err := a.PlanRasterPages(path)
	if err != nil || full.Mode != "full" || full.Pages == nil || !strings.Contains(full.Reason, "분석 실패") {
		t.Fatalf("analysis did not fall back: %+v, %v", full, err)
	}
	a.DiscardGoCandidate(path)
	if _, err := os.Stat(candidateDir); !os.IsNotExist(err) {
		t.Fatalf("discard retained candidate directory: %v", err)
	}
	if _, err := a.PlanRasterPages(path); err == nil {
		t.Fatal("discarded candidate was still available")
	}
	actual, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(actual, original) {
		t.Fatal("failed selective attempts modified the original")
	}
}

func TestRasterRejectsSnapshotFromDifferentPendingOutput(t *testing.T) {
	const target = 200_000
	a, path, original, plan := pendingVectorPages(t, target, 600_000)
	// Both pending operations have two pages and the same input path, but different first-page drawings.
	changed := bytes.Replace(original, []byte("1 1 20 20 re f"), []byte("2 2 30 30 re f"), 1)
	if bytes.Equal(changed, original) {
		t.Fatal("fixture did not change")
	}
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(filepath.Dir(path), "next.pdf")
	if _, err := a.CompressAndMerge([]string{path}, next, target); err != nil {
		t.Fatal(err)
	}
	dims := []pdfcomp.PageDim{{WidthPt: 144, HeightPt: 144}}
	jpegPage := rasterPage(t, 24)
	if _, err := a.PrepareMergedForRaster([]string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveSelectiveRasterPDF(plan.Pages, []string{jpegPage}, dims, path, target); err == nil {
		t.Fatal("accepted selective rendering from another snapshot")
	}
	if _, err := a.PrepareMergedForRaster([]string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveRasterizedPDF([]string{jpegPage, jpegPage}, nil, path, 0, target); err == nil {
		t.Fatal("accepted full rendering from another snapshot")
	}
	if _, ok := a.pendingGoCandidates[next]; !ok {
		t.Fatal("removed unrelated candidate")
	}
	actual, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(actual, changed) {
		t.Fatal("mismatched rendering replaced the destination")
	}
}

func TestPrepareBatchOutputDirEmptyFolder(t *testing.T) {
	a := NewApp("")
	srcDir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "nested-empty")
	inA := samplePDF(t, srcDir)
	inB := filepath.Join(srcDir, "second.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 48)}, inB, 0); err != nil {
		t.Fatal(err)
	}

	plan, err := a.PrepareBatchOutputDir(outDir, []string{inA, inB}, []string{"견적서.pdf", "산출내역"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.UsedSubfolder {
		t.Fatalf("expected UsedSubfolder=false for empty dir, got %+v", plan)
	}
	if plan.OutputDir != filepath.Clean(outDir) {
		t.Fatalf("OutputDir = %q, want %q", plan.OutputDir, filepath.Clean(outDir))
	}
	want := []string{
		filepath.Join(outDir, "견적서.pdf"),
		filepath.Join(outDir, "산출내역.pdf"),
	}
	if len(plan.OutputPaths) != len(want) {
		t.Fatalf("OutputPaths = %v, want %v", plan.OutputPaths, want)
	}
	for i := range want {
		if plan.OutputPaths[i] != want[i] {
			t.Errorf("OutputPaths[%d] = %q, want %q", i, plan.OutputPaths[i], want[i])
		}
	}
	if st, err := os.Stat(outDir); err != nil || !st.IsDir() {
		t.Fatalf("expected output directory to exist, err=%v", err)
	}
}

func TestPrepareBatchOutputDirCollisionCreatesSubfolder(t *testing.T) {
	a := NewApp("")
	dir := t.TempDir()
	inA := filepath.Join(dir, "견적서.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 40)}, inA, 0); err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(inA)
	if err != nil {
		t.Fatal(err)
	}

	first, err := a.PrepareBatchOutputDir(dir, []string{inA}, []string{"견적서.pdf", "추가.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	wantFirstDir := filepath.Join(dir, "에듀PDF_최적화")
	if !first.UsedSubfolder || first.OutputDir != wantFirstDir {
		t.Fatalf("first plan = %+v, want UsedSubfolder=true OutputDir=%q", first, wantFirstDir)
	}
	if st, err := os.Stat(wantFirstDir); err != nil || !st.IsDir() {
		t.Fatalf("expected %q to be created, err=%v", wantFirstDir, err)
	}
	if first.OutputPaths[0] != filepath.Join(wantFirstDir, "견적서.pdf") || first.OutputPaths[1] != filepath.Join(wantFirstDir, "추가.pdf") {
		t.Fatalf("unexpected first OutputPaths: %v", first.OutputPaths)
	}

	existingOnlyDir := t.TempDir()
	existingFile := filepath.Join(existingOnlyDir, "report.pdf")
	if err := os.WriteFile(existingFile, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(existingOnlyDir, "에듀PDF_최적화"), 0755); err != nil {
		t.Fatal(err)
	}
	second, err := a.PrepareBatchOutputDir(existingOnlyDir, nil, []string{"report.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	wantSecondDir := filepath.Join(existingOnlyDir, "에듀PDF_최적화 (2)")
	if !second.UsedSubfolder || second.OutputDir != wantSecondDir {
		t.Fatalf("second plan = %+v, want UsedSubfolder=true OutputDir=%q", second, wantSecondDir)
	}
	if st, err := os.Stat(wantSecondDir); err != nil || !st.IsDir() {
		t.Fatalf("expected %q to be created, err=%v", wantSecondDir, err)
	}
	if second.OutputPaths[0] != filepath.Join(wantSecondDir, "report.pdf") {
		t.Fatalf("unexpected second OutputPaths: %v", second.OutputPaths)
	}

	afterBytes, err := os.ReadFile(inA)
	if err != nil || !bytes.Equal(origBytes, afterBytes) {
		t.Fatal("original input file was modified")
	}
	afterExisting, err := os.ReadFile(existingFile)
	if err != nil || string(afterExisting) != "existing" {
		t.Fatal("existing file in target dir was modified")
	}
}

func TestPrepareBatchOutputDirValidationAndDeduplication(t *testing.T) {
	a := NewApp("")
	dir := t.TempDir()

	plan, err := a.PrepareBatchOutputDir(dir, nil, []string{"Doc.pdf", "doc.PDF", "doc", "Doc (2).pdf"})
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"Doc.pdf", "doc (2).PDF", "doc (3).pdf", "Doc (2) (2).pdf"}
	for i, wantName := range wantNames {
		wantPath := filepath.Join(dir, wantName)
		if plan.OutputPaths[i] != wantPath {
			t.Errorf("OutputPaths[%d] = %q, want %q", i, plan.OutputPaths[i], wantPath)
		}
	}

	filePath := filepath.Join(dir, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PrepareBatchOutputDir("", nil, []string{"a.pdf"}); err == nil {
		t.Error("expected error for empty dir")
	}
	if _, err := a.PrepareBatchOutputDir(filePath, nil, []string{"a.pdf"}); err == nil {
		t.Error("expected error when dir path is a regular file")
	}
	if _, err := a.PrepareBatchOutputDir(dir, nil, nil); err == nil {
		t.Error("expected error for empty outputNames")
	}
	for _, bad := range []string{"", "   ", ".", "..", ".pdf", "sub/a.pdf", `sub\a.pdf`, "../escape.pdf"} {
		if _, err := a.PrepareBatchOutputDir(dir, nil, []string{bad}); err == nil {
			t.Errorf("expected error for invalid output name %q", bad)
		}
	}
}

func TestCommitGoCandidateSavesPendingAndRejectsSecondCall(t *testing.T) {
	dir := t.TempDir()
	a := NewApp("")
	defer a.shutdown(nil)

	input := samplePDF(t, dir)
	origBytes, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.pdf")

	pending, err := a.CompressAndMerge([]string{input}, out, 1)
	if err != nil || !pending.NeedsRasterFallback {
		t.Fatalf("expected pending Go candidate exceeding target, got %+v, %v", pending, err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("expected output not written before commit, stat err=%v", err)
	}

	committed, err := a.CommitGoCandidate(out)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatalf("expected committed output on disk: %v", err)
	}
	if committed.OutputPath != out || committed.CompressedSize != st.Size() || committed.Engine != "go-native" || !committed.NeedsRasterFallback {
		t.Fatalf("unexpected committed result: %+v (disk size %d)", committed, st.Size())
	}
	if _, ok := a.pendingGoCandidates[filepath.Clean(out)]; ok {
		t.Fatal("pending candidate remained after commit")
	}
	if _, err := a.CommitGoCandidate(out); err == nil {
		t.Fatal("expected error when committing the same candidate twice")
	}
	if _, err := a.CommitGoCandidate(""); err == nil {
		t.Fatal("expected error for empty outputPath")
	}
	afterOrig, err := os.ReadFile(input)
	if err != nil || !bytes.Equal(origBytes, afterOrig) {
		t.Fatal("original input was modified during commit")
	}
}

func TestBatchIndividualPreviewPreservesOriginals(t *testing.T) {
	a := NewApp("")
	defer a.shutdown(nil)

	dir := t.TempDir()
	fileA := filepath.Join(dir, "A.pdf")
	fileB := filepath.Join(dir, "B.pdf")
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 48)}, fileA, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := pdfcomp.BuildPDFFromJPEGs([]string{rasterPage(t, 64), rasterPage(t, 32)}, fileB, 0); err != nil {
		t.Fatal(err)
	}
	origA, err := os.ReadFile(fileA)
	if err != nil {
		t.Fatal(err)
	}
	origB, err := os.ReadFile(fileB)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := a.PrepareBatchOutputDir(dir, []string{fileA, fileB}, []string{"A.pdf", "B.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.UsedSubfolder {
		t.Fatalf("expected subfolder to protect originals, got %+v", plan)
	}

	const sliceTarget = 4_980_736
	resA, err := a.CompressAndMerge([]string{fileA}, plan.OutputPaths[0], sliceTarget)
	if err != nil {
		t.Fatal(err)
	}
	resB, err := a.CompressAndMerge([]string{fileB}, plan.OutputPaths[1], sliceTarget)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		input     string
		origBytes []byte
		output    string
		wantPages int
		wantSize  int64
	}{
		{"first", fileA, origA, plan.OutputPaths[0], 1, resA.CompressedSize},
		{"second", fileB, origB, plan.OutputPaths[1], 2, resB.CompressedSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview, err := a.CreatePreviewFromSaved([]string{tc.input}, tc.output, sliceTarget)
			if err != nil {
				t.Fatal(err)
			}
			if preview.PageCount != tc.wantPages || preview.OrigSize != int64(len(tc.origBytes)) || preview.CompSize != tc.wantSize {
				t.Fatalf("preview = %+v, want pages=%d orig=%d comp=%d", preview, tc.wantPages, len(tc.origBytes), tc.wantSize)
			}
			origRec := httptest.NewRecorder()
			a.assetHandler().ServeHTTP(origRec, httptest.NewRequest("GET", preview.OrigURL, nil))
			if origRec.Code != 200 || !bytes.Equal(origRec.Body.Bytes(), tc.origBytes) {
				t.Fatalf("orig preview HTTP %d, bytes match=%t", origRec.Code, bytes.Equal(origRec.Body.Bytes(), tc.origBytes))
			}
			savedBytes, err := os.ReadFile(tc.output)
			if err != nil {
				t.Fatal(err)
			}
			compRec := httptest.NewRecorder()
			a.assetHandler().ServeHTTP(compRec, httptest.NewRequest("GET", preview.CompURL, nil))
			if compRec.Code != 200 || !bytes.Equal(compRec.Body.Bytes(), savedBytes) {
				t.Fatalf("comp preview HTTP %d, bytes match=%t", compRec.Code, bytes.Equal(compRec.Body.Bytes(), savedBytes))
			}
		})
	}

	afterA, err := os.ReadFile(fileA)
	if err != nil || !bytes.Equal(origA, afterA) {
		t.Fatal("fileA original corrupted")
	}
	afterB, err := os.ReadFile(fileB)
	if err != nil || !bytes.Equal(origB, afterB) {
		t.Fatal("fileB original corrupted")
	}
}

func TestPlanRasterPagesWithTargetOverridesTargetForSelectiveSave(t *testing.T) {
	const initialTarget = int64(4_980_736)
	const smallerTarget = int64(3_500_000)
	a, path, _, _ := pendingVectorPages(t, initialTarget, int(initialTarget)+300_000)

	plan, err := a.PlanRasterPagesWithTarget(path, smallerTarget)
	if err != nil {
		t.Fatal(err)
	}
	if plan.TargetBytes != smallerTarget || plan.Mode != "selective" || len(plan.Pages) == 0 {
		t.Fatalf("unexpected overridden plan: %+v", plan)
	}
	if _, err := a.PrepareMergedForRaster([]string{path}); err != nil {
		t.Fatal(err)
	}
	dims := make([]pdfcomp.PageDim, len(plan.Pages))
	jpegs := make([]string, len(plan.Pages))
	for i := range plan.Pages {
		dims[i] = pdfcomp.PageDim{WidthPt: 144, HeightPt: 144}
		jpegs[i] = "data:image/jpeg;base64," + rasterPage(t, 24)
	}
	res, err := a.SaveSelectiveRasterPDF(plan.Pages, jpegs, dims, path, smallerTarget)
	if err != nil || !res.Saved || res.Result == nil || res.Result.TargetBytes != smallerTarget {
		t.Fatalf("selective save with overridden target: %+v, %v", res, err)
	}
}

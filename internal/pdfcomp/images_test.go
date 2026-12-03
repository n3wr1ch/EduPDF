package pdfcomp

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"golang.org/x/image/bmp"
)

func buildExifOrientedJPEG(t *testing.T, w, h int, orientation uint16) []byte {
	t.Helper()
	img := makeScannedPageImage(77, w, h)
	var rawBuf bytes.Buffer
	if err := jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode base jpeg: %v", err)
	}
	raw := rawBuf.Bytes()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xD8 {
		t.Fatalf("unexpected jpeg header")
	}

	// Build minimal TIFF payload with 1 IFD0 entry for Orientation (0x0112).
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0))

	app1Payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	segLen := uint16(len(app1Payload) + 2)

	var out bytes.Buffer
	out.Write(raw[:2])
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, segLen)
	out.Write(app1Payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestInspectImageFiles(t *testing.T) {
	dir := t.TempDir()
	img := makeScannedPageImage(1, 300, 200)

	pngPath := filepath.Join(dir, "sample.png")
	fPng, _ := os.Create(pngPath)
	_ = png.Encode(fPng, img)
	fPng.Close()

	bmpPath := filepath.Join(dir, "sample.bmp")
	fBmp, _ := os.Create(bmpPath)
	_ = bmp.Encode(fBmp, img)
	fBmp.Close()

	gifPath := filepath.Join(dir, "sample.gif")
	fGif, _ := os.Create(gifPath)
	_ = gif.Encode(fGif, img, nil)
	fGif.Close()

	txtPath := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(txtPath, []byte("not an image"), 0o600)

	for _, p := range []string{pngPath, bmpPath, gifPath} {
		info, err := InspectFile(p)
		if err != nil {
			t.Fatalf("InspectFile(%q) failed: %v", p, err)
		}
		if info.Kind != "image" || info.PageCount != 1 {
			t.Fatalf("unexpected info for %q: %+v", p, info)
		}
	}

	if _, err := InspectFile(txtPath); err == nil {
		t.Fatal("expected error for unsupported .txt file")
	}
}

func TestExifOrientationRotation(t *testing.T) {
	dir := t.TempDir()
	// Raw pixel buffer is 400x200 (landscape), EXIF=6 means rotate 90° CW -> 200x400 (portrait).
	jpgBytes := buildExifOrientedJPEG(t, 400, 200, 6)
	if got := ReadJPEGExifOrientation(jpgBytes); got != 6 {
		t.Fatalf("ReadJPEGExifOrientation = %d, want 6", got)
	}

	jpgPath := filepath.Join(dir, "rotated.jpg")
	if err := os.WriteFile(jpgPath, jpgBytes, 0o600); err != nil {
		t.Fatalf("write rotated jpg: %v", err)
	}

	outPDF := filepath.Join(dir, "rotated.pdf")
	if err := ConvertImageToA4PDF(jpgPath, outPDF); err != nil {
		t.Fatalf("ConvertImageToA4PDF failed: %v", err)
	}

	dims, err := api.PageDimsFile(context.Background(), outPDF)
	if err != nil {
		t.Fatalf("PageDimsFile failed: %v", err)
	}
	if len(dims) != 1 {
		t.Fatalf("expected 1 page, got %d", len(dims))
	}
	if dims[0].Height <= dims[0].Width {
		t.Fatalf("expected portrait A4 after EXIF=6 rotation, got %.1fx%.1f", dims[0].Width, dims[0].Height)
	}
}

func TestCompressAndMergeMixedPDFAndImages(t *testing.T) {
	dir := t.TempDir()
	pdf1 := buildLargeScannedPDF(t, dir, "doc_part1", 2, 800, 1000)
	pdf2 := buildLargeScannedPDF(t, dir, "doc_part2", 1, 800, 1000)

	// Landscape JPEG photo
	jpgPath := filepath.Join(dir, "photo.JPG")
	jf, err := os.Create(jpgPath)
	if err != nil {
		t.Fatalf("create jpg: %v", err)
	}
	if err := jpeg.Encode(jf, makeScannedPageImage(11, 1600, 1000), &jpeg.Options{Quality: 90}); err != nil {
		jf.Close()
		t.Fatalf("encode jpg: %v", err)
	}
	jf.Close()

	// Transparent RGBA PNG
	pngPath := filepath.Join(dir, "stamp.png")
	rgba := image.NewNRGBA(image.Rect(0, 0, 600, 800))
	for y := 200; y < 600; y++ {
		for x := 150; x < 450; x++ {
			rgba.SetNRGBA(x, y, color.NRGBA{R: 79, G: 70, B: 229, A: 180})
		}
	}
	pf, err := os.Create(pngPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(pf, rgba); err != nil {
		pf.Close()
		t.Fatalf("encode png: %v", err)
	}
	pf.Close()

	outPDF := filepath.Join(dir, "mixed_out.pdf")
	inputs := []string{pdf1, jpgPath, pngPath, pdf2}
	res, err := CompressAndMerge(inputs, outPDF, nil)
	if err != nil {
		t.Fatalf("CompressAndMerge mixed failed: %v", err)
	}

	if res.PageCount != 5 {
		t.Fatalf("expected 5 total pages (2 + 1 + 1 + 1), got %d", res.PageCount)
	}
	if res.CompressedSize > TargetEdufineBytes {
		t.Fatalf("expected compressed size <= %d, got %d", TargetEdufineBytes, res.CompressedSize)
	}

	dims, err := api.PageDimsFile(context.Background(), outPDF)
	if err != nil {
		t.Fatalf("PageDimsFile mixed failed: %v", err)
	}
	if len(dims) != 5 {
		t.Fatalf("expected 5 page dims, got %d", len(dims))
	}
	// Page 3 (index 2, landscape JPEG 1600x1000) should be landscape A4, Page 4 (index 3, 600x800 PNG) portrait A4.
	if dims[2].Width <= dims[2].Height {
		t.Fatalf("expected landscape A4 for landscape JPEG page, got %.1fx%.1f", dims[2].Width, dims[2].Height)
	}
	if dims[3].Height <= dims[3].Width {
		t.Fatalf("expected portrait A4 for portrait PNG page, got %.1fx%.1f", dims[3].Width, dims[3].Height)
	}
}

func TestCompressSingleImage(t *testing.T) {
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "receipt.png")
	f, err := os.Create(pngPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	_ = png.Encode(f, makeScannedPageImage(5, 900, 1200))
	f.Close()

	outPDF := filepath.Join(dir, "receipt.pdf")
	res, err := CompressAndMerge([]string{pngPath}, outPDF, nil)
	if err != nil {
		t.Fatalf("CompressAndMerge single image failed: %v", err)
	}
	if res.PageCount != 1 {
		t.Fatalf("expected 1 page, got %d", res.PageCount)
	}

	rawOut, err := os.ReadFile(outPDF)
	if err != nil || !bytes.HasPrefix(rawOut, []byte("%PDF-")) {
		t.Fatalf("expected valid PDF output starting with %%PDF-, err=%v", err)
	}
}

func TestImagePixelLimitBeforeDecode(t *testing.T) {
	// Minimal GIF logical screen header. No large pixel allocation is needed.
	data := []byte("GIF89a\x11\x27\x10\x27\x00\x00\x00")
	dir := t.TempDir()
	p := filepath.Join(dir, "large.gif")
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	_, inspectErr := InspectFile(p)
	convertErr := ConvertImageToA4PDF(p, filepath.Join(dir, "out.pdf"))
	for _, err := range []error{inspectErr, convertErr} {
		if err == nil || !strings.Contains(err.Error(), "픽셀") {
			t.Errorf("wanted pixel limit error: %v", err)
		}
	}
}

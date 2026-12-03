package pdfcomp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gen2brain/jpegli"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Return the same scan with and without a large, valid EXIF APP1. The embedded
// FF DA pair in the padding must never be mistaken for the real scan marker.
func makeJPEGWithLargeAPP1(t *testing.T, w, h, app1Len int, orientation uint16) (withExif, jfif []byte) {
	t.Helper()
	source := buildExifOrientedJPEG(t, w, h, orientation)
	exifEnd := 4 + int(binary.BigEndian.Uint16(source[4:6]))
	if app1Len < exifEnd-6+2 || app1Len > 65533 {
		t.Fatalf("invalid fixture APP1 payload length %d", app1Len)
	}

	// JFIF 1.01, square pixels, no thumbnail.
	header := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")
	jfif = append(bytes.Clone(header), source[exifEnd:]...)
	var buf bytes.Buffer
	buf.Write(header)
	buf.Write([]byte{0xff, 0xe1})
	buf.Write(binary.BigEndian.AppendUint16(nil, uint16(app1Len+2)))
	buf.Write(source[6:exifEnd])
	buf.Write([]byte{0xff, 0xda})
	buf.Write(make([]byte, app1Len-(exifEnd-6)-2))
	buf.Write(source[exifEnd:])
	return buf.Bytes(), jfif
}

func TestConvertShortAPP13JPEGPreservesDCT(t *testing.T) {
	_, jfif := makeJPEGWithLargeAPP1(t, 320, 240, 6144, 1)
	raw := append(bytes.Clone(jfif[:20]), 0xff, 0xed, 0, 3, 1)
	raw = append(raw, jfif[20:]...)
	dir := t.TempDir()
	src := filepath.Join(dir, "short-app13.jpg")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := InspectFile(src)
	if err != nil || info.Kind != "image" || info.PageCount != 1 {
		t.Fatalf("InspectFile = %+v, %v", info, err)
	}
	t.Run("ConvertImageToA4PDF", func(t *testing.T) {
		out := filepath.Join(dir, "a4.pdf")
		if err := ConvertImageToA4PDF(src, out); err != nil {
			t.Fatal(err)
		}
		a4 := types.PaperSize["A4"]
		checkAPP13Page(t, out, raw, a4.Height, a4.Width, 0.96)
	})
	t.Run("BuildPDFFromJPEGsWithOptions", func(t *testing.T) {
		out := filepath.Join(dir, "canvas.pdf")
		dim := PageDim{WidthPt: 400, HeightPt: 400}
		if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(raw)}, []PageDim{dim}, out, int64(len(raw)), TargetEdufineBytes); err != nil {
			t.Fatal(err)
		}
		checkAPP13Page(t, out, raw, dim.WidthPt, dim.HeightPt, 1)
	})
}

func checkAPP13Page(t *testing.T, path string, want []byte, pageW, pageH, scale float64) {
	t.Helper()
	sd := singlePageDCT(t, path)
	if !bytes.Equal(sd.Raw, want) || sd.Dict["ColorSpace"] != types.Name("DeviceRGB") {
		t.Fatalf("APP13 JPEG changed: same bytes=%t, color space=%v", bytes.Equal(sd.Raw, want), sd.Dict["ColorSpace"])
	}
	ctx, err := readPDFContext(path)
	if err != nil {
		t.Fatal(err)
	}
	page, _, attrs, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if box := attrs.MediaBox; box == nil || math.Abs(box.Width()-pageW) > 0.001 || math.Abs(box.Height()-pageH) > 0.001 {
		t.Fatalf("MediaBox = %v, want %g×%g", box, pageW, pageH)
	}
	fit := scale * math.Min(pageW/320, pageH/240)
	w, h := 320*fit, 240*fit
	checkPageImageMatrix(t, ctx, page, 1, [6]float64{w, 0, 0, h, (pageW - w) / 2, (pageH - h) / 2})
}

func checkPageImageMatrix(t *testing.T, ctx *model.Context, page types.Dict, pageNr int, wantMatrix [6]float64) {
	t.Helper()
	content, err := ctx.PageContent(page, pageNr)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(content))
	cm := slices.Index(fields, "cm")
	if cm < 6 || cm+2 >= len(fields) || fields[cm+1] != "/Im0" || fields[cm+2] != "Do" {
		t.Fatalf("missing image placement in %q", content)
	}
	for i, expected := range wantMatrix {
		got, err := strconv.ParseFloat(fields[cm-6+i], 64)
		if err != nil || math.Abs(got-expected) > 0.001 {
			t.Fatalf("image placement %q, want %v", content, wantMatrix)
		}
	}
}

func TestPDFImportWithUnavailableJpegliRuntime(t *testing.T) {
	isolateJpegliHooks(t)
	scan := jpegScanColor(32, 32)
	plain := stdJPEGBytes(t, scan, 92)
	if _, err := jpeg.DecodeConfig(bytes.NewReader(plain)); err != nil {
		t.Fatalf("standard JPEG config: %v", err)
	}
	if os.Getenv("EDUPDF_TEST_BROKEN_JPEGLI") == "1" {
		// In this mode the dependency's runtime itself is disabled. Prove
		// that the registry cannot read even a small, ordinary JPEG.
		usable := func() (ok bool) {
			defer func() { _ = recover() }()
			_, format, err := image.DecodeConfig(bytes.NewReader(plain))
			return err == nil && format == "jpeg"
		}()
		if usable {
			t.Fatal("fault injection did not disable JPEG registry decoding")
		}
	} else {
		jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
			panic("unavailable jpegli runtime")
		}
	}
	withExif, _ := makeJPEGWithLargeAPP1(t, 32, 32, 6144, 1)
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, scan); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Run("BuildPDFFromJPEGsWithOptions", func(t *testing.T) {
		out := filepath.Join(dir, "webview.pdf")
		if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(withExif)}, nil, out, int64(len(withExif)), TargetEdufineBytes); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(singlePageDCT(t, out).Raw, withExif) {
			t.Fatal("WebView source JPEG changed")
		}
	})
	for _, tc := range []struct {
		name        string
		input, want []byte
	}{
		{"scan.jpg", withExif, withExif},
		{"scan.png", pngBuf.Bytes(), plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(dir, tc.name)
			if err := os.WriteFile(src, tc.input, 0o600); err != nil {
				t.Fatal(err)
			}
			out := src + ".pdf"
			if err := ConvertImageToA4PDF(src, out); err != nil {
				t.Fatal(err)
			}
			raw := singlePageDCT(t, out).Raw
			if !bytes.Equal(raw, tc.want) {
				t.Fatal("unexpected JPEG bytes in PDF")
			}
			if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
				t.Fatal(err)
			}
		})
	}
	if !jpegliDisabled.Load() && jpegliPanics.Load() == 0 {
		t.Fatal("PNG conversion did not exercise jpegli failure")
	}
	t.Run("CMYK", func(t *testing.T) {
		raw := build4CompAdobeJPEG(32, 32, 0, [4]byte{255, 255, 255, 255}, [4]byte{255, 255, 255, 0})
		out := filepath.Join(dir, "cmyk-page.pdf")
		if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(raw)}, nil, out, int64(len(raw)), TargetEdufineBytes); err != nil {
			t.Fatal(err)
		}
		sd := singlePageDCT(t, out)
		if !bytes.Equal(sd.Raw, raw) || sd.Dict["ColorSpace"] != types.Name("DeviceCMYK") {
			t.Fatal("WebView page lost its CMYK JPEG")
		}
		src := filepath.Join(dir, "cmyk.jpg")
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ConvertImageToA4PDF(src, src+".pdf"); err != nil {
			t.Fatal(err)
		}
		sd = singlePageDCT(t, src+".pdf")
		if _, err := jpeg.Decode(bytes.NewReader(sd.Raw)); err != nil || sd.Dict["ColorSpace"] != types.Name("DeviceRGB") {
			t.Fatalf("converted CMYK scan: color space %v, decode error %v", sd.Dict["ColorSpace"], err)
		}
	})
}

func TestJPEGImportKeepsPNGWithJPEGExtension(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "scan.jpg")
	var data bytes.Buffer
	if err := png.Encode(&data, jpegScanColor(32, 32)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "scan.pdf")
	if err := ConvertImageToA4PDF(src, out); err != nil {
		t.Fatal(err)
	}
	ctx, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range ctx.Table {
		if entry != nil && !entry.Free {
			if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() && sd.HasSoleFilterNamed("FlateDecode") {
				return
			}
		}
	}
	t.Fatal("expected the lossless PNG image stream")
}

// Extract the actual DCT stream so these checks also cover pdfcpu import.
func singlePageDCT(t *testing.T, pdf string) types.StreamDict {
	t.Helper()
	ctx, err := readPDFContext(pdf)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.PageCount != 1 {
		t.Fatalf("PDF contains %d pages, want 1", ctx.PageCount)
	}
	return pageDCT(t, ctx, 1)
}

func pageDCT(t *testing.T, ctx *model.Context, pageNr int) types.StreamDict {
	t.Helper()
	_, _, attrs, err := ctx.PageDict(context.Background(), pageNr, false)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := ctx.DereferenceDict(attrs.Resources["XObject"])
	if err != nil || len(objects) != 1 {
		t.Fatalf("page %d XObjects = %v, err = %v", pageNr, objects, err)
	}
	var raw types.StreamDict
	for _, obj := range objects {
		sd, _, err := ctx.DereferenceStreamDict(obj)
		if err != nil || sd == nil || !sd.Image() || !sd.HasSoleFilterNamed("DCTDecode") || len(sd.Raw) == 0 {
			t.Fatalf("expected one embedded JPEG on page %d: %v", pageNr, err)
		}
		raw = *sd
	}
	return raw
}

func TestJPEGImportAppendsToExistingPDF(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "scan.jpg")
	out := filepath.Join(dir, "pages.pdf")
	pages := [][]byte{stdJPEGBytes(t, jpegScanGray(16, 32), 85), stdJPEGBytes(t, jpegScanColor(32, 16), 85)}
	for _, raw := range pages {
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ConvertImageToA4PDF(src, out); err != nil {
			t.Fatal(err)
		}
	}
	ctx, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.PageCount != len(pages) {
		t.Fatalf("got %d pages after append, want %d", ctx.PageCount, len(pages))
	}
	for i, raw := range pages {
		sd := pageDCT(t, ctx, i+1)
		wantCS := []types.Name{"DeviceGray", "DeviceRGB"}[i]
		if !bytes.Equal(sd.Raw, raw) || sd.Dict["ColorSpace"] != wantCS {
			t.Fatalf("wrong image on page %d, color space %v", i+1, sd.Dict["ColorSpace"])
		}
	}

	invalid := []byte("existing document is not a valid PDF")
	if err := os.WriteFile(out, invalid, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ConvertImageToA4PDF(src, out); err == nil {
		t.Fatal("append to invalid PDF succeeded")
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, invalid) {
		t.Fatalf("failed append changed destination: %v", err)
	}
}

func rgbComponentJPEGWithComment(t *testing.T, img image.Image) []byte {
	t.Helper()
	scan := stdJPEGBytes(t, img, 92)
	// Label the planes as RGB in both the frame and the scan, without APP14.
	if !walkJPEGHeader(scan, func(marker byte, payload []byte, _, _ int) bool {
		switch marker {
		case 0xc0:
			payload[6], payload[9], payload[12] = 'R', 'G', 'B'
		case 0xda:
			payload[1], payload[3], payload[5] = 'R', 'G', 'B'
		}
		return true
	}) {
		t.Fatal("invalid stdlib JPEG fixture")
	}
	const commentSize = 60_000
	raw := binary.BigEndian.AppendUint16([]byte{0xff, 0xd8, 0xff, 0xfe}, commentSize+2)
	raw = append(raw, bytes.Repeat([]byte{'x'}, commentSize)...)
	return append(raw, scan[2:]...)
}

func requirePreservedRGBJPEG(t *testing.T, path string, raw []byte) {
	t.Helper()
	sd := singlePageDCT(t, path)
	params, _ := sd.Dict["DecodeParms"].(types.Dict)
	if !bytes.Equal(sd.Raw, raw) || sd.Dict["ColorSpace"] != types.Name("DeviceRGB") || params["ColorTransform"] != types.Integer(0) {
		t.Fatalf("%s: want original RGB JPEG (%d bytes) with ColorTransform 0, got %d bytes, %v, %v",
			filepath.Base(path), len(raw), len(sd.Raw), sd.Dict["ColorSpace"], params)
	}
}

func TestCompressRGBComponentIDsWithoutAdobeAtPassZero(t *testing.T) {
	const w, h, target = 150, 103, 32 * 1024
	raw := rgbComponentJPEGWithComment(t, jpegScanColor(w, h))
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	_, hasAdobe := adobeAPP14ColorTransform(raw)
	if err != nil || cfg.ColorModel != color.RGBAModel || hasAdobe {
		t.Fatalf("expected an RGB JPEG without Adobe APP14, got %+v, %v", cfg, err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "scan.jpg")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(dir, "imported.pdf")
	if err := ConvertImageToA4PDF(src, imported); err != nil {
		t.Fatal(err)
	}
	requirePreservedRGBJPEG(t, imported, raw)

	out := filepath.Join(dir, "compressed.pdf")
	result, err := CompressAndMergeWithTarget([]string{src}, out, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.NeedsRasterFallback || result.CompressedSize > target || result.UsedQuality != 85 || result.UsedDPI != 0 || result.Passes != 1 {
		t.Fatalf("expected native pass-0 output within %d bytes, got %+v", target, result)
	}
	after := singlePageDCT(t, out)
	img, err := jpeg.Decode(bytes.NewReader(after.Raw))
	if err != nil || img.Bounds().Size() != image.Pt(w, h) {
		t.Fatalf("expected a decodable %d×%d JPEG, decode error %v", w, h, err)
	}
	if len(after.Raw) >= len(raw) || !walkJPEGHeader(after.Raw, func(marker byte, _ []byte, _, _ int) bool { return marker != 0xfe }) {
		t.Fatal("expected a smaller DCT stream without the COM segment")
	}
	t.Logf("pass-0 Q%d: DCT %d -> %d bytes, PDF %d bytes", result.UsedQuality, len(raw), len(after.Raw), result.CompressedSize)
}

func TestCompressDCTColorTransformZeroWithoutAdobeSkipped(t *testing.T) {
	const w, h = 48, 32
	raw := stdJPEGBytes(t, jpegScanColor(w, h), 85)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	_, hasAdobe := adobeAPP14ColorTransform(raw)
	if err != nil || cfg.ColorModel != color.YCbCrModel || hasAdobe {
		t.Fatalf("expected a YCbCr JPEG without Adobe APP14, got %+v, %v", cfg, err)
	}
	if _, _, ok := decodeJPEGBytes(raw, w, h, 3, false, true); ok {
		t.Fatal("accepted ambiguous YCbCr input with PDF ColorTransform 0")
	}
	if _, _, ok := decodeJPEGBytes(raw, w, h, 3, false, false); !ok {
		t.Fatal("rejected ordinary YCbCr input without PDF ColorTransform 0")
	}
}

func TestCompressDCTColorTransformZeroRGBIDsWithTrailingJFIF(t *testing.T) {
	const w, h = 150, 103
	raw := rgbComponentJPEGWithComment(t, jpegScanColor(w, h))
	// A JFIF marker after the scan is only visible to the full JPEG decoder.
	raw = append(raw[:len(raw)-2], "\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"...)
	raw = append(raw, 0xff, 0xd9)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	_, hasAdobe := adobeAPP14ColorTransform(raw)
	if err != nil || cfg.ColorModel != color.RGBAModel || hasAdobe {
		t.Fatalf("expected RGB header without Adobe APP14, got %+v, %v", cfg, err)
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if _, ok := img.(*image.YCbCr); err != nil || !ok {
		t.Fatalf("expected trailing JFIF to decode as YCbCr, got %T, %v", img, err)
	}
	if got, _, ok := decodeJPEGBytes(raw, w, h, 3, false, true); ok {
		t.Errorf("accepted %T for an RGB stream with ColorTransform 0", got)
	}
	if _, _, ok := decodeJPEGBytes(raw, w, h, 3, false, false); ok {
		t.Error("accepted a color model change between DecodeConfig and Decode without PDF ColorTransform")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "trailing-jfif.jpg")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(dir, "imported.pdf")
	if err := ConvertImageToA4PDF(src, imported); err != nil {
		t.Fatal(err)
	}
	requirePreservedRGBJPEG(t, imported, raw)
	out := filepath.Join(dir, "compressed.pdf")
	if _, err := CompressAndMergeWithTarget([]string{imported}, out, 32*1024, nil); err != nil {
		t.Fatal(err)
	}
	requirePreservedRGBJPEG(t, out, raw)
}

func adobeTestMarker(transform byte) []byte {
	return append([]byte("\xff\xee\x00\x0eAdobe\x00\x64\x00\x00\x00\x00"), transform)
}

func TestScanJPEGAdobeAPP14AcrossScans(t *testing.T) {
	sos := []byte{0xff, 0xda, 0, 8, 1, 1, 0, 0, 63, 0}
	fake := adobeTestMarker(9)
	// A stuffed FF in entropy and a literal APP14 inside COM are both data.
	raw := bytes.Join([][]byte{
		{0xff, 0xd8}, adobeTestMarker(1), {0, 0x23, 0xff, 1}, adobeTestMarker(0),
		sos, {0x42, 0xff, 0xd0, 0xff, 0, 0xee}, fake[2:],
		{0xff, 0xfe, 0, byte(len(fake) + 2)}, fake,
	}, nil)
	if pre, before, _, after := scanJPEGAdobeAPP14(raw); pre != 0 || !before || after {
		t.Fatalf("spurious Adobe marker: pre=%d found=%t, post found=%t", pre, before, after)
	}
	raw = bytes.Join([][]byte{
		raw, adobeTestMarker(0), sos, {0x51, 0xff, 0xd7, 0xff}, adobeTestMarker(2),
		{0xff, 0xd9}, adobeTestMarker(8),
	}, nil)
	if pre, before, post, after := scanJPEGAdobeAPP14(raw); pre != 0 || !before || post != 2 || !after {
		t.Fatalf("Adobe markers: pre=(%d,%t) post=(%d,%t)", pre, before, post, after)
	}
}

func TestAdobePlaneReinterpretationOnSubimages(t *testing.T) {
	bounds := image.Rect(3, 5, 12, 15)
	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		t.Run(ratio.String(), func(t *testing.T) {
			src := jpegTestYCbCr(20, 20, ratio)
			packed := ycbcrPlanesAsRGBA(src.SubImage(bounds).(*image.YCbCr))
			// Crop again so the inverse conversion also reads a padded stride.
			inner := bounds.Inset(1)
			converted := rgbaPlanesAsYCbCr(packed.SubImage(inner).(*image.RGBA))
			if packed.Bounds() != bounds || converted.Bounds() != inner {
				t.Fatalf("unexpected bounds: %v, %v", packed.Bounds(), converted.Bounds())
			}
			for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
				for x := bounds.Min.X; x < bounds.Max.X; x++ {
					p := src.YCbCrAt(x, y)
					if packed.RGBAAt(x, y) != (color.RGBA{R: p.Y, G: p.Cb, B: p.Cr, A: 255}) {
						t.Fatalf("incorrect plane values at (%d,%d)", x, y)
					}
					if image.Pt(x, y).In(inner) && converted.RGBAAt(x, y) != color.RGBAModel.Convert(p) {
						t.Fatalf("incorrect RGB at (%d,%d)", x, y)
					}
				}
			}
		})
	}
}

const testJFIFSegment = "\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"

// Red encoded in Adobe's declared color space. The stdlib encoder copies
// YCbCr input planes directly, so transform 0 can store literal RGB samples.
func adobeRedPlanes(transform byte) image.Image {
	bounds := image.Rect(0, 0, 150, 103)
	if transform == 0 {
		planes := image.NewYCbCr(bounds, image.YCbCrSubsampleRatio420)
		for i := range planes.Y {
			planes.Y[i] = 255
		}
		return planes
	}
	img := image.NewRGBA(bounds)
	draw.Draw(img, bounds, image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	return img
}

func conflictingAdobeRedJPEG(t *testing.T, transform byte) []byte {
	t.Helper()
	scan := rgbComponentJPEGWithComment(t, adobeRedPlanes(transform))
	header := append([]byte{0xff, 0xd8}, adobeTestMarker(transform)...)
	if transform == 0 {
		header = append(header, testJFIFSegment...)
	}
	return append(header, scan[2:]...)
}

func withTestJPEGOrientation(t *testing.T, raw []byte, orientation uint16) []byte {
	t.Helper()
	exif := buildExifOrientedJPEG(t, 1, 1, orientation)
	headerEnd := 4 + int(binary.BigEndian.Uint16(exif[4:6]))
	return append(exif[:headerEnd:headerEnd], raw[2:]...)
}

func writeRedJPEG(t *testing.T, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "red.jpg")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkRedCenter(t *testing.T, label string, img image.Image, wantSize image.Point) {
	t.Helper()
	if size := img.Bounds().Size(); size != wantSize {
		t.Fatalf("%s size = %v, want %v", label, size, wantSize)
	}
	center := img.Bounds().Min.Add(wantSize.Div(2))
	red := color.RGBAModel.Convert(img.At(center.X, center.Y)).(color.RGBA)
	if red.R <= 220 || red.G >= 30 || red.B >= 30 {
		t.Errorf("%s center = RGB(%d,%d,%d), want red", label, red.R, red.G, red.B)
	}
}

func checkRotatedAdobeRed(t *testing.T, scan []byte) {
	t.Helper()
	raw := withTestJPEGOrientation(t, scan, 6)
	original := bytes.Clone(raw)
	img, err := decodeImageBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	checkRedCenter(t, "decoded JPEG", img, image.Pt(150, 103))
	if !bytes.Equal(raw, original) {
		t.Fatal("decoding changed the source JPEG")
	}

	src := writeRedJPEG(t, raw)
	out := src + ".pdf"
	if err := ConvertImageToA4PDF(src, out); err != nil {
		t.Fatal(err)
	}
	sd := singlePageDCT(t, out)
	if sd.Dict["Width"] != types.Integer(103) || sd.Dict["Height"] != types.Integer(150) {
		t.Fatalf("rotated PDF image = %v x %v, want 103 x 150", sd.Dict["Width"], sd.Dict["Height"])
	}
	img, err = jpeg.Decode(bytes.NewReader(sd.Raw))
	if err != nil {
		t.Fatal(err)
	}
	checkRedCenter(t, "rotated PDF JPEG", img, image.Pt(103, 150))
}

func TestConvertRotatedAdobeYCbCrWithRGBComponentIDsPreservesRed(t *testing.T) {
	for _, transform := range []byte{1, 2, 0} {
		t.Run("transform_"+strconv.Itoa(int(transform)), func(t *testing.T) {
			scan := conflictingAdobeRedJPEG(t, transform)
			if transform == 0 {
				// Two JFIF markers before SOS both conflict with Adobe RGB.
				scan = slices.Insert(scan, 2, []byte(testJFIFSegment)...)
			}
			checkRotatedAdobeRed(t, scan)
		})
	}
}

func TestConvertRotatedAdobeConflictLateAPP0PreservesRed(t *testing.T) {
	t.Run("trailing_jfif_transform0", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			preJFIF bool
		}{{"with_initial_jfif", true}, {"without_initial_jfif", false}} {
			t.Run(tc.name, func(t *testing.T) {
				raw := conflictingAdobeRedJPEG(t, 0)
				if !tc.preJFIF {
					raw = bytes.Replace(raw, []byte(testJFIFSegment), nil, 1)
				}
				raw = slices.Insert(raw, len(raw)-2, []byte(testJFIFSegment)...)
				checkRotatedAdobeRed(t, raw)
			})
		}
	})
	t.Run("post_sof_jfxx_transform1", func(t *testing.T) {
		raw := conflictingAdobeRedJPEG(t, 1)
		raw = slices.Insert(raw, 2, []byte(testJFIFSegment)...)
		sofEnd := 0
		if !walkJPEGHeader(raw, func(marker byte, _ []byte, _, end int) bool {
			if marker == 0xc0 {
				sofEnd = end
			}
			return true
		}) || sofEnd == 0 {
			t.Fatal("missing SOF0 in red JPEG")
		}
		raw = slices.Insert(raw, sofEnd, []byte("\xff\xe0\x00\x07JFXX\x00")...)
		checkRotatedAdobeRed(t, raw)
	})
}

func TestConvertAdobeConflictWithExtraneousByteStillEmbeds(t *testing.T) {
	for _, transform := range []byte{1, 0} {
		t.Run("transform_"+strconv.Itoa(int(transform)), func(t *testing.T) {
			// Put one stray byte between the EXIF and Adobe segments.
			scan := slices.Insert(conflictingAdobeRedJPEG(t, transform), 2, byte(0))
			t.Run("orientation_1", func(t *testing.T) {
				raw := withTestJPEGOrientation(t, scan, 1)
				src := writeRedJPEG(t, raw)
				info, err := InspectFile(src)
				if err != nil || info.Kind != "image" || info.PageCount != 1 {
					t.Fatalf("InspectFile = %+v, %v", info, err)
				}
				if err := ConvertImageToA4PDF(src, src+".pdf"); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(singlePageDCT(t, src+".pdf").Raw, raw) {
					t.Fatal("orientation 1 changed the original DCT")
				}
			})
			t.Run("orientation_6", func(t *testing.T) { checkRotatedAdobeRed(t, scan) })
		})
	}
}

func TestNativeCompressionPreservesAdobeRGBWithJFIF(t *testing.T) {
	checkAdobeDCTPreservation(t, 0)
}

func TestNativeCompressionPreservesAdobeNonZeroTransformWithRGBComponentIDs(t *testing.T) {
	for _, transform := range []byte{1, 2, 255} {
		t.Run("transform_"+strconv.Itoa(int(transform)), func(t *testing.T) {
			checkAdobeDCTPreservation(t, transform)
		})
	}
}

func checkAdobeDCTPreservation(t *testing.T, transform byte) {
	t.Helper()
	raw := conflictingAdobeRedJPEG(t, transform)
	wantGoModel := color.RGBAModel
	if transform == 0 {
		wantGoModel = color.YCbCrModel
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.ColorModel != wantGoModel {
		t.Fatalf("unexpected JPEG fixture config %+v, err %v", cfg, err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil || decoded.ColorModel() != wantGoModel {
		t.Fatalf("unexpected JPEG fixture pixels %T, err %v", decoded, err)
	}
	if _, _, ok := decodeJPEGBytes(raw, cfg.Width, cfg.Height, 3, false, false); ok {
		t.Error("native decoder accepted a conflicting Adobe color transform")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "red.jpg")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(dir, "imported.pdf")
	if err := ConvertImageToA4PDF(src, imported); err != nil {
		t.Fatal(err)
	}
	webview := filepath.Join(dir, "webview.pdf")
	if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(raw)}, nil, webview, int64(len(raw)), TargetEdufineBytes); err != nil {
		t.Fatal(err)
	}
	compressed := filepath.Join(dir, "compressed.pdf")
	if _, err := CompressAndMergeWithTarget([]string{imported}, compressed, 32*1024, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{imported, webview, compressed} {
		sd := singlePageDCT(t, path)
		if !bytes.Equal(sd.Raw, raw) {
			t.Errorf("%s: DCT changed from %d to %d bytes", filepath.Base(path), len(raw), len(sd.Raw))
		}
		if sd.Dict["ColorSpace"] != types.Name("DeviceRGB") {
			t.Errorf("%s: color space = %v, want DeviceRGB", filepath.Base(path), sd.Dict["ColorSpace"])
		}
		params := sd.FilterPipeline[0].DecodeParms
		if got := params["ColorTransform"] == types.Integer(0); got != (transform == 0) {
			t.Errorf("%s: Adobe transform %d, unexpected DecodeParms %v", filepath.Base(path), transform, sd.Dict["DecodeParms"])
		}
	}
}

func TestNativeCompressionPreservesAdobeYCbCrWithLateRGB(t *testing.T) {
	// Go reads the later APP14 during full decoding. The PDF import uses
	// the YCbCr transform from the last Adobe marker before the scan.
	const w, h = 48, 32
	scan := stdJPEGBytes(t, jpegScanColor(w, h), 92)
	raw := append(bytes.Clone(scan[:2]), adobeTestMarker(0)...)
	raw = append(raw, adobeTestMarker(1)...)
	raw = append(raw, scan[2:]...)
	if _, _, ok := decodeJPEGBytes(raw, w, h, 3, false, false); !ok {
		t.Fatal("rejected ordinary YCbCr with a matching Adobe transform")
	}
	raw = append(raw[:len(raw)-2], adobeTestMarker(0)...)
	raw = append(raw, 0xff, 0xd9)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.ColorModel != color.YCbCrModel {
		t.Fatalf("expected a YCbCr header, got %+v, %v", cfg, err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(raw))
	if _, ok := decoded.(*image.RGBA); err != nil || !ok {
		t.Fatalf("expected a late change to RGB, got %T, %v", decoded, err)
	}
	if _, _, ok := decodeJPEGBytes(raw, w, h, 3, false, false); ok {
		t.Fatal("accepted RGBA pixels for a pre-scan Adobe YCbCr stream")
	}
}

func TestNativeCompressionPreservesLateAdobeYCbCrWithRGBIDs(t *testing.T) {
	// RGB IDs tell Go to treat the red YCbCr samples as RGB. The 60k COM
	// segment makes an incorrect native re-encode fit the 32 KiB target.
	ycbcrWithRGBIDs := rgbComponentJPEGWithComment(t, adobeRedPlanes(1))
	lateYCbCr := slices.Insert(bytes.Clone(ycbcrWithRGBIDs), len(ycbcrWithRGBIDs)-2, adobeTestMarker(1)...)
	// A pre-scan YCbCr marker takes precedence even when the last marker says RGB.
	preYCbCr := slices.Insert(bytes.Clone(ycbcrWithRGBIDs), 2, adobeTestMarker(1)...)
	preYCbCr = slices.Insert(preYCbCr, len(preYCbCr)-2, adobeTestMarker(0)...)
	// A regular YCbCr header (numeric component IDs) with only a late RGB declaration.
	lateRGB := stdJPEGBytes(t, adobeRedPlanes(0), 92)
	lateRGB = slices.Insert(lateRGB, len(lateRGB)-2, adobeTestMarker(0)...)
	for _, tc := range []struct {
		name    string
		raw     []byte
		wantRGB bool
	}{
		{"late_ycbcr_with_rgb_ids", lateYCbCr, false},
		{"late_rgb_with_ycbcr_ids", lateRGB, true},
		{"pre_ycbcr_late_rgb", preYCbCr, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, transformZero := range []bool{false, true} {
				if _, _, ok := decodeJPEGBytes(tc.raw, 150, 103, 3, false, transformZero); ok {
					t.Errorf("accepted a late Adobe marker for recompression, PDF ColorTransform 0 = %t", transformZero)
				}
			}
			img, err := decodeImageBytes(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			checkRedCenter(t, "decoded JPEG", img, image.Pt(150, 103))

			src := writeRedJPEG(t, tc.raw)
			imported := src + ".pdf"
			if err := ConvertImageToA4PDF(src, imported); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(filepath.Dir(src), "compressed.pdf")
			if _, err := CompressAndMergeWithTarget([]string{imported}, out, 32*1024, nil); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{imported, out} {
				sd := singlePageDCT(t, path)
				if !bytes.Equal(sd.Raw, tc.raw) || sd.Dict["ColorSpace"] != types.Name("DeviceRGB") {
					t.Errorf("%s: want original %d-byte DeviceRGB DCT, got %d bytes, %v", filepath.Base(path), len(tc.raw), len(sd.Raw), sd.Dict["ColorSpace"])
				}
				var wantTransform types.Object
				if tc.wantRGB {
					wantTransform = types.Integer(0)
				}
				if got := sd.FilterPipeline[0].DecodeParms["ColorTransform"]; got != wantTransform {
					t.Errorf("%s: ColorTransform = %v, want %v", filepath.Base(path), got, wantTransform)
				}
			}
		})
	}
}

func TestLargeAPP1ExifJPEG(t *testing.T) {
	const w, h = 320, 240
	withExif, jfif := makeJPEGWithLargeAPP1(t, w, h, 6144, 1)
	dir := t.TempDir()
	input := filepath.Join(dir, "large-exif.jpg")
	if err := os.WriteFile(input, withExif, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("InspectFile", func(t *testing.T) {
		info, err := InspectFile(input)
		if err != nil || info.Kind != "image" || info.PageCount != 1 || info.Size != int64(len(withExif)) {
			t.Fatalf("InspectFile = %+v, %v", info, err)
		}
	})
	t.Run("ConvertImageToA4PDF", func(t *testing.T) {
		out := filepath.Join(dir, "landscape.pdf")
		if err := ConvertImageToA4PDF(input, out); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(singlePageDCT(t, out).Raw, withExif) {
			t.Fatal("orientation 1 did not preserve the original EXIF JPEG stream")
		}
		rotated, _ := makeJPEGWithLargeAPP1(t, w, h, 6144, 6)
		src := filepath.Join(dir, "orientation-6.jpg")
		if err := os.WriteFile(src, rotated, 0o600); err != nil {
			t.Fatal(err)
		}
		out = filepath.Join(dir, "portrait.pdf")
		if err := ConvertImageToA4PDF(src, out); err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(singlePageDCT(t, out).Raw))
		if err != nil || cfg.Width != h || cfg.Height != w {
			t.Fatalf("orientation 6 embedded JPEG = %+v, %v; want %dx%d", cfg, err, h, w)
		}
	})
	t.Run("BuildPDFFromJPEGsWithOptions", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data []byte
		}{{"canvas", jfif}, {"exif", withExif}} {
			page := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(tc.data)
			out := filepath.Join(dir, tc.name+".pdf")
			result, err := BuildPDFFromJPEGsWithOptions([]string{page}, nil, out, int64(len(tc.data)), TargetEdufineBytes)
			if err != nil {
				t.Fatal(err)
			}
			if result.Engine != "webview-raster" || !bytes.Equal(singlePageDCT(t, out).Raw, tc.data) {
				t.Fatalf("%s: original JPEG missing from %s output", tc.name, result.Engine)
			}
		}
	})
	t.Run("CompressAndMergeWithTarget", func(t *testing.T) {
		out := filepath.Join(dir, "compressed.pdf")
		result, err := CompressAndMergeWithTarget([]string{input}, out, TargetPoomuiBytes, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Engine != "go-native" || result.PageCount != 1 || result.NeedsRasterFallback {
			t.Fatalf("unexpected result: %+v", result)
		}
		if _, err := jpeg.Decode(bytes.NewReader(singlePageDCT(t, out).Raw)); err != nil {
			t.Fatalf("compressed JPEG: %v", err)
		}
	})
}

func TestRasterMixedPageDimsReuseIdenticalJPEG(t *testing.T) {
	rng := rand.New(rand.NewPCG(4, 1))
	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	for y := range 512 {
		for x := range 512 {
			v := rng.Uint32()
			img.SetRGBA(x, y, color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 255})
		}
	}
	raw := stdJPEGBytes(t, img, 90)
	length := int64(len(raw))
	if length <= 32*1024 {
		t.Fatalf("fixture is only %d bytes", length)
	}
	target := length + length/2
	jpg := base64.StdEncoding.EncodeToString(raw)
	dims := []PageDim{{600, 600}, {612, 612}}
	out := filepath.Join(t.TempDir(), "mixed.pdf")
	result, err := BuildPDFFromJPEGsWithOptions([]string{jpg, jpg}, dims, out, 2*length, target)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	if ctx.PageCount != 2 || result.PageCount != 2 {
		t.Fatalf("PDF pages = %d, reported pages = %d, want 2", ctx.PageCount, result.PageCount)
	}
	var first types.IndirectRef
	for i, dim := range dims {
		pageNr := i + 1
		page, _, attrs, err := ctx.PageDict(context.Background(), pageNr, false)
		if err != nil {
			t.Fatal(err)
		}
		if box := attrs.MediaBox; box == nil || box.Width() != dim.WidthPt || box.Height() != dim.HeightPt {
			t.Fatalf("page %d MediaBox = %v, want %v", pageNr, box, dim)
		}
		checkPageImageMatrix(t, ctx, page, pageNr, [6]float64{dim.WidthPt, 0, 0, dim.HeightPt, 0, 0})
		objects, err := ctx.DereferenceDict(attrs.Resources["XObject"])
		if err != nil {
			t.Fatal(err)
		}
		ref := objects.IndirectRefEntry("Im0")
		if ref == nil {
			t.Fatalf("page %d lacks an indirect /Im0", pageNr)
		}
		if i == 0 {
			first = *ref
		} else if *ref != first {
			t.Errorf("page %d /Im0 = %v, first /Im0 = %v", pageNr, *ref, first)
		}
		if !bytes.Equal(pageDCT(t, ctx, pageNr).Raw, raw) {
			t.Fatalf("page %d JPEG differs from original", pageNr)
		}
	}
	st, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("JPEG %d bytes, PDF %d bytes, target %d bytes, first /Im0 %v", length, st.Size(), target, first)
	if result.CompressedSize != st.Size() || result.CompressedSize > target || result.NeedsRasterFallback {
		t.Fatalf("unexpected raster result: %+v", result)
	}
}

func TestJPEGImportKeepsDistinctDCTStreams(t *testing.T) {
	raw := stdJPEGBytes(t, jpegScanColor(32, 32), 90)
	// Identical image dimensions, encoding and length; only the COM byte differs.
	a := append([]byte{0xff, 0xd8, 0xff, 0xfe, 0, 3, 'A'}, raw[2:]...)
	b := bytes.Clone(a)
	b[6] = 'B'
	pages := []string{base64.StdEncoding.EncodeToString(a), base64.StdEncoding.EncodeToString(b)}
	out := filepath.Join(t.TempDir(), "distinct.pdf")
	if _, err := BuildPDFFromJPEGsWithOptions(pages, nil, out, int64(len(a)+len(b)), TargetEdufineBytes); err != nil {
		t.Fatal(err)
	}
	ctx, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]byte{a, b} {
		if !bytes.Equal(pageDCT(t, ctx, i+1).Raw, want) {
			t.Fatalf("wrong JPEG on page %d", i+1)
		}
	}
}

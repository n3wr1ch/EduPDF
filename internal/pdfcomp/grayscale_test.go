package pdfcomp

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestVisuallyGrayscaleThresholds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		count  int
		chroma uint8
		gray   bool
	}{
		{"scanner noise", 10000, 14, true},
		{"mild limit", 50, 15, true},
		{"pastel accent", 51, 15, false},
		{"mild only", 50, 28, true},
		{"strong limit", 16, 29, true},
		{"small blue stamp", 17, 29, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := image.NewRGBA(image.Rect(0, 0, 100, 100))
			for i := range tc.count {
				src.SetRGBA(i%100, i/100, color.RGBA{B: tc.chroma, A: 255})
			}
			out, gray := convertIfVisuallyGrayscale(src)
			if gray != tc.gray || (!gray && out != src) {
				t.Fatalf("gray = %t, want %t; output type %T", gray, tc.gray, out)
			}
		})
	}
}

func TestVisuallyGrayscalePixelFormats(t *testing.T) {
	empty := image.NewRGBA(image.Rectangle{})
	if out, ok := convertIfVisuallyGrayscale(empty); ok || out != empty {
		t.Fatal("empty RGB image should be preserved")
	}
	rect := image.Rect(4, 5, 13, 15)
	gray := image.NewGray(rect)
	if out, ok := convertIfVisuallyGrayscale(gray); !ok || out != gray {
		t.Fatal("an existing gray image should be reused")
	}

	// Use cropped images with a nonzero origin and padded scanlines.
	outer := rect.Inset(-3)
	rgba := image.NewRGBA(outer)
	nrgba := image.NewNRGBA(outer)
	ycc := image.NewYCbCr(outer, image.YCbCrSubsampleRatio420)
	rgba64 := image.NewRGBA64(outer)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			v := uint8(x + y*10)
			rgba.SetRGBA(x, y, color.RGBA{R: v, G: v + 6, B: v + 2, A: 255})
			nrgba.SetNRGBA(x, y, color.NRGBA{R: v, G: v + 6, B: v + 2, A: uint8(x%3) * 100})
			ycc.Y[ycc.YOffset(x, y)] = v
			idx := ycc.COffset(x, y)
			ycc.Cb[idx], ycc.Cr[idx] = 130, 127
			rgba64.SetRGBA64(x, y, color.RGBA64{R: uint16(v)<<8 | 0xff, G: uint16(v+4) << 8, B: uint16(v+1) << 8, A: 0xffff})
		}
	}
	for _, src := range []image.Image{rgba.SubImage(rect), nrgba.SubImage(rect), ycc.SubImage(rect), rgba64.SubImage(rect)} {
		out, ok := convertIfVisuallyGrayscale(src)
		gray, isGray := out.(*image.Gray)
		if !ok || !isGray || gray.Bounds() != rect {
			t.Fatalf("%T: got %T with bounds %v", src, out, out.Bounds())
		}
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, _ := src.At(x, y).RGBA()
				want, _, _ := color.RGBToYCbCr(uint8(r>>8), uint8(g>>8), uint8(b>>8))
				if got := gray.GrayAt(x, y).Y; got != want {
					t.Fatalf("%T: luminance at (%d,%d) = %d, want %d", src, x, y, got, want)
				}
			}
		}
	}
}

func TestVisuallyGrayscaleInvertedCMYKScan(t *testing.T) {
	const w, h = 160, 160
	raw := make([]byte, 4*w*h)
	for i := 0; i < w*h; i++ {
		k := uint8(245)
		if i/w%8 == 0 {
			k = 24
		}
		// Inverted CMYK samples with up to six levels of magenta scanner noise.
		raw[4*i], raw[4*i+1], raw[4*i+2], raw[4*i+3] = 255, 255-uint8(i%7), 255, k
	}
	job := imageJob{
		w: w, h: h, mode: decodeRawOrFlate, colorComp: 4, decodeInverted: true,
		origRawLen: len(raw), sdForDecode: types.StreamDict{Raw: raw},
	}
	out := encodeOneJob(&job, passSpec{Quality: 85}, true)
	if !out.changed || !out.isGray {
		t.Fatalf("noisy CMYK conversion: changed=%t gray=%t", out.changed, out.isGray)
	}
	img, err := jpeg.Decode(bytes.NewReader(out.jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := img.(*image.Gray); !ok {
		t.Fatalf("expected a gray JPEG from noisy CMYK, got %T", img)
	}
}

// noisyScannerPage returns a gray 1200×1600 scan whose pixels have at most
// six levels of scanner color noise.
func noisyScannerPage() *image.RGBA {
	scan := makeScannedPageImage(1, 1200, 1600)
	for i := 0; i < len(scan.Pix); i += 4 {
		v := scan.Pix[i]
		jitter := int(v%7) - 3
		luma := 245
		if v < 120 {
			luma = 32
		}
		scan.Pix[i], scan.Pix[i+1], scan.Pix[i+2] = uint8(luma+jitter), uint8(luma-jitter), uint8(luma)
	}
	return scan
}

func TestCompressVisuallyGrayscaleScan(t *testing.T) {
	for _, tc := range []struct {
		name       string
		accent     image.Rectangle
		ink        color.RGBA
		colorSpace types.Name
	}{
		{"scanner noise", image.Rectangle{}, color.RGBA{}, "DeviceGray"},
		{"red seal", image.Rect(1080, 1490, 1104, 1514), color.RGBA{R: 220, G: 10, B: 10, A: 255}, "DeviceRGB"},
		{"pastel chart", image.Rect(200, 500, 950, 700), color.RGBA{R: 204, G: 217, B: 228, A: 255}, "DeviceRGB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scan := noisyScannerPage()
			draw.Draw(scan, tc.accent, image.NewUniform(tc.ink), image.Point{}, draw.Src)
			input := importScanPNG(t, dir, scan)
			if tc.name == "red seal" {
				src, err := readPDFContext(input)
				if err != nil {
					t.Fatal(err)
				}
				jobs, _, _, _ := collectImageJobs(src)
				if len(jobs) != 1 {
					t.Fatalf("input contains %d image jobs, want 1", len(jobs))
				}
				// At this DPI only a few seal pixels survive; classify before resizing.
				reduced := encodeOneJob(&jobs[0], passSpec{DPI: 6, Quality: 85}, false)
				if !reduced.changed || reduced.isGray || max(reduced.newW, reduced.newH) > 150 {
					t.Fatalf("downsampled seal image = %dx%d gray=%t changed=%t", reduced.newW, reduced.newH, reduced.isGray, reduced.changed)
				}
			}
			img, jpegSize := compressScanJPEG(t, dir, input, scan.Bounds(), tc.colorSpace)
			if tc.colorSpace == "DeviceGray" {
				if _, ok := img.(*image.Gray); !ok {
					t.Fatalf("DeviceGray contains %T JPEG", img)
				}
				var rgb bytes.Buffer
				if err := jpeg.Encode(&rgb, scan, &jpeg.Options{Quality: 85}); err != nil {
					t.Fatal(err)
				}
				if jpegSize >= rgb.Len() {
					t.Fatalf("gray JPEG %d bytes, RGB at the same quality %d bytes", jpegSize, rgb.Len())
				}
				t.Logf("Q85 image stream: RGB %d bytes, gray %d bytes", rgb.Len(), jpegSize)
			} else {
				// Check the ink itself also survived the JPEG round-trip.
				p := tc.accent.Min.Add(tc.accent.Size().Div(2))
				c := color.RGBAModel.Convert(img.At(p.X, p.Y)).(color.RGBA)
				if abs8(c.R, tc.ink.R) > 8 || abs8(c.G, tc.ink.G) > 8 || abs8(c.B, tc.ink.B) > 8 {
					t.Fatalf("accent at %v = %v, want %v", p, c, tc.ink)
				}
			}
		})
	}
}

func importScanPNG(t *testing.T, dir string, scan image.Image) string {
	t.Helper()
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, scan); err != nil {
		t.Fatal(err)
	}
	pngPath := filepath.Join(dir, "scan.png")
	if err := os.WriteFile(pngPath, pngBytes.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "scan.pdf")
	if err := api.ImportImagesFile(t.Context(), []string{pngPath}, input, api.DefaultImportConfig(), newRelaxedConfig()); err != nil {
		t.Fatal(err)
	}
	return input
}

func compressScanJPEG(t *testing.T, dir, input string, bounds image.Rectangle, wantCS types.Name) (image.Image, int) {
	t.Helper()
	output := filepath.Join(dir, "compressed.pdf")
	result, err := CompressAndMergeWithTarget([]string{input}, output, TargetPoomuiBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.UsedDPI != 0 || result.UsedQuality != 85 || result.CompressedSize >= result.OriginalSize {
		t.Fatalf("expected a smaller PDF at original resolution and Q85, got %+v", result)
	}
	ctx, err := readPDFContext(output)
	if err != nil {
		t.Fatal(err)
	}
	var compressed image.Image
	jpegSize := 0
	for _, e := range ctx.Table {
		if e == nil || e.Free {
			continue
		}
		sd, ok := e.Object.(types.StreamDict)
		if !ok || !sd.Image() {
			continue
		}
		if compressed != nil {
			t.Fatal("expected a single image in the output")
		}
		if sd.Dict["ColorSpace"] != wantCS || !sd.HasSoleFilterNamed("DCTDecode") {
			t.Fatalf("image color space = %v, filter = %v; want %s JPEG", sd.Dict["ColorSpace"], sd.FilterPipeline, wantCS)
		}
		img, err := jpeg.Decode(bytes.NewReader(sd.Raw))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds() != bounds {
			t.Fatalf("JPEG bounds %v, want %v", img.Bounds(), bounds)
		}
		compressed, jpegSize = img, len(sd.Raw)
	}
	if compressed == nil {
		t.Fatal("no image in the output")
	}
	return compressed, jpegSize
}

func TestCompressPreservesOutlinedRedSeal(t *testing.T) {
	dir := t.TempDir()
	scan := makeScannedPageImage(1, 1200, 1600)
	seal := image.Rect(1080, 1490, 1104, 1514)
	ink := color.RGBA{R: 240, G: 12, B: 12, A: 255}
	var outline []image.Point
	for y := seal.Min.Y; y < seal.Max.Y; y++ {
		for x := seal.Min.X; x < seal.Max.X; x++ {
			p := image.Pt(x, y)
			if !p.In(seal.Inset(1)) {
				outline = append(outline, p)
				scan.SetRGBA(x, y, ink)
			}
		}
	}
	input := importScanPNG(t, dir, scan)
	img, _ := compressScanJPEG(t, dir, input, scan.Bounds(), "DeviceRGB")
	for _, p := range outline {
		r, g, b, _ := img.At(p.X, p.Y).RGBA()
		if r <= max(g, b)+16*257 {
			t.Fatalf("seal outline at %v lost red dominance: RGB=(%d,%d,%d)", p, r>>8, g>>8, b>>8)
		}
	}
}

func TestCompressPreservesColorfulPhoto(t *testing.T) {
	dir := t.TempDir()
	scan := makeScannedPageImage(3, 480, 360)
	// A textured landscape with blue sky, green hills and orange foreground.
	for y := range scan.Bounds().Dy() {
		for x := range scan.Bounds().Dx() {
			noise := scan.RGBAAt(x, y).R - 215
			col := color.RGBA{R: 24 + noise, G: 108 + noise, B: 190 + noise, A: 255}
			if y > 110+(x-220)*(x-220)/1500 {
				col = color.RGBA{R: 20 + noise, G: 128 + noise, B: 44 + noise, A: 255}
			}
			if y > 280-x/12 {
				col = color.RGBA{R: 187 + noise, G: 102 + noise, B: 30 + noise, A: 255}
			}
			scan.SetRGBA(x, y, col)
		}
	}
	input := importScanPNG(t, dir, scan)
	img, _ := compressScanJPEG(t, dir, input, scan.Bounds(), "DeviceRGB")
	for _, p := range []image.Point{{200, 50}, {200, 200}, {200, 310}} {
		want := scan.RGBAAt(p.X, p.Y)
		got := color.RGBAModel.Convert(img.At(p.X, p.Y)).(color.RGBA)
		if max(abs8(got.R, want.R), abs8(got.G, want.G), abs8(got.B, want.B)) > 30 {
			t.Fatalf("photo at %v: RGB %v, want close to %v", p, got, want)
		}
	}
}

func TestVisuallyGrayscaleLocalDensity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		secondCount, offset int
		wantGray            bool
	}{
		{"23 across two tiles", 11, 0, true},
		{"24 across two tiles", 12, 0, false},
		{"24 in separate blocks", 12, 32, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := image.Pt(7, -5)
			scan := image.NewRGBA(image.Rect(0, 0, 400, 400).Add(origin))
			ink := color.RGBA{R: 230, A: 255}
			// Only the top-right and bottom-left tiles of the block contain ink.
			for i := range 12 {
				scan.SetRGBA(origin.X+16+i, origin.Y+6, ink)
			}
			for i := range tc.secondCount {
				scan.SetRGBA(origin.X+i, origin.Y+22+tc.offset, ink)
			}
			if _, gray := convertIfVisuallyGrayscale(scan); gray != tc.wantGray {
				t.Fatalf("gray = %t, want %t", gray, tc.wantGray)
			}
		})
	}
}

func TestCompressPreservesSmallPastelLegend(t *testing.T) {
	legend := image.Rect(200, 500, 280, 580)
	ink := color.RGBA{R: 204, G: 217, B: 228, A: 255} // chroma 24: mild, never strong
	t.Run("legend", func(t *testing.T) {
		scan := noisyScannerPage()
		draw.Draw(scan, legend, image.NewUniform(ink), image.Point{}, draw.Src)
		if _, gray := convertIfVisuallyGrayscale(scan); gray {
			t.Fatal("an 80x80 pastel legend was classified as gray")
		}
		dir := t.TempDir()
		img, _ := compressScanJPEG(t, dir, importScanPNG(t, dir, scan), scan.Bounds(), "DeviceRGB")
		center := legend.Min.Add(legend.Size().Div(2))
		c := color.RGBAModel.Convert(img.At(center.X, center.Y)).(color.RGBA)
		if int(c.B)-int(c.R) <= 12 {
			t.Fatalf("legend center %v = %v; blue tint lost (B-R must exceed 12)", center, c)
		}
	})
	t.Run("noise only", func(t *testing.T) {
		scan := noisyScannerPage()
		if _, gray := convertIfVisuallyGrayscale(scan); !gray {
			t.Fatal("scanner noise without a legend should become gray")
		}
		dir := t.TempDir()
		compressScanJPEG(t, dir, importScanPNG(t, dir, scan), scan.Bounds(), "DeviceGray")
	})
	t.Run("sparse pastel dots", func(t *testing.T) {
		scan := noisyScannerPage()
		for y := 0; y < scan.Bounds().Dy(); y += 16 {
			for x := 0; x < scan.Bounds().Dx(); x += 16 {
				scan.SetRGBA(x, y, ink)
			}
		}
		if _, gray := convertIfVisuallyGrayscale(scan); !gray {
			t.Fatal("7500 scattered pastel dots (4 per block) should not count as a legend")
		}
	})
}

func TestVisuallyGrayscaleMildCluster(t *testing.T) {
	blue := color.RGBA{R: 204, G: 217, B: 228, A: 255}        // sextant 3, chroma 24
	cyanBlue := color.RGBA{R: 204, G: 206, B: 228, A: 255}    // sextant 3, chroma 24
	blueMagenta := color.RGBA{R: 206, G: 204, B: 228, A: 255} // sextant 4, chroma 24
	orange := color.RGBA{R: 228, G: 217, B: 204, A: 255}      // sextant 0, chroma 24
	neutral14 := color.RGBA{R: 200, G: 207, B: 214, A: 255}   // chroma 14: not mild
	type patch struct {
		rect image.Rectangle
		ink  color.RGBA
	}
	for _, tc := range []struct {
		name     string
		patches  []patch
		wantGray bool
	}{
		{"255 one hue", []patch{{image.Rect(32, 32, 47, 49), blue}}, true},
		{"256 one hue unaligned", []patch{{image.Rect(40, 40, 56, 56), blue}}, false},
		{"256 adjacent hues", []patch{{image.Rect(40, 40, 56, 48), cyanBlue}, {image.Rect(40, 48, 56, 56), blueMagenta}}, false},
		{"256 opposite hues", []patch{{image.Rect(40, 40, 56, 48), blue}, {image.Rect(40, 48, 56, 56), orange}}, true},
		{"256 in distant blocks", []patch{{image.Rect(40, 40, 56, 48), blue}, {image.Rect(200, 200, 216, 208), blue}}, true},
		{"chroma 14 block", []patch{{image.Rect(40, 40, 80, 80), neutral14}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := image.Pt(7, -5) // tiles are relative to bounds.Min
			scan := image.NewRGBA(image.Rect(0, 0, 400, 400).Add(origin))
			draw.Draw(scan, scan.Bounds(), image.NewUniform(color.RGBA{R: 240, G: 240, B: 240, A: 255}), image.Point{}, draw.Src)
			for _, p := range tc.patches {
				draw.Draw(scan, p.rect.Add(origin), image.NewUniform(p.ink), image.Point{}, draw.Src)
			}
			if _, gray := convertIfVisuallyGrayscale(scan); gray != tc.wantGray {
				t.Fatalf("gray = %t, want %t", gray, tc.wantGray)
			}
		})
	}
}

func TestHueSextant(t *testing.T) {
	for _, tc := range []struct {
		r, g, b uint8
		want    int
	}{
		{204, 217, 228, 3},
		{204, 206, 228, 3},
		{206, 204, 228, 4},
		{228, 217, 204, 0},
		{220, 220, 200, 0},
		{200, 220, 220, 2},
		{220, 200, 220, 5},
	} {
		if got := hueSextant(tc.r, tc.g, tc.b); got != tc.want {
			t.Errorf("hueSextant(%d, %d, %d) = %d, want %d", tc.r, tc.g, tc.b, got, tc.want)
		}
	}
}

func abs8(a, b uint8) uint8 {
	return max(a, b) - min(a, b)
}

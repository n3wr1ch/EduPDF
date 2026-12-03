package pdfcomp

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"math/rand"
	"path/filepath"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"golang.org/x/image/ccitt"
)

func TestCompressBilevelKeepsHalftonePatch(t *testing.T) {
	const side = 512
	dir := t.TempDir()
	scan := image.NewGray(image.Rect(0, 0, side, side))
	draw.Draw(scan, scan.Rect, image.White, image.Point{}, draw.Src)
	center := image.Rect(128, 128, 384, 384)
	for y := center.Min.Y; y < center.Max.Y; y += 2 {
		for x := center.Min.X; x < center.Max.X; x += 2 {
			scan.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	input, nr := writeHalftoneSquarePDF(t, dir, scan, 122.88)
	decoded, filter := compressedHalftoneImage(t, input, nr, scan.Rect)
	var centerSum, marginSum int
	for y := range side {
		for x := range side {
			v := int(color.GrayModel.Convert(decoded.At(x, y)).(color.Gray).Y)
			if image.Pt(x, y).In(center) {
				centerSum += v
			} else {
				marginSum += v
			}
		}
	}
	centerPixels := center.Dx() * center.Dy()
	centerMean := float64(centerSum) / float64(centerPixels)
	marginMean := float64(marginSum) / float64(side*side-centerPixels)
	t.Logf("%s margin %.2f, center %.2f, difference %.2f", filter, marginMean, centerMean, marginMean-centerMean)
	if marginMean-centerMean < 40 {
		t.Errorf("halftone luminance difference %.2f, want at least 40", marginMean-centerMean)
	}
	if candidate := prepareBilevel(scan, 300); candidate.ok || candidate.reason != "halftone" {
		t.Errorf("bilevel candidate accepted=%v reason=%q, want halftone refusal", candidate.ok, candidate.reason)
	}
}

func writeHalftoneSquarePDF(t *testing.T, dir string, scan *image.Gray, sidePt float64) (string, int) {
	t.Helper()
	ctx, page, ref := ctmTestPage(t, importScanPNG(t, dir, scan))
	page.Update("MediaBox", types.NewNumberArray(0, 0, sidePt, sidePt))
	page.Update("Contents", ctmTestStream(t, ctx, fmt.Sprintf("q %.2f 0 0 %.2f 0 0 cm /Scan Do Q", sidePt, sidePt), nil))
	// Use raw pixels so the input stream exceeds the minimum size for compression.
	sd := scanOutputStream(t, ctx, ref.ObjectNumber.Value())
	sd.Delete("Filter")
	sd.Delete("DecodeParms")
	sd.FilterPipeline, sd.Content = nil, scan.Pix
	if err := sd.Encode(); err != nil {
		t.Fatal(err)
	}
	ctx.Table[ref.ObjectNumber.Value()].Object = sd
	input := filepath.Join(dir, "halftone.pdf")
	if err := api.WriteContextFile(t.Context(), ctx, input); err != nil {
		t.Fatal(err)
	}
	return input, ref.ObjectNumber.Value()
}

func compressedHalftoneImage(t *testing.T, input string, nr int, wantBounds image.Rectangle) (image.Image, string) {
	t.Helper()
	out := compressDocumentScan(t, input, "compressed.pdf")
	sd := scanOutputStream(t, scanOutputContext(t, out.OutputPath), nr)
	w, h := sd.IntEntry("Width"), sd.IntEntry("Height")
	if w == nil || h == nil || *w <= 0 || *h <= 0 {
		t.Fatalf("missing or invalid image dimensions in %v", sd.Dict)
	}
	bounds := image.Rect(0, 0, *w, *h)
	if !wantBounds.Empty() && bounds != wantBounds {
		t.Fatalf("output image bounds %v, want %v", bounds, wantBounds)
	}
	var decoded image.Image
	switch {
	case sd.HasSoleFilterNamed("DCTDecode"):
		img, err := jpeg.Decode(bytes.NewReader(sd.Raw))
		if err != nil {
			t.Fatal(err)
		}
		decoded = img
	case sd.HasSoleFilterNamed("CCITTFaxDecode"):
		img := image.NewGray(bounds)
		if err := ccitt.DecodeIntoGray(img, bytes.NewReader(sd.Raw), ccitt.MSB, ccitt.Group4, nil); err != nil {
			t.Fatal(err)
		}
		decoded = img
	default:
		t.Fatalf("unexpected output image filter %v", sd.FilterPipeline)
	}
	if decoded.Bounds() != bounds {
		t.Fatalf("decoded image bounds %v, want %v", decoded.Bounds(), bounds)
	}
	return decoded, sd.FilterPipeline[0].Name
}

func checkHalftoneContrast(t *testing.T, decoded image.Image, filter string, patch, margin image.Rectangle) {
	t.Helper()
	mean := func(r image.Rectangle) float64 {
		var sum int
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				sum += int(color.GrayModel.Convert(decoded.At(x, y)).(color.Gray).Y)
			}
		}
		return float64(sum) / float64(r.Dx()*r.Dy())
	}
	diff := mean(margin) - mean(patch)
	t.Logf("%s %dx%d margin minus halftone luminance %.2f", filter, decoded.Bounds().Dx(), decoded.Bounds().Dy(), diff)
	if diff < 40 {
		t.Errorf("halftone luminance difference %.2f, want at least 40", diff)
	}
}

// With rowStep 2 the cell contains isolated dots; with 1 they form vertical lines.
func ruledScanWithHalftoneCell(rowStep int) *image.Gray {
	const side = 512
	scan := image.NewGray(image.Rect(0, 0, side, side))
	draw.Draw(scan, scan.Rect, image.White, image.Point{}, draw.Src)
	for y := 0; y < side/2; y += 16 {
		draw.Draw(scan, image.Rect(0, y, side, y+4), image.Black, image.Point{}, draw.Src)
	}
	cell := image.Rect(224, 320, 288, 384)
	for y := cell.Min.Y; y < cell.Max.Y; y += rowStep {
		for x := cell.Min.X; x < cell.Max.X; x += 2 {
			scan.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	return scan
}

func TestCompressBilevelKeepsHalftoneCellBesideRules(t *testing.T) {
	scan := ruledScanWithHalftoneCell(2)
	input, nr := writeHalftoneSquarePDF(t, t.TempDir(), scan, 122.88)
	decoded, filter := compressedHalftoneImage(t, input, nr, scan.Rect)
	checkHalftoneContrast(t, decoded, filter, image.Rect(224, 320, 288, 384), image.Rect(320, 320, 384, 384))
}

func TestCompressBilevelKeepsHalftoneCellAt600DPI(t *testing.T) {
	scan := ruledScanWithHalftoneCell(2)
	checkCenter := func(t *testing.T, decoded image.Image, filter string) {
		t.Helper()
		w, h := decoded.Bounds().Dx(), decoded.Bounds().Dy()
		patch := image.Rect(252*w/512, 348*h/512, 260*w/512, 356*h/512)
		margin := image.Rect(348*w/512, 348*h/512, 356*w/512, 356*h/512)
		if patch.Empty() || margin.Empty() {
			t.Fatalf("sampling windows too small for %dx%d output", w, h)
		}
		checkHalftoneContrast(t, decoded, filter, patch, margin)
	}
	t.Run("prepareBilevel", func(t *testing.T) {
		candidate := prepareBilevel(scan, 600)
		if candidate.ok {
			img := image.NewGray(image.Rect(0, 0, candidate.w, candidate.h))
			if err := ccitt.DecodeIntoGray(img, bytes.NewReader(candidate.g4), ccitt.MSB, ccitt.Group4, nil); err != nil {
				t.Fatal(err)
			}
			checkCenter(t, img, "G4 candidate")
		}
		if candidate.ok || candidate.reason != "halftone" {
			t.Fatalf("accepted=%v reason=%q, want halftone refusal", candidate.ok, candidate.reason)
		}
	})
	t.Run("saved PDF", func(t *testing.T) {
		input, nr := writeHalftoneSquarePDF(t, t.TempDir(), scan, 61.44)
		decoded, filter := compressedHalftoneImage(t, input, nr, image.Rectangle{})
		checkCenter(t, decoded, filter)
		if filter != "DCTDecode" {
			t.Errorf("saved filter %s, want JPEG fallback", filter)
		}
	})
}

func TestPrepareBilevelRejectsDownsampledStripedCell(t *testing.T) {
	// Each source pixel of ink has a black neighbor. At half resolution the
	// lines blend into a flat midtone, exercising the post-resize guard alone.
	scan := ruledScanWithHalftoneCell(1)
	if candidate := prepareBilevel(scan, 600); candidate.ok || candidate.reason != "shaded" {
		t.Errorf("accepted=%v reason=%q, want shaded refusal", candidate.ok, candidate.reason)
	}
	draw.Draw(scan, image.Rect(224, 320, 288, 384), image.White, image.Point{}, draw.Src)
	if candidate := prepareBilevel(scan, 600); !candidate.ok {
		t.Errorf("ruled scan without the cell rejected: %s", candidate.reason)
	}
}

func TestPrepareBilevelKeepsDocumentAt600DPI(t *testing.T) {
	scan, _ := documentScanGray()
	candidate := prepareBilevel(scan, 600)
	if !candidate.ok || candidate.w != scanTestW/2 || candidate.h != scanTestH/2 {
		t.Fatalf("600 DPI text scan: accepted=%v reason=%q, mask %dx%d", candidate.ok, candidate.reason, candidate.w, candidate.h)
	}
}

func TestCompressBilevelKeepsHalftonePatchOnTextPage(t *testing.T) {
	scan, _ := documentScanGray()
	patch := image.Rect(100, 750, 300, 880)
	for y := patch.Min.Y; y < patch.Max.Y; y += 2 {
		for x := patch.Min.X; x < patch.Max.X; x += 2 {
			scan.SetGray(x, y, color.Gray{Y: 8})
		}
	}
	input, objects := writeDocumentScanPDF(t, t.TempDir(), scan.Pix, "DeviceGray", false, 1)
	decoded, filter := compressedHalftoneImage(t, input, objects[0], scan.Rect)
	checkHalftoneContrast(t, decoded, filter, patch, image.Rect(360, 750, 560, 880))
}

func TestBilevelClassifierDocumentAndExclusions(t *testing.T) {
	t.Run("300 DPI document", func(t *testing.T) {
		img, _ := syntheticBilevelScan(false)
		stats, reason := classifyBilevel(img)
		if reason != "" || stats.eta < .9999 || stats.whiteMean != 240 || stats.blackMean != 27 {
			t.Fatalf("bimodal document classified as %+v, reason %q", stats, reason)
		}
	})
	t.Run("20 percent gray shaded table", func(t *testing.T) {
		img, _ := syntheticBilevelScan(false)
		draw.Draw(img, image.Rect(0, 0, img.Rect.Dx(), img.Rect.Dy()/5), image.NewUniform(color.Gray{Y: 204}), image.Point{}, draw.Src)
		if _, reason := classifyBilevel(img); reason != "shaded" {
			t.Fatalf("shaded table refusal reason = %q", reason)
		}
	})
	t.Run("continuous tone photograph", func(t *testing.T) {
		img := image.NewGray(image.Rect(0, 0, 231, 215))
		for y := range img.Rect.Dy() {
			for x := range img.Rect.Dx() {
				value := 28.0
				for _, blob := range [][4]float64{{71, 81, 42, 145}, {128, 155, 28, 160}, {213, 5, 60, 215}} {
					dx, dy := float64(x)-blob[0], float64(y)-blob[1]
					value += blob[3] * math.Exp(-(dx*dx+dy*dy)/(2*blob[2]*blob[2]))
				}
				img.Pix[y*img.Stride+x] = uint8(min(255, math.Round(value)))
			}
		}
		if _, reason := classifyBilevel(img); reason == "" {
			t.Fatal("continuous-tone Gaussian blobs accepted as text")
		}
	})
	t.Run("continuous gradient", func(t *testing.T) {
		img := image.NewGray(image.Rect(0, 0, 320, 96))
		for y := range img.Rect.Dy() {
			for x := range img.Rect.Dx() {
				img.Pix[y*img.Stride+x] = uint8(x * 255 / (img.Rect.Dx() - 1))
			}
		}
		if _, reason := classifyBilevel(img); reason == "" {
			t.Fatal("smooth gradient accepted as text")
		}
	})
	t.Run("legacy horizontal strip", func(t *testing.T) {
		src := makeScannedPageImage(10, 2000, 100)
		gray := image.NewGray(src.Bounds())
		draw.Draw(gray, gray.Bounds(), src, src.Bounds().Min, draw.Src)
		if _, reason := classifyBilevel(gray); reason == "" {
			t.Fatal("legacy strip accepted as text")
		}
	})
	t.Run("legacy full resolution CTM scan", func(t *testing.T) {
		src := makeScannedPageImage(1, 2000, 2000)
		gray := image.NewGray(src.Bounds())
		draw.Draw(gray, gray.Bounds(), src, src.Bounds().Min, draw.Src)
		if _, reason := classifyBilevel(gray); reason == "" {
			t.Fatal("textured dark bands on gray paper accepted as flat ink")
		}
	})
	t.Run("noisy text on light gray paper", func(t *testing.T) {
		img, ink := syntheticBilevelScan(false)
		rng := rand.New(rand.NewSource(149))
		for i, dark := range ink {
			value := 228.
			if dark {
				value = 40
			}
			img.Pix[i] = uint8(min(255, max(0, math.Round(value+rng.NormFloat64()*8))))
		}
		if _, reason := classifyBilevel(img); reason != "" {
			t.Fatalf("low-noise document rejected: %s", reason)
		}
	})
	t.Run("half black half white", func(t *testing.T) {
		img := image.NewGray(image.Rect(0, 0, 128, 96))
		draw.Draw(img, image.Rect(0, 0, 128, 48), image.White, image.Point{}, draw.Src)
		if _, reason := classifyBilevel(img); reason == "" {
			t.Fatal("legacy CMYK two-band pattern accepted as text")
		}
	})
}

func TestBilevelTileGuards(t *testing.T) {
	for _, axis := range []string{"horizontal", "vertical"} {
		t.Run(axis+" distinct tile means", func(t *testing.T) {
			// Keep a two-level global histogram. Only the monotonically changing
			// coverage distinguishes this fixture from a document.
			img := image.NewGray(image.Rect(0, 0, 256, 256))
			for y := range img.Rect.Dy() {
				for x := range img.Rect.Dx() {
					tx, ty := x, y
					if axis == "vertical" {
						tx, ty = y, x
					}
					v := uint8(240)
					if ty%32 < tx/32+2 {
						v = 20
					}
					img.Pix[y*img.Stride+x] = v
				}
			}
			if _, reason := classifyBilevel(img); reason != "gradient" {
				t.Fatalf("refusal reason = %q", reason)
			}
		})
	}
	t.Run("small photograph embedded in text", func(t *testing.T) {
		img, _ := syntheticBilevelScan(false)
		// 8% of tiles contain 50% middle tones; these pass the global 8%
		// threshold, but the per-tile rule still detects the local photograph.
		for y := range img.Rect.Dy() {
			for x := range img.Rect.Dx() {
				if (x/32+(y/32)*(img.Rect.Dx()/32))%13 == 0 && x%2 == 0 {
					img.Pix[y*img.Stride+x] = 126
				}
			}
		}
		if _, reason := classifyBilevel(img); reason != "photo" {
			t.Fatalf("refusal reason = %q", reason)
		}
	})
}

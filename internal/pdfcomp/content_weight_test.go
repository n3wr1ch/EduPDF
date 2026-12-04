package pdfcomp

import (
	"image"
	"image/color"
	"math"
	"testing"
)

func TestContentWeightClassifyTextVsPhoto(t *testing.T) {
	// Text/document scan: crisp black strokes over white paper.
	doc := buildSealScanPageRGBA(512, 512, false)
	if got := classifyImageQualityOffset(doc, false); got != 6 {
		t.Fatalf("document scan offset = %d, want +6", got)
	}

	// Smooth continuous-tone gradient photo: low edge ratio, minimal flat paper.
	photo := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			photo.SetRGBA(x, y, color.RGBA{
				R: uint8(40 + x*140/255),
				G: uint8(60 + y*110/255),
				B: uint8(90 + (x+y)*40/510),
				A: 255,
			})
		}
	}
	if got := classifyImageQualityOffset(photo, false); got != -4 {
		t.Fatalf("continuous-tone photo offset = %d, want -4", got)
	}

	// Sharp UI / line graphics with dark saturated fills (non-paper).
	ui := image.NewRGBA(image.Rect(0, 0, 256, 256))
	mrcFill(ui, ui.Bounds(), color.RGBA{30, 40, 60, 255})
	for y := 8; y < 248; y += 8 {
		mrcFill(ui, image.Rect(8, y, 248, y+3), color.RGBA{210, 210, 210, 255})
		mrcFill(ui, image.Rect(y, 8, y+3, 248), color.RGBA{210, 210, 210, 255})
	}
	if got := classifyImageQualityOffset(ui, false); got != 4 {
		t.Fatalf("sharp UI graphic offset = %d, want +4", got)
	}

	// Monotonicity check across all offsets.
	for _, off := range []int{-4, 0, 4, 6} {
		prev := effectiveJobQuality(1, off)
		for q := 2; q <= 100; q++ {
			cur := effectiveJobQuality(q, off)
			if cur < prev || cur < contentMinQuality || cur > contentMaxQuality {
				t.Fatalf("non-monotonic or out-of-range effectiveJobQuality(%d, %d) = %d (prev %d)", q, off, cur, prev)
			}
			prev = cur
		}
	}
}

func TestContentWeightPredictQualityForBudget(t *testing.T) {
	// Synthetic R-D curve: size(q) = 200_000 * exp(0.055 * q)
	sizeAt := func(q int) int64 {
		return int64(math.Round(200_000 * math.Exp(0.055*float64(q))))
	}
	const trueQ = 64
	target := int64(float64(sizeAt(trueQ)) / 0.975)

	qPred, ok := predictQualityForBudget(50, sizeAt(50), 80, sizeAt(80), target, 40, 85)
	if !ok {
		t.Fatal("expected predictQualityForBudget to succeed on clean exponential curve")
	}
	if absIntDiff(qPred, trueQ) > 1 {
		t.Fatalf("predicted quality = %d, want %d (±1)", qPred, trueQ)
	}

	// Reject non-monotonic or equal points cleanly.
	if _, ok := predictQualityForBudget(60, 500_000, 60, 500_000, 400_000, 40, 80); ok {
		t.Fatal("expected equal qualities to return ok=false")
	}
	if _, ok := predictQualityForBudget(50, 800_000, 70, 700_000, 600_000, 40, 80); ok {
		t.Fatal("expected inverted size-vs-quality slope to return ok=false")
	}
	if _, ok := predictQualityForBudget(50, 0, 70, 700_000, 600_000, 40, 80); ok {
		t.Fatal("expected zero size to return ok=false")
	}
}

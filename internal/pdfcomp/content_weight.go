package pdfcomp

import (
	"image"
	"math"
)

const (
	contentSampleGridMax = 128
	contentMinQuality    = 32
	contentMaxQuality    = 92
)

// classifyImageQualityOffset inspects a uniform <=128x128 sample grid and returns a
// quality offset: +6 for text/document scans, +4 for sharp line/UI graphics, -4 for photos.
func classifyImageQualityOffset(img image.Image, isGray bool) int {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 2 || h < 2 {
		return 0
	}

	stepX := max(1, w/contentSampleGridMax)
	stepY := max(1, h/contentSampleGridMax)

	sample := makeContentPixelSampler(img, isGray)

	var total, edges, flatPaper, highSat int
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		ny := min(b.Max.Y-1, y+1)
		for x := b.Min.X; x < b.Max.X; x += stepX {
			nx := min(b.Max.X-1, x+1)
			l, c := sample(x, y)
			lx, _ := sample(nx, y)
			ly, _ := sample(x, ny)

			dl := absIntDiff(int(l), int(lx)) + absIntDiff(int(l), int(ly))
			if dl >= 48 {
				edges++
			}
			if l >= 220 && c <= 22 {
				flatPaper++
			}
			if c >= 45 {
				highSat++
			}
			total++
		}
	}
	if total == 0 {
		return 0
	}

	n := float64(total)
	edgeRatio := float64(edges) / n
	flatPaperRatio := float64(flatPaper) / n
	highSatRatio := float64(highSat) / n

	switch {
	case edgeRatio >= 0.04 && flatPaperRatio >= 0.35:
		return 6
	case edgeRatio >= 0.12 && highSatRatio < 0.35:
		return 4
	case flatPaperRatio < 0.08 && edgeRatio < 0.06:
		return -4
	default:
		return 0
	}
}

func makeContentPixelSampler(img image.Image, isGray bool) func(x, y int) (luma uint8, chroma uint8) {
	if isGray {
		if gray, ok := img.(*image.Gray); ok {
			return func(x, y int) (uint8, uint8) {
				return gray.Pix[gray.PixOffset(x, y)], 0
			}
		}
	}
	switch src := img.(type) {
	case *image.RGBA:
		return func(x, y int) (uint8, uint8) {
			off := src.PixOffset(x, y)
			r, g, b := src.Pix[off], src.Pix[off+1], src.Pix[off+2]
			return mrcLuminance(r, g, b), max(r, g, b) - min(r, g, b)
		}
	case *image.NRGBA:
		return func(x, y int) (uint8, uint8) {
			off := src.PixOffset(x, y)
			r, g, b := src.Pix[off], src.Pix[off+1], src.Pix[off+2]
			return mrcLuminance(r, g, b), max(r, g, b) - min(r, g, b)
		}
	default:
		rgb := grayscaleRGBReader(img)
		return func(x, y int) (uint8, uint8) {
			r, g, b := rgb(x, y)
			return mrcLuminance(r, g, b), max(r, g, b) - min(r, g, b)
		}
	}
}

func absIntDiff(a, b int) int {
	if a >= b {
		return a - b
	}
	return b - a
}

// effectiveJobQuality clamps baseQuality + offset to [32, 92], preserving monotonicity in baseQuality.
func effectiveJobQuality(baseQuality, offset int) int {
	return max(contentMinQuality, min(contentMaxQuality, baseQuality+offset))
}

// predictQualityForBudget fits ln(size) = a + b*q from two strictly monotonic observations
// and returns the clamped quality expected to hit 97.5% of target bytes.
func predictQualityForBudget(q1 int, size1 int64, q2 int, size2 int64, target int64, lo, hi int) (int, bool) {
	if q1 == q2 || size1 <= 0 || size2 <= 0 || target <= 0 || lo > hi {
		return 0, false
	}
	if (q2 > q1 && size2 <= size1) || (q2 < q1 && size2 >= size1) {
		return 0, false
	}
	l1 := math.Log(float64(size1))
	l2 := math.Log(float64(size2))
	slope := (l2 - l1) / float64(q2-q1)
	if slope <= 1e-6 || math.IsNaN(slope) || math.IsInf(slope, 0) {
		return 0, false
	}
	goal := float64(target) * 0.975
	if goal < 1 {
		goal = 1
	}
	pred := float64(q1) + (math.Log(goal)-l1)/slope
	if math.IsNaN(pred) || math.IsInf(pred, 0) {
		return 0, false
	}
	return max(lo, min(hi, int(math.Round(pred)))), true
}

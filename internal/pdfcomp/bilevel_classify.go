package pdfcomp

import (
	"image"
	"math"
)

type bilevelCache struct {
	tried, ok   bool
	qualified   bool
	lastMaskDPI float64
	failedTiers uint8
	g4          []byte
	w, h        int
	reason      string
}

func maskTierBit(maxDPI float64) uint8 {
	switch {
	case maxDPI <= 150:
		return 1 << 2
	case maxDPI <= 200:
		return 1 << 1
	default:
		return 1 << 0
	}
}

type grayStats struct {
	threshold            int
	blackMean, whiteMean float64
	blackFraction, eta   float64
}

const minBilevelBlackFraction = 0.003

func grayRow(img *image.Gray, y int) []byte {
	start := y * img.Stride
	return img.Pix[start : start+img.Rect.Dx()]
}

// otsuStats maximizes the between-class variance over the possible split levels.
func otsuStats(hist [256]int) grayStats {
	var count int
	var total, totalSq float64
	for v, n := range hist {
		count += n
		total += float64(n) * float64(v)
		totalSq += float64(n) * float64(v*v)
	}
	if count == 0 {
		return grayStats{}
	}
	mean := total / float64(count)
	best := grayStats{threshold: int(mean), whiteMean: mean, blackMean: mean}
	var below int
	var belowSum, bestVariance float64
	for v, n := range hist {
		if n == 0 {
			continue
		}
		below += n
		belowSum += float64(n) * float64(v)
		if below == count {
			break
		}
		black := belowSum / float64(below)
		white := (total - belowSum) / float64(count-below)
		p := float64(below) / float64(count)
		variance := p * (1 - p) * (white - black) * (white - black)
		if variance > bestVariance {
			bestVariance = variance
			best = grayStats{threshold: v, blackMean: black, whiteMean: white, blackFraction: p}
		}
	}
	if variance := totalSq/float64(count) - mean*mean; variance > 0 {
		best.eta = bestVariance / variance
	}
	return best
}

func classifyBilevel(gray *image.Gray) (grayStats, string) {
	var hist [256]int
	for y := range gray.Rect.Dy() {
		for _, v := range grayRow(gray, y) {
			hist[v]++
		}
	}
	stats := otsuStats(hist)
	delta := stats.whiteMean - stats.blackMean
	if stats.eta < 0.80 || stats.whiteMean < 170 || stats.blackMean > 110 || delta < 80 ||
		stats.blackFraction < minBilevelBlackFraction || stats.blackFraction > 0.35 {
		return stats, "histogram"
	}
	low, high := stats.blackMean+0.25*delta, stats.whiteMean-0.25*delta
	var middle int
	for v, n := range hist {
		if low < float64(v) && float64(v) < high {
			middle += n
		}
	}
	if float64(middle) > 0.08*float64(gray.Rect.Dx()*gray.Rect.Dy()) {
		return stats, "midtones"
	}
	if reason := scanTileGuards(gray, low, high, false); reason != "" {
		return stats, reason
	}
	// The tile-mean guard can miss textured ink on light gray paper just
	// above its 225 cutoff. Use the same ten-level paper tolerance as
	// binarization, and check local variation inside the ink, away from edges.
	if stats.whiteMean-10 <= 225 && hasTexturedInk(gray, stats.threshold) {
		return stats, "textured ink"
	}
	return stats, ""
}

func hasTexturedInk(gray *image.Gray, threshold int) bool {
	var blocks, variation int64
	for y := 1; y < gray.Rect.Dy(); y++ {
		prev, row := grayRow(gray, y-1), grayRow(gray, y)
		for x := 1; x < len(row); x++ {
			if int(max(prev[x-1], prev[x], row[x-1], row[x])) > threshold {
				continue
			}
			v := int(row[x])
			dx, dy := v-int(row[x-1]), v-int(prev[x])
			blocks++
			variation += int64(max(dx, -dx) + max(dy, -dy))
		}
	}
	// Changes exceeding 16 gray levels per neighboring pair throughout the
	// ink interiors indicate texture that a single black fill would erase.
	return blocks >= 64 && variation > 2*16*blocks
}

// A run counts signed steps between adjacent tile means. Five steps span six tiles.
func gradientSteps(steps int, delta float64) int {
	switch {
	case delta >= 4 && delta <= 24:
		return max(0, steps) + 1
	case delta <= -4 && delta >= -24:
		return min(0, steps) - 1
	default:
		return 0
	}
}

const uniformTileVariance = 10 * 10

func isUniformMidtone(mean, variance float64) bool {
	return variance < uniformTileVariance && mean >= 60 && mean <= 225
}

// scanTileGuards uses luminance counts for the supplied midtone interval. On
// color scans, only textured midtone tiles count as photographs.
func scanTileGuards(gray *image.Gray, low, high float64, colorScan bool) string {
	const side = 32
	w, h := gray.Rect.Dx(), gray.Rect.Dy()
	cols := (w + side - 1) / side
	above := make([]float64, cols)
	vertical := make([]int, cols)
	var tiles, shaded, photo int
	for y := 0; y < h; y += side {
		var left float64
		var horizontal int
		for x := 0; x < w; x += side {
			xEnd, yEnd := min(w, x+side), min(h, y+side)
			var sum, sq, mid int
			for yy := y; yy < yEnd; yy++ {
				for _, v := range grayRow(gray, yy)[x:xEnd] {
					n := int(v)
					sum += n
					sq += n * n
					if low < float64(n) && float64(n) < high {
						mid++
					}
				}
			}
			n := float64((xEnd - x) * (yEnd - y))
			mean := float64(sum) / n
			variance := float64(sq)/n - mean*mean
			tiles++
			if colorScan {
				if variance > 25*25 && float64(mid) > 0.4*n {
					photo++
				}
			} else {
				if isUniformMidtone(mean, variance) {
					shaded++
				}
				if float64(mid) > 0.30*n {
					photo++
				}
			}
			col := x / side
			if x > 0 {
				horizontal = gradientSteps(horizontal, mean-left)
			}
			if y > 0 {
				vertical[col] = gradientSteps(vertical[col], mean-above[col])
			}
			if horizontal >= 5 || horizontal <= -5 || vertical[col] >= 5 || vertical[col] <= -5 {
				return "gradient"
			}
			left, above[col] = mean, mean
		}
	}
	if float64(shaded) > 0.02*float64(tiles) {
		return "shaded"
	}
	photoFraction := 0.03
	if colorScan {
		photoFraction = 0.04
	}
	if float64(photo) > photoFraction*float64(tiles) {
		return "photo"
	}
	return ""
}

func scanMaskDimensions(w, h int, srcDPI float64) (int, int, float64) {
	return scanMaskDimensionsWithMaxDPI(w, h, srcDPI, 300)
}

func scanMaskDimensionsWithMaxDPI(w, h int, srcDPI, maxDPI float64) (int, int, float64) {
	if maxDPI <= 0 {
		maxDPI = 300
	}
	if srcDPI <= maxDPI {
		return w, h, srcDPI
	}
	scale := maxDPI / srcDPI
	return max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale))), maxDPI
}

// maskMaxDPIForPass selects the 1-bit mask DPI cap for MRC and bilevel G4.
// For 5MB 품의용 targets, high passes preserve 300 DPI, mid/low passes step to the
// 200 DPI default floor, and only extreme overflow passes (<=75 DPI) allow 150 DPI.
func maskMaxDPIForPass(targetBytes int64, passDPI int) float64 {
	if targetBytes > 0 && targetBytes <= TargetPoomuiBytes {
		switch {
		case passDPI > 0 && passDPI <= 75:
			return 150
		case passDPI > 0 && passDPI <= 120:
			return 200
		default:
			return 300
		}
	}
	if passDPI > 0 && passDPI <= 95 {
		return 200
	}
	return 300
}

func tileLuminance(gray *image.Gray, tile image.Rectangle) (mean, variance float64) {
	var sum, sq int64
	for y := tile.Min.Y; y < tile.Max.Y; y++ {
		for _, v := range grayRow(gray, y)[tile.Min.X:tile.Max.X] {
			sum += int64(v)
			sq += int64(v) * int64(v)
		}
	}
	n := float64(tile.Dx() * tile.Dy())
	mean = float64(sum) / n
	return mean, float64(sq)/n - mean*mean
}

// Fine connected strokes can blend into gray without any isolated source
// dots. Check complete cells so a thin antialiased edge cannot veto a page.
func hasNewShadedTile(src, scaled *image.Gray) bool {
	const side = 16
	w, h := scaled.Rect.Dx(), scaled.Rect.Dy()
	sourcePoint := func(p image.Point) image.Point {
		return image.Pt(
			int(int64(p.X)*int64(src.Rect.Dx())/int64(w)),
			int(int64(p.Y)*int64(src.Rect.Dy())/int64(h)),
		)
	}
	for y := 0; y+side <= h; y += side {
		for x := 0; x+side <= w; x += side {
			tile := image.Rect(x, y, x+side, y+side)
			if !isUniformMidtone(tileLuminance(scaled, tile)) {
				continue
			}
			// A tile already uniform in the source is covered by classifyBilevel.
			footprint := image.Rectangle{Min: sourcePoint(tile.Min), Max: sourcePoint(tile.Max)}
			if _, variance := tileLuminance(src, footprint); variance >= uniformTileVariance {
				return true
			}
		}
	}
	return false
}

func prepareBilevel(gray *image.Gray, srcDPI float64) bilevelCache {
	return prepareBilevelWithMaxDPI(gray, srcDPI, 300)
}

func prepareBilevelWithMaxDPI(gray *image.Gray, srcDPI, maxMaskDPI float64) bilevelCache {
	stats, reason := classifyBilevel(gray)
	if reason != "" {
		return bilevelCache{tried: true, lastMaskDPI: maxMaskDPI, reason: reason}
	}
	w, h, dpi := scanMaskDimensionsWithMaxDPI(gray.Rect.Dx(), gray.Rect.Dy(), srcDPI, maxMaskDPI)
	if w != gray.Rect.Dx() || h != gray.Rect.Dy() {
		if hasSourceHalftone(gray, stats) {
			return bilevelCache{tried: true, lastMaskDPI: maxMaskDPI, reason: "halftone"}
		}
		scaled := resampleGray(gray, w, h, kernelCatmullRom)
		if hasNewShadedTile(gray, scaled) {
			return bilevelCache{tried: true, lastMaskDPI: maxMaskDPI, reason: "shaded"}
		}
		gray = scaled
	}
	bits, before, after, localHalftone := sauvolaWithInkCounts(gray, dpi, stats)
	// Isolated dots can carry printed tone even on a page with plenty of text.
	if localHalftone || before-after > before/10 || float64(after) < minBilevelBlackFraction*float64(w*h) {
		return bilevelCache{tried: true, lastMaskDPI: maxMaskDPI, reason: "halftone"}
	}
	return bilevelCache{tried: true, ok: true, lastMaskDPI: maxMaskDPI, w: w, h: h, g4: encodeG4(bits, w, h, (w+7)/8)}
}

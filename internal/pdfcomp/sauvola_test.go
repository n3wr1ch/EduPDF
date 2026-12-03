package pdfcomp

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"math/rand"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

func testBitIsWhite(bits []byte, w, x, y int) bool {
	return bits[y*((w+7)/8)+x/8]&(0x80>>uint(x%8)) != 0
}

func TestHasLocalHalftoneBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name            string
		before, removed uint16
		want            bool
	}{
		{"31_isolated", 31, 31, false},
		{"32_isolated", 32, 32, true},
		{"below_half", 65, 32, false},
		{"exactly_half", 64, 32, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Spread the ink across both rows of tile columns 1 and 2.
			// The first window (columns 0 and 1) has only 16 isolated dots.
			eightDots := inkTileLoss{before: 8, removed: 8}
			above := []inkTileLoss{{}, eightDots, eightDots}
			row := []inkTileLoss{{}, eightDots, {before: tc.before - 24, removed: tc.removed - 24}}
			if got := hasLocalHalftone(above, row); got != tc.want {
				t.Fatalf("%d of %d ink pixels isolated: got %t, want %t", tc.removed, tc.before, got, tc.want)
			}
		})
	}
}

// Reference implementation keeps the complete two-dimensional integral images
// and a separate uncompressed ink plane, including during speck removal.
func referenceSauvola(img *image.Gray, win int, stats grayStats) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	stride := w + 1
	sum, sq := make([]int64, stride*(h+1)), make([]int64, stride*(h+1))
	for y := range h {
		for x := range w {
			v := int64(img.GrayAt(b.Min.X+x, b.Min.Y+y).Y)
			i := (y+1)*stride + x + 1
			sum[i] = v + sum[i-1] + sum[i-stride] - sum[i-stride-1]
			sq[i] = v*v + sq[i-1] + sq[i-stride] - sq[i-stride-1]
		}
	}
	rectSum := func(prefix []int64, l, t, r, b int) float64 {
		return float64(prefix[b*stride+r] - prefix[t*stride+r] - prefix[b*stride+l] + prefix[t*stride+l])
	}
	ink := make([]bool, w*h)
	for y := range h {
		for x := range w {
			l, r := max(0, x-win/2), min(w, x+win/2+1)
			t, bottom := max(0, y-win/2), min(h, y+win/2+1)
			n := float64((r - l) * (bottom - t))
			m := rectSum(sum, l, t, r, bottom) / n
			s := math.Sqrt(max(0, rectSum(sq, l, t, r, bottom)/n-m*m))
			threshold := m * (1 + 0.30*(s/128-1))
			if s < 12 {
				threshold = float64(stats.threshold)
			}
			v := float64(img.GrayAt(b.Min.X+x, b.Min.Y+y).Y)
			ink[y*w+x] = v < stats.whiteMean-10 && v <= threshold
		}
	}
	packed := make([]byte, ((w+7)/8)*h)
	for y := range h {
		for x := range w {
			hasNeighbor := false
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					nx, ny := x+dx, y+dy
					if (dx != 0 || dy != 0) && nx >= 0 && nx < w && ny >= 0 && ny < h && ink[ny*w+nx] {
						hasNeighbor = true
					}
				}
			}
			if !ink[y*w+x] || !hasNeighbor {
				packed[y*((w+7)/8)+x/8] |= 0x80 >> uint(x%8)
			}
		}
	}
	return packed
}

func TestSauvolaMatchesIntegralReference(t *testing.T) {
	parent := image.NewGray(image.Rect(-4, 3, 84, 83))
	rng := rand.New(rand.NewSource(1729))
	for i := range parent.Pix {
		parent.Pix[i] = uint8(rng.Intn(256))
	}
	stats := grayStats{threshold: 110, whiteMean: 243}
	for _, rect := range []image.Rectangle{image.Rect(7, 8, 74, 61), image.Rect(9, 11, 15, 15), image.Rect(-4, 7, 7, 8)} {
		t.Run(rect.String(), func(t *testing.T) {
			src := parent.SubImage(rect).(*image.Gray)
			for _, tc := range []struct {
				dpi float64
				win int
			}{{150, 15}, {200, 17}, {300, 25}, {700, 51}} {
				got := sauvola(src, tc.dpi, stats)
				want := referenceSauvola(src, tc.win, stats)
				if !bytes.Equal(got, want) {
					t.Fatalf("%.0f DPI: packed bitmap differs: got %x, want %x", tc.dpi, got, want)
				}
			}
		})
	}
}

func TestSauvolaWidePrefixAndClippedWindows(t *testing.T) {
	const w, h = 65535, 51
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Pix[y*img.Stride+x] = uint8(88 + (3*x/5+19*y/7)%165)
		}
	}
	stats := grayStats{threshold: 139, whiteMean: 250}
	got := sauvola(img, 700, stats)
	// Reference strips include a full window radius plus a neighbor for
	// speck removal. Check both document edges and positions beyond 2^32
	// in the squared-sample prefix, without allocating a full-page oracle.
	const halo = 26
	for _, x0 := range []int{0, 3299, 44137, w - 70} {
		strip := img.SubImage(image.Rect(max(0, x0-halo), 0, min(w, x0+70+halo), h)).(*image.Gray)
		want := referenceSauvola(strip, 51, stats)
		for y := range h {
			for x := x0; x < x0+70; x++ {
				if testBitIsWhite(got, w, x, y) != testBitIsWhite(want, strip.Rect.Dx(), x-strip.Rect.Min.X, y) {
					t.Fatalf("wide scan differs at (%d,%d)", x, y)
				}
			}
		}
	}
}

func TestSauvolaUniformGrayAndSpecks(t *testing.T) {
	const w, h = 84, 56
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 128
	}
	stats, _ := classifyBilevel(img)
	bits := sauvola(img, 300, stats)
	first := testBitIsWhite(bits, w, 0, 0)
	for y := range h {
		for x := range w {
			if testBitIsWhite(bits, w, x, y) != first {
				t.Fatalf("uniform gray acquired a speck at (%d,%d)", x, y)
			}
		}
	}
	for i := range img.Pix {
		img.Pix[i] = 245
	}
	img.Pix[0] = 0 // Isolated in the corner.
	for y := 16; y < 43; y++ {
		for x := 24; x < 58; x++ {
			img.Pix[y*w+x] = 25
		}
	}
	img.Pix[30*w+40] = 245 // A white hole in a broad dark region.
	bits = sauvola(img, 300, grayStats{threshold: 50, whiteMean: 245})
	for y := range h {
		for x := range w {
			wantWhite := !(x >= 24 && x < 58 && y >= 16 && y < 43) || (x == 40 && y == 30)
			if testBitIsWhite(bits, w, x, y) != wantWhite {
				t.Fatalf("speck, hole or solid region mismatch at (%d,%d)", x, y)
			}
		}
	}
}

// Render regular printed glyphs at two pixels per font pixel. The separately
// retained ink mask is the ground truth before exposure and scanner noise.
func syntheticBilevelScan(noisy bool) (*image.Gray, []bool) {
	const w, h = 640, 448
	glyph := image.NewGray(image.Rect(0, 0, 16, 16))
	d := font.Drawer{Dst: glyph, Src: image.White, Face: basicfont.Face7x13, Dot: fixed.P(1, 13)}
	d.DrawString("H2")
	img := image.NewGray(image.Rect(0, 0, w, h))
	ink := make([]bool, w*h)
	rng := rand.New(rand.NewSource(897))
	for y := range h {
		for x := range w {
			i := y*w + x
			ink[i] = glyph.GrayAt((x/2)%16, (y/2)%16).Y != 0
			value := 240.0
			if ink[i] {
				value = 27
			}
			if noisy {
				value += 60*float64(x)/float64(w-1) - 30 + rng.NormFloat64()*8
			}
			img.Pix[i] = uint8(min(255, max(0, math.Round(value))))
		}
	}
	return img, ink
}

func TestSauvolaNoisyScanRecall(t *testing.T) {
	img, ink := syntheticBilevelScan(true)
	stats, reason := classifyBilevel(img)
	if reason != "" {
		t.Fatalf("document rejected: %s", reason)
	}
	bits := sauvola(img, 300, stats)
	var tp, fp, positives int
	for i, expected := range ink {
		black := !testBitIsWhite(bits, img.Rect.Dx(), i%img.Stride, i/img.Stride)
		if expected {
			positives++
			if black {
				tp++
			}
		} else if black {
			fp++
		}
	}
	recall := float64(tp) / float64(positives)
	falsePositive := float64(fp) / float64(len(ink)-positives)
	t.Logf("ink recall %.5f, background false-positive rate %.5f", recall, falsePositive)
	if recall < 0.98 || falsePositive > 0.001 {
		t.Fatalf("recall %.5f or false-positive rate %.5f outside document limits", recall, falsePositive)
	}
}

func TestScanMaskResolution(t *testing.T) {
	for _, tc := range []struct {
		dpi          float64
		wantW, wantH int
		wantDPI      float64
	}{
		{200, 1601, 1000, 200}, {299, 1601, 1000, 299}, {300, 1601, 1000, 300}, {600, 801, 500, 300},
	} {
		t.Run(fmt.Sprint(tc.dpi), func(t *testing.T) {
			w, h, dpi := scanMaskDimensions(1601, 1000, tc.dpi)
			if w != tc.wantW || h != tc.wantH || dpi != tc.wantDPI {
				t.Fatalf("got %dx%d at %.2f DPI, want %dx%d at %.2f", w, h, dpi, tc.wantW, tc.wantH, tc.wantDPI)
			}
		})
	}
}

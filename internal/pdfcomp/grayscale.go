package pdfcomp

import (
	"image"
	"image/color"
)

const (
	// Protect strong color differences during grayscale conversion and MRC separation.
	strongChromaThreshold = 28
	mildChromaThreshold   = 14
	// Strongly colored pixels in a 32×32 block that mark an outlined seal.
	strongClusterLimit = 24
	// Mildly colored pixels of one hue direction in a 32×32 block. Any patch of
	// at least 16×16 such pixels reaches it at every tile alignment.
	mildClusterLimit = 256
)

type tileColorCounts struct {
	strong int
	hue    [6]int // mild pixels (strong included) per hue sextant
}

type colorTiles map[uint64]*tileColorCounts

func (tiles colorTiles) countHue(x, y int, r, g, b uint8) *tileColorCounts {
	key := tileKey(x>>4, y>>4)
	t := tiles[key]
	if t == nil {
		t = &tileColorCounts{}
		tiles[key] = t
	}
	t.hue[hueSextant(r, g, b)]++
	return t
}

// Inspect the full-resolution image so downsampling cannot hide a small seal.
func convertIfVisuallyGrayscale(img image.Image) (image.Image, bool) {
	if _, ok := img.(*image.Gray); ok {
		return img, true
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return img, false
	}
	pixels := bounds.Dx() * bounds.Dy()
	strongLimit := min(256, max(16, pixels/5000))
	mildLimit := pixels / 200
	rgbAt := grayscaleRGBReader(img)
	strong, mild := 0, 0
	tiles := make(colorTiles)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b := rgbAt(x, y)
			chroma := max(r, g, b) - min(r, g, b)
			if chroma > mildChromaThreshold {
				mild++
				t := tiles.countHue(x-bounds.Min.X, y-bounds.Min.Y, r, g, b)
				if chroma > strongChromaThreshold {
					strong++
					t.strong++
				}
				if strong > strongLimit || mild > mildLimit {
					return img, false
				}
			}
		}
	}
	for key := range tiles {
		if tiles.denseColorBlock(key) {
			return img, false
		}
	}

	// Allocate a gray plane only after the image passes both color limits.
	return toGrayscaleImage(img), true
}

func toGrayscaleImage(img image.Image) *image.Gray {
	if gray, ok := img.(*image.Gray); ok {
		return gray
	}
	bounds := img.Bounds()
	rgbAt := grayscaleRGBReader(img)
	gray := image.NewGray(bounds)
	i := 0
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b := rgbAt(x, y)
			gray.Pix[i] = uint8((19595*uint32(r) + 38470*uint32(g) + 7471*uint32(b) + 32768) >> 16)
			i++
		}
	}
	return gray
}

func tileKey(tx, ty int) uint64 {
	return uint64(uint32(tx))<<32 | uint64(uint32(ty))
}

// hueSextant splits hues into six 60° sectors in cyclic order, so neighboring
// indexes (mod 6) are neighboring hues.
func hueSextant(r, g, b uint8) int {
	switch {
	case r >= g && g >= b:
		return 0 // red → yellow
	case g > r && r >= b:
		return 1 // yellow → green
	case g >= b && b > r:
		return 2 // green → cyan
	case b > g && g > r:
		return 3 // cyan → blue
	case b > r && r >= g:
		return 4 // blue → magenta
	default:
		return 5 // magenta → red (r >= b > g)
	}
}

// A tile belongs to a dense block if any 2×2 neighborhood containing it
// reaches the strong-color limit or the limit for two adjacent hue sextants.
func (tiles colorTiles) denseColorBlock(key uint64) bool {
	tx, ty := int(key>>32), int(uint32(key))
	for y := max(0, ty-1); y <= ty; y++ {
		for x := max(0, tx-1); x <= tx; x++ {
			var sum tileColorCounts
			for _, k := range [4]uint64{tileKey(x, y), tileKey(x+1, y), tileKey(x, y+1), tileKey(x+1, y+1)} {
				if t := tiles[k]; t != nil {
					sum.strong += t.strong
					for s := range sum.hue {
						sum.hue[s] += t.hue[s]
					}
				}
			}
			if sum.strong >= strongClusterLimit {
				return true
			}
			for s := range 6 {
				if sum.hue[s]+sum.hue[(s+1)%6] >= mildClusterLimit {
					return true
				}
			}
		}
	}
	return false
}

// All paths use the premultiplied RGB components of every pixel, as in Color.RGBA.
func grayscaleRGBReader(img image.Image) func(x, y int) (r, g, b uint8) {
	switch src := img.(type) {
	case *image.RGBA:
		return func(x, y int) (uint8, uint8, uint8) {
			p := src.RGBAAt(x, y)
			return p.R, p.G, p.B
		}
	case *image.NRGBA:
		return func(x, y int) (uint8, uint8, uint8) {
			p := src.NRGBAAt(x, y)
			if p.A == 255 {
				return p.R, p.G, p.B
			}
			r, g, b, _ := p.RGBA()
			return uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)
		}
	case *image.YCbCr:
		return func(x, y int) (uint8, uint8, uint8) {
			p := src.YCbCrAt(x, y)
			return color.YCbCrToRGB(p.Y, p.Cb, p.Cr)
		}
	default:
		return func(x, y int) (uint8, uint8, uint8) {
			r, g, b, _ := src.At(x, y).RGBA()
			return uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)
		}
	}
}

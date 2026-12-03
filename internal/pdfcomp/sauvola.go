package pdfcomp

import (
	"image"
	"math"
)

func sauvola(gray *image.Gray, dpi float64, stats grayStats) []byte {
	bitmap, _, _, _ := sauvolaWithInkCounts(gray, dpi, stats)
	return bitmap
}

// Each row is packed MSB first with 1 for white. Only column sums for
// the current vertical window and one row of prefix sums are kept.
func sauvolaWithInkCounts(gray *image.Gray, dpi float64, stats grayStats) ([]byte, int, int, bool) {
	w, h := gray.Rect.Dx(), gray.Rect.Dy()
	stride := (w + 7) / 8
	bitmap := make([]byte, stride*h)
	win := min(51, max(15, int(math.Round(dpi*0.08))|1))
	radius := win / 2
	colSum, colSq := make([]uint32, w), make([]uint32, w)
	sum, sq := make([]uint64, w+1), make([]uint64, w+1)

	addRow := func(y int) {
		for x, pixel := range grayRow(gray, y) {
			v := uint32(pixel)
			colSum[x] += v
			colSq[x] += v * v
		}
	}
	for y := 0; y < min(h, radius); y++ {
		addRow(y)
	}
	for y := range h {
		if y+radius < h {
			addRow(y + radius)
		}
		if leaving := y - radius - 1; leaving >= 0 {
			for x, pixel := range grayRow(gray, leaving) {
				v := uint32(pixel)
				colSum[x] -= v
				colSq[x] -= v * v
			}
		}
		rows := min(h, y+radius+1) - max(0, y-radius)
		for x := range w {
			sum[x+1] = sum[x] + uint64(colSum[x])
			sq[x+1] = sq[x] + uint64(colSq[x])
		}
		for x, pixel := range grayRow(gray, y) {
			v := float64(pixel)
			white := v >= stats.whiteMean-10
			if !white {
				x0, x1 := max(0, x-radius), min(w, x+radius+1)
				n := float64(rows * (x1 - x0))
				mean := float64(sum[x1]-sum[x0]) / n
				variance := max(0, float64(sq[x1]-sq[x0])/n-mean*mean)
				threshold := float64(stats.threshold)
				if variance >= 12*12 {
					threshold = mean * (1 + 0.30*(math.Sqrt(variance)/128-1))
				}
				white = v > threshold
			}
			if white {
				bitmap[y*stride+x/8] |= 0x80 >> uint(x&7)
			}
		}
	}
	before, after, localHalftone := removeIsolatedBlack(bitmap, w, h)
	return bitmap, before, after, localHalftone
}

type inkTileLoss struct{ before, removed uint16 }

// Check every adjacent pair of columns across two tile rows, sliding 16 px at a time.
func hasLocalHalftone(above, row []inkTileLoss) bool {
	for x := 1; x < len(row); x++ {
		a, b := above[x-1], above[x]
		c, d := row[x-1], row[x]
		blockBefore := a.before + b.before + c.before + d.before
		blockRemoved := a.removed + b.removed + c.removed + d.removed
		if blockRemoved >= 32 && blockRemoved*2 >= blockBefore {
			return true
		}
	}
	return false
}

func removeIsolatedBlack(bits []byte, w, h int) (before, after int, localHalftone bool) {
	stride := (w + 7) / 8
	isBlack := func(x, y int) bool { return bits[y*stride+x/8]&(0x80>>uint(x&7)) == 0 }
	whiten := func(x, y int) { bits[y*stride+x/8] |= 0x80 >> uint(x&7) }
	return scanIsolatedBlack(w, h, isBlack, whiten)
}

// Scan the original dots before resampling blends them into gray. Use the
// uniform-window Otsu and paper cutoffs without allocating a source bitmap.
func hasSourceHalftone(gray *image.Gray, stats grayStats) bool {
	var dark [256]bool
	for v := range dark {
		dark[v] = v <= stats.threshold && float64(v) < stats.whiteMean-10
	}
	isBlack := func(x, y int) bool { return dark[gray.Pix[y*gray.Stride+x]] }
	_, _, found := scanIsolatedBlack(gray.Rect.Dx(), gray.Rect.Dy(), isBlack, nil)
	return found
}

// With no whitening callback, stop at the first halftone block. Otherwise
// remove isolated pixels in place: none has a black neighbor that could change.
func scanIsolatedBlack(w, h int, isBlack func(x, y int) bool, whiten func(x, y int)) (before, after int, localHalftone bool) {
	const tileSize = 16
	cols := (w + tileSize - 1) / tileSize
	above, row := make([]inkTileLoss, cols), make([]inkTileLoss, cols)
	for y := range h {
		for x := range w {
			if !isBlack(x, y) {
				continue
			}
			before++
			row[x/tileSize].before++
			neighbor := false
			for yy := max(0, y-1); !neighbor && yy <= min(h-1, y+1); yy++ {
				for xx := max(0, x-1); xx <= min(w-1, x+1); xx++ {
					if (xx != x || yy != y) && isBlack(xx, yy) {
						neighbor = true
						break
					}
				}
			}
			if neighbor {
				after++
			} else {
				if whiten != nil {
					whiten(x, y)
				}
				row[x/tileSize].removed++
			}
		}
		if (y+1)%tileSize == 0 || y+1 == h {
			if y >= tileSize && !localHalftone {
				localHalftone = hasLocalHalftone(above, row)
				if localHalftone && whiten == nil {
					return before, after, true
				}
			}
			above, row = row, above
			clear(row)
		}
	}
	return before, after, localHalftone
}

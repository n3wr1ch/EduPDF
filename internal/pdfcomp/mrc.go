package pdfcomp

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"sort"
	"sync/atomic"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	xdraw "golang.org/x/image/draw"
)

const mrcFormOverhead = 320
const mrcPaperLuma = 180

type mrcStats struct {
	gray         grayStats
	mildInkTiles map[uint64]bool
}

func (s mrcStats) protectedColor(x, y int, chroma, luma uint8) bool {
	return chroma > strongChromaThreshold ||
		chroma > mildChromaThreshold && luma < mrcPaperLuma && s.mildInkTiles[tileKey(x>>4, y>>4)]
}

type mrcSealPatch struct {
	x, y, w, h     int
	srcW, srcH     int
	patchW, patchH int
	jpeg           []byte
}

type mrcCache struct {
	tried, ok            bool
	qualified            bool
	stats                mrcStats
	baseBgDPI            float64
	lastMaskDPI          float64
	lastBgFactor         int
	failedTiers          uint8
	factor, maskW, maskH int
	maskG4               []byte
	bg                   *image.RGBA
	sealROIs             []image.Rectangle
	sealCrops            []*image.RGBA
	lastBgQ              int
	lastBgW, lastBgH     int
	lastBgJPEG           []byte
	lastPatchQ           int
	lastSealPatches      []mrcSealPatch
}

// Track the context of each reference. The same indirect dictionary can be
// reached as both an XObject name dictionary and as an ordinary dictionary.
func collectImageXObjectOnlyRefs(ctx *model.Context) map[int]bool {
	type role uint8
	const (
		ordinary role = iota
		resources
		xobjects
		xobjectValue
	)
	type reference struct {
		nr  int
		use role
	}
	only := make(map[int]bool)
	seen := make(map[reference]bool)
	reached := make(map[int]bool)
	var queue []reference
	valid := true
	var walk func(types.Object, role)
	walk = func(obj types.Object, use role) {
		switch v := obj.(type) {
		case types.IndirectRef:
			n := int(v.ObjectNumber)
			// A prohibited use wins even if a permitted use is discovered later.
			if allowed, known := only[n]; !known || allowed {
				only[n] = use == xobjectValue
			}
			if use == xobjectValue {
				use = ordinary
			}
			ref := reference{n, use}
			if !seen[ref] {
				seen[ref], reached[n] = true, true
				queue = append(queue, ref)
			}
		case types.Dict:
			for key, child := range v {
				childUse := ordinary
				switch {
				case use == xobjects:
					childUse = xobjectValue
				case key == "Resources":
					childUse = resources
				case use == resources && key == "XObject":
					childUse = xobjects
				}
				walk(child, childUse)
			}
		case types.Array:
			for _, child := range v {
				walk(child, ordinary)
			}
		case types.StreamDict:
			walk(v.Dict, ordinary)
		case types.ObjectStreamDict:
			walk(v.Dict, ordinary)
		case types.XRefStreamDict:
			walk(v.Dict, ordinary)
		}
	}
	drain := func() {
		for len(queue) > 0 && valid {
			ref := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			entry := ctx.Table[ref.nr]
			if entry == nil || entry.Free {
				continue
			}
			obj := entry.Object
			if _, lazy := obj.(types.LazyObjectStreamObject); lazy {
				var err error
				obj, err = ctx.Dereference(*types.NewIndirectRef(ref.nr, *entry.Generation))
				if err != nil {
					valid = false
					return
				}
			}
			walk(obj, ref.use)
		}
	}
	if ctx.Root != nil {
		walk(*ctx.Root, ordinary)
		drain()
	}
	for n, entry := range ctx.Table {
		// Include references outside the page tree (including orphan objects).
		if entry != nil && !entry.Free && !reached[n] {
			queue = append(queue, reference{n, ordinary})
			reached[n] = true
			seen[reference{n, ordinary}] = true
		}
	}
	// An orphan dictionary has no trusted resource role. Queue all of them
	// before walking any so map iteration order cannot change eligibility.
	drain()
	if !valid {
		return map[int]bool{}
	}
	return only
}

func mrcStructureEligible(job *imageJob, d types.Dict, xobjectOnly bool) bool {
	if !xobjectOnly || !job.scanResolutionEligible() || (job.colorComp != 3 && job.colorComp != 4) {
		return false
	}
	for _, key := range [...]string{"OC", "Alternates", "OPI", "Measure", "PtData", "StructParent"} {
		if d.HasEntry(key) {
			return false
		}
	}
	return true
}

func mrcFactor(w, h int, srcDPI, bgDPI float64) int {
	return max(1, int(min(math.Round(srcDPI/bgDPI), float64(max(w, h)))))
}

func (job *imageJob) mrcWorkBytes() int64 {
	weight := job.decodedBytes()
	if !job.mrcEligible || (job.mrc.tried && !job.mrc.ok) {
		return weight
	}
	f := max(2, mrcFactor(job.w, job.h, job.sourceDPI(), 150))
	return weight + 2*int64((job.w+7)/8)*int64(job.h) + 4*int64((job.w+f-1)/f)*int64((job.h+f-1)/f)
}

func (job *imageJob) parallelWorkBytes(dpi int) int64 {
	var resizeWork int64
	if w, h := resizeDimensions(job.w, job.h, job.targetLongEdge(dpi)); w != job.w || h != job.h {
		resizeWork = resamplerWorkBytes(job.w, job.h, w, h, job.isGray, job.isStrip)
	}
	// An RGB scan may become gray after decoding and take the bilevel path.
	if (enableBilevelG4 || job.mrcEligible) && job.scanResolutionEligible() {
		w, h, _ := scanMaskDimensions(job.w, job.h, job.sourceDPI())
		if w != job.w || h != job.h {
			resizeWork = max(resizeWork, resamplerWorkBytes(job.w, job.h, w, h, true, false))
		}
	}
	// Streaming separable resampling keeps only a small ring buffer of source rows
	// plus the destination image rather than a full [dstW*srcH][4]float64 scratch.
	return job.mrcWorkBytes() + resizeWork
}

func mrcLuminance(r, g, b uint8) uint8 {
	return uint8((299*int(r) + 587*int(g) + 114*int(b) + 500) / 1000)
}

func classifyMRC(img image.Image) (*image.Gray, mrcStats, float64, bool) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	luma := image.NewGray(image.Rect(0, 0, w, h))
	rgb := grayscaleRGBReader(img)
	tiles := make(colorTiles)
	for y := range h {
		for x := range w {
			r, g, b := rgb(x+bounds.Min.X, y+bounds.Min.Y)
			c := max(r, g, b) - min(r, g, b)
			l := mrcLuminance(r, g, b)
			luma.Pix[y*luma.Stride+x] = l
			// Strong colors are always protected separately. Only dark pixels
			// contribute hue counts here, so a paper tint cannot form an ink cluster.
			if c > mildChromaThreshold && l < mrcPaperLuma {
				tiles.countHue(x, y, r, g, b)
			}
		}
	}
	stats := mrcStats{mildInkTiles: make(map[uint64]bool)}
	for key := range tiles {
		if tiles.denseColorBlock(key) {
			stats.mildInkTiles[key] = true
		}
	}
	var hist [256]int
	var paper, ink, chromatic int
	for y := range h {
		for x := range w {
			r, g, b := rgb(x+bounds.Min.X, y+bounds.Min.Y)
			c := max(r, g, b) - min(r, g, b)
			l := luma.Pix[y*luma.Stride+x]
			if l >= mrcPaperLuma && c <= 20 {
				paper++
			}
			if stats.protectedColor(x, y, c, l) {
				chromatic++
				continue
			}
			hist[l]++
			if l <= 110 {
				ink++
			}
		}
	}
	stats.gray = otsuStats(hist)
	n := float64(w) * float64(h)
	chroma := float64(chromatic) / n
	ok := n > 0 && float64(paper) >= 0.55*n && float64(ink) >= 0.005*n && float64(ink) <= 0.30*n && chroma <= 0.12 &&
		stats.gray.eta >= 0.75 && scanTileGuards(luma, 60, 200, true) == ""
	return luma, stats, chroma, ok
}

func setWhiteSpan(row []byte, start, end int) {
	for start < end && start%8 != 0 {
		row[start/8] |= 0x80 >> uint(start%8)
		start++
	}
	for start+8 <= end {
		row[start/8] = 0xff
		start += 8
	}
	for start < end {
		row[start/8] |= 0x80 >> uint(start%8)
		start++
	}
}

func mrcForeground(img image.Image, luma *image.Gray, dpi float64, stats mrcStats) ([]byte, bool) {
	w, h := luma.Rect.Dx(), luma.Rect.Dy()
	bits := sauvola(luma, dpi, stats.gray)
	stride := (w + 7) / 8
	rgb, origin := grayscaleRGBReader(img), img.Bounds().Min
	// Project original colored runs onto the mask before dilation. A fine
	// seal line can lose its chroma when a 600-DPI scan is reduced to 300 DPI.
	sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
	for y := range sh {
		start := -1
		for x := 0; x <= sw; x++ {
			if x < sw {
				r, g, b := rgb(x+origin.X, y+origin.Y)
				c := max(r, g, b) - min(r, g, b)
				if stats.protectedColor(x, y, c, mrcLuminance(r, g, b)) {
					if start < 0 {
						start = x
					}
					continue
				}
			}
			if start < 0 {
				continue
			}
			lo, hi := max(0, start*w/sw-2), min(w, (x*w+sw-1)/sw+2)
			top, bottom := max(0, y*h/sh-2), min(h, ((y+1)*h+sh-1)/sh+2)
			for yy := top; yy < bottom; yy++ {
				setWhiteSpan(bits[yy*stride:(yy+1)*stride], lo, hi)
			}
			start = -1
		}
	}
	removeIsolatedBlack(bits, w, h)
	return bits, !mostlyTinyComponents(bits, w, h, int(math.Floor(dpi*0.02)))
}

type inkRun struct{ lo, hi, label int }
type inkComponent struct{ parent, top, bottom, area int }

// Count 8-connected components by merging horizontal runs on adjacent rows.
// Finalize closed components immediately, so even a page of dots needs O(W) memory.
func mostlyTinyComponents(bits []byte, w, h, maxHeight int) bool {
	stride := (w + 7) / 8
	var prev, curr []inkRun
	var comps, next []inkComponent
	root := func(label int) int {
		for comps[label].parent != label {
			comps[label].parent = comps[comps[label].parent].parent
			label = comps[label].parent
		}
		return label
	}
	var total, tiny int
	var labels []int
	for y := 0; y <= h; y++ {
		curr = curr[:0]
		p := 0
		for x := 0; y < h && x < w; {
			if bits[y*stride+x/8]&(0x80>>uint(x%8)) != 0 {
				x++
				continue
			}
			lo := x
			for x < w && bits[y*stride+x/8]&(0x80>>uint(x%8)) == 0 {
				x++
			}
			for p < len(prev) && prev[p].hi < lo {
				p++
			}
			label := len(comps)
			comps = append(comps, inkComponent{label, y, y, x - lo})
			for i := p; i < len(prev) && prev[i].lo <= x; i++ {
				id := root(prev[i].label)
				if id == label {
					continue
				}
				comps[id].parent = label
				comps[label].top = min(comps[label].top, comps[id].top)
				comps[label].area += comps[id].area
			}
			total += x - lo
			curr = append(curr, inkRun{lo, x, label})
		}
		next = next[:0]
		labels = append(labels[:0], make([]int, len(comps))...)
		for i := range comps {
			c := &comps[i]
			if c.parent != i {
				continue
			}
			if c.bottom < y {
				if c.bottom-c.top+1 <= maxHeight {
					tiny += c.area
				}
				continue
			}
			labels[i] = len(next)
			next = append(next, inkComponent{len(next), c.top, c.bottom, c.area})
		}
		for i := range curr {
			curr[i].label = labels[root(curr[i].label)]
		}
		prev, curr = curr, prev
		comps, next = next, comps
	}
	return total == 0 || float64(tiny) >= 0.30*float64(total)
}

// Exclude a 3x3 neighborhood of the stencil to remove dark antialiasing
// halos. A set bit means that this source pixel may contribute to the paper.
func backgroundSampleMask(bits []byte, w, h int) []byte {
	stride := (w + 7) / 8
	keep := make([]byte, len(bits))
	for y := range h {
		for j := range stride {
			a, b, c := byte(0xff), byte(0xff), byte(0xff)
			for yy := max(0, y-1); yy <= min(h-1, y+1); yy++ {
				row := bits[yy*stride : (yy+1)*stride]
				if j > 0 {
					a &= row[j-1]
				}
				b &= row[j]
				if j+1 < stride {
					c &= row[j+1]
				}
			}
			if j == stride-1 && w%8 != 0 {
				b |= 0xff >> uint(w%8)
			}
			keep[y*stride+j] = b & ((b >> 1) | (a << 7)) & ((b << 1) | (c >> 7))
		}
	}
	return keep
}

func mrcBackground(img image.Image, bits []byte, mw, mh, f int) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	keep := backgroundSampleMask(bits, mw, mh)
	stride := (mw + 7) / 8
	bg := image.NewRGBA(image.Rect(0, 0, (w+f-1)/f, (h+f-1)/f))
	rgb := grayscaleRGBReader(img)
	holes := false
	for by := range bg.Rect.Dy() {
		for bx := range bg.Rect.Dx() {
			var r, g, bl, n int64
			for y := by * f; y < min(h, (by+1)*f); y++ {
				row := (y * mh / h) * stride
				for x := bx * f; x < min(w, (bx+1)*f); x++ {
					mx := x * mw / w
					if keep[row+mx/8]&(0x80>>uint(mx%8)) == 0 {
						continue
					}
					rr, gg, bb := rgb(b.Min.X+x, b.Min.Y+y)
					r += int64(rr)
					g += int64(gg)
					bl += int64(bb)
					n++
				}
			}
			if n == 0 {
				holes = true
				continue
			}
			bg.SetRGBA(bx, by, color.RGBA{uint8((r + n/2) / n), uint8((g + n/2) / n), uint8((bl + n/2) / n), 255})
		}
	}
	if holes {
		fillPaperHoles(bg)
	}
	return bg
}

// Alpha marks which background samples have a color. Push known colors up a
// 2x pyramid, then pull a parent color into each still-empty child.
func fillPaperHoles(img *image.RGBA) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if w == 1 && h == 1 {
		if img.Pix[3] == 0 {
			img.SetRGBA(0, 0, color.RGBA{255, 255, 255, 255})
		}
		return
	}
	small := image.NewRGBA(image.Rect(0, 0, (w+1)/2, (h+1)/2))
	holes := false
	for y := range small.Rect.Dy() {
		for x := range small.Rect.Dx() {
			var r, g, b, n int
			for yy := 2 * y; yy < min(h, 2*y+2); yy++ {
				for xx := 2 * x; xx < min(w, 2*x+2); xx++ {
					p := img.RGBAAt(xx, yy)
					if p.A == 0 {
						continue
					}
					r += int(p.R)
					g += int(p.G)
					b += int(p.B)
					n++
				}
			}
			if n == 0 {
				holes = true
				continue
			}
			small.SetRGBA(x, y, color.RGBA{uint8((r + n/2) / n), uint8((g + n/2) / n), uint8((b + n/2) / n), 255})
		}
	}
	if holes {
		fillPaperHoles(small)
	}
	for y := range h {
		for x := range w {
			if img.Pix[img.PixOffset(x, y)+3] == 0 {
				img.SetRGBA(x, y, small.RGBAAt(x/2, y/2))
			}
		}
	}
}

func acceptMRC(payload int64, jpegLen, origRawLen int) bool {
	return payload*4 <= int64(jpegLen)*3 && payload+1024 < int64(origRawLen)
}

func mrcAcceptsForPass(payload int64, jpegLen, origRawLen int, qualified bool, dpi int) bool {
	if payload+1024 >= int64(origRawLen) {
		return false
	}
	if qualified || (dpi > 0 && dpi <= 150) {
		return payload <= int64(jpegLen)
	}
	return acceptMRC(payload, jpegLen, origRawLen)
}

const (
	sealMaxPatches       = 6
	sealMaxPatchLongEdge = 480
	sealMinChroma        = 45
	sealMinTilePixels    = 4
	sealPadPixels        = 4
	sealMergeGapPixels   = 16
	sealMinSidePixels    = 16
)

func detectSealROIs(img image.Image, stats mrcStats) []image.Rectangle {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w < sealMinSidePixels || h < sealMinSidePixels {
		return nil
	}
	txCount := (w + 15) >> 4
	tyCount := (h + 15) >> 4
	nTiles := txCount * tyCount
	counts := make([]int, nTiles)
	minX := make([]int, nTiles)
	minY := make([]int, nTiles)
	maxX := make([]int, nTiles)
	maxY := make([]int, nTiles)
	for i := range nTiles {
		minX[i], minY[i] = w, h
		maxX[i], maxY[i] = -1, -1
	}

	rgb := grayscaleRGBReader(img)
	for y := range h {
		ty := y >> 4
		for x := range w {
			r, g, b := rgb(x+bounds.Min.X, y+bounds.Min.Y)
			chroma := max(r, g, b) - min(r, g, b)
			if chroma < sealMinChroma {
				continue
			}
			luma := mrcLuminance(r, g, b)
			if !stats.protectedColor(x, y, chroma, luma) {
				continue
			}
			ti := ty*txCount + (x >> 4)
			counts[ti]++
			if x < minX[ti] {
				minX[ti] = x
			}
			if x+1 > maxX[ti] {
				maxX[ti] = x + 1
			}
			if y < minY[ti] {
				minY[ti] = y
			}
			if y+1 > maxY[ti] {
				maxY[ti] = y + 1
			}
		}
	}

	active := make([]bool, nTiles)
	for i, c := range counts {
		if c >= sealMinTilePixels {
			active[i] = true
		}
	}

	visited := make([]bool, nTiles)
	var boxes []image.Rectangle
	queue := make([]int, 0, 16)
	for start := range nTiles {
		if !active[start] || visited[start] {
			continue
		}
		visited[start] = true
		queue = append(queue[:0], start)
		box := image.Rectangle{}
		hasBox := false
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			tileRect := image.Rect(minX[cur], minY[cur], maxX[cur], maxY[cur])
			if !hasBox {
				box = tileRect
				hasBox = true
			} else {
				box = box.Union(tileRect)
			}
			cx, cy := cur%txCount, cur/txCount
			for dy := -1; dy <= 1; dy++ {
				ny := cy + dy
				if ny < 0 || ny >= tyCount {
					continue
				}
				for dx := -1; dx <= 1; dx++ {
					nx := cx + dx
					if nx < 0 || nx >= txCount {
						continue
					}
					ni := ny*txCount + nx
					if active[ni] && !visited[ni] {
						visited[ni] = true
						queue = append(queue, ni)
					}
				}
			}
		}
		if hasBox {
			padded := image.Rect(
				max(0, box.Min.X-sealPadPixels),
				max(0, box.Min.Y-sealPadPixels),
				min(w, box.Max.X+sealPadPixels),
				min(h, box.Max.Y+sealPadPixels),
			)
			if !padded.Empty() {
				boxes = append(boxes, padded)
			}
		}
	}

	// Merge overlapping or nearby boxes until convergence.
	for merged := true; merged; {
		merged = false
		for i := 0; i < len(boxes); i++ {
			for j := i + 1; j < len(boxes); j++ {
				if boxes[i].Inset(-sealMergeGapPixels).Overlaps(boxes[j]) {
					boxes[i] = boxes[i].Union(boxes[j])
					boxes = append(boxes[:j], boxes[j+1:]...)
					merged = true
					break
				}
			}
		}
	}

	pageArea := int64(w) * int64(h)
	candidates := make([]image.Rectangle, 0, len(boxes))
	for _, r := range boxes {
		rw, rh := r.Dx(), r.Dy()
		if rw < sealMinSidePixels || rh < sealMinSidePixels {
			continue
		}
		area := int64(rw) * int64(rh)
		if area*1000 > pageArea*25 {
			continue
		}
		candidates = append(candidates, r)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Min.Y != candidates[j].Min.Y {
			return candidates[i].Min.Y < candidates[j].Min.Y
		}
		return candidates[i].Min.X < candidates[j].Min.X
	})

	kept := make([]image.Rectangle, 0, min(sealMaxPatches, len(candidates)))
	var totalArea int64
	for _, r := range candidates {
		area := int64(r.Dx()) * int64(r.Dy())
		if len(kept) >= sealMaxPatches || (totalArea+area)*100 > pageArea*4 {
			continue
		}
		kept = append(kept, r)
		totalArea += area
	}
	return kept
}

func cropSealRGBA(img image.Image, roi image.Rectangle, maxLongEdge int) *image.RGBA {
	rw, rh := roi.Dx(), roi.Dy()
	cropped := image.NewRGBA(image.Rect(0, 0, rw, rh))
	srcPt := roi.Min.Add(img.Bounds().Min)
	xdraw.Draw(cropped, cropped.Rect, img, srcPt, xdraw.Src)
	longEdge := max(rw, rh)
	if maxLongEdge > 0 && longEdge > maxLongEdge {
		scale := float64(maxLongEdge) / float64(longEdge)
		sw := max(1, int(math.Round(float64(rw)*scale)))
		sh := max(1, int(math.Round(float64(rh)*scale)))
		return resampleRGBA(cropped, sw, sh, kernelCatmullRom)
	}
	return cropped
}

func (job *imageJob) encodeMRC(img image.Image, srcDPI float64, quality, jpegLen int, useDecodedCache bool) encodedImageResult {
	return job.encodeMRCForPass(img, srcDPI, passSpec{Quality: quality}, jpegLen, useDecodedCache)
}

func (job *imageJob) encodeMRCForPass(img image.Image, srcDPI float64, spec passSpec, jpegLen int, useDecodedCache bool) encodedImageResult {
	cache := &job.mrc
	if cache.tried && !cache.ok {
		return encodedImageResult{}
	}
	dpi := spec.DPI
	quality := spec.Quality
	bgQ := max(45, min(80, quality-6))
	patchQ := max(82, min(92, quality+8))
	maxMaskDPI := maskMaxDPIForPass(spec.TargetBytes, dpi)
	effMaskDPI := min(srcDPI, maxMaskDPI)
	tierBit := maskTierBit(maxMaskDPI)

	effectiveBgDPIFor := func(baseDPI, maskCap float64) float64 {
		bgDPI := baseDPI
		if bgDPI <= 0 {
			bgDPI = 100
		}
		if maskCap <= 150 && bgDPI > 75 {
			bgDPI = 75
		} else if maskCap <= 200 && dpi > 0 && dpi <= 95 && bgDPI > 100 {
			bgDPI = 100
		}
		return bgDPI
	}

	// Determine whether mask DPI tier or background downscale factor changed before reusing cache.
	wantMaskTierChange := cache.tried && effMaskDPI != cache.lastMaskDPI && (cache.failedTiers&tierBit == 0)
	var wantBgFactor int
	var bgFactorChanged bool
	if cache.tried {
		effMaskForBg := maxMaskDPI
		if cache.failedTiers&tierBit != 0 && cache.lastMaskDPI > 0 {
			effMaskForBg = cache.lastMaskDPI
		}
		wantBgFactor = max(2, mrcFactor(job.w, job.h, srcDPI, effectiveBgDPIFor(cache.baseBgDPI, effMaskForBg)))
		bgFactorChanged = wantBgFactor != cache.lastBgFactor
	}

	bgJPEG := cache.lastBgJPEG
	bgW, bgH := cache.lastBgW, cache.lastBgH
	needBgJPEG := !cache.tried || wantMaskTierChange || bgFactorChanged || cache.lastBgQ != bgQ || len(bgJPEG) == 0

	if needBgJPEG {
		// Only reuse cached bg RGBA when neither mask tier nor background factor changed.
		var bg *image.RGBA
		if cache.tried && !wantMaskTierChange && !bgFactorChanged {
			bg = cache.bg
		}
		if bg == nil {
			var luma *image.Gray
			stats := cache.stats
			first := !cache.tried
			if first {
				var chroma float64
				var ok bool
				cache.tried = true
				luma, stats, chroma, ok = classifyMRC(img)
				if !ok {
					return encodedImageResult{}
				}
				bgDPI := 100.
				if chroma >= 0.002 || len(stats.mildInkTiles) > 0 {
					bgDPI = 150
				}
				cache.baseBgDPI = bgDPI
				cache.factor = mrcFactor(job.w, job.h, srcDPI, bgDPI)
				if cache.factor < 2 {
					return encodedImageResult{}
				}
				cache.sealROIs = detectSealROIs(img, stats)
				if useDecodedCache && len(cache.sealROIs) > 0 {
					cache.sealCrops = make([]*image.RGBA, len(cache.sealROIs))
					for i, roi := range cache.sealROIs {
						cache.sealCrops[i] = cropSealRGBA(img, roi, sealMaxPatchLongEdge)
					}
				}
			}

			buildLuma := func(mw, mh int) *image.Gray {
				l := luma
				if l == nil {
					l = image.NewGray(image.Rect(0, 0, job.w, job.h))
					rgb := grayscaleRGBReader(img)
					o := img.Bounds().Min
					for y := range job.h {
						for x := range job.w {
							l.Pix[y*l.Stride+x] = mrcLuminance(rgb(x+o.X, y+o.Y))
						}
					}
				}
				if mw != job.w || mh != job.h {
					l = resampleGray(l, mw, mh, kernelCatmullRom)
				}
				return l
			}

			targetMaskCap := maxMaskDPI
			if !first && !wantMaskTierChange && cache.lastMaskDPI > 0 {
				targetMaskCap = cache.lastMaskDPI
			}
			mw, mh, maskDPI := scanMaskDimensionsWithMaxDPI(job.w, job.h, srcDPI, targetMaskCap)
			mask, ok := mrcForeground(img, buildLuma(mw, mh), maskDPI, stats)
			if !ok {
				if first {
					return encodedImageResult{}
				}
				// Transactional fallback: preserve previous valid tier when a lower tier fails.
				if wantMaskTierChange {
					cache.failedTiers |= tierBit
				}
				if !cache.ok {
					return encodedImageResult{}
				}
				prevMaskCap := cache.lastMaskDPI
				prevFactor := max(2, mrcFactor(job.w, job.h, srcDPI, effectiveBgDPIFor(cache.baseBgDPI, prevMaskCap)))
				if cache.bg != nil && cache.lastBgFactor == prevFactor {
					bg = cache.bg
				} else if cache.lastBgQ == bgQ && cache.lastBgFactor == prevFactor && len(cache.lastBgJPEG) > 0 {
					bgJPEG = cache.lastBgJPEG
					bgW, bgH = cache.lastBgW, cache.lastBgH
					goto sealsStage
				} else {
					pmw, pmh, pMaskDPI := scanMaskDimensionsWithMaxDPI(job.w, job.h, srcDPI, prevMaskCap)
					pMask, pok := mrcForeground(img, buildLuma(pmw, pmh), pMaskDPI, stats)
					if !pok {
						return encodedImageResult{}
					}
					bg = mrcBackground(img, pMask, pmw, pmh, prevFactor)
					if useDecodedCache {
						cache.bg = bg
					}
					cache.lastBgFactor = prevFactor
				}
			} else {
				factor := max(2, mrcFactor(job.w, job.h, srcDPI, effectiveBgDPIFor(cache.baseBgDPI, targetMaskCap)))
				newBg := mrcBackground(img, mask, mw, mh, factor)
				if first || wantMaskTierChange {
					cache.maskG4 = encodeG4(mask, mw, mh, (mw+7)/8)
					cache.maskW, cache.maskH, cache.ok = mw, mh, true
					cache.lastMaskDPI = maskDPI
				}
				cache.factor = factor
				cache.lastBgFactor = factor
				bg = newBg
				if useDecodedCache {
					cache.bg = bg
				} else {
					cache.bg = nil
				}
				if first {
					cache.stats = stats
				}
			}
		}
		spBgJPEG := startProf()
		if spBgJPEG.p != nil {
			spBgJPEG.p.JpegEncodeCalls.Add(1)
		}
		var err error
		bgJPEG, err = encodeJPEG(bg, bgQ)
		spBgJPEG.add(func(p *CompressProfile) *atomic.Int64 { return &p.MrcJpegNs })
		if err != nil {
			return encodedImageResult{}
		}
		bgW, bgH = bg.Rect.Dx(), bg.Rect.Dy()
		// Retain compressed bg JPEG across passes when cached or in the Q50/38/32 clamp zone.
		if useDecodedCache || bgQ == 45 {
			cache.lastBgQ = bgQ
			cache.lastBgW, cache.lastBgH = bgW, bgH
			cache.lastBgJPEG = bgJPEG
		} else {
			cache.lastBgQ = 0
			cache.lastBgJPEG = nil
		}
	}

sealsStage:
	var sealPatches []mrcSealPatch
	if len(cache.sealROIs) > 0 {
		if cache.lastPatchQ == patchQ && cache.lastSealPatches != nil {
			sealPatches = cache.lastSealPatches
		} else {
			allSealsOK := true
			sealPatches = make([]mrcSealPatch, 0, len(cache.sealROIs))
			for i, roi := range cache.sealROIs {
				var crop *image.RGBA
				if i < len(cache.sealCrops) && cache.sealCrops[i] != nil {
					crop = cache.sealCrops[i]
				} else if img != nil {
					crop = cropSealRGBA(img, roi, sealMaxPatchLongEdge)
				}
				if crop == nil {
					allSealsOK = false
					continue
				}
				spPatch := startProf()
				if spPatch.p != nil {
					spPatch.p.JpegEncodeCalls.Add(1)
				}
				patchJPEG, err := encodeJPEG444(crop, patchQ)
				spPatch.add(func(p *CompressProfile) *atomic.Int64 { return &p.MrcJpegNs })
				if err != nil {
					allSealsOK = false
					continue
				}
				sealPatches = append(sealPatches, mrcSealPatch{
					x:      roi.Min.X,
					y:      roi.Min.Y,
					w:      roi.Dx(),
					h:      roi.Dy(),
					srcW:   job.w,
					srcH:   job.h,
					patchW: crop.Rect.Dx(),
					patchH: crop.Rect.Dy(),
					jpeg:   patchJPEG,
				})
			}
			// Only cache seal patches when all ROIs encoded cleanly (transient failures retry next pass).
			if allSealsOK && (useDecodedCache || patchQ == 82) {
				cache.lastPatchQ = patchQ
				cache.lastSealPatches = sealPatches
			}
		}
	}

	if len(cache.maskG4) == 0 || len(bgJPEG) == 0 {
		return encodedImageResult{}
	}
	res := encodedImageResult{
		kind: kindMRC, changed: true,
		jpegBytes: bgJPEG, newW: bgW, newH: bgH,
		maskG4: cache.maskG4, maskW: cache.maskW, maskH: cache.maskH,
		sealPatches: sealPatches,
	}
	if !mrcAcceptsForPass(res.payloadBytes(), jpegLen, job.origRawLen, cache.qualified, dpi) {
		if len(res.sealPatches) > 0 {
			res.sealPatches = nil
			if mrcAcceptsForPass(res.payloadBytes(), jpegLen, job.origRawLen, cache.qualified, dpi) {
				cache.qualified = true
				return res
			}
		}
		return encodedImageResult{}
	}
	cache.qualified = true
	return res
}

type mrcLayerKey struct {
	bg, mask, seals [sha256.Size]byte
	w, h, mw, mh    int
}

func (r *encodedImageResult) mrcLayerKey() mrcLayerKey {
	var sealsHash [sha256.Size]byte
	if len(r.sealPatches) > 0 {
		h := sha256.New()
		var buf [36]byte
		binary.BigEndian.PutUint32(buf[0:4], uint32(len(r.sealPatches)))
		_, _ = h.Write(buf[:4])
		for _, p := range r.sealPatches {
			binary.BigEndian.PutUint32(buf[0:4], uint32(p.x))
			binary.BigEndian.PutUint32(buf[4:8], uint32(p.y))
			binary.BigEndian.PutUint32(buf[8:12], uint32(p.w))
			binary.BigEndian.PutUint32(buf[12:16], uint32(p.h))
			binary.BigEndian.PutUint32(buf[16:20], uint32(p.srcW))
			binary.BigEndian.PutUint32(buf[20:24], uint32(p.srcH))
			binary.BigEndian.PutUint32(buf[24:28], uint32(p.patchW))
			binary.BigEndian.PutUint32(buf[28:32], uint32(p.patchH))
			binary.BigEndian.PutUint32(buf[32:36], uint32(len(p.jpeg)))
			_, _ = h.Write(buf[:36])
			_, _ = h.Write(p.jpeg)
		}
		copy(sealsHash[:], h.Sum(nil))
	}
	return mrcLayerKey{
		bg: sha256.Sum256(r.jpegBytes), mask: sha256.Sum256(r.maskG4), seals: sealsHash,
		w: r.newW, h: r.newH, mw: r.maskW, mh: r.maskH,
	}
}

type mrcLayerRefs struct {
	bg, mask types.IndirectRef
	seals    []types.IndirectRef
}

func applyMRC(ctx *model.Context, objNr int, res *encodedImageResult, layers map[mrcLayerKey]mrcLayerRefs) (bool, error) {
	entry := ctx.Table[objNr]
	if entry == nil || entry.Free {
		return false, nil
	}
	if sd, ok := entry.Object.(types.StreamDict); !ok || !isImageStream(sd) {
		return false, nil
	}
	key := res.mrcLayerKey()
	refs, duplicate := layers[key]
	if !duplicate {
		bg := types.StreamDict{Dict: types.Dict{
			"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
			"Width": types.Integer(res.newW), "Height": types.Integer(res.newH),
			"ColorSpace": types.Name("DeviceRGB"), "BitsPerComponent": types.Integer(8),
			"Interpolate": types.Boolean(true),
		}}
		setEncodedStream(&bg, res.jpegBytes, "DCTDecode", nil)
		mask := types.StreamDict{Dict: types.Dict{
			"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
			"Width": types.Integer(res.maskW), "Height": types.Integer(res.maskH),
			"ImageMask": types.Boolean(true), "BitsPerComponent": types.Integer(1),
		}}
		setEncodedStream(&mask, res.maskG4, "CCITTFaxDecode", g4DecodeParms(res.maskW, res.maskH))
		bgRef, err := ctx.IndRefForNewObject(bg)
		if err != nil {
			return false, err
		}
		maskRef, err := ctx.IndRefForNewObject(mask)
		if err != nil {
			return false, err
		}
		var sealRefs []types.IndirectRef
		if len(res.sealPatches) > 0 {
			sealRefs = make([]types.IndirectRef, 0, len(res.sealPatches))
			for _, p := range res.sealPatches {
				sealSD := types.StreamDict{Dict: types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
					"Width": types.Integer(p.patchW), "Height": types.Integer(p.patchH),
					"ColorSpace": types.Name("DeviceRGB"), "BitsPerComponent": types.Integer(8),
					"Interpolate": types.Boolean(true),
				}}
				setEncodedStream(&sealSD, p.jpeg, "DCTDecode", nil)
				sRef, err := ctx.IndRefForNewObject(sealSD)
				if err != nil {
					return false, err
				}
				sealRefs = append(sealRefs, *sRef)
			}
		}
		refs = mrcLayerRefs{bg: *bgRef, mask: *maskRef, seals: sealRefs}
		layers[key] = refs
	}
	content := []byte("q 1 0 0 1 0 0 cm /B Do Q")
	xobjects := types.Dict{"B": refs.bg, "M": refs.mask}
	for i, p := range res.sealPatches {
		if i >= len(refs.seals) || p.srcW <= 0 || p.srcH <= 0 {
			continue
		}
		name := fmt.Sprintf("S%d", i)
		xobjects[name] = refs.seals[i]
		sx := float64(p.w) / float64(p.srcW)
		sy := float64(p.h) / float64(p.srcH)
		tx := float64(p.x) / float64(p.srcW)
		ty := float64(p.srcH-p.y-p.h) / float64(p.srcH)
		content = fmt.Appendf(content, " q %.6f 0 0 %.6f %.6f %.6f cm /%s Do Q", sx, sy, tx, ty, name)
	}
	content = append(content, " 0 g /M Do"...)
	size := int64(len(content))
	entry.Object = types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "FormType": types.Integer(1),
		"BBox": types.NewIntegerArray(0, 0, 1, 1), "Matrix": types.NewIntegerArray(1, 0, 0, 1, 0, 0),
		"Resources": types.Dict{"XObject": xobjects},
		// Composite the background, seal patches, and ink before applying the caller's opacity
		// or blend mode, as for the single image this form replaces.
		"Group":  types.Dict{"S": types.Name("Transparency"), "I": types.Boolean(true), "CS": types.Name("DeviceRGB")},
		"Length": types.Integer(size),
	}, Raw: content, StreamLength: &size}
	return duplicate, nil
}

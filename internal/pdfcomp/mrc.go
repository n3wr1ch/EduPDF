package pdfcomp

import (
	"crypto/sha256"
	"image"
	"image/color"
	"math"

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

type mrcCache struct {
	tried, ok            bool
	stats                mrcStats
	factor, maskW, maskH int
	maskG4               []byte
	bg                   *image.RGBA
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
	if !job.mrcEligible {
		return weight
	}
	f := max(2, mrcFactor(job.w, job.h, job.sourceDPI(), 150))
	return weight + 2*int64((job.w+7)/8)*int64(job.h) + 4*int64((job.w+f-1)/f)*int64((job.h+f-1)/f)
}

func (job *imageJob) parallelWorkBytes(dpi int) int64 {
	var scratchWidth int
	if w, h := resizeDimensions(job.w, job.h, job.targetLongEdge(dpi)); w != job.w || h != job.h {
		scratchWidth = w
	}
	// An RGB scan may become gray after decoding and take the bilevel path.
	if (enableBilevelG4 || job.mrcEligible) && job.scanResolutionEligible() {
		w, h, _ := scanMaskDimensions(job.w, job.h, job.sourceDPI())
		if w != job.w || h != job.h {
			scratchWidth = max(scratchWidth, w)
		}
	}
	// The JPEG and mask resizes run in sequence. Each x/image kernel scaler
	// uses one [4]float64 per destination column and source row.
	return job.mrcWorkBytes() + int64(scratchWidth)*int64(job.h)*32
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

func (job *imageJob) encodeMRC(img image.Image, srcDPI float64, quality, jpegLen int, useDecodedCache bool) encodedImageResult {
	cache := &job.mrc
	if cache.tried && !cache.ok {
		return encodedImageResult{}
	}
	bg := cache.bg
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
			cache.factor = mrcFactor(job.w, job.h, srcDPI, bgDPI)
			if cache.factor < 2 {
				return encodedImageResult{}
			}
		}
		mw, mh, dpi := scanMaskDimensions(job.w, job.h, srcDPI)
		if luma == nil {
			luma = image.NewGray(image.Rect(0, 0, job.w, job.h))
			rgb := grayscaleRGBReader(img)
			o := img.Bounds().Min
			for y := range job.h {
				for x := range job.w {
					luma.Pix[y*luma.Stride+x] = mrcLuminance(rgb(x+o.X, y+o.Y))
				}
			}
		}
		if mw != job.w || mh != job.h {
			scaled := image.NewGray(image.Rect(0, 0, mw, mh))
			xdraw.CatmullRom.Scale(scaled, scaled.Rect, luma, luma.Rect, xdraw.Src, nil)
			luma = scaled
		}
		mask, ok := mrcForeground(img, luma, dpi, stats)
		if !ok {
			return encodedImageResult{}
		}
		if first {
			cache.maskG4 = encodeG4(mask, mw, mh, (mw+7)/8)
			cache.maskW, cache.maskH, cache.ok = mw, mh, true
		}
		bg = mrcBackground(img, mask, mw, mh, cache.factor)
		if useDecodedCache {
			cache.bg = bg
		} else if first {
			cache.stats = stats
		}
	}
	jpeg, err := encodeJPEG(bg, max(45, min(80, quality-6)))
	if err != nil {
		return encodedImageResult{}
	}
	res := encodedImageResult{
		kind: kindMRC, changed: true,
		jpegBytes: jpeg, newW: bg.Rect.Dx(), newH: bg.Rect.Dy(),
		maskG4: cache.maskG4, maskW: cache.maskW, maskH: cache.maskH,
	}
	if !acceptMRC(res.payloadBytes(), jpegLen, job.origRawLen) {
		return encodedImageResult{}
	}
	return res
}

type mrcLayerKey struct {
	bg, mask     [sha256.Size]byte
	w, h, mw, mh int
}

func (r *encodedImageResult) mrcLayerKey() mrcLayerKey {
	return mrcLayerKey{
		bg: sha256.Sum256(r.jpegBytes), mask: sha256.Sum256(r.maskG4),
		w: r.newW, h: r.newH, mw: r.maskW, mh: r.maskH,
	}
}

type mrcLayerRefs struct{ bg, mask types.IndirectRef }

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
		refs = mrcLayerRefs{*bgRef, *maskRef}
		layers[key] = refs
	}
	content := []byte("q 1 0 0 1 0 0 cm /B Do Q 0 g /M Do")
	size := int64(len(content))
	entry.Object = types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "FormType": types.Integer(1),
		"BBox": types.NewIntegerArray(0, 0, 1, 1), "Matrix": types.NewIntegerArray(1, 0, 0, 1, 0, 0),
		"Resources": types.Dict{"XObject": types.Dict{"B": refs.bg, "M": refs.mask}},
		// Composite the background and ink before applying the caller's opacity
		// or blend mode, as for the single image this form replaces.
		"Group":  types.Dict{"S": types.Name("Transparency"), "I": types.Boolean(true), "CS": types.Name("DeviceRGB")},
		"Length": types.Integer(size),
	}, Raw: content, StreamLength: &size}
	return duplicate, nil
}

package pdfcomp

import (
	"image"
	"image/color"
	"math"
)

type resampleKernel uint8

const (
	kernelCatmullRom resampleKernel = iota
	kernelBiLinear
)

func (k resampleKernel) support() float64 {
	if k == kernelBiLinear {
		return 1
	}
	return 2
}

func (k resampleKernel) at(t float64) float64 {
	if k == kernelBiLinear {
		return 1 - t
	}
	if t < 1 {
		return ((1.5*t)-2.5)*t*t + 1
	}
	return (((-0.5*t)+2.5)*t-4)*t + 2
}

type resampleTap struct {
	coord  int32
	weight float32
}

type resampleSpan struct {
	offset int32
	count  int32
	minSrc int32
	maxSrc int32
}

type resamplePlan struct {
	spans    []resampleSpan
	taps     []resampleTap
	ringSize int
}

// buildResamplePlan mirrors golang.org/x/image/draw.newDistrib so kernel weights
// and boundary normalization match CatmullRom/BiLinear within <= 1 LSB.
func buildResamplePlan(k resampleKernel, dstLen, srcLen int) resamplePlan {
	scale := float64(srcLen) / float64(dstLen)
	support := k.support()
	halfWidth, argScale := support, 1.0
	if scale > 1 {
		halfWidth *= scale
		argScale = 1 / scale
	}

	spans := make([]resampleSpan, dstLen)
	estTaps := dstLen * max(2, int(math.Ceil(2*halfWidth))+1)
	taps := make([]resampleTap, 0, estTaps)

	for d := range dstLen {
		center := (float64(d)+0.5)*scale - 0.5
		i := int(math.Floor(center - halfWidth))
		if i < 0 {
			i = 0
		}
		j := int(math.Ceil(center + halfWidth))
		if j > srcLen {
			j = srcLen
			if j < i {
				j = i
			}
		}

		start := len(taps)
		totalWeight := 0.0
		minSrc, maxSrc := int32(srcLen), int32(-1)
		for coord := i; coord < j; coord++ {
			t := math.Abs((center - float64(coord)) * argScale)
			if t >= support {
				continue
			}
			w := k.at(t)
			if w == 0 {
				continue
			}
			totalWeight += w
			c32 := int32(coord)
			if c32 < minSrc {
				minSrc = c32
			}
			if c32 > maxSrc {
				maxSrc = c32
			}
			taps = append(taps, resampleTap{coord: c32, weight: float32(w)})
		}
		if len(taps) == start {
			// Fallback to nearest clamped pixel if numerical edge drops all taps.
			c := min(srcLen-1, max(0, int(math.Round(center))))
			c32 := int32(c)
			minSrc, maxSrc = c32, c32
			taps = append(taps, resampleTap{coord: c32, weight: 1})
			totalWeight = 1
		}
		inv := 1.0 / totalWeight
		for idx := start; idx < len(taps); idx++ {
			taps[idx].weight = float32(float64(taps[idx].weight) * inv)
		}
		spans[d] = resampleSpan{
			offset: int32(start),
			count:  int32(len(taps) - start),
			minSrc: minSrc,
			maxSrc: maxSrc,
		}
	}

	// Compute safe ring size by tracking the minimum source row needed by any
	// current or future destination row.
	ringSize := 1
	minFuture := int32(srcLen)
	for d := dstLen - 1; d >= 0; d-- {
		if spans[d].minSrc < minFuture {
			minFuture = spans[d].minSrc
		}
		if need := int(spans[d].maxSrc-minFuture) + 1; need > ringSize {
			ringSize = need
		}
	}

	return resamplePlan{spans: spans, taps: taps, ringSize: ringSize}
}

// resamplerWorkBytes estimates destination + streaming ring-buffer + filter plan memory for one resize.
func resamplerWorkBytes(srcW, srcH, dstW, dstH int, isGray, isStrip bool) int64 {
	if dstW <= 0 || dstH <= 0 || (dstW == srcW && dstH == srcH) {
		return 0
	}
	bpp := int64(4)
	chans := int64(4)
	if isGray {
		bpp = 1
		chans = 1
	}
	dstBytes := int64(dstW) * int64(dstH) * bpp
	support := 2.0
	if isStrip {
		support = 1.0
	}
	hScale := max(1.0, float64(srcW)/float64(dstW))
	vScale := max(1.0, float64(srcH)/float64(dstH))
	ringRows := int64(math.Ceil(2*support*vScale)) + 2
	ringBytes := ringRows * int64(dstW) * chans * 4
	hTaps := int64(dstW) * (int64(math.Ceil(2*support*hScale)) + 1)
	vTaps := int64(dstH) * (int64(math.Ceil(2*support*vScale)) + 1)
	planBytes := (hTaps+vTaps)*8 + int64(dstW+dstH)*16
	return dstBytes + ringBytes + planBytes
}

func clampFloatToUint8(v float32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func resampleGray(src image.Image, dstW, dstH int, k resampleKernel) *image.Gray {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewGray(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}

	hPlan := buildResamplePlan(k, dstW, srcW)
	vPlan := buildResamplePlan(k, dstH, srcH)

	ringSize := vPlan.ringSize
	ring := make([]float32, ringSize*dstW)
	graySrc, isGrayImg := src.(*image.Gray)
	var rowBuf []uint8
	if !isGrayImg {
		rowBuf = make([]uint8, srcW)
	}

	computeHRow := func(srcY int) {
		out := ring[(srcY%ringSize)*dstW:]
		var sRow []uint8
		if isGrayImg {
			off := graySrc.PixOffset(b.Min.X, b.Min.Y+srcY)
			sRow = graySrc.Pix[off : off+srcW]
		} else {
			for x := range srcW {
				r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+srcY).RGBA()
				rowBuf[x] = uint8((19595*r + 38470*g + 7471*bl + 1<<15) >> 24)
			}
			sRow = rowBuf
		}
		for dx := range dstW {
			sp := hPlan.spans[dx]
			var sum float32
			for _, tap := range hPlan.taps[sp.offset : sp.offset+sp.count] {
				sum += float32(sRow[tap.coord]) * tap.weight
			}
			out[dx] = sum
		}
	}

	lastSrcY := -1
	for dy := range dstH {
		vsp := vPlan.spans[dy]
		for lastSrcY < int(vsp.maxSrc) {
			lastSrcY++
			computeHRow(lastSrcY)
		}
		dRow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW]
		vTaps := vPlan.taps[vsp.offset : vsp.offset+vsp.count]
		for dx := range dstW {
			var sum float32
			for _, tap := range vTaps {
				sum += ring[(int(tap.coord)%ringSize)*dstW+dx] * tap.weight
			}
			dRow[dx] = clampFloatToUint8(sum)
		}
	}
	return dst
}

func resampleRGBA(src image.Image, dstW, dstH int, k resampleKernel) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}

	// Opaque *image.YCbCr (99% of decoded color JPEGs) uses a 3-channel ring buffer.
	if ycc, ok := src.(*image.YCbCr); ok {
		return resampleYCbCrToRGBA(ycc, dst, dstW, dstH, k)
	}

	hPlan := buildResamplePlan(k, dstW, srcW)
	vPlan := buildResamplePlan(k, dstH, srcH)

	ringSize := vPlan.ringSize
	rowFloats := dstW * 4
	ring := make([]float32, ringSize*rowFloats)

	rgbaSrc, isRGBA := src.(*image.RGBA)
	nrgbaSrc, isNRGBA := src.(*image.NRGBA)
	var tmpRow []float32
	if !isRGBA {
		tmpRow = make([]float32, srcW*4)
	}

	computeHRow := func(srcY int) {
		out := ring[(srcY%ringSize)*rowFloats:]
		if isRGBA {
			off := rgbaSrc.PixOffset(b.Min.X, b.Min.Y+srcY)
			sRow := rgbaSrc.Pix[off : off+srcW*4]
			for dx := range dstW {
				sp := hPlan.spans[dx]
				var sr, sg, sb, sa float32
				for _, tap := range hPlan.taps[sp.offset : sp.offset+sp.count] {
					p := int(tap.coord) * 4
					w := tap.weight
					sr += float32(sRow[p]) * w
					sg += float32(sRow[p+1]) * w
					sb += float32(sRow[p+2]) * w
					sa += float32(sRow[p+3]) * w
				}
				o := dx * 4
				out[o] = sr
				out[o+1] = sg
				out[o+2] = sb
				out[o+3] = sa
			}
			return
		}
		if isNRGBA {
			off := nrgbaSrc.PixOffset(b.Min.X, b.Min.Y+srcY)
			sRow := nrgbaSrc.Pix[off : off+srcW*4]
			for x := range srcW {
				p := x * 4
				a := sRow[p+3]
				if a == 255 {
					tmpRow[p] = float32(sRow[p])
					tmpRow[p+1] = float32(sRow[p+1])
					tmpRow[p+2] = float32(sRow[p+2])
					tmpRow[p+3] = 255
				} else if a == 0 {
					tmpRow[p], tmpRow[p+1], tmpRow[p+2], tmpRow[p+3] = 0, 0, 0, 0
				} else {
					af := float32(a) / 255.0
					tmpRow[p] = float32(sRow[p]) * af
					tmpRow[p+1] = float32(sRow[p+1]) * af
					tmpRow[p+2] = float32(sRow[p+2]) * af
					tmpRow[p+3] = float32(a)
				}
			}
		} else {
			const inv257 = 1.0 / 257.0
			for x := range srcW {
				r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+srcY).RGBA()
				p := x * 4
				tmpRow[p] = float32(r) * inv257
				tmpRow[p+1] = float32(g) * inv257
				tmpRow[p+2] = float32(bl) * inv257
				tmpRow[p+3] = float32(a) * inv257
			}
		}
		for dx := range dstW {
			sp := hPlan.spans[dx]
			var sr, sg, sb, sa float32
			for _, tap := range hPlan.taps[sp.offset : sp.offset+sp.count] {
				p := int(tap.coord) * 4
				w := tap.weight
				sr += tmpRow[p] * w
				sg += tmpRow[p+1] * w
				sb += tmpRow[p+2] * w
				sa += tmpRow[p+3] * w
			}
			o := dx * 4
			out[o] = sr
			out[o+1] = sg
			out[o+2] = sb
			out[o+3] = sa
		}
	}

	lastSrcY := -1
	for dy := range dstH {
		vsp := vPlan.spans[dy]
		for lastSrcY < int(vsp.maxSrc) {
			lastSrcY++
			computeHRow(lastSrcY)
		}
		dRow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
		vTaps := vPlan.taps[vsp.offset : vsp.offset+vsp.count]
		for dx := range dstW {
			var sr, sg, sb, sa float32
			o := dx * 4
			for _, tap := range vTaps {
				base := (int(tap.coord)%ringSize)*rowFloats + o
				w := tap.weight
				sr += ring[base] * w
				sg += ring[base+1] * w
				sb += ring[base+2] * w
				sa += ring[base+3] * w
			}
			if sr > sa {
				sr = sa
			}
			if sg > sa {
				sg = sa
			}
			if sb > sa {
				sb = sa
			}
			dRow[o] = clampFloatToUint8(sr)
			dRow[o+1] = clampFloatToUint8(sg)
			dRow[o+2] = clampFloatToUint8(sb)
			dRow[o+3] = clampFloatToUint8(sa)
		}
	}
	return dst
}

func resampleYCbCrToRGBA(src *image.YCbCr, dst *image.RGBA, dstW, dstH int, k resampleKernel) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	hPlan := buildResamplePlan(k, dstW, srcW)
	vPlan := buildResamplePlan(k, dstH, srcH)

	ringSize := vPlan.ringSize
	rowFloats := dstW * 3
	ring := make([]float32, ringSize*rowFloats)
	rgbRow := make([]uint8, srcW*3)

	computeHRow := func(srcY int) {
		sy := b.Min.Y + srcY
		yBase := src.YOffset(b.Min.X, sy)
		switch src.SubsampleRatio {
		case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422:
			cBase := src.COffset(b.Min.X, sy)
			xShift := b.Min.X & 1
			for x := range srcW {
				yv := src.Y[yBase+x]
				ci := cBase + ((x + xShift) >> 1)
				r, g, bl := color.YCbCrToRGB(yv, src.Cb[ci], src.Cr[ci])
				p := x * 3
				rgbRow[p] = r
				rgbRow[p+1] = g
				rgbRow[p+2] = bl
			}
		case image.YCbCrSubsampleRatio444:
			cBase := src.COffset(b.Min.X, sy)
			for x := range srcW {
				r, g, bl := color.YCbCrToRGB(src.Y[yBase+x], src.Cb[cBase+x], src.Cr[cBase+x])
				p := x * 3
				rgbRow[p] = r
				rgbRow[p+1] = g
				rgbRow[p+2] = bl
			}
		default:
			for x := range srcW {
				sx := b.Min.X + x
				ci := src.COffset(sx, sy)
				r, g, bl := color.YCbCrToRGB(src.Y[yBase+x], src.Cb[ci], src.Cr[ci])
				p := x * 3
				rgbRow[p] = r
				rgbRow[p+1] = g
				rgbRow[p+2] = bl
			}
		}

		out := ring[(srcY%ringSize)*rowFloats:]
		for dx := range dstW {
			sp := hPlan.spans[dx]
			var sr, sg, sb float32
			for _, tap := range hPlan.taps[sp.offset : sp.offset+sp.count] {
				p := int(tap.coord) * 3
				w := tap.weight
				sr += float32(rgbRow[p]) * w
				sg += float32(rgbRow[p+1]) * w
				sb += float32(rgbRow[p+2]) * w
			}
			o := dx * 3
			out[o] = sr
			out[o+1] = sg
			out[o+2] = sb
		}
	}

	lastSrcY := -1
	for dy := range dstH {
		vsp := vPlan.spans[dy]
		for lastSrcY < int(vsp.maxSrc) {
			lastSrcY++
			computeHRow(lastSrcY)
		}
		dRow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
		vTaps := vPlan.taps[vsp.offset : vsp.offset+vsp.count]
		for dx := range dstW {
			var sr, sg, sb float32
			ro := dx * 3
			for _, tap := range vTaps {
				base := (int(tap.coord)%ringSize)*rowFloats + ro
				w := tap.weight
				sr += ring[base] * w
				sg += ring[base+1] * w
				sb += ring[base+2] * w
			}
			do := dx * 4
			dRow[do] = clampFloatToUint8(sr)
			dRow[do+1] = clampFloatToUint8(sg)
			dRow[do+2] = clampFloatToUint8(sb)
			dRow[do+3] = 255
		}
	}
	return dst
}

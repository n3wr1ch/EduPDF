//go:build js && wasm

package pdfcomp

import (
	"image"

	xdraw "golang.org/x/image/draw"
)

const wasmJpegliMaxPixels = 40_000_000

func encodeWithPlatformJPEG(img image.Image, q, w, h int) ([]byte, bool) {
	return encodeWithPlatformJPEGFn(getExternalJPEGEncoder(), img, q, w, h, false)
}

func encodeWithPlatformJPEG444(img image.Image, q, w, h int) ([]byte, bool) {
	return encodeWithPlatformJPEGFn(getExternalJPEG444Encoder(), img, q, w, h, true)
}

func encodeWithPlatformJPEGFn(fn ExternalJPEGEncodeFunc, img image.Image, q, w, h int, chroma444 bool) ([]byte, bool) {
	if fn == nil || w <= 0 || h <= 0 || w >= 1<<16 || h >= 1<<16 || w > wasmJpegliMaxPixels/h {
		return nil, false
	}
	rgba := flattenPackedRGBA(img)
	data, err := fn(rgba, w, h, q)
	if err == nil && validateBaselineJPEGWithSubsampling(data, 3, w, h, chroma444) == nil {
		return data, true
	}
	return nil, false
}

func flattenPackedRGBA(img image.Image) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dstRect := image.Rect(0, 0, w, h)
	switch src := img.(type) {
	case *image.RGBA:
		if hasTransparentAlpha(src.Pix, src.Stride, w, h) {
			return compositeRGBAOverWhite(src.Pix, src.Stride, w, h, false)
		}
		if b.Min == (image.Point{}) && src.Stride == 4*w && len(src.Pix) >= 4*w*h {
			return src.Pix[:4*w*h]
		}
		dst := image.NewRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst.Pix
	case *image.NRGBA:
		if hasTransparentAlpha(src.Pix, src.Stride, w, h) {
			return compositeRGBAOverWhite(src.Pix, src.Stride, w, h, true)
		}
		if b.Min == (image.Point{}) && src.Stride == 4*w && len(src.Pix) >= 4*w*h {
			return src.Pix[:4*w*h]
		}
		dst := image.NewRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst.Pix
	}
	dst := image.NewRGBA(dstRect)
	xdraw.Draw(dst, dstRect, image.White, image.Point{}, xdraw.Src)
	xdraw.Draw(dst, dstRect, img, b.Min, xdraw.Over)
	return dst.Pix
}

func hasTransparentAlpha(pix []byte, stride, w, h int) bool {
	for y := range h {
		row := pix[y*stride : y*stride+w*4]
		for x := 3; x < len(row); x += 4 {
			if row[x] != 255 {
				return true
			}
		}
	}
	return false
}

func compositeRGBAOverWhite(pix []byte, stride, w, h int, nonPremul bool) []byte {
	out := make([]byte, 4*w*h)
	for y := range h {
		srcRow := pix[y*stride : y*stride+w*4]
		dstRow := out[y*w*4 : (y+1)*w*4]
		for x := 0; x < w*4; x += 4 {
			a := uint32(srcRow[x+3])
			if a == 255 {
				dstRow[x] = srcRow[x]
				dstRow[x+1] = srcRow[x+1]
				dstRow[x+2] = srcRow[x+2]
				dstRow[x+3] = 255
				continue
			}
			if a == 0 {
				dstRow[x] = 255
				dstRow[x+1] = 255
				dstRow[x+2] = 255
				dstRow[x+3] = 255
				continue
			}
			inv := 255 - a
			if nonPremul {
				dstRow[x] = uint8((uint32(srcRow[x])*a + 255*inv + 127) / 255)
				dstRow[x+1] = uint8((uint32(srcRow[x+1])*a + 255*inv + 127) / 255)
				dstRow[x+2] = uint8((uint32(srcRow[x+2])*a + 255*inv + 127) / 255)
			} else {
				dstRow[x] = uint8(min(255, uint32(srcRow[x])+inv))
				dstRow[x+1] = uint8(min(255, uint32(srcRow[x+1])+inv))
				dstRow[x+2] = uint8(min(255, uint32(srcRow[x+2])+inv))
			}
			dstRow[x+3] = 255
		}
	}
	return out
}

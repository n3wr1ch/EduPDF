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
		if b.Min == (image.Point{}) && src.Stride == 4*w && len(src.Pix) >= 4*w*h {
			return src.Pix[:4*w*h]
		}
		dst := image.NewRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst.Pix
	case *image.NRGBA:
		if b.Min == (image.Point{}) && src.Stride == 4*w && len(src.Pix) >= 4*w*h {
			return src.Pix[:4*w*h]
		}
		dst := image.NewRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst.Pix
	}
	dst := image.NewRGBA(dstRect)
	xdraw.Draw(dst, dstRect, img, b.Min, xdraw.Src)
	return dst.Pix
}

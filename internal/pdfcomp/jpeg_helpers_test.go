package pdfcomp

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

func jpegTestYCbCr(w, h int, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), ratio)
	copy(img.Y, jpegScanGray(w, h).Pix)
	for y := range h {
		for x := range w {
			i := img.COffset(x, y)
			img.Cb[i] = uint8(115 + x*23/w)
			img.Cr[i] = uint8(136 - y*19/h)
		}
	}
	return img
}

func stdJPEGBytes(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

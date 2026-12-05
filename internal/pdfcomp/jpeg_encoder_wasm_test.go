//go:build js && wasm

package pdfcomp

import (
	"image"
	"image/color"
	"testing"
)

func TestWasmFlattenPackedRGBACompositesNRGBAOverWhite(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	// Pixel 0: fully transparent black -> must become white (255,255,255,255).
	img.SetNRGBA(0, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
	// Pixel 1: 50% red over white -> ~255, 128, 128, 255.
	img.SetNRGBA(1, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 128})

	pix := flattenPackedRGBA(img)
	if len(pix) != 8 {
		t.Fatalf("got %d bytes, want 8", len(pix))
	}
	if pix[0] != 255 || pix[1] != 255 || pix[2] != 255 || pix[3] != 255 {
		t.Fatalf("transparent pixel = (%d,%d,%d,%d), want (255,255,255,255)", pix[0], pix[1], pix[2], pix[3])
	}
	if pix[4] != 255 || pix[5] < 120 || pix[5] > 135 || pix[6] < 120 || pix[6] > 135 || pix[7] != 255 {
		t.Fatalf("50%% red pixel = (%d,%d,%d,%d), want ~(255,127,127,255)", pix[4], pix[5], pix[6], pix[7])
	}
}

func TestWasmEncodeJPEG444ErrorsWithoutHook(t *testing.T) {
	SetExternalJPEG444Encoder(nil)
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	if _, _, err := encodeJPEG444WithBackend(img, 85); err == nil {
		t.Fatal("expected error when WASM 4:4:4 encoder hook is unset")
	}
}

package pdfcomp

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	xdraw "golang.org/x/image/draw"
)

func absDiffUint8(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func TestResamplerMatchesXDrawWithinOneLSB(t *testing.T) {
	// Prepare diverse source images: Gray, RGBA, NRGBA (with alpha), YCbCr (decoded JPEG), and subimage with non-zero Min.
	rgba := makeProfilePhoto(42, 480, 640)
	gray := makeProfileGrayScan(42, 480, 640)
	nrgba := image.NewNRGBA(image.Rect(0, 0, 240, 320))
	for y := range 320 {
		for x := range 240 {
			nrgba.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 7) & 255),
				G: uint8((y * 5) & 255),
				B: uint8(((x + y) * 3) & 255),
				A: uint8(128 + (x+y)%128),
			})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, rgba, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	ycc, err := jpeg.Decode(bytes.NewReader(jpgBuf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	subRGBA := rgba.SubImage(image.Rect(37, 51, 411, 589))

	cases := []struct {
		name   string
		src    image.Image
		dstW   int
		dstH   int
		isGray bool
		k      resampleKernel
		scaler *xdraw.Kernel
	}{
		{"Gray_CatmullRom_200", gray, 320, 427, true, kernelCatmullRom, xdraw.CatmullRom},
		{"Gray_CatmullRom_60", gray, 96, 128, true, kernelCatmullRom, xdraw.CatmullRom},
		{"Gray_BiLinear_150", gray, 240, 320, true, kernelBiLinear, xdraw.BiLinear},
		{"RGBA_CatmullRom_200", rgba, 320, 427, false, kernelCatmullRom, xdraw.CatmullRom},
		{"RGBA_CatmullRom_60", rgba, 96, 128, false, kernelCatmullRom, xdraw.CatmullRom},
		{"RGBA_BiLinear_Strip", rgba, 240, 320, false, kernelBiLinear, xdraw.BiLinear},
		{"YCbCr_CatmullRom_200", ycc, 320, 427, false, kernelCatmullRom, xdraw.CatmullRom},
		{"YCbCr_CatmullRom_75", ycc, 120, 160, false, kernelCatmullRom, xdraw.CatmullRom},
		{"YCbCr_BiLinear_150", ycc, 240, 320, false, kernelBiLinear, xdraw.BiLinear},
		{"NRGBA_CatmullRom", nrgba, 150, 200, false, kernelCatmullRom, xdraw.CatmullRom},
		{"SubRGBA_CatmullRom", subRGBA, 200, 290, false, kernelCatmullRom, xdraw.CatmullRom},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dstRect := image.Rect(0, 0, tc.dstW, tc.dstH)
			if tc.isGray {
				want := image.NewGray(dstRect)
				tc.scaler.Scale(want, dstRect, tc.src, tc.src.Bounds(), xdraw.Src, nil)
				got := resampleGray(tc.src, tc.dstW, tc.dstH, tc.k)
				maxDiff := 0
				for i := range want.Pix {
					if d := absDiffUint8(want.Pix[i], got.Pix[i]); d > maxDiff {
						maxDiff = d
					}
				}
				if maxDiff > 1 {
					t.Fatalf("%s: max channel diff=%d > 1", tc.name, maxDiff)
				}
			} else {
				want := image.NewRGBA(dstRect)
				tc.scaler.Scale(want, dstRect, tc.src, tc.src.Bounds(), xdraw.Src, nil)
				got := resampleRGBA(tc.src, tc.dstW, tc.dstH, tc.k)
				maxDiff := 0
				for i := range want.Pix {
					if d := absDiffUint8(want.Pix[i], got.Pix[i]); d > maxDiff {
						maxDiff = d
					}
				}
				if maxDiff > 1 {
					t.Fatalf("%s: max channel diff=%d > 1", tc.name, maxDiff)
				}
			}
		})
	}
}

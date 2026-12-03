package pdfcomp

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"testing"
)

// jpegScanGray models paper shading, scanner noise and rows of broken ink strokes.
func jpegScanGray(w, h int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(31, 47))
	for y := range h {
		for x := range w {
			light := 182 + 33*x/w + 26*y/h
			if y%23 >= 3 && y%23 < 8 && (x+y/23*3)%13 < 9 {
				light = 40 + 16*x/w
			}
			img.Pix[y*w+x] = uint8(light + rng.IntN(11) - 5)
		}
	}
	return img
}

func jpegScanColor(w, h int) *image.RGBA {
	gray := jpegScanGray(w, h)
	img := image.NewRGBA(gray.Bounds())
	for y := range h {
		for x := range w {
			v := int(gray.GrayAt(x, y).Y)
			// Gradually vary the tint so color and channel-order errors are visible.
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(v + 9 - 20*y/h),
				G: uint8(v - 5),
				B: uint8(v - 28 + 29*x/w),
				A: 255,
			})
		}
	}
	return img
}

// jpegPSNR compares opaque test images in 8-bit RGB. The region is relative
// to each image's origin, which lets cropped inputs be compared with decoding.
func jpegPSNR(want, got image.Image, region image.Rectangle) float64 {
	wantBounds, gotBounds := want.Bounds(), got.Bounds()
	if wantBounds.Size() != gotBounds.Size() || region.Empty() || !region.Add(wantBounds.Min).In(wantBounds) {
		return math.Inf(-1)
	}
	// All test image types implement RGBA64At, avoiding two boxed colors per pixel.
	a, b := want.(image.RGBA64Image), got.(image.RGBA64Image)
	var squaredError int64
	for y := region.Min.Y; y < region.Max.Y; y++ {
		for x := region.Min.X; x < region.Max.X; x++ {
			p := a.RGBA64At(wantBounds.Min.X+x, wantBounds.Min.Y+y)
			q := b.RGBA64At(gotBounds.Min.X+x, gotBounds.Min.Y+y)
			dr := int64(p.R>>8) - int64(q.R>>8)
			dg := int64(p.G>>8) - int64(q.G>>8)
			db := int64(p.B>>8) - int64(q.B>>8)
			squaredError += dr*dr + dg*dg + db*db
		}
	}
	if squaredError == 0 {
		return math.Inf(1)
	}
	mse := float64(squaredError) / (3 * float64(region.Dx()) * float64(region.Dy()))
	return 10 * math.Log10(255*255/mse)
}

func BenchmarkJPEGEncode(b *testing.B) {
	const w, h = 1241, 1754
	scans := []struct {
		name string
		img  image.Image
	}{
		{"color", jpegScanColor(w, h)},
		{"gray", jpegScanGray(w, h)},
	}
	encoders := []struct {
		name   string
		encode func(image.Image, int) ([]byte, error)
	}{
		{"stdlib", func(img image.Image, quality int) ([]byte, error) {
			var buf bytes.Buffer
			err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
			return buf.Bytes(), err
		}},
		{"jpegli", func(img image.Image, quality int) ([]byte, error) {
			data, backend, err := encodeJPEGWithBackend(img, quality)
			if err == nil && backend != jpegBackendJpegli {
				return nil, fmt.Errorf("jpegli benchmark used backend %v", backend)
			}
			return data, err
		}},
	}
	for _, encoder := range encoders {
		for _, scan := range scans {
			if encoder.name == "jpegli" && scan.name == "gray" {
				continue // Gray inputs use the standard encoder directly.
			}
			for _, q := range []int{32, 38, 50, 62, 74, 85} {
				b.Run(fmt.Sprintf("%s/%s/Q%d", encoder.name, scan.name, q), func(b *testing.B) {
					// Exclude one-time codec initialization from steady-state measurements.
					if _, err := encoder.encode(scan.img, q); err != nil {
						b.Fatal(err)
					}
					var data []byte
					var err error
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						data, err = encoder.encode(scan.img, q)
						if err != nil {
							b.Fatal(err)
						}
					}
					b.StopTimer()
					decoded, err := jpeg.Decode(bytes.NewReader(data))
					if err != nil {
						b.Fatal(err)
					}
					b.ReportMetric(float64(len(data)), "bytes/op")
					b.ReportMetric(jpegPSNR(scan.img, decoded, scan.img.Bounds()), "dB")
				})
			}
		}
	}
}

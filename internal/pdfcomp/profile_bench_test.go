package pdfcomp

import (
	"bytes"
	"image"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// makeProfilePhoto generates a rich photographic-like color image (high entropy, gradients, textures)
// that will NOT trigger MRC or grayscale conversion.
func makeProfilePhoto(seed uint64, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	rng := rand.New(rand.NewPCG(seed+1, seed*7919+13))
	// Precompute horizontal waves to keep generator fast while rich in detail.
	sinX := make([]int, w)
	for x := range w {
		sinX[x] = int(38*math.Sin(float64(x+int(seed*37))/23.0) + 22*math.Cos(float64(x)/7.5))
	}
	for y := range h {
		row := y * img.Stride
		sy := int(42*math.Sin(float64(y+int(seed*53))/31.0) + 18*math.Cos(float64(y)/11.0))
		baseR := 90 + (y*110)/h + sy/2
		baseG := 80 + ((h-y)*95)/h - sy/3
		baseB := 110 + (y*85)/h + sy/2
		// Add periodic "photo blocks" with sharp transitions and color variation
		blockY := (y / 120) + int(seed)
		for x := range w {
			n := int(rng.Uint32()&0x1f) - 16
			bx := (x / 160) ^ blockY
			sx := sinX[x]
			r := clampByte(baseR + sx + (bx%5)*19 + n)
			g := clampByte(baseG - sx/2 + ((bx*3)%5)*17 + n)
			b := clampByte(baseB + sx/3 + ((bx*7)%5)*21 - n)
			off := row + x*4
			pix[off] = r
			pix[off+1] = g
			pix[off+2] = b
			pix[off+3] = 255
		}
	}
	return img
}

// makeProfileColorScanWithSeal generates an A4 color document scan with white/warm paper,
// crisp dark text lines, and a red official seal (triggers MRC + 4:4:4 seal patch).
func makeProfileColorScanWithSeal(seed uint64, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	rng := rand.New(rand.NewPCG(seed+101, seed*3571+29))
	sealCX, sealCY := w*78/100, h*82/100
	sealR := max(24, w/30)
	sealR2 := sealR * sealR
	sealInner2 := (sealR - 6) * (sealR - 6)
	for y := range h {
		row := y * img.Stride
		inLine := y > h/12 && y < h*11/12 && (y%44 >= 8 && y%44 <= 20)
		for x := range w {
			n := int(rng.Uint32()&7) - 3
			r := 244 + n
			g := 242 + n
			b := 236 + n
			if inLine && x > w/10 && x < w*9/10 {
				glyphHash := ((x/6 + int(seed)*3) * 2654435761) ^ ((y / 4) * 2246822519)
				if (x%14 < 10) && (glyphHash&3 != 0) {
					r = 28 + n
					g = 30 + n
					b = 34 + n
				}
			}
			dx, dy := x-sealCX, y-sealCY
			d2 := dx*dx + dy*dy
			if d2 <= sealR2 && (d2 >= sealInner2 || ((dx+dy)&5 == 0)) {
				r = 212 + n
				g = 34 + n
				b = 30 + n
			}
			off := row + x*4
			pix[off] = clampByte(r)
			pix[off+1] = clampByte(g)
			pix[off+2] = clampByte(b)
			pix[off+3] = 255
		}
	}
	return img
}

// makeProfileGrayScan generates a 300DPI grayscale text document scan (triggers bilevel G4).
func makeProfileGrayScan(seed uint64, w, h int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, w, h))
	pix := img.Pix
	rng := rand.New(rand.NewPCG(seed+201, seed*6133+41))
	for y := range h {
		row := y * img.Stride
		inLine := y > h/12 && y < h*11/12 && (y%42 >= 8 && y%42 <= 19)
		for x := range w {
			n := int(rng.Uint32()&7) - 3
			v := 242 + n
			if inLine && x > w/10 && x < w*9/10 {
				glyphHash := ((x/6 + int(seed)*5) * 2654435761) ^ ((y / 4) * 2246822519)
				if (x%13 < 9) && (glyphHash&3 != 0) {
					v = 26 + n
				}
			}
			pix[row+x] = clampByte(v)
		}
	}
	return img
}

func clampByte(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func buildProfilePDF(t *testing.T, outPath string, pages int, quality int, gen func(i int) image.Image) int64 {
	t.Helper()
	rawPages := make([][]byte, pages)
	dims := make([]PageDim, pages)
	workers := min(runtime.GOMAXPROCS(0), pages)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	ch := make(chan int, pages)
	for i := range pages {
		ch <- i
	}
	close(ch)
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range ch {
				img := gen(i)
				var buf bytes.Buffer
				if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
				rawPages[i] = buf.Bytes()
				dims[i] = PageDim{WidthPt: 595.28, HeightPt: 841.89}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("encode synthetic page: %v", firstErr)
	}
	jpegPages, err := buildJPEGPagesFromBytes(rawPages, dims)
	if err != nil {
		t.Fatalf("buildJPEGPagesFromBytes: %v", err)
	}
	if err := importJPEGPagesToPDF(jpegPages, outPath, 1); err != nil {
		t.Fatalf("importJPEGPagesToPDF: %v", err)
	}
	st, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("stat pdf: %v", err)
	}
	return st.Size()
}

func runProfileScenario(t *testing.T, label, inPDF string, targetBytes int64) {
	t.Helper()
	outPDF := filepath.Join(t.TempDir(), "out.pdf")
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	prof := &CompressProfile{}
	restore := setActiveProfile(prof)
	start := time.Now()
	res, err := CompressAndMergeWithTarget([]string{inPDF}, outPDF, targetBytes, nil)
	wall := time.Since(start)
	restore()

	runtime.ReadMemStats(&mAfter)
	if err != nil {
		t.Fatalf("[%s] CompressAndMergeWithTarget failed: %v", label, err)
	}
	t.Logf("\n=== [%s] target=%.2fMB ===\n  size: %.2fMB -> %.2fMB (fit=%v, fallback=%v, passes=%d, dpi=%d, q=%d, pages=%d)\n  wall=%v totalAlloc=%.1fMB heapAlloc=%.1fMB\n  %s",
		label,
		float64(targetBytes)/(1024*1024),
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.CompressedSize <= targetBytes,
		res.NeedsRasterFallback,
		res.Passes, res.UsedDPI, res.UsedQuality, res.PageCount,
		wall.Round(time.Millisecond),
		float64(mAfter.TotalAlloc-mBefore.TotalAlloc)/(1024*1024),
		float64(mAfter.HeapAlloc)/(1024*1024),
		prof.Summary(),
	)
}

func TestProfileLargePDF(t *testing.T) {
	if os.Getenv("EDUPDF_PROFILE") == "" {
		t.Skip("set EDUPDF_PROFILE=1 to run large PDF profiling")
	}
	dir := t.TempDir()

	// Warm up jpegli once so init doesn't skew the first scenario.
	_, _ = encodeJPEG(makeProfilePhoto(0, 64, 64), 80)

	t.Run("Photo30p_300DPI", func(t *testing.T) {
		p := filepath.Join(dir, "photo30_300dpi.pdf")
		sz := buildProfilePDF(t, p, 30, 92, func(i int) image.Image { return makeProfilePhoto(uint64(i), 2480, 3508) })
		t.Logf("built photo30_300dpi.pdf: %.2fMB", float64(sz)/(1024*1024))
		runProfileScenario(t, "Photo30p_300DPI_10MB", p, TargetEdufineBytes)
		runProfileScenario(t, "Photo30p_300DPI_5MB", p, TargetPoomuiBytes)
	})

	t.Run("ColorScanMRC30p_300DPI", func(t *testing.T) {
		p := filepath.Join(dir, "mrc30_300dpi.pdf")
		sz := buildProfilePDF(t, p, 30, 92, func(i int) image.Image { return makeProfileColorScanWithSeal(uint64(i), 2480, 3508) })
		t.Logf("built mrc30_300dpi.pdf: %.2fMB", float64(sz)/(1024*1024))
		runProfileScenario(t, "ColorScanMRC30p_300DPI_10MB", p, TargetEdufineBytes)
		runProfileScenario(t, "ColorScanMRC30p_300DPI_5MB", p, TargetPoomuiBytes)
	})

	t.Run("GrayScan30p_300DPI", func(t *testing.T) {
		p := filepath.Join(dir, "gray30_300dpi.pdf")
		sz := buildProfilePDF(t, p, 30, 92, func(i int) image.Image { return makeProfileGrayScan(uint64(i), 2480, 3508) })
		t.Logf("built gray30_300dpi.pdf: %.2fMB", float64(sz)/(1024*1024))
		runProfileScenario(t, "GrayScan30p_300DPI_10MB", p, TargetEdufineBytes)
	})

	t.Run("Photo100p_200DPI", func(t *testing.T) {
		p := filepath.Join(dir, "photo100_200dpi.pdf")
		sz := buildProfilePDF(t, p, 100, 90, func(i int) image.Image { return makeProfilePhoto(uint64(i), 1654, 2339) })
		t.Logf("built photo100_200dpi.pdf: %.2fMB", float64(sz)/(1024*1024))
		runProfileScenario(t, "Photo100p_200DPI_10MB", p, TargetEdufineBytes)
	})
}

func TestProfileOpenQuestions(t *testing.T) {
	if os.Getenv("EDUPDF_PROFILE") == "" {
		t.Skip("set EDUPDF_PROFILE=1 to run open-question experiments")
	}
	_, _ = encodeJPEG(makeProfilePhoto(0, 64, 64), 80)

	// Open Question 1: Probe encoder comparison (jpegli vs stdlib image/jpeg) on 16 diverse images
	t.Run("Q1_ProbeEncoder_16Images", func(t *testing.T) {
		imgs := make([]image.Image, 16)
		kinds := make([]string, 16)
		for i := range 16 {
			switch i % 4 {
			case 0:
				imgs[i] = makeProfilePhoto(uint64(i), 1654, 2339)
				kinds[i] = "photo"
			case 1:
				imgs[i] = makeProfileColorScanWithSeal(uint64(i), 1654, 2339)
				kinds[i] = "color_scan"
			case 2:
				imgs[i] = jpegScanColor(1654, 2339)
				kinds[i] = "noisy_scan"
			case 3:
				imgs[i] = makeProfilePhoto(uint64(i+50), 1240, 1754)
				kinds[i] = "photo_150"
			}
		}

		for _, q := range []int{74, 50} {
			// Measure 8-core parallel jpegli vs stdlib
			for _, mode := range []string{"jpegli_1t", "jpegli_8t", "stdlib_8t"} {
				workers := 8
				if mode == "jpegli_1t" {
					workers = 1
				}
				sizes := make([]int, len(imgs))
				start := time.Now()
				var wg sync.WaitGroup
				ch := make(chan int, len(imgs))
				for i := range imgs {
					ch <- i
				}
				close(ch)
				wg.Add(workers)
				for range workers {
					go func() {
						defer wg.Done()
						for i := range ch {
							if mode == "stdlib_8t" {
								var buf bytes.Buffer
								_ = jpeg.Encode(&buf, imgs[i], &jpeg.Options{Quality: q})
								sizes[i] = buf.Len()
							} else {
								b, _ := encodeJPEG(imgs[i], q)
								sizes[i] = len(b)
							}
						}
					}()
				}
				wg.Wait()
				elapsed := time.Since(start)
				var sum int64
				for _, s := range sizes {
					sum += int64(s)
				}
				t.Logf("Q=%d %-10s wall=%v totalBytes=%.1fKB", q, mode, elapsed.Round(time.Millisecond), float64(sum)/1024)
			}

			// Measure per-kind jpegli/stdlib byte ratio variance
			var minR, maxR, sumR, sumR2 float64 = 1e9, 0, 0, 0
			for i, img := range imgs {
				jb, _ := encodeJPEG(img, q)
				var sbuf bytes.Buffer
				_ = jpeg.Encode(&sbuf, img, &jpeg.Options{Quality: q})
				r := float64(len(jb)) / float64(sbuf.Len())
				if r < minR {
					minR = r
				}
				if r > maxR {
					maxR = r
				}
				sumR += r
				sumR2 += r * r
				if i < 4 {
					t.Logf("  Q=%d kind=%-10s jpegli=%dB stdlib=%dB ratio=%.3f", q, kinds[i], len(jb), sbuf.Len(), r)
				}
			}
			mean := sumR / float64(len(imgs))
			std := math.Sqrt(max(0, sumR2/float64(len(imgs))-mean*mean))
			t.Logf("  Q=%d ratio(jpegli/stdlib): mean=%.3f min=%.3f max=%.3f std=%.3f (spread=%.1f%%)",
				q, mean, minR, maxR, std, (maxR-minR)/mean*100)
		}
	})

	// Open Question 2: MRC mask 300 vs 200 vs 150 DPI G4 byte sizes
	t.Run("Q2_MRCMaskDPI_300_200_150", func(t *testing.T) {
		img := makeProfileColorScanWithSeal(1, 2480, 3508)
		luma, stats, _, ok := classifyMRC(img)
		if !ok {
			t.Fatalf("classifyMRC returned false")
		}
		for _, targetDPI := range []float64{300, 200, 150} {
			scale := targetDPI / 300.0
			mw := max(1, int(math.Round(float64(2480)*scale)))
			mh := max(1, int(math.Round(float64(3508)*scale)))
			scaled := luma
			if mw != 2480 || mh != 3508 {
				scaled = resizeIfNeeded(luma, max(mw, mh), true, false).(*image.Gray)
			}
			mask, mok := mrcForeground(img, scaled, targetDPI, stats)
			if !mok {
				t.Fatalf("mrcForeground failed at %.0f DPI", targetDPI)
			}
			g4 := encodeG4(mask, scaled.Rect.Dx(), scaled.Rect.Dy(), (scaled.Rect.Dx()+7)/8)
			t.Logf("MRC mask @ %.0f DPI (%dx%d): G4=%d bytes (%.1f KB/page -> 100p=%.2f MB)",
				targetDPI, scaled.Rect.Dx(), scaled.Rect.Dy(), len(g4), float64(len(g4))/1024, float64(len(g4)*100)/(1024*1024))
		}
	})
}

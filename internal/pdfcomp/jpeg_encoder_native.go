//go:build !js || !wasm

package pdfcomp

import (
	"bytes"
	"errors"
	"image"
	"sync"
	"sync/atomic"

	"github.com/gen2brain/jpegli"
)

const jpegliPanicLimit = 3

var (
	jpegliInitOnce sync.Once
	jpegliDisabled atomic.Bool
	jpegliPanics   atomic.Int32

	jpegliInitFunc   = jpegli.Init
	jpegliEncodeFunc = jpegli.Encode
	jpegliMaxPixels  = 40_000_000
)

func encodeWithPlatformJPEG(img image.Image, q, w, h int) ([]byte, bool) {
	return encodeWithPlatformJPEGChroma(img, q, w, h, false)
}

func encodeWithPlatformJPEG444(img image.Image, q, w, h int) ([]byte, bool) {
	return encodeWithPlatformJPEGChroma(img, q, w, h, true)
}

func encodeWithPlatformJPEGChroma(img image.Image, q, w, h int, chroma444 bool) ([]byte, bool) {
	if jpegliDisabled.Load() || w <= 0 || h <= 0 || w >= 1<<16 || h >= 1<<16 || w > jpegliMaxPixels/h {
		return nil, false
	}
	jpegliInitOnce.Do(initJpegli)
	if jpegliDisabled.Load() {
		return nil, false
	}
	sub := image.YCbCrSubsampleRatio420
	if chroma444 {
		sub = image.YCbCrSubsampleRatio444
	}
	src, components := normalizeForJpegli(img)
	data, err := safeJpegliEncode(src, &jpegli.EncodingOptions{
		Quality:              q,
		ChromaSubsampling:    sub,
		ProgressiveLevel:     0,
		OptimizeCoding:       true,
		AdaptiveQuantization: true,
		StandardQuantTables:  false,
		FancyDownsampling:    false,
		DCTMethod:            jpegli.DCTISlow,
	})
	if err == nil && validateBaselineJPEGWithSubsampling(data, components, w, h, chroma444) == nil {
		return data, true
	}
	return nil, false
}

func initJpegli() {
	defer func() {
		if recover() != nil {
			jpegliDisabled.Store(true)
		}
	}()
	jpegliInitFunc()
}

func safeJpegliEncode(img image.Image, opts *jpegli.EncodingOptions) (data []byte, err error) {
	defer func() {
		if recover() != nil {
			if jpegliPanics.Add(1) >= jpegliPanicLimit {
				jpegliDisabled.Store(true)
			}
			err = errors.New("jpegli encoder panicked")
		}
	}()

	var out bytes.Buffer
	if err := jpegliEncodeFunc(&out, img, opts); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

package pdfcomp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"sync"
	"sync/atomic"

	"github.com/gen2brain/jpegli"
	xdraw "golang.org/x/image/draw"
)

type jpegBackend int

const (
	jpegBackendStdlib jpegBackend = iota
	jpegBackendJpegli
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

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	data, _, err := encodeJPEGWithBackend(img, quality)
	return data, err
}

func encodeJPEGWithBackend(img image.Image, quality int) ([]byte, jpegBackend, error) {
	q := max(1, min(100, quality))
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	_, isGray := img.(*image.Gray)
	// SOF0 uses 16-bit dimensions. Reject impossible sizes before allocating
	// normalization buffers, and compare the pixel budget without multiplying.
	if !isGray && !jpegliDisabled.Load() && w > 0 && h > 0 && w < 1<<16 && h < 1<<16 && w <= jpegliMaxPixels/h {
		jpegliInitOnce.Do(initJpegli)
		if !jpegliDisabled.Load() {
			src, components := normalizeForJpegli(img)
			data, err := safeJpegliEncode(src, &jpegli.EncodingOptions{
				Quality:              q,
				ChromaSubsampling:    image.YCbCrSubsampleRatio420,
				ProgressiveLevel:     0,
				OptimizeCoding:       true,
				AdaptiveQuantization: true,
				StandardQuantTables:  false,
				FancyDownsampling:    false,
				DCTMethod:            jpegli.DCTISlow,
			})
			if err == nil && validateBaselineJPEG(data, components, w, h) == nil {
				return data, jpegBackendJpegli, nil
			}
		}
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: q}); err != nil {
		return nil, jpegBackendStdlib, err
	}
	return out.Bytes(), jpegBackendStdlib, nil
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

func normalizeForJpegli(img image.Image) (image.Image, int) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dstRect := image.Rect(0, 0, w, h)
	switch src := img.(type) {
	case *image.Gray:
		// The raw grayscale encoder reads whole groups of eight rows.
		// Extend the backing buffer but keep the JPEG's visible height.
		paddedH := (h + 7) &^ 7
		dst := &image.Gray{Pix: make([]byte, w*paddedH), Stride: w, Rect: dstRect}
		copyPackedRows(dst.Pix, src.Pix, w, src.Stride, h)
		for y := h; y < paddedH; y++ {
			copy(dst.Pix[y*w:(y+1)*w], dst.Pix[(h-1)*w:h*w])
		}
		return dst, 1
	case *image.YCbCr:
		cw, ch := (w+1)/2, (h+1)/2
		if src.SubsampleRatio == image.YCbCrSubsampleRatio420 && b.Min == (image.Point{}) &&
			src.YStride == w && src.CStride == cw && len(src.Y) >= w*h &&
			len(src.Cb) == len(src.Cr) && len(src.Cb) >= cw*ch {
			return src, 3
		}
	case *image.RGBA:
		if b.Min == (image.Point{}) && src.Stride == 4*w {
			return src, 3
		}
		dst := image.NewRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst, 3
	case *image.NRGBA:
		if b.Min == (image.Point{}) && src.Stride == 4*w {
			return src, 3
		}
		dst := image.NewNRGBA(dstRect)
		copyPackedRows(dst.Pix, src.Pix, dst.Stride, src.Stride, h)
		return dst, 3
	}

	dst := image.NewRGBA(dstRect)
	xdraw.Draw(dst, dstRect, img, b.Min, xdraw.Src)
	return dst, 3
}

// Pix starts at Rect.Min, including on subimages with a non-zero origin.
func copyPackedRows(dst, src []byte, rowBytes, srcStride, height int) {
	for y := 0; y < height; y++ {
		copy(dst[y*rowBytes:(y+1)*rowBytes], src[y*srcStride:y*srcStride+rowBytes])
	}
}

func readBaselineDQT(payload []byte, defined *[4]bool) bool {
	// Each baseline table has one precision/ID byte and 64 one-byte values.
	const tableSize = 65
	if len(payload) == 0 || len(payload)%tableSize != 0 {
		return false
	}
	for pos := 0; pos < len(payload); pos += tableSize {
		id := payload[pos]
		if id > 3 { // Also excludes a nonzero precision nibble.
			return false
		}
		if bytes.IndexByte(payload[pos+1:pos+tableSize], 0) >= 0 {
			return false
		}
		defined[id] = true
	}
	return true
}

func readBaselineDHT(payload []byte, defined *[2][2]bool) bool {
	if len(payload) == 0 {
		return false
	}
	for len(payload) != 0 {
		if len(payload) < 17 {
			return false
		}
		class, id := payload[0]>>4, payload[0]&0x0f
		if class > 1 || id > 1 {
			return false
		}
		symbols, freeCodes := 0, 1
		for _, count := range payload[1:17] {
			// Each unused prefix yields two codes at the next length.
			freeCodes = 2*freeCodes - int(count)
			if freeCodes < 0 {
				return false
			}
			symbols += int(count)
		}
		if symbols == 0 || symbols > 256 || len(payload)-17 < symbols {
			return false
		}
		for _, sym := range payload[17 : 17+symbols] {
			if class == 0 {
				if sym > 11 {
					return false
				}
				continue
			}
			size := sym & 0x0f
			if size > 10 || (size == 0 && sym != 0x00 && sym != 0xf0) {
				return false
			}
		}
		defined[class][id] = true
		payload = payload[17+symbols:]
	}
	return true
}

func validateBaselineJPEG(data []byte, wantComp, w, h int) error {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 ||
		data[len(data)-2] != 0xff || data[len(data)-1] != 0xd9 {
		return errors.New("missing JPEG start or end marker")
	}
	if wantComp != 1 && wantComp != 3 {
		return errors.New("unsupported JPEG component count")
	}

	foundFrame := false
	var frameComponents [256]bool
	var quant [4]bool
	var huffman [2][2]bool
	valid := walkJPEGHeader(data, func(marker byte, payload []byte, _, _ int) bool {
		switch marker {
		case 0xdb:
			return readBaselineDQT(payload, &quant)
		case 0xc4:
			return readBaselineDHT(payload, &huffman)
		case 0xdd: // DRI carries a 16-bit restart interval.
			return len(payload) == 2
		}
		if wantComp == 3 && marker == 0xe2 && bytes.HasPrefix(payload, []byte("ICC_PROFILE")) {
			return false
		}
		if wantComp == 3 && marker == 0xee && bytes.HasPrefix(payload, []byte("Adobe")) {
			return len(payload) >= 12 && payload[11] == 1 // YCbCr
		}
		if marker == 0xda {
			if !foundFrame || len(payload) != 4+2*wantComp || int(payload[0]) != wantComp {
				return false
			}
			for i := range wantComp {
				id := payload[1+2*i]
				tables := payload[2+2*i]
				dc, ac := tables>>4, tables&0x0f
				if !frameComponents[id] || dc > 1 || ac > 1 || !huffman[0][dc] || !huffman[1][ac] {
					return false
				}
				frameComponents[id] = false // each frame component appears exactly once
			}
			params := payload[len(payload)-3:] // Ss, Se, Ah/Al for a baseline sequential scan.
			return params[0] == 0 && params[1] == 63 && params[2] == 0
		}
		if marker != 0xc0 {
			// Only APP0..APP15 and COM may be skipped in a baseline header.
			return (marker >= 0xe0 && marker <= 0xef) || marker == 0xfe
		}
		if foundFrame || len(payload) != 6+3*wantComp || payload[0] != 8 {
			return false
		}
		if int(binary.BigEndian.Uint16(payload[1:3])) != h || int(binary.BigEndian.Uint16(payload[3:5])) != w ||
			int(payload[5]) != wantComp {
			return false
		}
		if wantComp == 3 {
			if payload[6] == 'R' && payload[9] == 'G' && payload[12] == 'B' {
				return false
			}
			if payload[7] != 0x22 || payload[10] != 0x11 || payload[13] != 0x11 {
				return false
			}
		}
		for i := range wantComp {
			id := payload[6+3*i]
			tq := payload[8+3*i]
			if frameComponents[id] || tq > 3 || !quant[tq] {
				return false
			}
			frameComponents[id] = true
		}
		foundFrame = true
		return true
	})
	if !valid || !foundFrame {
		return errors.New("invalid baseline JPEG header")
	}
	return nil
}

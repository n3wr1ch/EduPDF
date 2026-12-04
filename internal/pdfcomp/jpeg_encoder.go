package pdfcomp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"sync"

	xdraw "golang.org/x/image/draw"
)

// ExternalJPEGEncodeFunc encodes a packed 4-byte-per-pixel RGBA image into baseline JPEG bytes.
type ExternalJPEGEncodeFunc func(rgba []byte, width, height, quality int) ([]byte, error)

type jpegBackend int

const (
	jpegBackendStdlib jpegBackend = iota
	jpegBackendJpegli
)

var (
	externalJPEGMu         sync.RWMutex
	externalJPEGEncoder    ExternalJPEGEncodeFunc
	externalJPEG444Encoder ExternalJPEGEncodeFunc
)

// SetExternalJPEGEncoder registers an external JPEG encoder (used by js/wasm to call browser jpegli.wasm).
func SetExternalJPEGEncoder(fn ExternalJPEGEncodeFunc) {
	externalJPEGMu.Lock()
	externalJPEGEncoder = fn
	externalJPEGMu.Unlock()
}

// SetExternalJPEG444Encoder registers an external 4:4:4 JPEG encoder for high-chroma seal/stamp ROIs.
func SetExternalJPEG444Encoder(fn ExternalJPEGEncodeFunc) {
	externalJPEGMu.Lock()
	externalJPEG444Encoder = fn
	externalJPEGMu.Unlock()
}

func getExternalJPEGEncoder() ExternalJPEGEncodeFunc {
	externalJPEGMu.RLock()
	fn := externalJPEGEncoder
	externalJPEGMu.RUnlock()
	return fn
}

func getExternalJPEG444Encoder() ExternalJPEGEncodeFunc {
	externalJPEGMu.RLock()
	fn := externalJPEG444Encoder
	externalJPEGMu.RUnlock()
	return fn
}

func hasExternalJPEGEncoder() bool {
	return getExternalJPEGEncoder() != nil
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	data, _, err := encodeJPEGWithBackend(img, quality)
	return data, err
}

func encodeJPEG444(img image.Image, quality int) ([]byte, error) {
	data, _, err := encodeJPEG444WithBackend(img, quality)
	return data, err
}

func encodeJPEGWithBackend(img image.Image, quality int) ([]byte, jpegBackend, error) {
	q := max(1, min(100, quality))
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	_, isGray := img.(*image.Gray)
	if !isGray {
		if data, ok := encodeWithPlatformJPEG(img, q, w, h); ok {
			return data, jpegBackendJpegli, nil
		}
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: q}); err != nil {
		return nil, jpegBackendStdlib, err
	}
	return out.Bytes(), jpegBackendStdlib, nil
}

func encodeJPEG444WithBackend(img image.Image, quality int) ([]byte, jpegBackend, error) {
	q := max(1, min(100, quality))
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, isGray := img.(*image.Gray); isGray {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: q}); err != nil {
			return nil, jpegBackendStdlib, err
		}
		return out.Bytes(), jpegBackendStdlib, nil
	}
	if data, ok := encodeWithPlatformJPEG444(img, q, w, h); ok {
		return data, jpegBackendJpegli, nil
	}
	// Stdlib fallback: image/jpeg writes 4:4:4 baseline when given *image.YCbCr(444).
	ycbcr := convertImageToYCbCr444(img)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, ycbcr, &jpeg.Options{Quality: q}); err != nil {
		return nil, jpegBackendStdlib, err
	}
	return out.Bytes(), jpegBackendStdlib, nil
}

func convertImageToYCbCr444(img image.Image) *image.YCbCr {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio444)
	for y := range h {
		for x := range w {
			r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			var r8, g8, b8 uint8
			if a == 0 {
				r8, g8, b8 = 255, 255, 255
			} else if a < 0xffff {
				// Composite over white like normalizeForJpegli.
				inv := uint32(0xffff - a)
				r8 = uint8((r*255/0xffff + inv*255/0xffff))
				g8 = uint8((g*255/0xffff + inv*255/0xffff))
				b8 = uint8((bl*255/0xffff + inv*255/0xffff))
			} else {
				r8, g8, b8 = uint8(r>>8), uint8(g>>8), uint8(bl>>8)
			}
			yy, cb, cr := colorRGBToYCbCr(r8, g8, b8)
			off := y*dst.YStride + x
			dst.Y[off] = yy
			dst.Cb[off] = cb
			dst.Cr[off] = cr
		}
	}
	return dst
}

func colorRGBToYCbCr(r, g, b uint8) (uint8, uint8, uint8) {
	// ITU-R BT.601 full-range JPEG conversion matching image/color.RGBToYCbCr.
	r1, g1, b1 := int32(r), int32(g), int32(b)
	yy := (19595*r1 + 38470*g1 + 7471*b1 + 1<<15) >> 16
	cb := ((-11056*r1 - 21712*g1 + 32768*b1 + 1<<15) >> 16) + 128
	cr := ((32768*r1 - 27440*g1 - 5328*b1 + 1<<15) >> 16) + 128
	return uint8(max(0, min(255, yy))), uint8(max(0, min(255, cb))), uint8(max(0, min(255, cr)))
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
	return validateBaselineJPEGWithSubsampling(data, wantComp, w, h, false)
}

func validateBaselineJPEGWithSubsampling(data []byte, wantComp, w, h int, chroma444 bool) error {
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
			if chroma444 {
				if payload[7] != 0x11 || payload[10] != 0x11 || payload[13] != 0x11 {
					return false
				}
			} else if payload[7] != 0x22 || payload[10] != 0x11 || payload[13] != 0x11 {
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

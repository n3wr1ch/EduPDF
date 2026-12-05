//go:build !js || !wasm

package pdfcomp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gen2brain/jpegli"
)

// region coordinates in jpegPSNR are relative to the origin of each image.
func checkJPEGPixels(src image.Image, b []byte, edges bool) error {
	size := src.Bounds().Size()
	rect := image.Rectangle{Max: size}
	_, gray := src.(*image.Gray)
	components := 3
	minDB := 30.0
	if gray {
		components = 1
		minDB = 32
	}
	if err := validateBaselineJPEG(b, components, size.X, size.Y); err != nil {
		return err
	}
	got, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return err
	}
	if got.Bounds() != rect {
		return fmt.Errorf("decoded bounds %v, want %v", got.Bounds(), rect)
	}
	if gray {
		if _, ok := got.(*image.Gray); !ok {
			return fmt.Errorf("decoded %T, want Gray", got)
		}
	} else {
		ycc, ok := got.(*image.YCbCr)
		if !ok || ycc.SubsampleRatio != image.YCbCrSubsampleRatio420 {
			return fmt.Errorf("expected YCbCr 4:2:0, decoded %T", got)
		}
	}
	regions := []image.Rectangle{rect}
	if edges {
		regions = append(regions,
			image.Rect(0, max(0, size.Y-8), size.X, size.Y),
			image.Rect(max(0, size.X-8), 0, size.X, size.Y),
		)
	}
	for _, region := range regions {
		if db := jpegPSNR(src, got, region); !(db >= minDB) {
			return fmt.Errorf("PSNR over %v = %.2f dB, want >= %.0f dB", region, db, minDB)
		}
	}
	return nil
}

func checkJPEGQ85(src image.Image, edges bool) error {
	data, backend, err := encodeJPEGWithBackend(src, 85)
	if err != nil {
		return err
	}
	wantBackend := jpegBackendJpegli
	if _, gray := src.(*image.Gray); gray {
		wantBackend = jpegBackendStdlib
	}
	if backend != wantBackend {
		return fmt.Errorf("backend %v, want %v for %T", backend, wantBackend, src)
	}
	return checkJPEGPixels(src, data, edges)
}

func TestEncodeJPEGColorBaseline420(t *testing.T) {
	src := jpegScanColor(193, 127)
	before := bytes.Clone(src.Pix)
	if err := checkJPEGQ85(src, false); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, src.Pix) {
		t.Fatal("RGBA source pixels changed")
	}
}

func TestEncodeJPEGGrayOneChannel(t *testing.T) {
	isolateJpegliHooks(t)
	jpegliInitFunc = func() { t.Fatal("Gray initialized jpegli") }
	jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
		t.Fatal("Gray invoked jpegli.Encode")
		return nil
	}
	if err := checkJPEGQ85(jpegScanGray(192, 128), false); err != nil {
		t.Fatal(err)
	}
}

func TestEncodeJPEGGrayNonMultipleOf8(t *testing.T) {
	for _, sz := range []image.Point{{1, 1}, {17, 19}, {101, 103}, {1241, 1754}} {
		t.Run(fmt.Sprintf("%dx%d", sz.X, sz.Y), func(t *testing.T) {
			src := jpegScanGray(sz.X, sz.Y)
			before := bytes.Clone(src.Pix)
			if err := checkJPEGQ85(src, true); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, src.Pix) {
				t.Fatal("Gray source pixels changed")
			}
		})
	}
}

func TestEncodeJPEGSubImages(t *testing.T) {
	colorSrc := jpegScanColor(144, 96)
	nrgba := image.NewNRGBA(colorSrc.Bounds())
	copy(nrgba.Pix, colorSrc.Pix) // scan is opaque
	sub := image.Rect(13, 7, 13+97, 7+61)
	for _, tc := range []struct {
		name string
		src  image.Image
	}{
		{"Gray", jpegScanGray(144, 96).SubImage(sub)},
		{"RGBA", colorSrc.SubImage(sub)},
		{"NRGBA", nrgba.SubImage(sub)},
		{"YCbCr420", jpegTestYCbCr(144, 96, image.YCbCrSubsampleRatio420).SubImage(sub)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkJPEGQ85(tc.src, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEncodeJPEGYCbCrSubsamplingNormalized(t *testing.T) {
	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio440,
		image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		t.Run(ratio.String(), func(t *testing.T) {
			src := jpegTestYCbCr(144, 96, ratio)
			if err := checkJPEGQ85(src, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEncodeJPEGYCbCr420OddSizes(t *testing.T) {
	for _, sz := range []image.Point{{17, 19}, {101, 103}, {1241, 1754}} {
		t.Run(fmt.Sprintf("%dx%d", sz.X, sz.Y), func(t *testing.T) {
			src := jpegTestYCbCr(sz.X, sz.Y, image.YCbCrSubsampleRatio420)
			y, cb, cr := bytes.Clone(src.Y), bytes.Clone(src.Cb), bytes.Clone(src.Cr)
			if err := checkJPEGQ85(src, true); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(y, src.Y) || !bytes.Equal(cb, src.Cb) || !bytes.Equal(cr, src.Cr) {
				t.Fatal("YCbCr source planes changed")
			}
		})
	}
}

func TestNormalizeForJpegliGrayPadding(t *testing.T) {
	src := jpegScanGray(42, 46).SubImage(image.Rect(7, 9, 24, 28)).(*image.Gray)
	img, comp := normalizeForJpegli(src)
	got, ok := img.(*image.Gray)
	if !ok || comp != 1 {
		t.Fatalf("normalized %T, components %d", img, comp)
	}
	if got.Bounds() != image.Rect(0, 0, 17, 19) || got.Stride != 17 || len(got.Pix) != 17*24 {
		t.Fatalf("gray layout: bounds %v, stride %d, len %d", got.Bounds(), got.Stride, len(got.Pix))
	}
	for y := range 24 {
		offset := src.PixOffset(7, 9+min(y, 18))
		if !bytes.Equal(got.Pix[y*17:(y+1)*17], src.Pix[offset:offset+17]) {
			t.Errorf("incorrect source or padding at row %d", y)
		}
	}
}

func resetJpegliStateForTest() {
	jpegliInitOnce = sync.Once{}
	jpegliDisabled.Store(false)
	jpegliPanics.Store(0)
}

// These tests replace process-wide hooks and run serially.
func isolateJpegliHooks(t *testing.T) {
	t.Helper()
	initFunc, encodeFunc, maxPixels := jpegliInitFunc, jpegliEncodeFunc, jpegliMaxPixels
	resetJpegliStateForTest()
	t.Cleanup(func() {
		jpegliInitFunc, jpegliEncodeFunc, jpegliMaxPixels = initFunc, encodeFunc, maxPixels
		resetJpegliStateForTest()
	})
}

func requireStdFallback(t *testing.T, img image.Image, quality int) {
	t.Helper()
	got, backend, err := encodeJPEGWithBackend(img, quality)
	if err != nil || backend != jpegBackendStdlib {
		t.Fatalf("backend=%v, err=%v, want stdlib", backend, err)
	}
	if !bytes.Equal(got, stdJPEGBytes(t, img, max(1, min(quality, 100)))) {
		t.Fatal("fallback differs from standard encoding of original image")
	}
	if _, err := jpeg.Decode(bytes.NewReader(got)); err != nil {
		t.Fatal(err)
	}
}

func TestEncodeJPEGFallbackOnError(t *testing.T) {
	isolateJpegliHooks(t)
	jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
		return errors.New("encoder failed")
	}
	requireStdFallback(t, jpegTestYCbCr(65, 63, image.YCbCrSubsampleRatio444), 85)
	if jpegliDisabled.Load() || jpegliPanics.Load() != 0 {
		t.Fatal("encoder error tripped panic breaker")
	}
}

func TestEncodeJPEGFallbackOnPanic(t *testing.T) {
	isolateJpegliHooks(t)
	calls := 0
	jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
		calls++
		panic("unreachable")
	}
	img := jpegScanColor(16, 16)
	for i := 1; i <= 4; i++ {
		requireStdFallback(t, img, 85)
		if jpegliDisabled.Load() != (i >= 3) || calls != min(i, 3) || jpegliPanics.Load() != int32(calls) {
			t.Fatalf("attempt %d: disabled=%v calls=%d panics=%d", i, jpegliDisabled.Load(), calls, jpegliPanics.Load())
		}
	}
}

func TestEncodeJPEGFallbackOnEmptyOrInvalid(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	sof := bytes.Index(valid, []byte{0xff, 0xc0})
	if sof < 0 {
		t.Fatal("expected stdlib SOF0")
	}
	set := func(offset int, v byte) []byte {
		b := bytes.Clone(valid)
		b[sof+offset] = v
		return b
	}
	rgb := bytes.Clone(valid)
	rgb[sof+10], rgb[sof+13], rgb[sof+16] = 'R', 'G', 'B'
	icc := append([]byte{0xff, 0xd8, 0xff, 0xe2, 0, 16}, []byte("ICC_PROFILE\x00\x01\x01")...)
	icc = append(icc, valid[2:]...)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil}, {"SOF2", set(1, 0xc2)}, {"one_component", stdJPEGBytes(t, jpegScanGray(48, 32), 85)},
		{"wrong_width", set(8, 47)}, {"wrong_sampling", set(11, 0x11)}, {"RGB", rgb},
		{"ICC", icc}, {"missing_EOI", valid[:len(valid)-2]}, {"trailing_byte", append(bytes.Clone(valid), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireFallbackForOutput(t, img, tc.data)
		})
	}
}

// Exercise output validation through the encoder so a rejected header must
// produce the standard library's complete encoding of the original pixels.
func requireFallbackForOutput(t *testing.T, img image.Image, output []byte) {
	t.Helper()
	isolateJpegliHooks(t)
	jpegliEncodeFunc = func(w io.Writer, _ image.Image, _ ...*jpegli.EncodingOptions) error {
		_, err := w.Write(output)
		return err
	}
	requireStdFallback(t, img, 85)
}

func TestEncodeJPEGFallbackOnEmptySOS(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	sos := bytes.Index(valid, []byte{0xff, 0xda})
	if sos < 0 {
		t.Fatal("missing SOS in stdlib fixture")
	}
	// Single baseline scan with three component selectors 1, 2, 3.
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"wrong_count", []byte{2, 1, 0, 2, 0x11, 0, 63, 0}},
		{"short_payload", []byte{3, 1, 0, 2, 0x11, 3, 0x11, 0, 63}},
		{"duplicate_selector", []byte{3, 1, 0, 2, 0x11, 2, 0x11, 0, 63, 0}},
		{"unknown_selector", []byte{3, 1, 0, 2, 0x11, 4, 0x11, 0, 63, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := append(bytes.Clone(valid[:sos+2]), 0, byte(len(tc.payload)+2))
			bad = append(bad, tc.payload...)
			// A stdlib color SOS has 2 marker + 2 length + 10 payload bytes.
			bad = append(bad, valid[sos+14:]...)
			requireFallbackForOutput(t, img, bad)
		})
	}
}

// Rebuild one header segment, preserving its marker, the other segments and
// the entropy-coded scan. The editor receives a private copy of the payload.
func editJPEGTestSegment(t *testing.T, data []byte, marker byte, edit func([]byte) []byte) []byte {
	t.Helper()
	var result []byte
	walkJPEGHeader(data, func(m byte, payload []byte, start, end int) bool {
		if m != marker {
			return true
		}
		payload = edit(bytes.Clone(payload))
		result = binary.BigEndian.AppendUint16(bytes.Clone(data[:start+2]), uint16(len(payload)+2))
		result = append(result, payload...)
		result = append(result, data[end:]...)
		return false
	})
	if result == nil {
		t.Fatalf("missing %02x in JPEG fixture", marker)
	}
	return result
}

func TestEncodeJPEGFallbackOnInvalidRestartIntervalLength(t *testing.T) {
	img := jpegScanColor(48, 32)
	raw := stdJPEGBytes(t, img, 85)
	t.Run("empty_payload", func(t *testing.T) {
		bad := append([]byte{0xff, 0xd8, 0xff, 0xdd, 0x00, 0x02}, raw[2:]...)
		if _, err := jpeg.DecodeConfig(bytes.NewReader(bad)); err != nil {
			t.Fatalf("unexpected config error: %v", err)
		}
		if _, err := jpeg.Decode(bytes.NewReader(bad)); err == nil {
			t.Fatal("stdlib decoded a DRI segment with no restart interval")
		}
		requireFallbackForOutput(t, img, bad)
	})
	t.Run("zero_interval", func(t *testing.T) {
		good := append([]byte{0xff, 0xd8, 0xff, 0xdd, 0x00, 0x04, 0x00, 0x00}, raw[2:]...)
		if err := validateBaselineJPEG(good, 3, 48, 32); err != nil {
			t.Fatal(err)
		}
		if _, err := jpeg.Decode(bytes.NewReader(good)); err != nil {
			t.Fatal(err)
		}
	})
}

func requirePNGFallbackForInvalidJPEG(t *testing.T, corrupt func([]byte) []byte) {
	t.Helper()
	const w, h = 48, 32
	img := jpegScanColor(w, h)
	want := stdJPEGBytes(t, img, 92)
	bad := corrupt(want)
	if validateBaselineJPEG(bad, 3, w, h) == nil {
		t.Error("invalid encoder output passed baseline validation")
	}
	var input bytes.Buffer
	if err := png.Encode(&input, img); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "scan.png")
	if err := os.WriteFile(src, input.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	isolateJpegliHooks(t)
	jpegliInitFunc = func() {}
	called := false
	jpegliEncodeFunc = func(w io.Writer, _ image.Image, _ ...*jpegli.EncodingOptions) error {
		called = true
		_, err := w.Write(bad)
		return err
	}
	out := filepath.Join(dir, "scan.pdf")
	if err := ConvertImageToA4PDF(src, out); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Equal(singlePageDCT(t, out).Raw, want) {
		t.Fatal("expected the rejected jpegli output to be replaced by the standard Q92 JPEG")
	}
}

func TestConvertPNGFallsBackOnReservedJPEGMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		segment []byte
	}{
		{"reserved", []byte{0xff, 0x02, 0, 2}},
		{"TEM", []byte{0xff, 0x01}},
		{"RST0_before_SOS", []byte{0xff, 0xd0}},
		{"DNL", []byte{0xff, 0xdc, 0, 4, 0, 32}},
		{"DAC", []byte{0xff, 0xcc, 0, 2}},
		{"EXP", []byte{0xff, 0xdf, 0, 3, 0}},
		{"JPG13", []byte{0xff, 0xfd, 0, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirePNGFallbackForInvalidJPEG(t, func(valid []byte) []byte {
				bad := append(bytes.Clone(valid[:2]), tc.segment...)
				return append(bad, valid[2:]...)
			})
		})
	}
}

func TestConvertPNGFallsBackOnInvalidDCHuffmanSymbol(t *testing.T) {
	// Redefine an in-use table at the end of the DHT segment. The payload
	// always contains exactly as many symbols as its length counts declare.
	dht := func(selector byte, symbols ...byte) func([]byte) []byte {
		return func(payload []byte) []byte {
			var table [17]byte
			table[0] = selector
			table[1] = byte(len(symbols)) // all codes have length one
			return append(append(payload, table[:]...), symbols...)
		}
	}
	for _, tc := range []struct {
		name   string
		marker byte
		edit   func([]byte) []byte
	}{
		{"DC_17", 0xc4, dht(0x00, 17)},
		{"AC_0x10", 0xc4, dht(0x10, 0x10)},
		{"AC_0x0b", 0xc4, dht(0x10, 0x0b)},
		{"oversubscribed", 0xc4, dht(0x00, 0, 1, 2)},
		{"zero_quantization", 0xdb, func(p []byte) []byte {
			p[len(p)-1] = 0
			return p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirePNGFallbackForInvalidJPEG(t, func(valid []byte) []byte {
				return editJPEGTestSegment(t, valid, tc.marker, tc.edit)
			})
		})
	}
}

func TestEncodeJPEGFallbackOnInvalidQuantizationTableSelector(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	if _, err := jpeg.Decode(bytes.NewReader(valid)); err != nil {
		t.Fatal(err)
	}
	bad := editJPEGTestSegment(t, valid, 0xc0, func(payload []byte) []byte {
		payload[8] = 4 // first component's quantization table
		return payload
	})
	if _, err := jpeg.Decode(bytes.NewReader(bad)); err == nil {
		t.Fatal("stdlib decoded a frame with quantization table selector 4")
	}
	requireFallbackForOutput(t, img, bad)
}

func TestEncodeJPEGBaselineTablesAndScan(t *testing.T) {
	// The single-component scan uses only Huffman table 0 in each class.
	valid := stdJPEGBytes(t, jpegScanGray(48, 32), 85)
	set := func(offset int, value byte) func([]byte) []byte {
		return func(p []byte) []byte {
			p[offset] = value
			return p
		}
	}
	for _, tc := range []struct {
		name   string
		marker byte
		edit   func([]byte) []byte
	}{
		{"DQT_precision", 0xdb, set(0, 0x10)},
		{"DQT_id", 0xdb, set(0, 4)},
		{"DQT_short_block", 0xdb, func(p []byte) []byte { return p[:len(p)-1] }},
		{"SOF_undefined_quant", 0xc0, set(8, 3)},
		{"DHT_class", 0xc4, set(0, 0x20)},
		{"DHT_id", 0xc4, set(0, 2)},
		{"DHT_short_counts", 0xc4, func(p []byte) []byte { return p[:16] }},
		{"DHT_short_values", 0xc4, func(p []byte) []byte { return p[:len(p)-1] }},
		{"SOS_undefined_DC", 0xda, set(2, 0x10)},
		{"SOS_undefined_AC", 0xda, set(2, 0x01)},
		{"SOS_Ss", 0xda, set(3, 1)},
		{"SOS_Se", 0xda, set(4, 62)},
		{"SOS_AhAl", 0xda, set(5, 0x01)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := editJPEGTestSegment(t, valid, tc.marker, tc.edit)
			if validateBaselineJPEG(bad, 1, 48, 32) == nil {
				t.Fatal("invalid baseline header accepted")
			}
		})
	}
	t.Run("defined_quant_3", func(t *testing.T) {
		data := editJPEGTestSegment(t, valid, 0xdb, set(0, 3))
		data = editJPEGTestSegment(t, data, 0xc0, set(8, 3))
		if err := validateBaselineJPEG(data, 1, 48, 32); err != nil {
			t.Fatal(err)
		}
		if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEncodeJPEGFallbackOnInvalidHuffmanSelector(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	sos := bytes.Index(valid, []byte{0xff, 0xda})
	if sos < 0 {
		t.Fatal("missing SOS in stdlib fixture")
	}
	for _, tc := range []struct {
		name      string
		component int
		tables    byte
	}{
		{"DC4", 0, 0x40},
		{"DC2", 1, 0x21},
		{"AC2", 2, 0x12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := bytes.Clone(valid)
			bad[sos+6+2*tc.component] = tc.tables
			if _, err := jpeg.Decode(bytes.NewReader(bad)); err == nil {
				t.Fatal("stdlib decoded a baseline scan with an invalid Huffman table selector")
			}
			requireFallbackForOutput(t, img, bad)
		})
	}
}

func TestEncodeJPEGFallbackOnAdobeAPP14MissingTransform(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	// Adobe version 100, zero flags, no color transform byte.
	bad := append(bytes.Clone(valid[:2]), 0xff, 0xee, 0, 13)
	bad = append(bad, "Adobe\x00\x64\x00\x00\x00\x00"...)
	bad = append(bad, valid[2:]...)
	requireFallbackForOutput(t, img, bad)
}

func TestEncodeJPEGFallbackOnAdobeRGBTransform(t *testing.T) {
	img := jpegScanColor(48, 32)
	valid := stdJPEGBytes(t, img, 85)
	for _, transform := range []byte{0, 1, 2} {
		t.Run(fmt.Sprintf("transform_%d", transform), func(t *testing.T) {
			b := append(bytes.Clone(valid[:2]), 0xff, 0xee, 0, 14)
			b = append(b, "Adobe"...)
			b = append(b, 0, 100, 0, 0, 0, 0, transform)
			b = append(b, valid[2:]...)
			if transform == 1 {
				if err := validateBaselineJPEG(b, 3, 48, 32); err != nil {
					t.Fatalf("rejected Adobe YCbCr: %v", err)
				}
				return
			}
			requireFallbackForOutput(t, img, b)
		})
	}
}

func TestEncodeJPEGFallbackOnInitFailure(t *testing.T) {
	isolateJpegliHooks(t)
	inits, encodes := 0, 0
	jpegliInitFunc = func() {
		inits++
		panic("init failed")
	}
	jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
		encodes++
		return errors.New("unexpected Encode after failed Init")
	}
	img := jpegScanColor(17, 19)
	for range 3 {
		requireStdFallback(t, img, 85)
	}
	if inits != 1 || encodes != 0 || !jpegliDisabled.Load() {
		t.Fatalf("init calls=%d, encode calls=%d, disabled=%v", inits, encodes, jpegliDisabled.Load())
	}
}

func TestEncodeJPEGFallbackOnPixelLimit(t *testing.T) {
	isolateJpegliHooks(t)
	jpegliMaxPixels = 31
	jpegliInitFunc = func() { t.Error("warmup started beyond pixel limit") }
	requireStdFallback(t, jpegScanColor(8, 4), 85)
}

func TestEncodeJPEGClampsQuality(t *testing.T) {
	isolateJpegliHooks(t)
	img := jpegScanColor(32, 32)
	for _, q := range []int{-8, 1000} {
		var quality int
		jpegliEncodeFunc = func(_ io.Writer, _ image.Image, opts ...*jpegli.EncodingOptions) error {
			quality = opts[0].Quality
			return errors.New("exercise fallback quality")
		}
		requireStdFallback(t, img, q)
		if want := min(100, max(1, q)); quality != want {
			t.Fatalf("quality %d clamped to %d, want %d", q, quality, want)
		}
	}
}

func TestEncodeJPEGConcurrent(t *testing.T) {
	isolateJpegliHooks(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Go(func() {
			<-start
			for run := range 8 {
				w, h := 48+worker, 32+run
				var src image.Image
				switch (worker + run) % 4 {
				case 0:
					src = jpegScanGray(w, h)
				case 1:
					src = jpegScanColor(w, h)
				case 2:
					src = jpegTestYCbCr(w, h, image.YCbCrSubsampleRatio420)
				case 3:
					src = jpegTestYCbCr(w, h, image.YCbCrSubsampleRatio422)
				}
				if err := checkJPEGQ85(src, false); err != nil {
					t.Errorf("worker %d run %d %T (%dx%d): %v", worker, run, src, w, h, err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestEncodeOneJobUsesJpegli(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  image.Image
		gray bool
	}{
		{"color", jpegScanColor(160, 96), false},
		{"gray", jpegScanGray(160, 96), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sz := tc.src.Bounds().Size()
			job := imageJob{
				w: sz.X, h: sz.Y, origRawLen: sz.X * sz.Y * 3,
				decodeTried: true, decodeOK: true, decoded: tc.src, decodedGray: tc.gray,
			}
			result := encodeOneJob(&job, passSpec{DPI: 150, Quality: 85}, true)
			if !result.changed || result.isGray != tc.gray || result.newW != sz.X || result.newH != sz.Y {
				t.Fatalf("job: changed=%v, gray=%v, size=%dx%d", result.changed, result.isGray, result.newW, result.newH)
			}
			if err := checkJPEGPixels(tc.src, result.jpegBytes, false); err != nil {
				t.Fatal(err)
			}
			want, backend, err := encodeJPEGWithBackend(tc.src, 85)
			wantBackend := jpegBackendJpegli
			if tc.gray {
				wantBackend = jpegBackendStdlib
			}
			if err != nil || backend != wantBackend || !bytes.Equal(result.jpegBytes, want) {
				t.Fatalf("job differs from expected Q85 encoding, backend=%v, want %v, err=%v", backend, wantBackend, err)
			}
		})
	}
}

func TestEncodeOneJobGrayNotLargerThanStdlibAtLowQuality(t *testing.T) {
	for _, tc := range []struct{ quality, dpi, w, h int }{
		{32, 0, 1241, 1754}, {38, 0, 1241, 1754}, {50, 0, 1241, 1754},
		{32, 60, 496, 701}, {38, 75, 620, 877}, {50, 95, 786, 1111},
	} {
		t.Run(fmt.Sprintf("Q%d_%ddpi_%dx%d", tc.quality, tc.dpi, tc.w, tc.h), func(t *testing.T) {
			src := jpegScanGray(tc.w, tc.h)
			job := imageJob{
				w: tc.w, h: tc.h, origRawLen: len(src.Pix),
				decodeTried: true, decodeOK: true, decoded: src, decodedGray: true,
			}
			r := encodeOneJob(&job, passSpec{DPI: tc.dpi, Quality: tc.quality}, true)
			if !r.changed || !r.isGray || r.newW != tc.w || r.newH != tc.h {
				t.Fatalf("unexpected gray job changed=%t gray=%t %dx%d", r.changed, r.isGray, r.newW, r.newH)
			}
			standard := stdJPEGBytes(t, src, tc.quality)
			if !bytes.Equal(r.jpegBytes, standard) {
				t.Fatalf("Q%d gray job differs from stdlib: got %d bytes, stdlib %d", tc.quality, len(r.jpegBytes), len(standard))
			}
		})
	}
}

func TestMRCSealPatchSkipsWhen444Unavailable(t *testing.T) {
	isolateJpegliHooks(t)
	jpegliDisabled.Store(true)

	img := buildSealScanPageRGBA(1200, 1600, true)
	w, h := img.Rect.Dx(), img.Rect.Dy()
	job := imageJob{w: w, h: h, origRawLen: w * h * 3}
	encoded := job.encodeMRC(img, 300, 85, w*h/2, true)
	if !encoded.changed || encoded.kind != kindMRC {
		t.Fatalf("expected MRC encoding even when 4:4:4 patch encoder is unavailable, got changed=%v kind=%v", encoded.changed, encoded.kind)
	}
	if len(encoded.sealPatches) != 0 {
		t.Fatalf("expected 0 seal patches when true 4:4:4 JPEG encoding is unavailable, got %d", len(encoded.sealPatches))
	}
	if _, _, err := encodeJPEG444WithBackend(img.SubImage(image.Rect(0, 0, 64, 64)), 85); err == nil {
		t.Fatal("expected encodeJPEG444WithBackend to return error instead of falling back to 4:2:0")
	}
}

func TestEncodePassParallelReleasesBudgetAfterEncoderPanic(t *testing.T) {
	old := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })
	// Each job claims the entire budget without allocating its simulated pixels.
	jobs := make([]imageJob, 4)
	for i := range jobs {
		jobs[i] = imageJob{objNr: i + 1, w: 32000, h: 32000, origRawLen: 100}
	}
	var calls atomic.Int32
	encoder := func(job *imageJob, _ passSpec, _ bool) encodedImageResult {
		calls.Add(1)
		if job.objNr != len(jobs) {
			panic("injected encoder failure")
		}
		return encodedImageResult{changed: true, jpegBytes: []byte{1}}
	}
	done := make(chan []encodedImageResult, 1)
	go func() {
		results, _ := encodePassParallelWithEncoder(jobs, passSpec{}, false, encoder)
		done <- results
	}()
	select {
	case results := <-done:
		if calls.Load() != int32(len(jobs)) {
			t.Fatal("some jobs never acquired the budget")
		}
		for i, r := range results {
			if r.changed != (i == len(jobs)-1) {
				t.Errorf("job %d: changed=%v", i, r.changed)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("memory budget remained locked after panic")
	}
}

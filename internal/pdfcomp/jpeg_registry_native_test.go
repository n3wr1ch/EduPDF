//go:build !js || !wasm

package pdfcomp

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/jpegli"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestPDFImportWithUnavailableJpegliRuntime(t *testing.T) {
	isolateJpegliHooks(t)
	scan := jpegScanColor(32, 32)
	plain := stdJPEGBytes(t, scan, 92)
	if _, err := jpeg.DecodeConfig(bytes.NewReader(plain)); err != nil {
		t.Fatalf("standard JPEG config: %v", err)
	}
	if os.Getenv("EDUPDF_TEST_BROKEN_JPEGLI") == "1" {
		// In this mode the dependency's runtime itself is disabled. Prove
		// that the registry cannot read even a small, ordinary JPEG.
		usable := func() (ok bool) {
			defer func() { _ = recover() }()
			_, format, err := image.DecodeConfig(bytes.NewReader(plain))
			return err == nil && format == "jpeg"
		}()
		if usable {
			t.Fatal("fault injection did not disable JPEG registry decoding")
		}
	} else {
		jpegliEncodeFunc = func(io.Writer, image.Image, ...*jpegli.EncodingOptions) error {
			panic("unavailable jpegli runtime")
		}
	}
	withExif, _ := makeJPEGWithLargeAPP1(t, 32, 32, 6144, 1)
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, scan); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Run("BuildPDFFromJPEGsWithOptions", func(t *testing.T) {
		out := filepath.Join(dir, "webview.pdf")
		if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(withExif)}, nil, out, int64(len(withExif)), TargetEdufineBytes); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(singlePageDCT(t, out).Raw, withExif) {
			t.Fatal("WebView source JPEG changed")
		}
	})
	for _, tc := range []struct {
		name        string
		input, want []byte
	}{
		{"scan.jpg", withExif, withExif},
		{"scan.png", pngBuf.Bytes(), plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(dir, tc.name)
			if err := os.WriteFile(src, tc.input, 0o600); err != nil {
				t.Fatal(err)
			}
			out := src + ".pdf"
			if err := ConvertImageToA4PDF(src, out); err != nil {
				t.Fatal(err)
			}
			raw := singlePageDCT(t, out).Raw
			if !bytes.Equal(raw, tc.want) {
				t.Fatal("unexpected JPEG bytes in PDF")
			}
			if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
				t.Fatal(err)
			}
		})
	}
	if !jpegliDisabled.Load() && jpegliPanics.Load() == 0 {
		t.Fatal("PNG conversion did not exercise jpegli failure")
	}
	t.Run("CMYK", func(t *testing.T) {
		raw := build4CompAdobeJPEG(32, 32, 0, [4]byte{255, 255, 255, 255}, [4]byte{255, 255, 255, 0})
		out := filepath.Join(dir, "cmyk-page.pdf")
		if _, err := BuildPDFFromJPEGsWithOptions([]string{base64.StdEncoding.EncodeToString(raw)}, nil, out, int64(len(raw)), TargetEdufineBytes); err != nil {
			t.Fatal(err)
		}
		sd := singlePageDCT(t, out)
		if !bytes.Equal(sd.Raw, raw) || sd.Dict["ColorSpace"] != types.Name("DeviceCMYK") {
			t.Fatal("WebView page lost its CMYK JPEG")
		}
		src := filepath.Join(dir, "cmyk.jpg")
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ConvertImageToA4PDF(src, src+".pdf"); err != nil {
			t.Fatal(err)
		}
		sd = singlePageDCT(t, src+".pdf")
		if _, err := jpeg.Decode(bytes.NewReader(sd.Raw)); err != nil || sd.Dict["ColorSpace"] != types.Name("DeviceRGB") {
			t.Fatalf("converted CMYK scan: color space %v, decode error %v", sd.Dict["ColorSpace"], err)
		}
	})
}

package pdfcomp

import (
	"bytes"
	"context"
	"image/jpeg"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func TestCTMUnfilteredInlineImagePreservesKnownPlacement(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "inline", 1, 2000, 2000)
	ctx, page, _ := ctmTestPage(t, base)
	page.Update("Contents", ctmTestStream(t, ctx, "BI /W 1 /H 1 /BPC 8 /CS /G ID x EI q 72 0 0 72 0 0 cm /Scan Do Q", nil))
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 {
		t.Fatalf("got %d image jobs, want 1", len(jobs))
	}
	job := jobs[0]
	if !job.hasDisplaySize || job.displayWPt != 72 || job.displayHPt != 72 {
		t.Fatalf("placement known=%v, %gx%g pt, want 72x72", job.hasDisplaySize, job.displayWPt, job.displayHPt)
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
	config, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != 150 || config.Height != 150 {
		t.Fatalf("JPEG is %dx%d px, want 150x150", config.Width, config.Height)
	}
}

func TestCTMInlineEscapedDeviceColorSpaceMatchesPlainName(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "escaped-colorspace", 1, 2000, 2000)
	for _, tc := range []struct {
		name, inline string
		known        bool
	}{
		{"plain G", "BI /W 1 /H 1 /BPC 8 /CS /G ID x EI", true},
		{"escaped G", "BI /W 1 /H 1 /BPC 8 /CS /#47 ID x EI", true},
		{"escaped DeviceGray", "BI /W 1 /H 1 /BPC 8 /ColorSpace /Device#47ray ID x EI", true},
		{"escaped key and RGB", "BI /W 1 /H 1 /BPC 8 /#43S /#44evice#52#47#42 ID xyz EI", true},
		{"lowercase hex CMYK", "BI /W 1 /H 1 /BPC 8 /CS /C#4dYK ID wxyz EI", true},
		{"truncated escape", "BI /W 1 /H 1 /BPC 8 /CS /#4 ID x EI", false},
		{"invalid hex escape", "BI /W 1 /H 1 /BPC 8 /CS /#4G ID x EI", false},
		{"unsupported decoded name", "BI /W 1 /H 1 /BPC 8 /CS /#5A ID x EI", false},
		{"value without slash", "BI /W 1 /H 1 /BPC 8 /CS G ID x EI", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, _ := ctmTestPage(t, base)
			page.Update("Contents", ctmTestStream(t, ctx, tc.inline+" q 72 0 0 72 0 0 cm /Scan Do Q", nil))
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			job := jobs[0]
			if job.hasDisplaySize != tc.known {
				t.Errorf("known = %t, want %t", job.hasDisplaySize, tc.known)
			}
			wantPixels := 1754
			if tc.known {
				wantPixels = 150
				if job.displayWPt != 72 || job.displayHPt != 72 {
					t.Errorf("placement is %gx%g pt, want 72x72", job.displayWPt, job.displayHPt)
				}
			}
			results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Width != wantPixels || cfg.Height != wantPixels {
				t.Errorf("JPEG is %dx%d px, want %dx%d", cfg.Width, cfg.Height, wantPixels, wantPixels)
			}
		})
	}
}

func TestCTMInlineImagePayloadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{"row padding and CRLF", "BI /Width 1 /Height 2 /BitsPerComponent 2 /ColorSpace /DeviceRGB ID\r\n(] EI", true},
		{"image mask", "BI /W 9 /H 1 /IM true ID %/ EI", true},
		{"escaped color space", "BI /W 1 /H 1 /BPC 8 /CS /#47 ID x EI", true},
		{"bad color space escape", "BI /W 1 /H 1 /BPC 8 /CS /#4 ID x EI", false},
		{"binary EI and leading space", "BI /W 1 /H 1 /BPC 16 /CS /CMYK ID  EI Q  x EI", true},
		{"filter", "BI /W 1 /H 1 /BPC 8 /CS /G /F /Fl ID x EI", false},
		{"indexed", "BI /W 1 /H 1 /BPC 8 /CS /I ID x EI", false},
		{"missing BPC", "BI /W 1 /H 1 /CS /RGB ID xyz EI", false},
		{"missing dictionary value at ID", "BI /W 1 /H 1 /BPC 8 /CS /G /I ID ID x EI", false},
		{"unsupported BPC", "BI /W 1 /H 1 /BPC 3 /CS /G ID x EI", false},
		{"incorrect length", "BI /W 1 /H 1 /BPC 8 /CS /G ID xy EI", false},
		{"overflow", "BI /W 9223372036854775807 /H 2 /BPC 16 /CS /CMYK ID x EI", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := displaySizeCollector{}
			if got := c.scan([]byte(tc.content), nil, pdfMatrix{1, 0, 0, 1, 0, 0}); got != tc.want {
				t.Fatalf("scan returned %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCTMMatrixMultiplication(t *testing.T) {
	rotateAndTranslate := pdfMatrix{0, 1, -1, 0, 200, 100}
	scaleAndTranslate := pdfMatrix{2, 0, 0, 3, 4, 5}
	want := pdfMatrix{0, 3, -2, 0, 404, 305}
	if got := matrixMul(rotateAndTranslate, scaleAndTranslate); got != want {
		t.Fatalf("PDF row-vector product = %v, want %v", got, want)
	}
}

func ctmTestPage(t *testing.T, path string) (*model.Context, types.Dict, types.IndirectRef) {
	t.Helper()
	ctx, err := readPDFContext(path)
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	for nr, entry := range ctx.Table {
		if sd, ok := entry.Object.(types.StreamDict); ok && sd.Image() {
			ref := *types.NewIndirectRef(nr, *entry.Generation)
			page.Update("Resources", types.Dict{"XObject": types.Dict{"Scan": ref}})
			return ctx, page, ref
		}
	}
	t.Fatal("fixture has no image")
	return nil, nil, types.IndirectRef{}
}

func ctmTestStream(t *testing.T, ctx *model.Context, content string, dict types.Dict) types.IndirectRef {
	t.Helper()
	sd, err := ctx.NewStreamDictForBuf([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range dict {
		sd.Update(k, v)
	}
	if err := sd.Encode(); err != nil {
		t.Fatal(err)
	}
	sd.Content = nil
	ref, err := ctx.IndRefForNewObject(*sd)
	if err != nil {
		t.Fatal(err)
	}
	return *ref
}

func TestCTMResizeToDisplaySize(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "scan", 1, 2000, 2000)
	for _, tc := range []struct {
		name, content                string
		dpi, wantW, wantH, wantPixel int
		hasSMask                     bool
	}{
		{"one inch", "72 0 0 72 0 0 cm /Scan Do", 150, 72, 72, 150, false},
		{"largest placement", "q 288 0 0 288 0 0 cm /Scan Do Q q 72 0 0 72 0 0 cm /Scan Do Q", 150, 288, 288, 600, false},
		{"stretched", "72 0 0 288 0 0 cm /Scan Do", 150, 72, 288, 600, false},
		{"rotation", "0 144 -144 0 200 100 cm /Scan Do", 150, 144, 144, 300, false},
		{"pass zero", "72 0 0 72 0 0 cm /Scan Do", 0, 72, 72, 2000, false},
		{"soft mask", "72 0 0 72 0 0 cm /Scan Do", 150, 72, 72, 2000, true},
		{"unknown placement", "(unterminated /Scan Do", 150, 0, 0, 1754, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			page.Update("Contents", ctmTestStream(t, ctx, tc.content, nil))
			if tc.hasSMask {
				mask := ctmTestStream(t, ctx, strings.Repeat("\x80", 96*64), types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Image"), "ColorSpace": types.Name("DeviceGray"),
					"Width": types.Integer(96), "Height": types.Integer(64), "BitsPerComponent": types.Integer(8),
				})
				source := ctx.Table[img.ObjectNumber.Value()].Object.(types.StreamDict)
				source.Update("SMask", mask)
			}
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			job := &jobs[0]
			if job.hasDisplaySize != (tc.wantW > 0) || job.displayWPt != float64(tc.wantW) || job.displayHPt != float64(tc.wantH) {
				t.Fatalf("placement known=%v, %gx%g pt, want %dx%d", job.hasDisplaySize, job.displayWPt, job.displayHPt, tc.wantW, tc.wantH)
			}
			if job.hasSMask != tc.hasSMask {
				t.Fatalf("hasSMask is %v, want %v", job.hasSMask, tc.hasSMask)
			}
			spec := passSpec{DPI: tc.dpi, Quality: 85}
			results, _ := encodePassParallel(jobs, spec, true)
			jpg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
			if err != nil {
				t.Fatal(err)
			}
			if jpg.Width != tc.wantPixel || jpg.Height != tc.wantPixel {
				t.Fatalf("JPEG is %dx%d px, want %dx%d", jpg.Width, jpg.Height, tc.wantPixel, tc.wantPixel)
			}
			if tc.name == "one inch" || tc.hasSMask {
				out := filepath.Join(t.TempDir(), "compressed.pdf")
				if _, _, err := applyEncodedResultsAndWrite(ctx, jobs, results, out); err != nil {
					t.Fatal(err)
				}
				written, err := readPDFContext(out)
				if err != nil {
					t.Fatal(err)
				}
				page, _, _, err := written.PageDict(context.Background(), 1, false)
				if err != nil {
					t.Fatal(err)
				}
				res, err := written.DereferenceDict(page["Resources"])
				if err != nil {
					t.Fatal(err)
				}
				xobj, err := written.DereferenceDict(res["XObject"])
				if err != nil {
					t.Fatal(err)
				}
				sd, _, err := written.DereferenceStreamDict(xobj["Scan"])
				if err != nil || sd == nil {
					t.Fatalf("unreadable output image: %v", err)
				}
				if w, h, ok := resolveImageDimensions(written, sd); !ok || w != tc.wantPixel || h != tc.wantPixel {
					t.Fatalf("written image has dimensions %dx%d, want %dx%d", w, h, tc.wantPixel, tc.wantPixel)
				}
				if tc.hasSMask {
					ref, ok := sd.Dict["SMask"].(types.IndirectRef)
					if !ok {
						t.Fatal("missing output soft mask reference")
					}
					mask, _, err := written.DereferenceStreamDict(ref)
					if err != nil || mask == nil {
						t.Fatalf("unreadable output soft mask: %v", err)
					}
					if w, h, ok := resolveImageDimensions(written, mask); !ok || w != 96 || h != 64 {
						t.Fatalf("written soft mask has dimensions %dx%d, want 96x64", w, h)
					}
				}
			}
		})
	}
}

func TestCTMContentsArrayMatchesConcatenatedBytes(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "contents", 1, 2000, 2000)
	const first, second = "q 288 0 0 288 0 0 c", "m /Scan Do Q"
	for _, name := range []string{"single stream", "split cm operator"} {
		t.Run(name, func(t *testing.T) {
			ctx, page, _ := ctmTestPage(t, base)
			if name == "single stream" {
				page.Update("Contents", ctmTestStream(t, ctx, first+second, nil))
			} else {
				page.Update("Contents", types.Array{ctmTestStream(t, ctx, first, nil), ctmTestStream(t, ctx, second, nil)})
			}
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			if job := jobs[0]; !job.hasDisplaySize || job.displayWPt != 288 || job.displayHPt != 288 {
				t.Errorf("placement known=%v, %gx%g pt, want 288x288 pt", job.hasDisplaySize, job.displayWPt, job.displayHPt)
			}
			results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
			jpg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
			if err != nil {
				t.Fatal(err)
			}
			if jpg.Width != 600 || jpg.Height != 600 {
				t.Errorf("JPEG is %dx%d px, want 600x600", jpg.Width, jpg.Height)
			}
		})
	}
}

func TestCTMContentsArrayAmbiguousBoundaryKeepsLargerPlacement(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "qq", 1, 2000, 2000)
	ctx, page, _ := ctmTestPage(t, base)
	page.Update("Contents", types.Array{
		ctmTestStream(t, ctx, "q 0.25 0 0 0.25 0 0 cm Q", nil),
		ctmTestStream(t, ctx, "q 288 0 0 288 0 0 cm /Scan Do Q", nil),
	})
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 {
		t.Fatalf("got %d image jobs, want 1", len(jobs))
	}
	if job := jobs[0]; job.hasDisplaySize && job.displayWPt < 288 {
		t.Errorf("shared boundary produced a %g pt placement, want at least 288 pt", job.displayWPt)
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
	if results[0].newW < 600 {
		t.Errorf("encoded width is %d px, want at least 600", results[0].newW)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width < 600 {
		t.Errorf("JPEG width is %d px, want at least 600", cfg.Width)
	}
	t.Logf("known=%t, placement %gx%g pt, JPEG %dx%d px", jobs[0].hasDisplaySize, jobs[0].displayWPt, jobs[0].displayHPt, cfg.Width, cfg.Height)
}

func TestCTMContentsArrayAmbiguousBoundaryFailureFallsBack(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "contents-fallback", 1, 128, 128)
	for _, tc := range []struct{ name, first, second string }{
		{"spaced reading fails", "q 72 0 0 72 0 0 cm /Scan Do Q 1", "2 0 0 1 0 0 cm"},
		{"joined reading fails", "q 72 0 0 72 0 0 cm /Scan Do", "Q"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, _ := ctmTestPage(t, base)
			page.Update("Contents", types.Array{
				ctmTestStream(t, ctx, tc.first, nil),
				ctmTestStream(t, ctx, tc.second, nil),
			})
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			if job := jobs[0]; job.hasDisplaySize {
				t.Fatalf("placement is still known at %gx%g pt after a failed reading", job.displayWPt, job.displayHPt)
			}
		})
	}
}

func TestCTMContentsAmbiguousBoundaryOffsets(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "boundary-offsets", 1, 128, 128)
	for _, tc := range []struct {
		name   string
		parts  []string
		want   []int
		spaced string
	}{
		{"Q|q", []string{"q Q", "q Q"}, []int{3}, "q Q q Q"},
		{"c|m", []string{"0 0 c", "m"}, []int{5}, "0 0 c m"},
		{"newline", []string{"q Q\n", "q Q"}, nil, "q Q\nq Q"},
		{"leading space", []string{"q Q", " q Q"}, nil, "q Q q Q"},
		{"name delimiter", []string{"q", "/Scan Do Q"}, nil, "q/Scan Do Q"},
		{"closing delimiter", []string{"(a)", "Tj"}, nil, "(a)Tj"},
		{"empty stream between", []string{"q Q", "", "q Q"}, []int{3}, "q Q q Q"},
		{"every boundary", []string{"q", "Q", "q", "Q"}, []int{1, 2, 3}, "q Q q Q"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, _ := ctmTestPage(t, base)
			var contents types.Array
			for _, part := range tc.parts {
				contents = append(contents, ctmTestStream(t, ctx, part, nil))
			}
			page.Update("Contents", contents)
			c := displaySizeCollector{ctx: ctx}
			data, breaks, ok := c.pageContents(page)
			if !ok {
				t.Fatal("could not read Contents array")
			}
			if want := strings.Join(tc.parts, ""); string(data) != want {
				t.Errorf("joined contents = %q, want %q", data, want)
			}
			if !slices.Equal(breaks, tc.want) {
				t.Errorf("breaks = %v, want %v", breaks, tc.want)
			}
			if spaced := string(withBoundarySpaces(data, breaks)); spaced != tc.spaced {
				t.Errorf("spaced contents = %q, want %q", spaced, tc.spaced)
			}
		})
	}
}

func TestCTMOversizedPageStillDownsamplesAtLowDPI(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "oversized", 1, 4000, 3000)
	ctx, page, _ := ctmTestPage(t, base)
	page.Update("MediaBox", types.NewNumberArray(0, 0, 4000, 3000))
	page.Update("Contents", ctmTestStream(t, ctx, "4000 0 0 3000 0 0 cm /Scan Do", nil))
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 || !jobs[0].hasDisplaySize || jobs[0].displayWPt != 4000 || jobs[0].displayHPt != 3000 {
		t.Fatal("image should cover the oversized 4000x3000 pt page")
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 75, Quality: 38}, false)
	limit := int(math.Round(16.54 * 75))
	if got := results[0]; !got.changed || got.newW != limit {
		t.Fatalf("JPEG is %dx%d px, want long edge %d px", got.newW, got.newH, limit)
	}
}

func TestCTMFormMatrixOnA3(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "a3", 1, 2000, 1400)
	ctx, page, img := ctmTestPage(t, base)
	form := ctmTestStream(t, ctx, "/Photo Do", types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"),
		"BBox": types.NewNumberArray(0, 0, 1, 1), "Matrix": types.NewNumberArray(.5, 0, 0, .5, 0, 0),
		"Resources": types.Dict{"XObject": types.Dict{"Photo": img}},
	})
	page.Update("MediaBox", types.NewNumberArray(0, 0, 1190, 842))
	page.Update("Resources", types.Dict{"XObject": types.Dict{"Form1": form}})
	page.Update("Contents", ctmTestStream(t, ctx, "2380 0 0 1684 0 0 cm /Form1 Do", nil))
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 || !jobs[0].hasDisplaySize || jobs[0].displayWPt != 1190 || jobs[0].displayHPt != 842 {
		t.Fatal("nested image should cover the A3 page at 1190x842 pt")
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
	if got := results[0]; !got.changed || got.newW != 2000 || got.newH != 1400 {
		t.Fatalf("A3 JPEG is %dx%d, want source resolution 2000x1400", got.newW, got.newH)
	}
}

func TestCTMGraphicsStateAcrossContentStreams(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "state", 2, 128, 128)
	ctx, page, img := ctmTestPage(t, base)
	// The form inherits the page resources. The rotation swaps the two differently
	// scaled axes, which detects matrix multiplication in the wrong order.
	form := ctmTestStream(t, ctx, "0 1 -1 0 0 0 cm /Scan Do", types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
	})
	page.Update("Resources", types.Dict{"XObject": types.Dict{"Form1": form, "Scan": img}})
	page.Update("UserUnit", types.Integer(2))
	first := ctmTestStream(t, ctx, `q 999 0 0 999 0 0 cm
		% /Scan Do
		BT [(literal (nested) \( /Scan Do \)) <2f5363616e20446f>] TJ ET
		/Span << /Props << /Text ( /Scan Do ) >> >> BDC EMC
		Q q 100 0 0 40 0 0 cm`, nil)
	second := ctmTestStream(t, ctx, "/Form1 Do Q", nil)
	page.Update("Contents", types.Array{first, second})
	page2, _, _, err := ctx.PageDict(context.Background(), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	page2.Update("Resources", types.Dict{"XObject": types.Dict{"Shared": img}})
	page2.Update("Contents", ctmTestStream(t, ctx, "90 0 0 25 0 0 cm /S#68ared Do", nil))
	got := collectImageDisplaySizes(ctx)[img.ObjectNumber.Value()]
	if got.wPt != 90 || got.hPt != 200 {
		t.Fatalf("got %gx%g pt, want max of rotated 80x200 and shared 90x25", got.wPt, got.hPt)
	}
}

func TestCTMSharedFormBudgetSpansPages(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "shared-form", 2, 128, 128)
	ctx, first, img := ctmTestPage(t, base)
	const formContent = "/Photo Do"
	form := ctmTestStream(t, ctx, formContent, types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
		"Resources": types.Dict{"XObject": types.Dict{"Photo": img}},
	})
	second, _, _, err := ctx.PageDict(context.Background(), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []types.Dict{first, second} {
		page.Update("Resources", types.Dict{"XObject": types.Dict{"SharedForm": form}})
	}
	first.Update("Contents", ctmTestStream(t, ctx, "72 0 0 72 0 0 cm /SharedForm Do", nil))
	second.Update("Contents", ctmTestStream(t, ctx, "288 0 0 288 0 0 cm /SharedForm Do", nil))
	if got := collectDisplaySizesWithFormBudget(ctx, 2*len(formContent))[img.ObjectNumber.Value()]; got != (imageDisplaySize{288, 288}) {
		t.Fatalf("two complete Form scans produced %v, want 288x288 pt", got)
	}
	if got, known := collectDisplaySizesWithFormBudget(ctx, len(formContent))[img.ObjectNumber.Value()]; known {
		t.Fatalf("second page exceeded the document Form budget but image placement is still known: %v", got)
	}
}

func TestCTMDamagedAndCyclicForms(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "forms", 1, 128, 128)
	ctx, page, img := ctmTestPage(t, base)
	badImg, err := ctx.IndRefForNewObject(ctx.Table[img.ObjectNumber.Value()].Object.Clone())
	if err != nil {
		t.Fatal(err)
	}
	loopRefs := types.Dict{}
	form := types.Dict{"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1)}
	form.Update("Resources", types.Dict{"XObject": loopRefs})
	loop := ctmTestStream(t, ctx, "/Self Do", form)
	loopRefs.Update("Self", loop)
	form.Update("Resources", types.Dict{"XObject": types.Dict{"DamagedImage": *badImg}})
	broken := ctmTestStream(t, ctx, "/DamagedImage Do", form)
	sd := ctx.Table[broken.ObjectNumber.Value()].Object.(types.StreamDict)
	sd.Raw = []byte("invalid zlib")
	ctx.Table[broken.ObjectNumber.Value()].Object = sd
	malformed := ctmTestStream(t, ctx, "999 0 0 999 0 0 cm /DamagedImage Do (truncated", form)
	page.Update("Resources", types.Dict{"XObject": types.Dict{"Loop": loop, "Bad": broken, "Truncated": malformed, "Scan": img}})
	page.Update("Contents", ctmTestStream(t, ctx, "/Loop Do /Bad Do /Truncated Do q 72 0 0 36 0 0 cm /Scan Do Q", nil))
	sizes := collectImageDisplaySizes(ctx)
	if _, ok := sizes[badImg.ObjectNumber.Value()]; ok {
		t.Error("image in damaged form has a partial placement")
	}
	got := sizes[img.ObjectNumber.Value()]
	if got.wPt != 72 || got.hPt != 36 {
		t.Fatalf("valid page placement after damaged forms was %gx%g pt, want 72x36", got.wPt, got.hPt)
	}
}

func ctmStampFixture(t *testing.T, base, appearance string, stateDict bool) *model.Context {
	t.Helper()
	ctx, page, img := ctmTestPage(t, base)
	page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))
	form := ctmTestStream(t, ctx, "/Photo Do", types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
		"Resources": types.Dict{"XObject": types.Dict{"Photo": img}},
	})
	ap := types.Dict{appearance: form}
	if appearance != "N" {
		ap.Update("N", ctmTestStream(t, ctx, "", types.Dict{
			"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
			"Resources": types.Dict{},
		}))
	}
	stamp := types.Dict{
		"Type": types.Name("Annot"), "Subtype": types.Name("Stamp"),
		"Rect": types.NewNumberArray(0, 0, 576, 576), "F": types.Integer(4), "AP": ap,
	}
	if stateDict {
		ap.Update(appearance, types.Dict{"On": form})
		stamp.Update("AS", types.Name("On"))
	}
	annot, err := ctx.IndRefForNewObject(stamp)
	if err != nil {
		t.Fatal(err)
	}
	page.Update("Annots", types.Array{*annot})
	return ctx
}

func TestCTMSharedImageInStampAppearanceKeepsPrintResolution(t *testing.T) {
	dir := t.TempDir()
	base := buildLargeScannedPDF(t, dir, "stamp-base", 1, 2000, 2000)
	ctx := ctmStampFixture(t, base, "N", false)
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 {
		t.Fatalf("got %d image jobs, want 1 shared image", len(jobs))
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
	out := filepath.Join(dir, "compressed-stamp.pdf")
	if _, _, err := applyEncodedResultsAndWrite(ctx, jobs, results, out); err != nil {
		t.Fatal(err)
	}
	written, err := readPDFContext(out)
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, err := written.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	annots, err := written.DereferenceArray(page["Annots"])
	if err != nil || len(annots) != 1 {
		t.Fatalf("expected one output stamp, got %v (%v)", annots, err)
	}
	dict := func(obj types.Object) types.Dict {
		t.Helper()
		d, err := written.DereferenceDict(obj)
		if err != nil || d == nil {
			t.Fatalf("missing output dictionary for %v: %v", obj, err)
		}
		return d
	}
	appearance := dict(dict(annots[0])["AP"])
	form, _, err := written.DereferenceStreamDict(appearance["N"])
	if err != nil || form == nil {
		t.Fatalf("unreadable stamp appearance: %v", err)
	}
	imageRef := dict(dict(form.Dict["Resources"])["XObject"])["Photo"]
	pageImage := dict(dict(page["Resources"])["XObject"])["Scan"]
	if imageRef != pageImage {
		t.Fatalf("output stamp uses %v, body uses %v; expected shared image", imageRef, pageImage)
	}
	sd, _, err := written.DereferenceStreamDict(imageRef)
	if err != nil || sd == nil {
		t.Fatalf("unreadable stamp image: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(sd.Raw))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width < 1200 || cfg.Height < 1200 {
		t.Fatalf("stamp JPEG is %dx%d px; 576x576 pt at 150 DPI needs at least 1200x1200", cfg.Width, cfg.Height)
	}
	t.Logf("150 DPI stamp JPEG: %dx%d px", cfg.Width, cfg.Height)
}

func TestCTMImageAlsoUsedInAnnotationFallsBack(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "appearance", 1, 2000, 2000)
	for _, tc := range []struct {
		appearance string
		stateDict  bool
	}{{"N", false}, {"R", true}, {"D", true}} {
		t.Run(tc.appearance, func(t *testing.T) {
			ctx := ctmStampFixture(t, base, tc.appearance, tc.stateDict)
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			if job := jobs[0]; job.hasDisplaySize && job.displayWPt < 576 {
				t.Fatalf("shared image only has %g pt for a 576 pt stamp appearance", job.displayWPt)
			}
		})
	}
}

func TestCTMSharedImageInPatternOrSoftMaskFallsBack(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "other-resources", 1, 500, 500)
	for _, tc := range []struct {
		kind, scope string
	}{{"Pattern", "Page"}, {"Pattern", "Form"}, {"ExtGState", "Page"}, {"ExtGState", "Form"}} {
		t.Run(tc.scope+"/"+tc.kind, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			imageResources := types.Dict{"XObject": types.Dict{"Photo": img}}
			resources := types.Dict{}
			content := ""
			switch tc.kind {
			case "Pattern":
				pattern := ctmTestStream(t, ctx, "/Photo Do", types.Dict{
					"Type": types.Name("Pattern"), "PatternType": types.Integer(1), "PaintType": types.Integer(1),
					"TilingType": types.Integer(1), "BBox": types.NewNumberArray(0, 0, 1, 1),
					"XStep": types.Integer(1), "YStep": types.Integer(1), "Resources": imageResources,
				})
				resources.Update("Pattern", types.Dict{"Tile": pattern})
				content = "/Pattern cs /Tile scn 0 0 576 576 re f"
			case "ExtGState":
				group := ctmTestStream(t, ctx, "/Photo Do", types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
					"Group": types.Dict{"S": types.Name("Transparency"), "CS": types.Name("DeviceRGB")}, "Resources": imageResources,
				})
				resources.Update("ExtGState", types.Dict{"GS": types.Dict{
					"SMask": types.Dict{"S": types.Name("Luminosity"), "G": group},
				}})
				content = "/GS gs 0 0 576 576 re f"
			}
			if tc.scope == "Form" {
				form := ctmTestStream(t, ctx, content, types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 576, 576),
					"Resources": resources,
				})
				resources = types.Dict{"XObject": types.Dict{"Wrapper": form, "Scan": img}}
				content = "/Wrapper Do"
			} else {
				resources.Update("XObject", types.Dict{"Scan": img})
			}
			// A second body image has no connection to the pattern or soft mask.
			unrelated := ctmTestStream(t, ctx, "x", types.Dict{
				"Type": types.Name("XObject"), "Subtype": types.Name("Image"), "ColorSpace": types.Name("DeviceGray"),
				"Width": types.Integer(1), "Height": types.Integer(1), "BitsPerComponent": types.Integer(8),
			})
			resources["XObject"].(types.Dict).Update("Other", unrelated)
			page.Update("Resources", resources)
			page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do /Other Do Q "+content, nil))
			if size := collectImageDisplaySizes(ctx)[unrelated.ObjectNumber.Value()]; size != (imageDisplaySize{72, 72}) {
				t.Fatalf("unrelated body image lost its 72x72 pt placement: %v", size)
			}
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want 1", len(jobs))
			}
			if jobs[0].hasDisplaySize {
				t.Fatalf("image shared with %s uses the %g pt body placement", tc.kind, jobs[0].displayWPt)
			}
			results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
			if got := results[0]; got.newW != 500 || got.newH != 500 {
				t.Fatalf("image shared with %s is %dx%d px, want original 500x500", tc.kind, got.newW, got.newH)
			}
		})
	}
}

func TestCTMUnreadablePageOrFormResourcesFallsBackForDocument(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "broken", 1, 128, 128)
	for _, scope := range []string{"Page", "Form"} {
		t.Run(scope, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			content := "q 72 0 0 72 0 0 cm /Scan Do Q"
			if scope == "Page" {
				// Simulate a page tree with a missing second page after a valid placement.
				ctx.PageCount++
			} else {
				broken := ctmTestStream(t, ctx, "/Scan Do", types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
					"Resources": types.Integer(42),
				})
				page.Update("Resources", types.Dict{"XObject": types.Dict{"Broken": broken, "Scan": img}})
				content += " /Broken Do"
			}
			page.Update("Contents", ctmTestStream(t, ctx, content, nil))
			if sizes := collectImageDisplaySizes(ctx); sizes != nil {
				t.Fatalf("expected whole-document fallback, got placements %v", sizes)
			}
		})
	}
}

func type3FontDict(glyph types.IndirectRef, resources types.Dict) types.Dict {
	font := types.Dict{
		"Type": types.Name("Font"), "Subtype": types.Name("Type3"),
		"FontBBox": types.NewNumberArray(0, 0, 1000, 1000), "FontMatrix": types.NewNumberArray(.001, 0, 0, .001, 0, 0),
		"FirstChar": types.Integer(65), "LastChar": types.Integer(65), "Widths": types.Array{types.Integer(1000)},
		"Encoding":  types.Dict{"Type": types.Name("Encoding"), "Differences": types.Array{types.Integer(65), types.Name("A")}},
		"CharProcs": types.Dict{"A": glyph},
	}
	if resources != nil {
		font.Update("Resources", resources)
	}
	return font
}

func TestCTMSharedImageInType3StampKeepsPrintResolution(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-stamp", 1, 2000, 2000)
	for _, tc := range []struct {
		name      string
		withStamp bool
	}{{"type3 stamp", true}, {"body only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))
			if tc.withStamp {
				glyph := ctmTestStream(t, ctx, "1000 0 d0 q 1000 0 0 1000 0 0 cm /Photo Do Q", nil)
				font, err := ctx.IndRefForNewObject(type3FontDict(glyph, types.Dict{"XObject": types.Dict{"Photo": img}}))
				if err != nil {
					t.Fatal(err)
				}
				ctmTestAddStamp(t, ctx, page, "BT /F 1 Tf (A) Tj ET", types.Dict{"Font": types.Dict{"F": *font}})
			}
			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			job := jobs[0]
			if tc.withStamp && job.hasDisplaySize {
				t.Errorf("image shared with Type 3 stamp has known body placement %gx%g pt", job.displayWPt, job.displayHPt)
			}
			if !tc.withStamp && (!job.hasDisplaySize || job.displayWPt != 72 || job.displayHPt != 72) {
				t.Errorf("body placement known=%v, %gx%g pt, want 72x72 pt", job.hasDisplaySize, job.displayWPt, job.displayHPt)
			}
			results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
			if err != nil {
				t.Fatal(err)
			}
			if tc.withStamp && (cfg.Width < 1200 || cfg.Height < 1200) {
				t.Fatalf("stamp JPEG is %dx%d px, want at least 1200x1200", cfg.Width, cfg.Height)
			}
			if !tc.withStamp && (cfg.Width != 150 || cfg.Height != 150) {
				t.Fatalf("body JPEG is %dx%d px, want 150x150", cfg.Width, cfg.Height)
			}
			t.Logf("150 DPI JPEG is %dx%d px", cfg.Width, cfg.Height)
		})
	}
}

func TestCTMType3FontResourcesFallBack(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-resources", 1, 500, 500)
	for _, tc := range []struct {
		name  string
		known bool
	}{
		{"font resources", false},
		{"inherited caller resources", false},
		{"glyph stream resources", false},
		{"self-referencing font", false},
		{"font in form resources", false},
		{"bitmap font without images", true},
		{"type1 font", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			photo := types.Dict{"XObject": types.Dict{"Photo": img}}
			fontResources := photo
			glyphContent := "1000 0 d0 q 1000 0 0 1000 0 0 cm /Photo Do Q"
			var glyphDict types.Dict
			switch tc.name {
			case "inherited caller resources":
				fontResources = nil
				glyphContent = "1000 0 d0 q 1000 0 0 1000 0 0 cm /Scan Do Q"
			case "glyph stream resources":
				fontResources = types.Dict{"ProcSet": types.NewNameArray("PDF")}
				glyphDict = types.Dict{"Resources": photo}
			case "bitmap font without images":
				fontResources = types.Dict{"ProcSet": types.NewNameArray("PDF", "ImageB")}
			}
			var font types.Dict
			if tc.name == "type1 font" {
				font = types.Dict{"Type": types.Name("Font"), "Subtype": types.Name("Type1"), "BaseFont": types.Name("Helvetica"), "Resources": photo}
			} else {
				font = type3FontDict(ctmTestStream(t, ctx, glyphContent, glyphDict), fontResources)
			}
			fontRef, err := ctx.IndRefForNewObject(font)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "self-referencing font" {
				photo.Update("Font", types.Dict{"Self": *fontRef})
			}
			fonts := types.Dict{"F": *fontRef}
			xObjects := types.Dict{"Scan": img}
			resources := types.Dict{"XObject": xObjects}
			content := "q 72 0 0 72 0 0 cm /Scan Do Q"
			if tc.name == "font in form resources" {
				form := ctmTestStream(t, ctx, "BT /F 1 Tf (A) Tj ET", types.Dict{
					"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
					"Resources": types.Dict{"Font": fonts},
				})
				xObjects.Update("Wrapper", form)
				content += " q 576 0 0 576 0 0 cm /Wrapper Do Q"
			} else {
				resources.Update("Font", fonts)
				content += " BT /F 576 Tf (A) Tj ET"
			}
			page.Update("Resources", resources)
			page.Update("Contents", ctmTestStream(t, ctx, content, nil))
			sizes := collectImageDisplaySizes(ctx)
			if sizes == nil {
				t.Fatal("unexpected whole-document fallback")
			}
			size, known := sizes[img.ObjectNumber.Value()]
			if known != tc.known || (known && size != (imageDisplaySize{72, 72})) {
				t.Fatalf("placement known=%v, size=%v, want known=%v (72x72 pt when known)", known, size, tc.known)
			}
		})
	}
}

func TestCTMType3NestingLimitFallsBackForDocument(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-depth", 1, 500, 500)
	for _, tc := range []struct {
		name  string
		depth int
	}{{"depth 8", 8}, {"depth 9", 9}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			glyph := ctmTestStream(t, ctx, "1000 0 d0", nil)
			resources := types.Dict{"ProcSet": types.NewNameArray("PDF")}
			for range tc.depth {
				ref, err := ctx.IndRefForNewObject(type3FontDict(glyph, resources))
				if err != nil {
					t.Fatal(err)
				}
				resources = types.Dict{"Font": types.Dict{"F": *ref}}
			}
			resources.Update("XObject", types.Dict{"Scan": img})
			page.Update("Resources", resources)
			page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))
			sizes := collectImageDisplaySizes(ctx)
			if tc.depth == 9 {
				if sizes != nil {
					t.Fatalf("depth 9 produced placements %v, want whole-document fallback", sizes)
				}
			} else if sizes == nil || sizes[img.ObjectNumber.Value()] != (imageDisplaySize{72, 72}) {
				t.Fatalf("depth 8 produced placements %v, want known 72x72 pt", sizes)
			}
		})
	}
}

func ctmTestAddStamp(t *testing.T, ctx *model.Context, page types.Dict, content string, resources types.Dict) {
	t.Helper()
	ap := ctmTestStream(t, ctx, content, types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1, 1),
		"Resources": resources,
	})
	annot, err := ctx.IndRefForNewObject(types.Dict{
		"Type": types.Name("Annot"), "Subtype": types.Name("Stamp"), "F": types.Integer(4),
		"Rect": types.NewNumberArray(0, 0, 576, 576), "AP": types.Dict{"N": ap},
	})
	if err != nil {
		t.Fatal(err)
	}
	page.Update("Annots", types.Array{*annot})
}

func ctmTestType3Font(t *testing.T, ctx *model.Context, glyph types.IndirectRef, resources types.Dict) types.IndirectRef {
	t.Helper()
	ref, err := ctx.IndRefForNewObject(type3FontDict(glyph, resources))
	if err != nil {
		t.Fatal(err)
	}
	return *ref
}

func ctmTestImageAt150DPI(t *testing.T, ctx *model.Context) (imageJob, int, int) {
	t.Helper()
	jobs, _, _, _ := collectImageJobs(ctx)
	if len(jobs) != 1 {
		t.Fatalf("got %d image jobs, want 1", len(jobs))
	}
	results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("placement known=%v, %gx%g pt; 150 DPI JPEG is %dx%d px", jobs[0].hasDisplaySize, jobs[0].displayWPt, jobs[0].displayHPt, cfg.Width, cfg.Height)
	return jobs[0], cfg.Width, cfg.Height
}

func TestCTMType3StampSelectedByExtGStateKeepsPrintResolution(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-gs-stamp", 1, 2000, 2000)
	ctx, page, img := ctmTestPage(t, base)
	page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))
	glyph := ctmTestStream(t, ctx, "1000 0 d0 q 1000 0 0 1000 0 0 cm /Photo Do Q", nil)
	font := ctmTestType3Font(t, ctx, glyph, types.Dict{"XObject": types.Dict{"Photo": img}})
	gs := types.Dict{"Type": types.Name("ExtGState"), "Font": types.Array{font, types.Integer(1)}}
	ctmTestAddStamp(t, ctx, page, "/GS gs BT (A) Tj ET", types.Dict{"ExtGState": types.Dict{"GS": gs}})

	job, w, h := ctmTestImageAt150DPI(t, ctx)
	if job.hasDisplaySize {
		t.Errorf("stamp image has known body placement %gx%g pt", job.displayWPt, job.displayHPt)
	}
	if w < 1200 || h < 1200 {
		t.Errorf("stamp JPEG is %dx%d px, want at least 1200x1200", w, h)
	}
}

func TestCTMType3DepthThroughFormsFallsBackAtNine(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-stream-depth", 1, 128, 128)
	for _, via := range []string{"Form", "CharProc"} {
		for _, tc := range []struct {
			name  string
			depth int
		}{{"depth 8", 8}, {"depth 9", 9}} {
			t.Run(via+"/"+tc.name, func(t *testing.T) {
				ctx, page, img := ctmTestPage(t, base)
				resources := types.Dict{}
				content := "0 0 1000 1000 re f"
				for range tc.depth {
					fontResources := types.Dict{}
					var glyphDict types.Dict
					glyphContent := content
					if via == "Form" {
						form := ctmTestStream(t, ctx, content, types.Dict{
							"Type": types.Name("XObject"), "Subtype": types.Name("Form"),
							"BBox": types.NewNumberArray(0, 0, 1000, 1000), "Resources": resources,
						})
						fontResources.Update("XObject", types.Dict{"W": form})
						glyphContent = "/W Do"
					} else {
						glyphDict = types.Dict{"Resources": resources}
					}
					glyph := ctmTestStream(t, ctx, "1000 0 d0 "+glyphContent, glyphDict)
					font := ctmTestType3Font(t, ctx, glyph, fontResources)
					resources = types.Dict{"Font": types.Dict{"F": font}}
					content = "BT /F 1 Tf (A) Tj ET"
				}
				resources.Update("XObject", types.Dict{"Scan": img})
				page.Update("Resources", resources)
				page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q "+content, nil))

				sizes := collectImageDisplaySizes(ctx)
				if tc.depth == 9 {
					if sizes != nil {
						t.Fatalf("depth 9 produced placements %v, want whole-document fallback", sizes)
					}
				} else if got := sizes[img.ObjectNumber.Value()]; got != (imageDisplaySize{72, 72}) {
					t.Fatalf("depth 8 produced %v, want known 72x72 pt", got)
				}
			})
		}
	}
}

func TestCTMType3VectorFormKeepsUnrelatedBodyPlacement(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-vector-form", 1, 2000, 2000)
	for _, tc := range []struct {
		name         string
		ownResources bool
	}{{"inherited resources", false}, {"empty resources", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			form := types.Dict{
				"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewNumberArray(0, 0, 1000, 1000),
			}
			if tc.ownResources {
				form.Update("Resources", types.Dict{})
			}
			box := ctmTestStream(t, ctx, "0 0 1000 1000 re f", form)
			glyph := ctmTestStream(t, ctx, "1000 0 d0 /Box Do", nil)
			font := ctmTestType3Font(t, ctx, glyph, types.Dict{"XObject": types.Dict{"Box": box}})
			page.Update("Resources", types.Dict{"XObject": types.Dict{"Scan": img}, "Font": types.Dict{"F": font}})
			page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q BT /F 1 Tf (A) Tj ET", nil))

			job, w, h := ctmTestImageAt150DPI(t, ctx)
			if !job.hasDisplaySize || job.displayWPt != 72 || job.displayHPt != 72 {
				t.Errorf("body placement known=%v, %gx%g pt, want 72x72 pt", job.hasDisplaySize, job.displayWPt, job.displayHPt)
			}
			if w != 150 || h != 150 {
				t.Errorf("body JPEG is %dx%d px, want 150x150", w, h)
			}
		})
	}
}

func TestCTMType3NestingLimitIsOrderIndependent(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "type3-shared-subtree", 1, 128, 128)
	ctx, page, img := ctmTestPage(t, base)
	glyph := ctmTestStream(t, ctx, "1000 0 d0", nil)
	var fonts [9]types.IndirectRef
	resources := types.Dict{}
	for i := len(fonts) - 1; i >= 0; i-- {
		fonts[i] = ctmTestType3Font(t, ctx, glyph, resources)
		resources = types.Dict{"Font": types.Dict{"Next": fonts[i]}}
	}
	page.Update("Resources", types.Dict{
		"Font": types.Dict{"F1": fonts[0], "F2": fonts[1]}, "XObject": types.Dict{"Scan": img},
	})
	page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))

	missed := 0
	for range 64 {
		if collectImageDisplaySizes(ctx) != nil {
			missed++
		}
	}
	if missed != 0 {
		t.Fatalf("%d of 64 traversals missed the depth-9 chain", missed)
	}

	t.Run("expansion budget", func(t *testing.T) {
		ctx, page, img := ctmTestPage(t, base)
		glyph := ctmTestStream(t, ctx, "1000 0 d0", nil)
		fonts := types.Dict{}
		page.Update("Resources", types.Dict{"Font": fonts, "XObject": types.Dict{"Scan": img}})
		page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q", nil))

		for i := range 4096 {
			fonts.Update("F"+strconv.Itoa(i), ctmTestType3Font(t, ctx, glyph, types.Dict{}))
		}
		if got := collectImageDisplaySizes(ctx)[img.ObjectNumber.Value()]; got != (imageDisplaySize{72, 72}) {
			t.Errorf("4096 independent fonts produced %v, want known 72x72 pt", got)
		}
		fonts.Update("F4096", ctmTestType3Font(t, ctx, glyph, types.Dict{}))
		if sizes := collectImageDisplaySizes(ctx); sizes != nil {
			t.Errorf("4097 independent fonts produced %v, want whole-document fallback", sizes)
		}

		self := types.Dict{}
		font := ctmTestType3Font(t, ctx, glyph, types.Dict{"Font": self})
		self.Update("Self", font)
		for name := range fonts {
			fonts[name] = font
		}
		if got := collectImageDisplaySizes(ctx)[img.ObjectNumber.Value()]; got != (imageDisplaySize{72, 72}) {
			t.Errorf("4097 aliases of one self-referencing font produced %v, want known 72x72 pt", got)
		}
	})
}

func TestCTMIndirectFormSubtypePreservesLargerSharedPlacement(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "indirect-form-subtype", 1, 2000, 2000)
	for _, tc := range []struct {
		name     string
		indirect bool
	}{
		{name: "direct Form subtype", indirect: false},
		{name: "indirect Form subtype", indirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, page, img := ctmTestPage(t, base)
			var subtype types.Object = types.Name("Form")
			if tc.indirect {
				ref, err := ctx.IndRefForNewObject(subtype)
				if err != nil {
					t.Fatal(err)
				}
				subtype = *ref
			}
			form := ctmTestStream(t, ctx, "/Photo Do", types.Dict{
				"Type":      types.Name("XObject"),
				"Subtype":   subtype,
				"BBox":      types.NewNumberArray(0, 0, 1, 1),
				"Resources": types.Dict{"XObject": types.Dict{"Photo": img}},
			})
			page.Update("Resources", types.Dict{"XObject": types.Dict{"Scan": img, "Large": form}})
			page.Update("Contents", ctmTestStream(t, ctx, "q 72 0 0 72 0 0 cm /Scan Do Q q 576 0 0 576 0 0 cm /Large Do Q", nil))

			jobs, _, _, _ := collectImageJobs(ctx)
			if len(jobs) != 1 {
				t.Fatalf("got %d image jobs, want 1", len(jobs))
			}
			job := jobs[0]
			if !job.hasDisplaySize || job.displayWPt != 576 || job.displayHPt != 576 {
				t.Fatalf("placement known=%v, %gx%g pt, want 576x576", job.hasDisplaySize, job.displayWPt, job.displayHPt)
			}
			results, _ := encodePassParallel(jobs, passSpec{DPI: 150, Quality: 74}, false)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(results[0].jpegBytes))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Width != 1200 || cfg.Height != 1200 {
				t.Fatalf("JPEG is %dx%d px, want 1200x1200", cfg.Width, cfg.Height)
			}
		})
	}
}

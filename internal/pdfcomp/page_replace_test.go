package pdfcomp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Page 1 has searchable text, a shared font/image, and a link to page 2.
// An outline also targets page 2, whose large scan is exclusive.
func replacementFixture(t *testing.T, dir string, rotate int, inheritedResources, widget bool) (string, []byte) {
	t.Helper()
	original := stdJPEGBytes(t, makeScannedPageImage(73, 768, 768), 90)
	shared := stdJPEGBytes(t, makeScannedPageImage(44, 64, 48), 80)
	stream := func(dict string, raw []byte) string {
		return fmt.Sprintf("<< %s /Length %d >>\nstream\n%s\nendstream", dict, len(raw), raw)
	}
	img := func(w, h int, raw []byte) string {
		return stream(fmt.Sprintf("/Type /XObject /Subtype /Image /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Width %d /Height %d", w, h), raw)
	}
	r := "/Resources << /Font << /F1 5 0 R >> /XObject << /Scan 6 0 R /Badge 14 0 R >> >>"
	parentRes, leafRes := "", r
	if inheritedResources {
		parentRes, leafRes = r, ""
	}
	annot := "/Subtype /Text"
	if widget {
		annot = "/Subtype /Widget /FT /Tx /T (Name)"
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R /Outlines 8 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Count 2 /Kids [3 0 R 7 0 R] /MediaBox [0 0 500 500] /CropBox [10 20 310 420] /Rotate %d %s >>", rotate, parentRes),
		"<< /Type /Page /Parent 2 0 R /Rotate 0 /Resources << /Font << /F1 5 0 R >> /XObject << /Badge 14 0 R >> >> /Contents 4 0 R /Annots [11 0 R] >>",
		stream("", []byte("BT /F1 16 Tf 30 40 Td (Keep searchable text) Tj ET q 32 0 0 32 45 60 cm /Badge Do Q")),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		img(768, 768, original),
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /Contents 9 0 R %s /Annots [12 0 R 13 0 R] >>", leafRes),
		"<< /Type /Outlines /First 10 0 R /Last 10 0 R /Count 1 >>",
		stream("", []byte("q 300 0 0 400 10 20 cm /Scan Do Q q 20 0 0 20 35 50 cm /Badge Do Q BT /F1 8 Tf (stamp) Tj ET")),
		"<< /Title (scan) /Parent 8 0 R /Dest [7 0 R /Fit] >>",
		"<< /Type /Annot /Subtype /Link /Rect [20 30 70 80] /P 3 0 R /Dest [7 0 R /Fit] >>",
		"<< /Type /Annot /Subtype /Link /Rect [30 50 80 75] /P 7 0 R /Dest [3 0 R /Fit] >>",
		fmt.Sprintf("<< /Type /Annot %s /Rect [30 50 80 75] /P 7 0 R >>", annot),
		img(64, 48, shared),
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	startxref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, startxref)
	path := filepath.Join(dir, "native.pdf")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path, original
}

func replacementDocument(t *testing.T, path string) *model.Context {
	t.Helper()
	ctx, err := readPDFContext(path)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func replacementObject(t *testing.T, ctx *model.Context, obj int) types.Object {
	t.Helper()
	o, err := ctx.Dereference(*types.NewIndirectRef(obj, 0))
	if err != nil || o == nil {
		t.Fatalf("missing object %d: %v", obj, err)
	}
	return o
}

func TestReplacePagesDropsOrphanedImages(t *testing.T) {
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprintf("inheritedResources=%t", inherited), func(t *testing.T) {
			dir := t.TempDir()
			path, oldJPEG := replacementFixture(t, dir, 90, inherited, false)
			report, err := AnalyzePageWeights(path)
			if err != nil {
				t.Fatal(err)
			}
			newJPEG := stdJPEGBytes(t, image.NewGray(image.Rect(0, 0, 100, 75)), 72)
			out := filepath.Join(dir, "selective.pdf")
			rep := PageReplacement{2, newJPEG, PageDim{400, 300}}
			res, err := ReplacePagesWithJPEGs(path, out, []PageReplacement{rep}, report.FileSize, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			before, after := replacementDocument(t, path), replacementDocument(t, out)
			oldHash := sha256.Sum256(oldJPEG)
			for nr, entry := range after.Table {
				if entry == nil || entry.Free {
					continue
				}
				sd, ok := entry.Object.(types.StreamDict)
				if ok && (sha256.Sum256(sd.Raw) == oldHash || (nr == 6 && sd.Image())) {
					t.Fatalf("old scan obj#6 (%d bytes, sha256 %x) remains at obj#%d", len(oldJPEG), oldHash, nr)
				}
			}
			limit := report.FileSize - report.Pages[1].ExclusiveBytes + int64(len(newJPEG)) + 8192
			t.Logf("obj#6 SHA256 %x absent; native %d, exclusive %d, JPEG %d, output %d, limit %d", oldHash, report.FileSize, report.Pages[1].ExclusiveBytes, len(newJPEG), res.CompressedSize, limit)
			if res.CompressedSize > limit || res.Engine != "selective-raster" || res.PageCount != 2 ||
				res.OriginalSize != report.FileSize || res.NeedsRasterFallback || res.Passes != 1 {
				t.Fatalf("unexpected selective result %+v (limit %d)", res, limit)
			}

			keep, _, _, err := after.PageDict(context.Background(), 1, false)
			if err != nil {
				t.Fatal(err)
			}
			content, err := after.PageContent(keep, 1)
			if err != nil || !bytes.Contains(content, []byte("(Keep searchable text) Tj")) {
				t.Fatalf("searchable content changed: %q (%v)", content, err)
			}
			for _, nr := range []int{4, 14} { // Untouched text stream and shared image.
				old := replacementObject(t, before, nr).(types.StreamDict)
				new := replacementObject(t, after, nr).(types.StreamDict)
				if !bytes.Equal(old.Raw, new.Raw) {
					t.Fatalf("raw bytes changed for untouched obj#%d", nr)
				}
			}
			if replacementObject(t, before, 5).PDFString() != replacementObject(t, after, 5).PDFString() {
				t.Fatal("shared font object changed")
			}
			page, ref, attrs, err := after.PageDict(context.Background(), 2, false)
			if err != nil || ref.ObjectNumber != 7 {
				t.Fatalf("page reference changed: %v (%v)", ref, err)
			}
			box := types.RectForDim(400, 300)
			if *attrs.MediaBox != *box || (attrs.CropBox != nil && *attrs.CropBox != *box) || attrs.Rotate != 0 || page["Rotate"] != types.Integer(0) {
				t.Fatalf("rotated crop not normalized: %+v", attrs)
			}
			if page["Annots"] != nil {
				t.Fatal("rotated annotations should be flattened")
			}
			content, err = after.PageContent(page, 2)
			if err != nil || string(content) != "q 400.00000 0 0 300.00000 0 0 cm /Im0 Do Q" {
				t.Fatalf("unexpected replacement drawing: %q (%v)", content, err)
			}
			images, err := after.DereferenceDict(attrs.Resources["XObject"])
			if err != nil {
				t.Fatal(err)
			}
			sd, _, err := after.DereferenceStreamDict(images["Im0"])
			if err != nil || sd == nil || !bytes.Equal(sd.Raw, newJPEG) {
				t.Fatalf("original replacement JPEG not embedded: %v", err)
			}
			for _, nr := range []int{10, 11} { // Outline and unselected page's link.
				dest := replacementObject(t, after, nr).(types.Dict).ArrayEntry("Dest")
				if len(dest) == 0 || dest[0] != *ref {
					t.Fatalf("obj#%d destination no longer targets the same page: %v", nr, dest)
				}
			}
		})
	}
}

func TestReplacePagesPreservesOffsetLink(t *testing.T) {
	dir := t.TempDir()
	path, _ := replacementFixture(t, dir, 0, false, false)
	raw := stdJPEGBytes(t, image.NewGray(image.Rect(0, 0, 3, 4)), 72)
	out := filepath.Join(dir, "selective.pdf")
	_, err := ReplacePagesWithJPEGs(path, out, []PageReplacement{{2, raw, PageDim{300, 400}}}, 1000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	ctx := replacementDocument(t, out)
	page, _, _, err := ctx.PageDict(context.Background(), 2, false)
	if err != nil {
		t.Fatal(err)
	}
	arr, err := ctx.DereferenceArray(page["Annots"])
	if err != nil || len(arr) != 1 {
		t.Fatalf("want exactly one link, got %v (%v)", arr, err)
	}
	link, err := ctx.DereferenceDict(arr[0])
	if err != nil {
		t.Fatal(err)
	}
	if *types.RectForArray(link.ArrayEntry("Rect")) != *types.NewRectangle(20, 30, 70, 55) ||
		link.ArrayEntry("Dest")[0] != *types.NewIndirectRef(3, 0) {
		t.Fatalf("offset link mismatch: %v", link)
	}
}

func TestReplacePagesRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	p, _ := replacementFixture(t, dir, 0, false, false)
	raw := stdJPEGBytes(t, image.NewGray(image.Rect(0, 0, 1, 1)), 72)
	good := PageReplacement{PageNr: 1, JPEG: raw, Dim: PageDim{300, 400}}
	widget, _ := replacementFixture(t, t.TempDir(), 0, false, true)
	for _, tc := range []struct {
		name string
		src  string
		reps []PageReplacement
	}{
		{"empty", p, nil}, {"duplicate", p, []PageReplacement{good, good}},
		{"page zero", p, []PageReplacement{{0, raw, good.Dim}}}, {"past end", p, []PageReplacement{{3, raw, good.Dim}}},
		{"zero width", p, []PageReplacement{{1, raw, PageDim{0, 400}}}}, {"NaN", p, []PageReplacement{{1, raw, PageDim{300, math.NaN()}}}},
		{"Inf", p, []PageReplacement{{1, raw, PageDim{math.Inf(1), 400}}}}, {"JPEG", p, []PageReplacement{{1, []byte("bad"), good.Dim}}},
		{"Widget", widget, []PageReplacement{{2, raw, good.Dim}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "selective.pdf")
			if _, err := ReplacePagesWithJPEGs(tc.src, out, tc.reps, 10, 20); err == nil {
				t.Fatal("expected invalid input error")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("invalid input wrote output: %v", err)
			}
		})
	}
}

func TestReplacePagesKeepsReferencedImages(t *testing.T) {
	for _, source := range []string{"unselected leaf inherits Resources", "catalog form uses page image"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			path, oldJPEG := replacementFixture(t, dir, 90, true, false)
			ctx := replacementDocument(t, path)
			imgRef := *types.NewIndirectRef(6, 0)
			if source == "unselected leaf inherits Resources" {
				keep := replacementObject(t, ctx, 3).(types.Dict)
				keep.Delete("Resources")
				keep["Contents"] = ctmTestStream(t, ctx, "q 100 0 0 100 20 30 cm /Scan Do Q", nil)
			} else {
				// The page estimator intentionally does not count document-level users.
				field, err := ctx.IndRefForNewObject(types.Dict{"Type": types.Name("Annot"), "Subtype": types.Name("Widget"), "Rect": types.RectForDim(20, 10).Array(), "FT": types.Name("Tx"), "T": types.StringLiteral("Name"), "P": *types.NewIndirectRef(3, 0)})
				if err != nil {
					t.Fatal(err)
				}
				keep := replacementObject(t, ctx, 3).(types.Dict)
				keep["Annots"] = append(keep.ArrayEntry("Annots"), *field)
				ctx.RootDict["AcroForm"] = types.Dict{
					"Fields": types.Array{*field},
					"DA":     types.StringLiteral("/Helv 10 Tf 0 g"),
					"DR":     types.Dict{"XObject": types.Dict{"FormImage": imgRef}, "Font": types.Dict{"Helv": *types.NewIndirectRef(5, 0)}},
				}
			}
			src := filepath.Join(dir, "referenced.pdf")
			if err := api.WriteContextFile(context.Background(), ctx, src); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "selective.pdf")
			raw := stdJPEGBytes(t, image.NewGray(image.Rect(0, 0, 12, 9)), 72)
			_, err := ReplacePagesWithJPEGs(src, out, []PageReplacement{{2, raw, PageDim{400, 300}}}, 1000, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			sd := replacementObject(t, replacementDocument(t, out), 6).(types.StreamDict)
			if !bytes.Equal(sd.Raw, oldJPEG) {
				t.Fatal("image still referenced outside the replacement lost its original bytes")
			}
		})
	}
}

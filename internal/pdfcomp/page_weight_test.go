package pdfcomp

import (
	"context"
	"math"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Three short text pages and two image pages, or five references to a single scan.
// Keep the font on the page tree so text pages inherit an indirect resource dict.
func makeWeightedPages(t *testing.T, sharedImage bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "weights.pdf")
	ctx, err := openJPEGImportContext(path, &types.Dim{Width: 144, Height: 216})
	if err != nil {
		t.Fatal(err)
	}
	newRef := func(obj types.Object) types.IndirectRef {
		ref, err := ctx.IndRefForNewObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		return *ref
	}
	parent, err := ctx.Pages()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := ctx.DereferenceDict(*parent)
	if err != nil {
		t.Fatal(err)
	}
	font := newRef(types.Dict{"Type": types.Name("Font"), "Subtype": types.Name("Type1"), "BaseFont": types.Name("Helvetica")})
	fonts := types.Dict{"F": font}
	tree["Resources"] = newRef(types.Dict{"Font": fonts})
	tree["MediaBox"] = types.RectForDim(144, 216).Array()
	rng := rand.New(rand.NewSource(57))
	makeImage := func() types.IndirectRef {
		data := make([]byte, 512*512)
		_, _ = rng.Read(data)
		return ctmTestStream(t, ctx, string(data), types.Dict{
			"Type": types.Name("XObject"), "Subtype": types.Name("Image"), "BitsPerComponent": types.Integer(8),
			"ColorSpace": types.Name("DeviceGray"), "Width": types.Integer(512), "Height": types.Integer(512),
		})
	}
	img := makeImage()
	var pages []types.Dict
	var refs []types.IndirectRef
	for i := range 5 {
		p := types.Dict{"Type": types.Name("Page"), "Parent": *parent}
		content := "BT /F 12 Tf (Test) Tj ET"
		if sharedImage || i >= 3 {
			if !sharedImage && i == 4 {
				img = makeImage()
			}
			// The Form exercises nested Resources traversal (MRC background/mask).
			form := ctmTestStream(t, ctx, "/A Do", types.Dict{
				"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.RectForDim(1, 1).Array(),
				"Resources": types.Dict{"XObject": types.Dict{"A": img}},
			})
			p["Resources"] = types.Dict{"Font": fonts, "XObject": types.Dict{"P": form}}
			content += " q 144 0 0 216 0 0 cm /P Do Q"
		}
		p["Contents"] = ctmTestStream(t, ctx, content, nil)
		ref := newRef(p)
		if err := model.AppendPageTree(&ref, 1, tree); err != nil {
			t.Fatal(err)
		}
		ctx.PageCount++
		pages = append(pages, p)
		refs = append(refs, ref)
	}
	pages[0]["Annots"] = types.Array{newRef(types.Dict{"Type": types.Name("Annot"), "Subtype": types.Name("Link"),
		"Rect": types.RectForDim(10, 10).Array(), "P": refs[0], "Dest": types.Array{refs[4], types.Name("Fit")}})}
	pages[2]["UserUnit"] = types.Integer(2)
	pages[4]["Rotate"] = types.Integer(90)
	pages[4]["CropBox"] = types.NewRectangle(-10, 20, 120, 250).Array()
	widget := newRef(types.Dict{"Subtype": types.Name("Widget"), "Rect": types.RectForDim(4, 4).Array(),
		"P": refs[1], "FT": types.Name("Tx"), "T": types.StringLiteral("name")})
	pages[1]["Annots"] = types.Array{widget}
	catalog, err := ctx.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	catalog["AcroForm"] = types.Dict{"Fields": types.Array{widget}, "DR": types.Dict{"Font": fonts}, "DA": types.StringLiteral("/F 10 Tf 0 g")}
	if err := api.WriteContextFile(context.Background(), ctx, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnalyzePageWeightsExclusiveAndInherited(t *testing.T) {
	report, err := AnalyzePageWeights(makeWeightedPages(t, false))
	if err != nil {
		t.Fatal(err)
	}
	if report.PageCount != 5 || len(report.Pages) != 5 {
		t.Fatalf("pages = %d, weights = %d", report.PageCount, len(report.Pages))
	}
	total := report.NonPageBytes
	for i, page := range report.Pages {
		total += page.SharedBytes + page.ExclusiveBytes
		if page.PageNr != i+1 || page.SharedBytes == 0 {
			t.Fatalf("shared font lost for page %d: %+v", i+1, page)
		}
		if (i >= 3 && page.ExclusiveBytes < 256<<10) || (i < 3 && page.ExclusiveBytes > 4<<10) {
			t.Errorf("unexpected exclusive cost for page %d: %d", i+1, page.ExclusiveBytes)
		}
		if page.Eligible != (i != 1 && i != 2) {
			t.Errorf("eligibility for page %d: %+v", i+1, page)
		}
	}
	if report.Pages[4].WidthPt != 196 || report.Pages[4].HeightPt != 120 || report.FileSize != total {
		t.Fatalf("geometry/size: %+v", report)
	}
}

func TestPlanRasterPagesSharedImage(t *testing.T) {
	report, err := AnalyzePageWeights(makeWeightedPages(t, true))
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanRasterPages(report, report.FileSize/2)
	if plan.Mode != "full" || plan.SharedRatio < 0.5 || len(plan.Pages) != 0 {
		t.Fatalf("shared scan: %+v", plan)
	}
}

func TestPlanRasterPagesDecisions(t *testing.T) {
	const kib = 1024
	for _, tc := range []struct {
		name       string
		costs      []int64 // in KiB, pages in reverse order to exercise sorting
		size, goal int64
		wantPages  []int
		reason     string
	}{
		{"tie", []int64{0, 400, 400, 0, 0}, 900, 700, []int{3}, ""},
		{"two pages sorted", []int64{0, 500, 450, 0, 0}, 1024, 500, []int{3, 4}, ""},
		{"most pages", []int64{200, 200, 200}, 700, 400, nil, "선별 페이지가 대부분"},
		{"insufficient gain", []int64{60, 60}, 800, 600, nil, "선별 교체로도 목표 초과 예상"},
		{"single page", []int64{600}, 700, 400, nil, "단일 페이지"},
		{"below target", []int64{0, 0}, 20, 100, nil, "이미 목표 이하"},
		{"budget", []int64{85, 0, 0}, 200, 148, nil, "선별 페이지 예산 부족"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := &PageWeightReport{FileSize: tc.size * kib, PageCount: len(tc.costs)}
			for i, cost := range tc.costs {
				rep.Pages = append(rep.Pages, PageWeight{PageNr: len(tc.costs) - i, ExclusiveBytes: cost * kib, WidthPt: 72, HeightPt: 72, Eligible: true})
			}
			plan := PlanRasterPages(rep, tc.goal*kib)
			if tc.reason != "" {
				if plan.Mode != "full" || plan.Reason != tc.reason || plan.Pages == nil || len(plan.Pages) != 0 {
					t.Fatalf("full plan: %+v", plan)
				}
				return
			}
			wantBudget := tc.goal*kib - tc.goal*kib/20 - rep.FileSize - int64(len(tc.wantPages))*(4<<10)
			for _, n := range tc.wantPages {
				wantBudget += tc.costs[len(tc.costs)-n] * kib
			}
			if plan.Mode != "selective" || !slices.Equal(tc.wantPages, plan.Pages) || plan.PageBudgetBytes != wantBudget {
				t.Fatalf("plan = %+v, want pages %v and budget %d", plan, tc.wantPages, wantBudget)
			}
		})
	}
}

func TestEffectivePageBoxRejectsInvalidSizes(t *testing.T) {
	for _, box := range []*types.Rectangle{nil, types.RectForDim(0, 1), types.RectForDim(math.Inf(1), 1), types.RectForDim(1, math.NaN())} {
		if _, err := effectivePageBox(&model.InheritedPageAttrs{MediaBox: box}); err == nil {
			t.Errorf("accepted %v", box)
		}
	}
}

func TestPageWeightAppearanceStatesAndGlyphNames(t *testing.T) {
	ctx, err := openJPEGImportContext(filepath.Join(t.TempDir(), "weights.pdf"), &types.Dim{Width: 72, Height: 72})
	if err != nil {
		t.Fatal(err)
	}
	glyph := ctmTestStream(t, ctx, "q Q", nil)
	appearance := ctmTestStream(t, ctx, "/A Do", nil)
	page := types.Dict{
		"Resources": types.Dict{"Font": types.Dict{"F": types.Dict{"CharProcs": types.Dict{"A": glyph}}}},
		"Annots":    types.Array{types.Dict{"AP": types.Dict{"N": types.Dict{"P": appearance}}}},
	}
	set, err := pageReachableObjects(ctx, page, make(map[int]int64))
	if err != nil || !set[glyph.ObjectNumber.Value()] || !set[appearance.ObjectNumber.Value()] {
		t.Fatalf("missing glyph or appearance state: %v, %v", set, err)
	}
}

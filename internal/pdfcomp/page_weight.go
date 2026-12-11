package pdfcomp

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

const (
	selectiveBytesPerPixel   = 0.12
	selectiveRenderDPI       = 150
	selectiveMinGainBytes    = 64 << 10
	selectiveGainSafety      = 1.15
	selectiveMaxPageFraction = 0.6
	selectiveMaxSharedRatio  = 0.5
	selectiveMinPageBudget   = 40 << 10
)

// PageWeight estimates the stored bytes attributable to a single page.
type PageWeight struct {
	PageNr         int
	ExclusiveBytes int64
	SharedBytes    int64
	WidthPt        float64
	HeightPt       float64
	Eligible       bool
	IneligibleWhy  string
}

type PageWeightReport struct {
	FileSize     int64
	PageCount    int
	Pages        []PageWeight
	NonPageBytes int64
}

type RasterPagePlan struct {
	Mode            string  `json:"mode"`
	Pages           []int   `json:"pages"`
	PageCount       int     `json:"pageCount"`
	NativeSize      int64   `json:"nativeSize"`
	TargetBytes     int64   `json:"targetBytes"`
	PageBudgetBytes int64   `json:"pageBudgetBytes"`
	SharedRatio     float64 `json:"sharedRatio"`
	Reason          string  `json:"reason"`
}

// effectivePageBox returns the visible rectangle in unrotated PDF coordinates.
func effectivePageBox(attrs *model.InheritedPageAttrs) (*types.Rectangle, error) {
	if attrs == nil || attrs.MediaBox == nil {
		return nil, fmt.Errorf("페이지 MediaBox 없음")
	}
	box := *attrs.MediaBox
	if crop := attrs.CropBox; crop != nil {
		box.LL.X = max(box.LL.X, crop.LL.X)
		box.LL.Y = max(box.LL.Y, crop.LL.Y)
		box.UR.X = min(box.UR.X, crop.UR.X)
		box.UR.Y = min(box.UR.Y, crop.UR.Y)
	}
	if !(box.Width() > 0 && box.Height() > 0) || math.IsInf(box.Width(), 0) || math.IsInf(box.Height(), 0) {
		return nil, fmt.Errorf("페이지 크기가 유효하지 않음")
	}
	return &box, nil
}

func pageHasWidget(ctx *model.Context, page types.Dict) (bool, error) {
	annotObj, _ := page.Find("Annots")
	annots, err := ctx.DereferenceArray(annotObj)
	if err != nil {
		return false, err
	}
	for _, obj := range annots {
		annot, err := ctx.DereferenceDict(obj)
		if err != nil {
			return false, err
		}
		subtypeObj, _ := annot.Find("Subtype")
		subtype, err := ctx.Dereference(subtypeObj)
		if err != nil {
			return false, err
		}
		if subtype == types.Name("Widget") {
			return true, nil
		}
	}
	return false, nil
}

// Look up the inherited resource entry itself. InheritedPageAttrs.Resources
// already contains the dictionary, but loses its object number when indirect.
func pageResourceRoot(ctx *model.Context, page types.Dict) (types.Object, error) {
	seen := types.IntSet{}
	for page != nil {
		if res, ok := page.Find("Resources"); ok {
			return res, nil
		}
		parent := page.IndirectRefEntry("Parent")
		if parent == nil {
			break
		}
		n := parent.ObjectNumber.Value()
		if seen[n] {
			return nil, fmt.Errorf("페이지 상속 순환 참조")
		}
		seen[n] = true
		var err error
		page, err = ctx.DereferenceDict(*parent)
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

type pageObjectVisit struct {
	obj types.Object
	// Resource name tables allow arbitrary keys, including "P" and "A".
	names      bool
	appearance bool // /AP may map /N, /R and /D to dictionaries of named states.
}

func pageReachableObjects(ctx *model.Context, page types.Dict, sizes map[int]int64) (types.IntSet, error) {
	seen := types.IntSet{}
	res, err := pageResourceRoot(ctx, page)
	if err != nil {
		return seen, err
	}
	stack := []pageObjectVisit{{obj: res}}
	for _, key := range []string{"Contents", "Annots", "Thumb", "Group"} {
		obj, _ := page.Find(key)
		stack = append(stack, pageObjectVisit{obj: obj})
	}
	var unresolved error
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		obj := item.obj
		ref, indirect := obj.(types.IndirectRef)
		if indirect {
			if seen[ref.ObjectNumber.Value()] {
				continue
			}
			obj, err = ctx.Dereference(ref)
			if err != nil || obj == nil {
				unresolved = fmt.Errorf("객체 %d를 읽을 수 없음", ref.ObjectNumber)
				continue
			}
		}
		var dict types.Dict
		switch v := obj.(type) {
		case types.Dict:
			if typ := v.Type(); typ != nil && (*typ == "Page" || *typ == "Pages") {
				continue
			}
			dict = v
		case types.StreamDict:
			dict = v.Dict
			item.names = false // An appearance entry may be a single stream.
		case types.Array:
			for _, child := range v {
				stack = append(stack, pageObjectVisit{obj: child})
			}
		}
		if indirect {
			n := ref.ObjectNumber.Value()
			seen[n] = true
			if _, ok := sizes[n]; sizes != nil && !ok {
				if stream, ok := obj.(types.StreamDict); ok {
					sizes[n] = int64(len(stream.Raw)) + int64(len(stream.Dict.PDFString())) + 48
				} else {
					sizes[n] = int64(len(obj.PDFString())) + 48
				}
			}
		}
		for key, child := range dict {
			visit := pageObjectVisit{obj: child}
			if item.appearance {
				visit.names = true
			} else if !item.names {
				switch key {
				case "Parent", "P", "A", "Dest", "StructParent", "StructParents":
					continue
				case "XObject", "Font", "Pattern", "ColorSpace", "ExtGState", "Shading", "Properties", "CharProcs":
					visit.names = true
				case "AP":
					visit.appearance = true
				}
			}
			stack = append(stack, visit)
		}
	}
	return seen, unresolved
}

func pageEligibility(ctx *model.Context, page types.Dict, attrs *model.InheritedPageAttrs, weight *PageWeight) error {
	box, err := effectivePageBox(attrs)
	if err != nil {
		return err
	}
	weight.WidthPt, weight.HeightPt = box.Width(), box.Height()
	if attrs.Rotate%180 == 90 || attrs.Rotate%180 == -90 {
		weight.WidthPt, weight.HeightPt = weight.HeightPt, weight.WidthPt
	}
	if unit, ok := page.Find("UserUnit"); ok {
		v, err := ctx.DereferenceNumber(unit)
		if err != nil || v != 1 {
			return fmt.Errorf("표준 UserUnit이 아닌 페이지")
		}
	}
	widget, err := pageHasWidget(ctx, page)
	if err != nil {
		return err
	}
	if widget {
		return fmt.Errorf("Widget 주석이 있는 페이지")
	}
	return nil
}

// AnalyzePageWeights traces resources separately from each page so that a
// replacement is only credited with savings on objects unique to that page.
func AnalyzePageWeights(pdfPath string) (*PageWeightReport, error) {
	ctx, err := readPDFContext(pdfPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(pdfPath)
	if err != nil {
		return nil, err
	}
	return analyzePageWeightsContext(ctx, info.Size()), nil
}

// AnalyzePageWeightsBytes runs page-weight analysis on an in-memory PDF buffer.
func AnalyzePageWeightsBytes(pdfBytes []byte) (*PageWeightReport, error) {
	ctx, err := readPDFContextBytes(pdfBytes)
	if err != nil {
		return nil, err
	}
	return analyzePageWeightsContext(ctx, int64(len(pdfBytes))), nil
}

func analyzePageWeightsContext(ctx *model.Context, fileSize int64) *PageWeightReport {
	report := PageWeightReport{FileSize: fileSize, PageCount: ctx.PageCount, Pages: make([]PageWeight, ctx.PageCount), NonPageBytes: fileSize}
	sets := make([]types.IntSet, ctx.PageCount)
	refPages := make(map[int]int)
	sizes := make(map[int]int64)
	pageIndex, indexErr := collectPageIndex(ctx)
	for i := range report.Pages {
		weight := &report.Pages[i]
		weight.PageNr = i + 1
		var (
			page  types.Dict
			attrs *model.InheritedPageAttrs
			err   error
		)
		if indexErr == nil {
			page = pageIndex[i].dict
			attrs = &pageIndex[i].attrs
		} else {
			page, _, attrs, err = ctx.PageDict(context.Background(), i+1, false)
			if err != nil {
				weight.IneligibleWhy = err.Error()
				continue
			}
		}
		sets[i], err = pageReachableObjects(ctx, page, sizes)
		for n := range sets[i] {
			refPages[n]++
		}
		if err == nil {
			err = pageEligibility(ctx, page, attrs, weight)
		}
		if err != nil {
			weight.IneligibleWhy = err.Error()
			continue
		}
		weight.Eligible = true
	}
	for i, set := range sets {
		weight := &report.Pages[i]
		for n := range set {
			if refPages[n] == 1 {
				weight.ExclusiveBytes += sizes[n]
			} else {
				weight.SharedBytes += sizes[n] / int64(refPages[n])
			}
		}
		report.NonPageBytes -= weight.ExclusiveBytes + weight.SharedBytes
	}
	return &report
}

// PlanRasterPages selects the smallest set of eligible pages by estimated gain.
func PlanRasterPages(report *PageWeightReport, targetBytes int64) RasterPagePlan {
	plan := RasterPagePlan{Mode: "full", Pages: []int{}, PageCount: report.PageCount, NativeSize: report.FileSize, TargetBytes: targetBytes}
	margin := min(int64(estimateMarginBytes), targetBytes/20)
	need := report.FileSize - (targetBytes - margin)
	if need <= 0 {
		plan.Reason = "이미 목표 이하"
		return plan
	}
	if report.PageCount < 2 {
		plan.Reason = "단일 페이지"
		return plan
	}
	type candidate struct {
		page PageWeight
		gain float64
	}
	var candidates []candidate
	var shared, exclusive int64
	for _, p := range report.Pages {
		shared += p.SharedBytes
		exclusive += p.ExclusiveBytes
		rasterBytes := (p.WidthPt / 72 * selectiveRenderDPI) * (p.HeightPt / 72 * selectiveRenderDPI) * selectiveBytesPerPixel
		gain := float64(p.ExclusiveBytes) - rasterBytes
		if p.Eligible && gain >= selectiveMinGainBytes {
			candidates = append(candidates, candidate{p, gain})
		}
	}
	if shared+exclusive > 0 {
		plan.SharedRatio = float64(shared) / float64(shared+exclusive)
	}
	if plan.SharedRatio >= selectiveMaxSharedRatio {
		plan.Reason = "공유 리소스 비중이 커서 선별 교체 실익 없음"
		return plan
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].gain == candidates[j].gain {
			return candidates[i].page.PageNr < candidates[j].page.PageNr
		}
		return candidates[i].gain > candidates[j].gain
	})
	var selected []int
	var selectedBytes int64
	var gain float64
	for _, c := range candidates {
		selected = append(selected, c.page.PageNr)
		selectedBytes += c.page.ExclusiveBytes
		gain += c.gain
		if gain >= float64(need)*selectiveGainSafety {
			break
		}
	}
	k := len(selected)
	switch {
	case gain < float64(need)*selectiveGainSafety:
		plan.Reason = "선별 교체로도 목표 초과 예상"
	case k > max(1, int(float64(report.PageCount)*selectiveMaxPageFraction)):
		plan.Reason = "선별 페이지가 대부분"
	default:
		budget := targetBytes - margin - (report.FileSize - selectedBytes) - int64(k)*(4<<10)
		if budget < int64(k)*selectiveMinPageBudget {
			plan.Reason = "선별 페이지 예산 부족"
			break
		}
		sort.Ints(selected)
		plan.Mode, plan.Pages, plan.PageBudgetBytes = "selective", selected, budget
		plan.Reason = fmt.Sprintf("용량이 큰 %d쪽 선별", k)
	}
	return plan
}

package pdfcomp

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

type PageReplacement struct {
	PageNr int // 1-based
	JPEG   []byte
	Dim    PageDim // PDF.js viewport in points, with rotation applied.
}

// ReplacePagesWithJPEGs preserves page references and rewrites the selected pages in place.
func ReplacePagesWithJPEGs(srcPDF, outPDF string, reps []PageReplacement, originalSize, targetBytes int64) (*CompressResult, error) {
	if len(reps) == 0 {
		return nil, fmt.Errorf("교체할 페이지가 없습니다")
	}
	ctx, err := readPDFContext(srcPDF)
	if err != nil {
		return nil, err
	}
	pageCount, err := replacePagesWithJPEGsContext(ctx, reps)
	if err != nil {
		return nil, err
	}
	if err := api.WriteContextFile(context.Background(), ctx, outPDF); err != nil {
		return nil, err
	}
	count, err := countPagesRelaxed(outPDF)
	if err != nil {
		return nil, err
	}
	if count != pageCount {
		return nil, fmt.Errorf("교체 후 페이지 수 불일치: %d → %d", pageCount, count)
	}
	st, err := os.Stat(outPDF)
	if err != nil {
		return nil, err
	}
	return &CompressResult{
		Engine: "selective-raster", Passes: 1, PageCount: count, OutputPath: outPDF,
		OriginalSize: originalSize, CompressedSize: st.Size(), TargetBytes: targetBytes,
		NeedsRasterFallback: st.Size() > targetBytes,
	}, nil
}

// ReplacePagesWithJPEGsBytes rewrites selected pages in an in-memory PDF buffer.
func ReplacePagesWithJPEGsBytes(srcPDF []byte, reps []PageReplacement, originalSize, targetBytes int64) ([]byte, *CompressResult, error) {
	targetBytes = ResolveTargetBytes(targetBytes)
	if len(reps) == 0 {
		return nil, nil, fmt.Errorf("교체할 페이지가 없습니다")
	}
	ctx, err := readPDFContextBytes(srcPDF)
	if err != nil {
		return nil, nil, err
	}
	pageCount, err := replacePagesWithJPEGsContext(ctx, reps)
	if err != nil {
		return nil, nil, err
	}
	var out bytes.Buffer
	if err := api.WriteContext(context.Background(), ctx, &out); err != nil {
		return nil, nil, err
	}
	outBytes := out.Bytes()
	count, err := countPagesBytesRelaxed(outBytes)
	if err != nil {
		return nil, nil, err
	}
	if count != pageCount {
		return nil, nil, fmt.Errorf("교체 후 페이지 수 불일치: %d → %d", pageCount, count)
	}
	return outBytes, &CompressResult{
		Engine: "selective-raster", Passes: 1, PageCount: count,
		OriginalSize: originalSize, CompressedSize: int64(len(outBytes)), TargetBytes: targetBytes,
		NeedsRasterFallback: int64(len(outBytes)) > targetBytes,
	}, nil
}

func replacePagesWithJPEGsContext(ctx *model.Context, reps []PageReplacement) (int, error) {
	pageCount := ctx.PageCount
	seen := make(types.IntSet)
	images := make([]jpegPDFPage, 0, len(reps))
	c := context.Background()
	for _, rep := range reps {
		n := rep.PageNr
		if n < 1 || n > pageCount || seen[n] {
			return 0, fmt.Errorf("교체 페이지 번호가 중복되었거나 범위를 벗어났습니다: %d", n)
		}
		seen[n] = true
		w, h := rep.Dim.WidthPt, rep.Dim.HeightPt
		if !(w > 0 && h > 0) || math.IsInf(w, 0) || math.IsInf(h, 0) {
			return 0, fmt.Errorf("페이지 %d 크기가 올바르지 않습니다", n)
		}
		img, err := newJPEGPDFPage(rep.JPEG)
		if err != nil {
			return 0, fmt.Errorf("페이지 %d JPEG 확인 실패: %w", n, err)
		}
		img.dim = types.Dim{Width: w, Height: h}
		images = append(images, img)
	}
	stale, exclusive, err := supersededPageResources(ctx, seen)
	if err != nil {
		return 0, err
	}
	refs := make(jpegImageRefs)
	for i, img := range images {
		n := reps[i].PageNr
		if err := replacePageImage(c, ctx, n, img, refs); err != nil {
			return 0, fmt.Errorf("페이지 %d 교체 실패: %w", n, err)
		}
	}
	if len(stale) > 0 {
		for _, ancestor := range stale {
			ancestor.Delete("Resources")
		}
		if err := freeUnreachableExclusiveObjects(ctx, exclusive); err != nil {
			return 0, err
		}
	}
	if err := api.OptimizeContext(c, ctx); err != nil {
		return 0, err
	}
	return pageCount, nil
}

func replacePageImage(c context.Context, ctx *model.Context, n int, img jpegPDFPage, refs jpegImageRefs) error {
	page, _, attrs, err := ctx.PageDict(c, n, false)
	if err != nil {
		return err
	}
	widget, err := pageHasWidget(ctx, page)
	if err != nil {
		return err
	}
	if widget {
		return fmt.Errorf("양식 위젯이 있는 페이지입니다")
	}
	box, err := effectivePageBox(attrs)
	if err != nil {
		return err
	}
	links, err := rasterPageLinks(ctx, page, attrs.Rotate, box, img.dim)
	if err != nil {
		return err
	}
	imgRef, err := img.imageRef(ctx, refs)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("q %.5f 0 0 %.5f 0 0 cm /Im0 Do Q", img.dim.Width, img.dim.Height)
	content, err := ctx.StreamDictIndRef([]byte(text))
	if err != nil {
		return err
	}
	for _, key := range []string{"CropBox", "BleedBox", "TrimBox", "ArtBox", "UserUnit", "Thumb", "PieceInfo", "VP", "Group", "Annots"} {
		page.Delete(key)
	}
	media := types.RectForDim(img.dim.Width, img.dim.Height).Array()
	page["MediaBox"] = media
	page["Rotate"] = types.Integer(0)
	page["Resources"] = types.Dict{"XObject": types.Dict{"Im0": *imgRef}}
	page["Contents"] = *content
	if len(links) > 0 {
		page["Annots"] = links
	}
	if attrs.CropBox != nil {
		// Removing a leaf box exposes a parent's CropBox. Override it only if inherited.
		_, _, after, err := ctx.PageDict(c, n, false)
		if err != nil {
			return err
		}
		if after.CropBox != nil {
			page["CropBox"] = media
		}
	}
	return nil
}

func rasterPageLinks(ctx *model.Context, page types.Dict, rotate int, box *types.Rectangle, dim types.Dim) (types.Array, error) {
	if rotate%360 != 0 {
		return nil, nil
	}
	annots, err := ctx.DereferenceArray(page["Annots"])
	if err != nil {
		return nil, err
	}
	var links types.Array
	for _, obj := range annots {
		d, err := ctx.DereferenceDict(obj)
		if err != nil {
			return nil, err
		}
		subtype, _, err := ctx.DereferenceNameEntry(d, "Subtype")
		if err != nil {
			return nil, err
		}
		if subtype == nil || *subtype != "Link" {
			continue
		}
		if dim.Width == box.Width() && dim.Height == box.Height() && box.LL.X == 0 && box.LL.Y == 0 {
			links = append(links, obj)
			continue
		}
		// Do not preserve a complex hit region whose other coordinates would be stale.
		if d["QuadPoints"] != nil {
			continue
		}
		arr, err := ctx.DereferenceArray(d["Rect"])
		if err != nil || len(arr) != 4 {
			continue
		}
		r, err := ctx.RectForArray(arr)
		if err != nil {
			continue
		}
		sx, sy := dim.Width/box.Width(), dim.Height/box.Height()
		r = types.NewRectangle(
			(max(r.LL.X, box.LL.X)-box.LL.X)*sx, (max(r.LL.Y, box.LL.Y)-box.LL.Y)*sy,
			(min(r.UR.X, box.UR.X)-box.LL.X)*sx, (min(r.UR.Y, box.UR.Y)-box.LL.Y)*sy,
		)
		if !(r.Width() > 0 && r.Height() > 0) {
			continue
		}
		link := d.Clone().(types.Dict)
		link["Rect"] = r.Array()
		ref, err := ctx.IndRefForNewObject(link)
		if err != nil {
			return nil, err
		}
		links = append(links, *ref)
	}
	return links, nil
}

// pdfcpu also writes Resources on inner Pages nodes, even when all their leaves
// shadow them. Only inspect those ancestors affected by these replacements.
func supersededPageResources(ctx *model.Context, selected types.IntSet) (map[int]types.Dict, types.IntSet, error) {
	pageIndex, indexErr := collectPageIndex(ctx)
	stale := make(map[int]types.Dict)
	for n := range selected {
		var (
			page types.Dict
			err  error
		)
		if indexErr == nil && n >= 1 && n <= len(pageIndex) {
			page = pageIndex[n-1].dict
		} else {
			page, _, _, err = ctx.PageDict(context.Background(), n, false)
			if err != nil {
				return nil, nil, err
			}
		}
		seen := types.IntSet{}
		for parent := page.IndirectRefEntry("Parent"); parent != nil; parent = page.IndirectRefEntry("Parent") {
			id := parent.ObjectNumber.Value()
			if seen[id] {
				return nil, nil, fmt.Errorf("페이지 상속 순환 참조")
			}
			seen[id] = true
			page, err = ctx.DereferenceDict(*parent)
			if err != nil {
				return nil, nil, err
			}
			if res, _ := page.Find("Resources"); res != nil {
				stale[id] = page
			}
		}
	}
	if len(stale) == 0 {
		return nil, nil, nil
	}
	// An unselected leaf protects the nearest Resources it inherits.
	owners := make(map[int]int)
	for n := 1; n <= ctx.PageCount; n++ {
		var (
			page types.Dict
			ref  *types.IndirectRef
			err  error
		)
		if indexErr == nil {
			page = pageIndex[n-1].dict
			r := pageIndex[n-1].ref
			ref = &r
		} else {
			page, ref, _, err = ctx.PageDict(context.Background(), n, false)
			if err != nil {
				return nil, nil, err
			}
		}
		objects, err := pageReachableObjects(ctx, page, nil)
		if err != nil {
			return nil, nil, err
		}
		for id := range objects {
			if _, present := owners[id]; present {
				owners[id] = 0 // shared, even when all its pages are selected
			} else {
				owners[id] = n
			}
		}
		if selected[n] {
			continue
		}
		for ref != nil {
			if res, _ := page.Find("Resources"); res != nil {
				delete(stale, ref.ObjectNumber.Value())
				break
			}
			ref = page.IndirectRefEntry("Parent")
			if ref != nil {
				page, err = ctx.DereferenceDict(*ref)
				if err != nil {
					return nil, nil, err
				}
			}
		}
	}
	exclusive := make(types.IntSet)
	for id, owner := range owners {
		if selected[owner] {
			exclusive[id] = true
		}
	}
	return stale, exclusive, nil
}

// Page reachability omits backreferences on purpose. A catalog or annotation
// may still need the same object, so follow the entire surviving trailer
// graph (including those backreferences) before touching the free list.
func freeUnreachableExclusiveObjects(ctx *model.Context, exclusive types.IntSet) error {
	stack := []types.Object{ctx.DirectInfoDict, ctx.ID}
	for _, root := range []*types.IndirectRef{ctx.Root, ctx.Info, ctx.Encrypt} {
		if root != nil {
			stack = append(stack, *root)
		}
	}
	if ctx.AdditionalStreams != nil {
		stack = append(stack, *ctx.AdditionalStreams)
	}
	visited := types.IntSet{}
	for len(stack) != 0 {
		obj := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch v := obj.(type) {
		case types.IndirectRef:
			id := v.ObjectNumber.Value()
			if visited[id] {
				continue
			}
			visited[id] = true
			delete(exclusive, id)
			o, err := ctx.Dereference(v)
			if err != nil {
				return err
			}
			stack = append(stack, o)
		case types.Array:
			stack = append(stack, v...)
		case types.StreamDict:
			stack = append(stack, v.Dict)
		case types.Dict:
			for _, child := range v {
				stack = append(stack, child)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(exclusive)) {
		if err := ctx.FreeObject(id); err != nil {
			return err
		}
	}
	return nil
}

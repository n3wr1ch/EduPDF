package pdfcomp

import (
	"fmt"
	"math"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

const maxPageTreeDepth = 128

type indexedPage struct {
	pageNr int
	dict   types.Dict
	ref    types.IndirectRef
	attrs  model.InheritedPageAttrs
}

// collectPageIndex traverses the PDF /Pages tree once in O(P) time and returns
// every page dictionary, its indirect reference, and its inherited attributes
// (MediaBox, CropBox, Rotate, Resources) in 1-based page order.
// Callers may fall back to ctx.PageDict if the tree is malformed.
func collectPageIndex(ctx *model.Context) ([]indexedPage, error) {
	if ctx == nil || ctx.XRefTable == nil || ctx.PageCount <= 0 {
		return nil, nil
	}
	rootRef, err := ctx.Pages()
	if err != nil || rootRef == nil {
		return nil, fmt.Errorf("pages root unavailable: %w", err)
	}

	pages := make([]indexedPage, 0, ctx.PageCount)
	active := make(map[int]bool)

	var walk func(ref types.IndirectRef, parentAttrs model.InheritedPageAttrs, depth int) error
	walk = func(ref types.IndirectRef, parentAttrs model.InheritedPageAttrs, depth int) error {
		if depth > maxPageTreeDepth {
			return fmt.Errorf("page tree depth exceeded")
		}
		d, err := ctx.DereferenceDict(ref)
		if err != nil || d == nil {
			return fmt.Errorf("page tree node %s deref failed", ref)
		}

		attrs := parentAttrs
		if err := applyInheritedPageAttrs(ctx, d, &attrs); err != nil {
			return err
		}

		pageType, _, err := ctx.DereferenceNameEntry(d, "Type")
		if err != nil {
			return err
		}
		objType := ""
		if pageType != nil {
			objType = pageType.Value()
		} else if _, hasCount := d.Find("Count"); hasCount {
			if _, hasKids := d.Find("Kids"); hasKids {
				objType = "Pages"
			}
		}

		if objType == "Page" {
			pages = append(pages, indexedPage{
				pageNr: len(pages) + 1,
				dict:   d,
				ref:    ref,
				attrs:  attrs,
			})
			return nil
		}

		if objType != "Pages" {
			return fmt.Errorf("unexpected page tree node type %q at %s", objType, ref)
		}

		objNr := ref.ObjectNumber.Value()
		if active[objNr] {
			return fmt.Errorf("page tree cycle at obj#%d", objNr)
		}
		active[objNr] = true
		defer delete(active, objNr)

		kidsObj, hasKids := d.Find("Kids")
		if !hasKids || kidsObj == nil {
			return nil
		}
		var wantCount *int
		if countObj, hasCount := d.Find("Count"); hasCount && countObj != nil {
			cv, err := ctx.DereferenceInteger(countObj)
			if err != nil || cv == nil {
				return fmt.Errorf("invalid page tree Count in obj#%d", objNr)
			}
			n := cv.Value()
			wantCount = &n
		}
		startLeaves := len(pages)
		kids, err := ctx.DereferenceArray(kidsObj)
		if err != nil {
			return err
		}
		for _, o := range kids {
			if o == nil {
				continue
			}
			kidRef, ok := o.(types.IndirectRef)
			if !ok {
				return fmt.Errorf("corrupt page node kid in obj#%d", objNr)
			}
			if err := walk(kidRef, attrs, depth+1); err != nil {
				return err
			}
		}
		if wantCount != nil && len(pages)-startLeaves != *wantCount {
			return fmt.Errorf("page tree Count mismatch in obj#%d: got %d, want %d", objNr, len(pages)-startLeaves, *wantCount)
		}
		return nil
	}

	if err := walk(*rootRef, model.InheritedPageAttrs{}, 0); err != nil {
		return nil, err
	}
	if len(pages) != ctx.PageCount {
		return nil, fmt.Errorf("page index count mismatch: got %d, want %d", len(pages), ctx.PageCount)
	}
	return pages, nil
}

func applyInheritedPageAttrs(ctx *model.Context, d types.Dict, attrs *model.InheritedPageAttrs) error {
	if obj, found := d.Find("MediaBox"); found {
		a, err := ctx.DereferenceArray(obj)
		if err != nil {
			return err
		}
		r, err := ctx.RectForArray(a)
		if err != nil {
			return err
		}
		attrs.MediaBox = r
	}
	if obj, found := d.Find("CropBox"); found {
		a, err := ctx.DereferenceArray(obj)
		if err != nil {
			return err
		}
		r, err := ctx.RectForArray(a)
		if err != nil {
			return err
		}
		attrs.CropBox = r
	}
	if obj, found := d.Find("Rotate"); found {
		v, err := ctx.Dereference(obj)
		if err != nil {
			return err
		}
		switch rv := v.(type) {
		case types.Integer:
			attrs.Rotate = rv.Value()
		case types.Float:
			attrs.Rotate = int(math.Round(rv.Value()))
		default:
			return fmt.Errorf("invalid Rotate value %T", v)
		}
	}
	if obj, found := d.Find("Resources"); found {
		res, err := ctx.DereferenceDict(obj)
		if err != nil {
			return err
		}
		attrs.Resources = res
	}
	return nil
}

package pdfcomp

import (
	"image"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func buildSealScanPageRGBA(w, h int, withSeal bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	mrcFill(img, img.Bounds(), mrcPaper)
	for y := 24; y+22 < h; y += 44 {
		for x := 36; x+16 < w-36; x += 32 {
			mrcFill(img, image.Rect(x, y, x+3, y+18), mrcInk)
			mrcFill(img, image.Rect(x+10, y, x+13, y+18), mrcInk)
			mrcFill(img, image.Rect(x, y+8, x+13, y+11), mrcInk)
		}
	}
	if withSeal {
		cx, cy := w*3/4, h*3/4
		for y := cy - 42; y <= cy+42; y++ {
			for x := cx - 42; x <= cx+42; x++ {
				d2 := (x-cx)*(x-cx) + (y-cy)*(y-cy)
				if d2 >= 32*32 && d2 <= 38*38 {
					img.SetRGBA(x, y, mrcSeal)
				}
			}
		}
		// Inner horizontal stamp bar.
		mrcFill(img, image.Rect(cx-24, cy-4, cx+24, cy+4), mrcSeal)
	}
	return img
}

func TestMRCSealROIPatchEmits444XObject(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "seal-roi", 1, 180, 240)
	ctx, _, ref := ctmTestPage(t, base)

	img := buildSealScanPageRGBA(1200, 1600, true)
	w, h := img.Rect.Dx(), img.Rect.Dy()
	job := imageJob{w: w, h: h, origRawLen: w * h * 3}
	encoded := job.encodeMRC(img, 300, 85, w*h/2, true)
	if !encoded.changed || encoded.kind != kindMRC {
		t.Fatalf("expected MRC encoding for document scan with red seal, got changed=%v kind=%v", encoded.changed, encoded.kind)
	}
	if len(encoded.sealPatches) != 1 {
		t.Fatalf("expected 1 seal ROI patch, got %d", len(encoded.sealPatches))
	}
	patch := encoded.sealPatches[0]
	if patch.srcW != w || patch.srcH != h || patch.patchW <= 0 || patch.patchH <= 0 {
		t.Fatalf("unexpected seal patch geometry: %+v", patch)
	}
	if err := validateBaselineJPEGWithSubsampling(patch.jpeg, 3, patch.patchW, patch.patchH, true); err != nil {
		t.Fatalf("seal ROI patch must be valid 4:4:4 baseline JPEG: %v", err)
	}

	nr := ref.ObjectNumber.Value()
	if _, err := applyMRC(ctx, nr, &encoded, make(map[mrcLayerKey]mrcLayerRefs)); err != nil {
		t.Fatalf("applyMRC failed: %v", err)
	}
	form := ctx.Table[nr].Object.(types.StreamDict)
	resDict, err := ctx.DereferenceDict(form.Dict["Resources"])
	if err != nil {
		t.Fatalf("missing form Resources: %v", err)
	}
	xobjs, err := ctx.DereferenceDict(resDict["XObject"])
	if err != nil {
		t.Fatalf("missing form XObject dict: %v", err)
	}
	for _, name := range []string{"B", "S0", "M"} {
		if _, ok := xobjs[name]; !ok {
			t.Fatalf("expected XObject /%s in MRC form resources, got %v", name, xobjs)
		}
	}
	stream := string(form.Raw)
	idxB := strings.Index(stream, "/B Do")
	idxS := strings.Index(stream, "/S0 Do")
	idxM := strings.Index(stream, "/M Do")
	if idxB < 0 || idxS <= idxB || idxM <= idxS {
		t.Fatalf("unexpected draw order in MRC form stream %q", stream)
	}

	// Verify mrcLayerKey changes when seal patch content changes.
	k1 := encoded.mrcLayerKey()
	modified := encoded
	modified.sealPatches = append([]mrcSealPatch(nil), encoded.sealPatches...)
	modified.sealPatches[0].jpeg = append([]byte(nil), encoded.sealPatches[0].jpeg...)
	modified.sealPatches[0].jpeg[len(modified.sealPatches[0].jpeg)-10] ^= 0xff
	if k2 := modified.mrcLayerKey(); k1 == k2 {
		t.Fatal("mrcLayerKey did not change after mutating seal patch bytes")
	}
}

func TestMRCPlainBlackTextHasNoSealPatch(t *testing.T) {
	img := buildSealScanPageRGBA(1200, 1600, false)
	w, h := img.Rect.Dx(), img.Rect.Dy()
	job := imageJob{w: w, h: h, origRawLen: w * h * 3}
	encoded := job.encodeMRC(img, 300, 85, w*h/2, true)
	if !encoded.changed || encoded.kind != kindMRC {
		t.Fatalf("expected MRC encoding for monochrome text scan, got changed=%v kind=%v", encoded.changed, encoded.kind)
	}
	if len(encoded.sealPatches) != 0 {
		t.Fatalf("expected 0 seal patches on monochrome text page, got %d", len(encoded.sealPatches))
	}
}

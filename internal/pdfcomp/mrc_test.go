package pdfcomp

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	xdraw "golang.org/x/image/draw"
)

var (
	mrcPaper = color.RGBA{247, 246, 245, 255}
	mrcInk   = color.RGBA{20, 20, 20, 255}
	mrcSeal  = color.RGBA{200, 18, 21, 255}
	mrcMark  = color.RGBA{249, 239, 45, 255}
)

func mrcFill(img *image.RGBA, rect image.Rectangle, c color.RGBA) {
	draw.Draw(img, rect, image.NewUniform(c), image.Point{}, draw.Src)
}

func mrcSealFixture() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 512, 320))
	mrcFill(img, img.Bounds(), mrcPaper)
	mrcFill(img, image.Rect(33, 83, 72, 110), mrcMark)
	for y := 16; y+18 < 320; y += 36 {
		for x := 24; x+13 < 500; x += 26 {
			mrcFill(img, image.Rect(x, y, x+3, y+17), mrcInk)
			mrcFill(img, image.Rect(x+9, y, x+12, y+17), mrcInk)
			mrcFill(img, image.Rect(x, y+7, x+12, y+10), mrcInk)
		}
	}
	// A bold stroke on the highlight has achromatic ink beyond the color guard.
	mrcFill(img, image.Rect(43, 94, 52, 107), mrcInk)
	for y := 115; y <= 185; y++ {
		for x := 286; x <= 356; x++ {
			d2 := (x-321)*(x-321) + (y-150)*(y-150)
			if d2 >= 30*30 && d2 < 33*33 {
				img.SetRGBA(x, y, mrcSeal)
			}
		}
	}
	return img
}

func TestMRCProtectsMutedRedSeal(t *testing.T) {
	path, images, _ := makeDocumentScanPDF(t, t.TempDir(), true, false, 1, color.RGBA{48, 16, 16, 255})
	out := compressDocumentScan(t, path, "muted-seal.pdf")
	ctx := scanOutputContext(t, out.OutputPath)
	picture := scanOutputStream(t, ctx, images[0])
	const x, y = 723, 810 // right edge of the seal on the 300 DPI source
	if picture.Dict["Subtype"] == types.Name("Form") {
		bgNr, maskNr := scanFormLayerRefs(t, ctx, images[0])
		mask := checkScanG4(t, scanOutputStream(t, ctx, maskNr), true)
		if mask[(y*scanTestW+x)/8]&(0x80>>(x%8)) == 0 {
			t.Errorf("black stencil covers the muted red seal at (%d,%d)", x, y)
		}
		picture = scanOutputStream(t, ctx, bgNr)
		if picture.Dict["Width"] != types.Integer(scanTestW/2) || picture.Dict["Height"] != types.Integer(scanTestH/2) {
			t.Fatalf("expected 150 DPI seal background, got %v x %v", picture.Dict["Width"], picture.Dict["Height"])
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(picture.Raw))
	if err != nil {
		t.Fatal(err)
	}
	size := img.Bounds().Size()
	r, g, b := grayscaleRGBReader(img)(x*size.X/scanTestW, y*size.Y/scanTestH)
	// Retain at least a quarter of the original 32-level red difference after JPEG compression.
	if int(r)-int(max(g, b)) < 8 {
		t.Errorf("muted red seal lost its color at (%d,%d): RGB=(%d,%d,%d)", x, y, r, g, b)
	}
	t.Logf("seal at (%d,%d): RGB=(%d,%d,%d), R-max(G,B)=%d", x, y, r, g, b, int(r)-int(max(g, b)))
}

func TestMRCProtectsClusterOfMildRedInk(t *testing.T) {
	gray, _ := documentScanGray()
	scan := image.NewRGBA(gray.Bounds())
	draw.Draw(scan, scan.Rect, gray, gray.Rect.Min, draw.Src)
	mrcFill(scan, image.Rect(640, 768, 672, 800), color.RGBA{36, 12, 12, 255})
	if _, converted := convertIfVisuallyGrayscale(scan); converted {
		t.Fatal("grayscale conversion discarded the mild red patch")
	}
	pixels := make([]byte, 0, scanTestW*scanTestH*3)
	for i := 0; i < len(scan.Pix); i += 4 {
		pixels = append(pixels, scan.Pix[i:i+3]...)
	}
	path, refs := writeDocumentScanPDF(t, t.TempDir(), pixels, "DeviceRGB", false, 1)
	out := compressDocumentScan(t, path, "mild-red.pdf")
	ctx := scanOutputContext(t, out.OutputPath)
	picture := scanOutputStream(t, ctx, refs[0])
	const x, y = 656, 784
	paintedBlack := false
	if picture.Dict["Subtype"] == types.Name("Form") {
		bgNr, maskNr := scanFormLayerRefs(t, ctx, refs[0])
		mask := checkScanG4(t, scanOutputStream(t, ctx, maskNr), true)
		bit := mask[(y*scanTestW+x)/8] >> (7 - x%8) & 1
		t.Logf("MRC mask bit at (%d,%d) = %d", x, y, bit)
		paintedBlack = bit == 0
		if paintedBlack {
			t.Error("black stencil covers the mild red patch")
		}
		picture = scanOutputStream(t, ctx, bgNr)
		if picture.Dict["Width"] != types.Integer(scanTestW/2) || picture.Dict["Height"] != types.Integer(scanTestH/2) {
			t.Errorf("expected 150 DPI background, got %v x %v", picture.Dict["Width"], picture.Dict["Height"])
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(picture.Raw))
	if err != nil {
		t.Fatal(err)
	}
	size := img.Bounds().Size()
	r, g, b := grayscaleRGBReader(img)(x*size.X/scanTestW, y*size.Y/scanTestH)
	if paintedBlack {
		r, g, b = 0, 0, 0
	}
	delta := int(r) - int(max(g, b))
	t.Logf("pixel (%d,%d): RGB=(%d,%d,%d), R-max(G,B)=%d", x, y, r, g, b, delta)
	if delta < 6 {
		t.Errorf("mild red patch lost color: R-max(G,B)=%d, want >= 6", delta)
	}
}

func TestMRCProtectedColorBoundaries(t *testing.T) {
	// The 16x16 patch straddles four tiles. The surrounding ink exposes the
	// exact dilation radius; a separate black stroke sits on mildly tinted paper.
	patch := image.Rect(24, 24, 40, 40)
	mildRed := color.RGBA{24, 0, 0, 255}
	tintedPaper := color.RGBA{194, 174, 174, 255} // C=20, L=180
	for _, tc := range []struct {
		name      string
		protected bool
	}{
		{"255 hue pixels", false},
		{"256 hue pixels", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := image.NewRGBA(image.Rect(0, 0, 96, 96))
			mrcFill(img, img.Rect, mrcPaper)
			mrcFill(img, patch.Inset(-6), mrcInk)
			mrcFill(img, patch, mildRed)
			if !tc.protected {
				img.SetRGBA(39, 39, mrcInk)
			}
			mrcFill(img, image.Rect(43, 22, 48, 42), tintedPaper)
			mrcFill(img, image.Rect(45, 24, 46, 40), mrcInk)

			luma, stats, _, ok := classifyMRC(img)
			if !ok {
				t.Fatal("boundary fixture rejected by MRC classification")
			}
			for _, p := range []image.Point{{25, 25}, {38, 25}, {25, 38}, {38, 38}} {
				if got := stats.protectedColor(p.X, p.Y, 24, luma.GrayAt(p.X, p.Y).Y); got != tc.protected {
					t.Fatalf("mild red at %v: protected=%t, want %t", p, got, tc.protected)
				}
			}
			if l := luma.GrayAt(44, 30).Y; l != 180 || stats.protectedColor(44, 30, 20, l) {
				t.Fatalf("tinted paper at (44,30) must be unprotected at L=180; got L=%d", l)
			}

			bits, ok := mrcForeground(img, luma, 300, stats)
			if !ok {
				t.Fatal("boundary fixture lost its foreground")
			}
			stride := (img.Rect.Dx() + 7) / 8
			maskWhite := func(x, y int) bool { return bits[y*stride+x/8]&(0x80>>uint(x%8)) != 0 }
			dilated := patch.Inset(-2)
			for y := patch.Min.Y - 3; y < patch.Max.Y+3; y++ {
				for x := patch.Min.X - 3; x < patch.Max.X+3; x++ {
					want := tc.protected && image.Pt(x, y).In(dilated)
					if got := maskWhite(x, y); got != want {
						t.Fatalf("white mask bit at (%d,%d) = %t, want %t", x, y, got, want)
					}
				}
			}
			for y := 24; y < 40; y++ {
				if maskWhite(45, y) {
					t.Fatalf("lost black stroke on L=180 paper at (45,%d)", y)
				}
			}
		})
	}
}

func TestMRCSealForeground(t *testing.T) {
	img := mrcSealFixture()
	luma, stats, fraction, ok := classifyMRC(img)
	if !ok || fraction < 0.002 || fraction > 0.12 {
		t.Fatalf("seal scan rejected or inaccurate chromatic fraction: accepted=%v fraction=%g", ok, fraction)
	}
	bits, ok := mrcForeground(img, luma, 300, stats)
	if !ok {
		t.Fatal("seal scan has no foreground")
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	stride := (w + 7) / 8
	if bits[100*stride+47/8]&(0x80>>(47%8)) != 0 {
		t.Fatal("black center of highlighted stroke missing from stencil")
	}
	ink, recovered, inkNearSeal := 0, 0, 0
	for y := range h {
		for x := range w {
			c := img.RGBAAt(x, y)
			black := bits[stride*y+x/8]&(0x80>>(x%8)) == 0
			if (c == mrcSeal || c == mrcMark) && black {
				t.Fatalf("chromatic pixel (%d,%d) painted by stencil", x, y)
			}
			if c != mrcInk {
				continue
			}
			ink++
			if black {
				recovered++
			}
			nearSeal := false
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					if dx*dx+dy*dy <= 4 && img.RGBAAt(x+dx, y+dy) == mrcSeal {
						nearSeal = true
					}
				}
			}
			if nearSeal {
				inkNearSeal++
				if black {
					t.Fatalf("seal dilation left ink at (%d,%d) in stencil", x, y)
				}
			}
		}
	}
	if inkNearSeal == 0 || recovered*100 < ink*97 {
		t.Fatalf("recovered %d/%d ink pixels; %d ink pixels next to seal", recovered, ink, inkNearSeal)
	}
	t.Logf("recovered %d/%d (%.2f%%) ink pixels; %d near seal protected", recovered, ink, 100*float64(recovered)/float64(ink), inkNearSeal)
}

func TestMRCPushPullRemovesInkFromBackground(t *testing.T) {
	const w, h, factor = 73, 59, 3
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	mrcFill(img, img.Bounds(), mrcPaper)
	ink := image.Rect(17, 12, 48, 45)
	mrcFill(img, ink.Inset(-1), color.RGBA{110, 110, 110, 255})
	mrcFill(img, ink, mrcInk)
	mrcFill(img, image.Rect(63, 3, 72, 12), mrcSeal)
	stride := (w + 7) / 8
	bits := make([]byte, stride*h)
	for i := range bits {
		bits[i] = 0xff
	}
	for y := ink.Min.Y; y < ink.Max.Y; y++ {
		for x := ink.Min.X; x < ink.Max.X; x++ {
			bits[y*stride+x/8] &^= 0x80 >> (x % 8)
		}
	}
	bg := mrcBackground(img, bits, w, h, factor)
	if bg.Bounds().Dx() != (w+factor-1)/factor || bg.Bounds().Dy() != (h+factor-1)/factor {
		t.Fatalf("cropped partial edge blocks: %v", bg.Bounds())
	}
	near := func(got, want uint8) bool {
		delta := int(got) - int(want)
		return delta >= -8 && delta <= 8
	}
	for y := ink.Min.Y; y < ink.Max.Y; y++ {
		for x := ink.Min.X; x < ink.Max.X; x++ {
			p := bg.RGBAAt(x/factor, y/factor)
			if p.A != 255 || !near(p.R, mrcPaper.R) || !near(p.G, mrcPaper.G) || !near(p.B, mrcPaper.B) {
				t.Fatalf("ink or unfilled hole at (%d,%d) in background: %v", x, y, p)
			}
		}
	}
	if p := bg.RGBAAt(66/factor, 6/factor); p != mrcSeal {
		t.Fatalf("unmasked seal was changed: %v", p)
	}
}

func TestMRCProtectsFineSealBeforeMaskDownsampling(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	mrcFill(img, img.Bounds(), mrcPaper)
	mrcFill(img, image.Rect(32, 16, 64, 80), mrcInk)
	mrcFill(img, image.Rect(49, 16, 50, 80), color.RGBA{75, 14, 14, 255})
	luma, stats, _, ok := classifyMRC(img)
	if !ok {
		t.Fatal("fine seal scan rejected")
	}
	// The single-pixel colored stroke falls below the strong chroma threshold
	// when the 600 DPI source is reduced to the 300 DPI mask grid.
	rect := image.Rect(0, 0, 48, 48)
	rgb := image.NewRGBA(rect)
	xdraw.CatmullRom.Scale(rgb, rect, img, img.Bounds(), xdraw.Src, nil)
	p := rgb.RGBAAt(24, 24)
	if max(p.R, p.G, p.B)-min(p.R, p.G, p.B) > strongChromaThreshold {
		t.Fatal("fixture retained strong chroma after downsampling")
	}
	low := image.NewGray(rect)
	xdraw.CatmullRom.Scale(low, rect, luma, luma.Bounds(), xdraw.Src, nil)
	bits, ok := mrcForeground(img, low, 300, stats)
	if !ok {
		t.Fatal("mask for fine seal scan rejected")
	}
	for x := 22; x <= 26; x++ {
		if bits[24*6+x/8]&(0x80>>(x%8)) == 0 {
			t.Fatalf("source seal was split into ink within protected radius at (%d,24)", x)
		}
	}
	if bits[24*6+18/8]&(0x80>>(18%8)) != 0 {
		t.Fatal("lost text outside color guard")
	}
}

func TestMRCRejectsContinuousToneAndHeavyColor(t *testing.T) {
	for _, name := range []string{"color photo patch", "gradient", "more than 12 percent color"} {
		t.Run(name, func(t *testing.T) {
			img := mrcSealFixture()
			switch name {
			case "color photo patch":
				for y := range 128 {
					for x := range 160 {
						v := uint8(60 + (37*x+53*y)%140)
						img.SetRGBA(x, y, color.RGBA{v + 12, v, v - 12, 255})
					}
				}
			case "gradient":
				for y := range 32 {
					for x := range 320 {
						v := uint8(168 + x/4)
						img.SetRGBA(x, y, color.RGBA{v, v, v, 255})
					}
				}
			default:
				mrcFill(img, image.Rect(0, 0, 512, 40), mrcMark)
			}
			if _, _, _, ok := classifyMRC(img); ok {
				t.Fatal("classified as a color document scan")
			}
		})
	}
}

func TestMRCRejectsDitheredForeground(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	mrcFill(img, img.Bounds(), mrcPaper)
	for y := 4; y < 256; y += 12 {
		for x := 4; x < 256; x += 12 {
			mrcFill(img, image.Rect(x, y, x+2, y+2), mrcInk)
		}
	}
	mrcFill(img, image.Rect(12, 14, 28, 30), mrcSeal)
	luma, stats, _, ok := classifyMRC(img)
	if !ok {
		t.Fatal("dither fixture must reach connected-component guard")
	}
	if _, ok := mrcForeground(img, luma, 300, stats); ok {
		t.Fatal("accepted 2px-tall foreground components at 300 DPI")
	}
}

func TestMRCStructureEligibility(t *testing.T) {
	job := imageJob{w: 600, h: 900, displayWPt: 144, displayHPt: 216, hasDisplaySize: true, colorComp: 3}
	if !mrcStructureEligible(&job, types.Dict{}, true) {
		t.Fatal("ordinary 300 DPI RGB image should be eligible")
	}
	for _, key := range []string{"OC", "Alternates", "OPI", "Measure", "PtData", "StructParent"} {
		if mrcStructureEligible(&job, types.Dict{key: types.Integer(1)}, true) {
			t.Errorf("accepted image with /%s", key)
		}
	}
	if mrcStructureEligible(&job, types.Dict{}, false) {
		t.Fatal("accepted non-XObject reference")
	}
	for _, alter := range []func(*imageJob){
		func(j *imageJob) { j.hasSMask = true },
		func(j *imageJob) { j.isStrip = true },
		func(j *imageJob) { j.hasDisplaySize = false },
		func(j *imageJob) { j.colorComp = 1 },
		func(j *imageJob) { j.displayHPt = 400 },
		func(j *imageJob) { j.w, j.h = 8000, 8000 },
	} {
		ineligible := job
		alter(&ineligible)
		if mrcStructureEligible(&ineligible, types.Dict{}, true) {
			t.Fatalf("accepted ineligible job %+v", ineligible)
		}
	}
}

func TestMRCImageXObjectOnlyReferences(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "refs", 1, 180, 240)
	for _, indirect := range []bool{false, true} {
		ctx, page, original := ctmTestPage(t, base)
		// The importer may retain its original resource dictionaries in xref.
		// Use a separate object so the references below are its only owners.
		newImage, err := ctx.IndRefForNewObject(ctx.Table[original.ObjectNumber.Value()].Object)
		if err != nil {
			t.Fatal(err)
		}
		img := *newImage
		var xobj types.Object = types.Dict{"Scan": img}
		if indirect {
			ref, err := ctx.IndRefForNewObject(xobj)
			if err != nil {
				t.Fatal(err)
			}
			xobj = *ref
		}
		var resources types.Object = types.Dict{"XObject": xobj}
		if indirect {
			ref, err := ctx.IndRefForNewObject(resources)
			if err != nil {
				t.Fatal(err)
			}
			resources = *ref
		}
		page.Update("Resources", resources)
		nr := img.ObjectNumber.Value()
		if !collectImageXObjectOnlyRefs(ctx)[nr] {
			t.Fatalf("XObject reference rejected (indirect=%v)", indirect)
		}
		page.Update("Thumb", img)
		if collectImageXObjectOnlyRefs(ctx)[nr] {
			t.Fatalf("image also used as page thumbnail accepted (indirect=%v)", indirect)
		}
		page.Delete("Thumb")
		page.Update("Annots", types.Array{types.Dict{"Subtype": types.Name("Stamp"), "AP": types.Dict{"N": img}}})
		if collectImageXObjectOnlyRefs(ctx)[nr] {
			t.Fatalf("image also used as direct appearance accepted (indirect=%v)", indirect)
		}
		page.Delete("Annots")
		_ = ctmTestStream(t, ctx, "mask owner", types.Dict{"SMask": img})
		if collectImageXObjectOnlyRefs(ctx)[nr] {
			t.Fatalf("image also used as soft mask accepted (indirect=%v)", indirect)
		}
	}
}

func TestMRCAcceptanceMargins(t *testing.T) {
	for _, tc := range []struct {
		payload        int64
		jpeg, original int
		want           bool
	}{
		{7400, 10000, 20000, true}, {7500, 10000, 20000, true}, {7600, 10000, 20000, false},
		{7400, 10000, 8424, false}, {7400, 10000, 8425, true},
	} {
		if got := acceptMRC(tc.payload, tc.jpeg, tc.original); got != tc.want {
			t.Errorf("acceptMRC(%d,%d,%d) = %v, want %v", tc.payload, tc.jpeg, tc.original, got, tc.want)
		}
	}
}

func TestMRCFormCompositesLayersAsIsolatedGroup(t *testing.T) {
	base := buildLargeScannedPDF(t, t.TempDir(), "group", 1, 180, 240)
	ctx, _, ref := ctmTestPage(t, base)
	img := mrcSealFixture()
	w, h := img.Rect.Dx(), img.Rect.Dy()
	job := imageJob{w: w, h: h, origRawLen: w * h * 3}
	encoded := job.encodeMRC(img, 300, 85, w*h, true)
	if !encoded.changed {
		t.Fatal("fixture did not produce MRC layers")
	}
	nr := ref.ObjectNumber.Value()
	if _, err := applyMRC(ctx, nr, &encoded, make(map[mrcLayerKey]mrcLayerRefs)); err != nil {
		t.Fatal(err)
	}
	form := ctx.Table[nr].Object.(types.StreamDict)
	group, err := ctx.DereferenceDict(form.Dict["Group"])
	if err != nil || form.Dict["Subtype"] != types.Name("Form") || group["S"] != types.Name("Transparency") ||
		group["I"] != types.Boolean(true) || group["CS"] != types.Name("DeviceRGB") {
		t.Fatalf("form must composite both layers before caller opacity: group=%v err=%v", group, err)
	}
}

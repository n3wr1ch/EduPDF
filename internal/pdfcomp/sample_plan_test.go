package pdfcomp

import (
	"bytes"
	"image"
	"image/jpeg"
	"path/filepath"
	"testing"
)

func TestMRCNoNonMonotonicReversalAcrossPasses(t *testing.T) {
	img := makeProfileColorScanWithSeal(11, 2480, 3508)
	var rawBuf bytes.Buffer
	if err := jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("encode scan: %v", err)
	}
	job := imageJob{
		objNr:          1,
		origRawLen:     rawBuf.Len(),
		w:              2480,
		h:              3508,
		displayWPt:     595.28,
		displayHPt:     841.89,
		hasDisplaySize: true,
		colorComp:      3,
		mrcEligible:    true,
	}

	// Pass 0 (DPI=0, Q=85): large ordinary JPEG -> MRC qualifies.
	rHigh := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 0, Quality: 85}, rawBuf.Len()*2, false)
	if !rHigh.changed || rHigh.kind != kindMRC || !job.mrc.qualified {
		t.Fatalf("expected MRC to qualify on high-res pass")
	}

	// Pass 4 (DPI=95, Q=50): ordinary JPEG is only 15% bigger than MRC payload (payload/jpeg = 0.87 > 0.75).
	// Previously acceptMRC rejected MRC and reverted to the LARGER blurry JPEG!
	mrcPayload := rHigh.payloadBytes()
	slightlyLargerJPEG := int(mrcPayload + mrcPayload/6)
	rLow := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 95, Quality: 50}, slightlyLargerJPEG, false)
	if !rLow.changed || rLow.kind != kindMRC {
		t.Fatalf("expected qualified MRC (payload=%d) to be kept over larger blurry JPEG (%d)", mrcPayload, slightlyLargerJPEG)
	}

	// If ordinary JPEG is genuinely smaller than MRC payload, reject MRC so budget can still shrink.
	smallerJPEG := int(mrcPayload / 2)
	rSmaller := job.encodeMRCForPass(img, job.sourceDPI(), passSpec{DPI: 75, Quality: 38}, smallerJPEG, false)
	if rSmaller.changed {
		t.Fatalf("expected MRC (payload=%d) to yield to genuinely smaller JPEG (%d)", mrcPayload, smallerJPEG)
	}
}

func TestStratifiedSampleFoldsDuplicateLogos(t *testing.T) {
	// 20 unique photos + 20 identical small logos -> sample must only stratify the 21 unique images.
	jobs := make([]imageJob, 0, 40)
	logoRaw := bytes.Repeat([]byte{0xAB}, 8000)
	for i := range 20 {
		raw := bytes.Repeat([]byte{byte(i + 1)}, 100_000+i*10_000)
		jobs = append(jobs, imageJob{
			objNr:      i + 1,
			origRawLen: len(raw),
			w:          1600,
			h:          2200,
			colorComp:  3,
			mode:       decodeDCT,
			rawBytes:   raw,
		})
	}
	for i := range 20 {
		jobs = append(jobs, imageJob{
			objNr:      100 + i,
			origRawLen: len(logoRaw),
			w:          200,
			h:          200,
			colorComp:  3,
			mode:       decodeDCT,
			rawBytes:   logoRaw,
		})
	}
	plan, ok := buildStratifiedSample(jobs)
	if !ok {
		t.Fatalf("expected stratified sample plan")
	}
	var memberSum int
	for _, st := range plan.strata {
		memberSum += st.memberCount
	}
	if memberSum != 21 {
		t.Fatalf("expected 21 unique stratified members (20 photos + 1 logo), got %d", memberSum)
	}
}

func TestStratifiedSamplePredictsAndRefinesLargePDF(t *testing.T) {
	dir := t.TempDir()
	// 24 pages of 200 DPI color photos (~24 * 15.5MB = 372MB decoded > 256MB cache limit).
	inPDF := filepath.Join(dir, "photo24.pdf")
	buildProfilePDF(t, inPDF, 24, 90, func(i int) image.Image {
		return makeProfilePhoto(uint64(i+500), 1654, 2339)
	})
	outPDF := filepath.Join(dir, "out5mb.pdf")

	res, err := CompressAndMergeWithTarget([]string{inPDF}, outPDF, TargetPoomuiBytes, nil)
	if err != nil {
		t.Fatalf("CompressAndMergeWithTarget: %v", err)
	}
	t.Logf("Sampled 24p -> 5MB: %.2fMB -> %.2fMB (passes=%d, dpi=%d, q=%d)",
		float64(res.OriginalSize)/(1024*1024),
		float64(res.CompressedSize)/(1024*1024),
		res.Passes, res.UsedDPI, res.UsedQuality)

	if res.CompressedSize > TargetPoomuiBytes {
		t.Fatalf("exceeded 5MB target: %d > %d", res.CompressedSize, TargetPoomuiBytes)
	}
	if res.Passes > 2 {
		t.Fatalf("expected <=2 full passes via stratified sampling, got %d", res.Passes)
	}
	if res.CompressedSize < TargetPoomuiBytes*75/100 {
		t.Fatalf("expected sample-guided refine to recover quality budget (>75%% of target), got %.2fMB / %.2fMB",
			float64(res.CompressedSize)/(1024*1024), float64(TargetPoomuiBytes)/(1024*1024))
	}
}

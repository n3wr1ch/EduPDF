//go:build js && wasm

package pdfcomp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/jpeg"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func webTestJPEG(t *testing.T, quality int) []byte {
	t.Helper()
	return webTestJPEGSize(t, 128, 128, quality)
}

func webTestJPEGSize(t *testing.T, w, h, quality int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(i/4), byte(i/13), byte(i/18), 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWebPhotoGuards(t *testing.T) {
	raw := webTestJPEG(t, 97)
	base := imageJob{mode: decodeDCT, rawBytes: raw, hasRawHash: true, rawHash: sha256.Sum256(raw), origRawLen: len(raw), colorComp: 3, w: 128, h: 128}
	if !canTranscodePhoto(&base) {
		t.Fatal("baseline YCbCr JPEG was rejected")
	}
	for name, mutate := range map[string]func(*imageJob){
		"smask":      func(j *imageJob) { j.hasSMask = true },
		"inverted":   func(j *imageJob) { j.decodeInverted = true },
		"strip":      func(j *imageJob) { j.isStrip = true },
		"cmyk":       func(j *imageJob) { j.colorComp = 4 },
		"gray":       func(j *imageJob) { j.colorComp = 1 },
		"rawRGB":     func(j *imageJob) { j.dctColorTransformZero = true },
		"flate":      func(j *imageJob) { j.mode = decodeFlateDCT },
		"wrongWidth": func(j *imageJob) { j.w++ },
		"truncated":  func(j *imageJob) { j.rawBytes = raw[:len(raw)-1] },
		"lateMarker": func(j *imageJob) {
			j.rawBytes = append(append([]byte{}, raw[:len(raw)-2]...), 0xff, 0xee, 0, 2, 0xff, 0xd9)
		},
		"noDigest": func(j *imageJob) { j.hasRawHash = false },
	} {
		t.Run(name, func(t *testing.T) {
			j := base
			mutate(&j)
			if canTranscodePhoto(&j) {
				t.Fatal("unsafe photo accepted")
			}
		})
	}
}

func TestWebPhotoFailureReturnsToGoAndValidResultIsChecked(t *testing.T) {
	raw := webTestJPEG(t, 98)
	smaller := webTestJPEG(t, 65)
	job := imageJob{webPhoto: true, mode: decodeDCT, rawBytes: raw, hasRawHash: true, rawHash: sha256.Sum256(raw), origRawLen: len(raw), colorComp: 3, w: 128, h: 128}
	previous := transcodePhoto
	defer SetPhotoTranscoder(previous)
	spec := passSpec{Quality: 65}
	var failed bool
	var wantPhoto bool
	SetPhotoTranscoder(func(data []byte, w, h, nw, nh, q int, digest string, requirePhoto, strip bool) ([]byte, error) {
		if !bytes.Equal(data, raw) || len(digest) != 64 || w != 128 || h != 128 || q != 65 || requirePhoto != wantPhoto || strip {
			t.Fatal("wrong transcode request")
		}
		if failed {
			return nil, errors.New("worker unavailable")
		}
		return smaller, nil
	})
	if r, ok := tryWebPhoto(&job, spec); !ok || !r.changed || r.isGray || !bytes.Equal(r.jpegBytes, smaller) {
		t.Fatal("valid response not used")
	}
	job.hasDisplaySize, job.displayWPt, job.displayHPt = true, 32, 32
	wantPhoto = true
	if _, ok := tryWebPhoto(&job, passSpec{DPI: 100, Quality: 65}); ok {
		t.Fatal("wrong output dimensions accepted")
	}
	failed = true
	if _, ok := tryWebPhoto(&job, spec); ok {
		t.Fatal("worker failure accepted")
	}
	job.hasDisplaySize = false
	wantPhoto = false
	got := encodeOneJob(&job, spec, false)
	if !got.changed || got.newW != 128 || got.newH != 128 {
		t.Fatal("no fallback after worker rejection")
	}
}

func TestWebSamplingHonorsImageDiversityAndScanProtection(t *testing.T) {
	previous := transcodePhoto
	defer SetPhotoTranscoder(previous)
	SetPhotoTranscoder(func([]byte, int, int, int, int, int, string, bool, bool) ([]byte, error) {
		return nil, errors.New("unexpected worker call")
	})
	jobs := make([]imageJob, 24)
	for i := range jobs {
		jobs[i] = imageJob{webPhoto: true, mode: decodeDCT, w: 1800, h: 1200, origRawLen: 100000 + i, hasRawHash: true, rawHash: sha256.Sum256([]byte{byte(i)}), objNr: i + 1}
	}
	p, ok := buildStratifiedSample(jobs)
	if !ok || len(p.sampleJobs) != 6 {
		t.Fatal("expected a single six-image probe for uniform photos")
	}
	jobs[0].origRawLen *= 2
	p, ok = buildStratifiedSample(jobs)
	if !ok || len(p.sampleJobs) != 8 {
		t.Fatal("size diversity lost")
	}
	jobs[0].hasDisplaySize, jobs[0].displayWPt, jobs[0].displayHPt = true, 360, 240
	if webFullSizePhotos(jobs) {
		t.Fatal("high resolution scan entered full-size predictor")
	}
	jobs[0].hasDisplaySize = false
	jobs[0].webPhoto = false
	if webFullSizePhotos(jobs) {
		t.Fatal("unsupported object entered full-size predictor")
	}
}

func TestWebStripPreflightAndGroupFallback(t *testing.T) {
	const w, h = 12000, 80
	jpegBytes := webTestJPEGSize(t, w, h, 90)
	marked := func(marker []byte) []byte {
		return bytes.Join([][]byte{jpegBytes[:2], marker, jpegBytes[2:]}, nil)
	}
	raw := marked(adobeTestMarker(1))
	base := imageJob{mode: decodeDCT, w: w, h: h, pageNr: 1, isStrip: true, colorComp: 3,
		rawBytes: raw, origRawLen: len(raw), rawHash: sha256.Sum256(raw), hasRawHash: true}
	base.webPhoto = canTranscodePhoto(&base)
	if !base.webPhoto {
		t.Fatal("wide YCbCr strip rejected")
	}
	for name, mutate := range map[string]func(*imageJob){
		"ordinary":     func(j *imageJob) { j.isStrip = false },
		"mask":         func(j *imageJob) { j.hasSMask = true },
		"inverted":     func(j *imageJob) { j.decodeInverted = true },
		"transform":    func(j *imageJob) { j.dctColorTransformZero = true },
		"rgb":          func(j *imageJob) { j.rawBytes = marked(adobeTestMarker(0)) },
		"duplicate":    func(j *imageJob) { j.rawBytes = marked(bytes.Repeat(adobeTestMarker(1), 2)) },
		"icc":          func(j *imageJob) { j.rawBytes = marked([]byte{255, 226, 0, 2}) },
		"excessPixels": func(j *imageJob) { j.mode = decodeFlateDCT; j.h = 200 },
		"excessWidth":  func(j *imageJob) { j.mode = decodeFlateDCT; j.w = 32769; j.h = 32 },
	} {
		j := base
		mutate(&j)
		if canTranscodePhoto(&j) {
			t.Errorf("%s should stay in Go", name)
		}
	}

	defer SetPhotoTranscoder(transcodePhoto)
	spec := passSpec{DPI: 120, Quality: 62}
	calls := 0
	SetPhotoTranscoder(func(data []byte, srcW, srcH, nw, nh, q int, digest string, requirePhoto, strip bool) ([]byte, error) {
		calls++
		if !bytes.Equal(data, raw) || srcW != w || srcH != h || nw != 1403 || nh != 9 || q != 68 || requirePhoto || !strip {
			t.Fatal("wrong grouped strip request")
		}
		return nil, errors.New("worker unavailable")
	})
	if _, ok := tryWebPhoto(&base, spec); ok || calls != 0 {
		t.Fatal("ungrouped strip sent to worker")
	}
	jobs := make([]imageJob, 8)
	for i := range jobs {
		jobs[i] = base
		jobs[i].objNr = i + 1
	}
	jobs[0].mode = decodeFlateDCT
	jobs[0].rawBytes = compressZlibTest(t, raw)
	jobs[0].origRawLen = len(jobs[0].rawBytes)
	jobs[0].rawHash = sha256.Sum256(jobs[0].rawBytes)
	jobs[0].webPhoto = canTranscodePhoto(&jobs[0])
	jobs[7] = imageJob{mode: decodeRawOrFlate, w: 9600, h: 64, isStrip: true, pageNr: 1, colorComp: 3, objNr: 8,
		sdForDecode: types.StreamDict{Dict: types.Dict{"ColorSpace": types.Name("DeviceRGB"), "BitsPerComponent": types.Integer(8)}}}
	alignPageStripGroups(jobs, true)
	for i, j := range jobs {
		if j.decodeTried || j.decodeFailed || !j.stripForceColor || !j.contentAnalyzed || j.stripGroupMaxLongEdge != w || j.qualityOffset != 6 {
			t.Fatalf("strip %d lost shared policy or was predecoded", i)
		}
	}
	if jobs[7].targetLongEdge(120) != 1122 {
		t.Fatal("lossless tile did not share scale")
	}
	got := encodeOneJob(&jobs[0], spec, false)
	if calls != 1 || !got.changed || got.isGray || got.newW != 1403 || got.newH != 9 {
		t.Fatal("worker failure did not produce a valid color strip via Go")
	}
	for _, bad := range [][]byte{raw[:8], compressZlibTest(t, marked(adobeTestMarker(0))), compressZlibTest(t, make([]byte, maxWebJPEGBytes+1))} {
		jobs[0].rawBytes = bad
		if _, ok := tryWebPhoto(&jobs[0], spec); ok || calls != 1 {
			t.Fatal("invalid wrapped JPEG reached worker")
		}
	}
}

func TestWebStripSampleUsesOutputGeometry(t *testing.T) {
	// Equal source bytes but very different projected areas. Sampling only
	// by input size misses the expensive minority at the end of this set.
	jobs := make([]imageJob, 256)
	for i := range jobs {
		w, h := 16000, 64
		if i >= 250 {
			w, h = 4000, 256
		}
		jobs[i] = imageJob{objNr: i + 1, mode: decodeDCT, origRawLen: 100000,
			w: w, h: h, webPhoto: true, isStrip: true, stripForceColor: true, stripGroupMaxLongEdge: w,
			rawHash: sha256.Sum256([]byte{byte(i)}), hasRawHash: true}
	}
	plan, ok := buildStratifiedSample(jobs)
	if !ok || len(plan.sampleJobs) > 28 {
		t.Fatal("expected bounded strip sample")
	}
	results := make([]encodedImageResult, len(plan.sampleJobs))
	for i, idx := range plan.sampleJobs {
		size := 1500
		if jobs[idx].w == 4000 {
			size = 15000
		}
		results[i] = encodedImageResult{changed: true, jpegBytes: make([]byte, size)}
	}
	if got := plan.predictImageBytes(jobs, results); got != 250*1500+6*15000 {
		t.Fatalf("geometry-weighted estimate = %d", got)
	}
}

func TestWebStripDedupHonorsGroupQuality(t *testing.T) {
	j := imageJob{isStrip: true, stripForceColor: true, webPhoto: true, hasRawHash: true, w: 3000, h: 100, stripGroupMaxLongEdge: 3000}
	jobs := []imageJob{j, j}
	jobs[1].qualityOffset = 6
	results, _ := encodePassParallelWithEncoder(jobs, passSpec{DPI: 120}, false, func(j *imageJob, _ passSpec, _ bool) encodedImageResult {
		return encodedImageResult{changed: true, jpegBytes: []byte{byte(j.qualityOffset)}}
	})
	if bytes.Equal(results[0].jpegBytes, results[1].jpegBytes) {
		t.Fatal("different group qualities reused one encoding")
	}
}

func TestWebRepeatedStripsKeepOriginalJPEGWhenDedupFits(t *testing.T) {
	raw := webTestJPEGSize(t, 2000, 128, 95)
	page, err := newJPEGPDFPage(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := pdfcpu.CreateContextWithXRefTable(newRelaxedConfig(), &page.dim)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		// Separate imports create a new image object on each page.
		if err := appendJPEGPagesToContext(ctx, []jpegPDFPage{page}, 1); err != nil {
			t.Fatal(err)
		}
	}
	var input bytes.Buffer
	if err := api.WriteContext(context.Background(), ctx, &input); err != nil {
		t.Fatal(err)
	}
	limit := int64(len(raw) * 2)
	if int64(input.Len()) <= limit {
		t.Fatal("fixture already fits")
	}
	out, r, err := CompressBytesWithTarget([]MemoryInput{{Name: "strips.pdf", Data: input.Bytes()}}, limit, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.PageCount != 3 || r.NeedsRasterFallback || r.UsedQuality != 0 || !bytes.Contains(out, raw) {
		t.Fatalf("unnecessary JPEG recompression: %+v", r)
	}
}

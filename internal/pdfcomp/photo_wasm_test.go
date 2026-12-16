//go:build js && wasm

package pdfcomp

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"image"
	"image/jpeg"
	"testing"
)

func webTestJPEG(t *testing.T, quality int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 128, 128))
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
	SetPhotoTranscoder(func(data []byte, w, h, nw, nh, q int, digest string, requirePhoto bool) ([]byte, error) {
		if !bytes.Equal(data, raw) || len(digest) != 64 || w != 128 || h != 128 || q != 65 || requirePhoto != wantPhoto {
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
	SetPhotoTranscoder(func([]byte, int, int, int, int, int, string, bool) ([]byte, error) {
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

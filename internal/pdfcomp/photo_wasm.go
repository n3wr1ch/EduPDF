//go:build js && wasm

package pdfcomp

import (
	"crypto/sha256"
	"encoding/hex"
)

// The host can use the browser's SHA-256 implementation for large images.
var webImageDigest = sha256.Sum256

// SetImageDigest selects a host SHA-256 implementation during initialization.
func SetImageDigest(fn func([]byte) [sha256.Size]byte) { webImageDigest = fn }

// The browser processes a self-contained JPEG in one worker. Go retains
// ownership of the PDF object, its display dimensions and the size decision.
type PhotoTranscoder func(jpeg []byte, w, h, dstW, dstH, quality int, digest string, requirePhoto bool) ([]byte, error)

var transcodePhoto PhotoTranscoder

// SetPhotoTranscoder is called once when the web engine starts.
func SetPhotoTranscoder(fn PhotoTranscoder) { transcodePhoto = fn }

func canTranscodePhoto(job *imageJob) bool {
	if job.mode != decodeDCT || !job.hasRawHash || job.colorComp != 3 || job.isGray ||
		job.hasSMask || job.isStrip || job.decodeInverted || job.dctColorTransformZero ||
		job.contentAnalyzed ||
		job.w < 2 || job.h < 2 || job.w > 8192 || job.h > 8192 || job.w*job.h > 10_000_000 ||
		len(job.rawBytes) > 4<<20 {
		return false
	}
	raw := job.rawBytes
	if validateBaselineJPEGWithSubsampling(raw, 3, job.w, job.h, false) != nil &&
		validateBaselineJPEGWithSubsampling(raw, 3, job.w, job.h, true) != nil {
		return false
	}
	// Only ordinary component IDs, in scan order. Exclude Adobe/ICC and
	// additional scans/markers, even ones after the first SOS.
	return walkJPEGHeader(raw, func(marker byte, p []byte, _, end int) bool {
		switch marker {
		case 0xee, 0xe2:
			return false
		case 0xc0:
			return p[6] == 1 && p[9] == 2 && p[12] == 3
		case 0xda:
			if p[1] != 1 || p[3] != 2 || p[5] != 3 {
				return false
			}
			for i := end; i < len(raw)-2; i++ {
				if raw[i] == 0xff {
					i++
					if raw[i] != 0 && (raw[i] < 0xd0 || raw[i] > 0xd7) {
						return false
					}
				}
			}
		}
		return true
	})
}

func tryWebPhoto(job *imageJob, spec passSpec) (encodedImageResult, bool) {
	if transcodePhoto == nil || !job.webPhoto || job.contentAnalyzed {
		return encodedImageResult{}, false
	}
	w, h := resizeDimensions(job.w, job.h, job.targetLongEdge(spec.DPI))
	data, err := transcodePhoto(job.rawBytes, job.w, job.h, w, h, spec.Quality, hex.EncodeToString(job.rawHash[:]), job.scanResolutionEligible() || job.mrcEligible)
	if err != nil {
		return encodedImageResult{}, false
	}
	gray := validateBaselineJPEG(data, 3, w, h) != nil
	if gray && (job.scanResolutionEligible() || job.mrcEligible || validateBaselineJPEG(data, 1, w, h) != nil) {
		return encodedImageResult{}, false
	}
	if len(data) >= job.origRawLen {
		return encodedImageResult{}, true
	}
	return encodedImageResult{changed: true, jpegBytes: data, newW: w, newH: h, isGray: gray}, true
}

// Keep the normal estimator for strips, masks, high-DPI scans and any
// document where the second rung would actually change pixel dimensions.
func webFullSizePhotos(jobs []imageJob) bool {
	if transcodePhoto == nil || len(jobs) == 0 {
		return false
	}
	for i := range jobs {
		j := &jobs[i]
		w, h := resizeDimensions(j.w, j.h, j.targetLongEdge(200))
		if !j.webPhoto || j.contentAnalyzed || j.scanResolutionEligible() || j.mrcEligible || w != j.w || h != j.h {
			return false
		}
	}
	return true
}

func webUniformPhotos(jobs []imageJob) bool {
	if !webFullSizePhotos(jobs) {
		return false
	}
	lo, hi := jobs[0].origRawLen, jobs[0].origRawLen
	for i := range jobs {
		j := &jobs[i]
		if j.w != jobs[0].w || j.h != jobs[0].h {
			return false
		}
		lo, hi = min(lo, j.origRawLen), max(hi, j.origRawLen)
	}
	return hi-lo <= lo/10
}

func webProbeQuality(jobs []imageJob, plan *samplePlan, first, second passSpec, firstSize, secondSize, budget int64) (int, []encodedImageResult, int64) {
	low, high := minQualityForDPI(second.DPI), second.Quality-1
	q, ok := predictQualityForBudget(first.Quality, firstSize, second.Quality, secondSize, budget, low, high)
	if !ok {
		return 0, nil, 0
	}
	var best []encodedImageResult
	var bestSize int64
	bestQ := 0
	for attempt := 0; attempt < 3 && low <= high; attempt++ {
		spec := second
		spec.Quality = q
		sample := runSampleSubsetParallel(jobs, plan.sampleJobs, spec, nil, 0)
		size := plan.predictImageBytes(jobs, sample)
		if size <= budget {
			bestQ, best, bestSize = q, sample, size
			low = q + 1
		} else {
			high = q - 1
		}
		if low > high {
			break
		}
		q = low
		if bestQ == 0 {
			q = high
		}
	}
	// A poor estimate should not lock in a visibly lower-quality result.
	if bestQ == 0 || (low <= high && bestSize < budget*95/100) {
		return 0, nil, 0
	}
	return bestQ, best, bestSize
}

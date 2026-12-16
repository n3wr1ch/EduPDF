//go:build js && wasm

package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/bits"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// The host can use the browser's SHA-256 implementation for large images.
var webImageDigest = sha256.Sum256

// SetImageDigest selects a host SHA-256 implementation during initialization.
func SetImageDigest(fn func([]byte) [sha256.Size]byte) { webImageDigest = fn }

// The browser processes a self-contained JPEG in one worker. Go retains
// ownership of the PDF object, its display dimensions and the size decision.
type PhotoTranscoder func(jpeg []byte, w, h, dstW, dstH, quality int, digest string, requirePhoto, strip bool) ([]byte, error)

var transcodePhoto PhotoTranscoder

// SetPhotoTranscoder is called once when the web engine starts.
func SetPhotoTranscoder(fn PhotoTranscoder) { transcodePhoto = fn }

// Keep these bounds in sync with the worker decoder in web-codec.
const maxWebJPEGBytes = 4 << 20

func canTranscodePhoto(job *imageJob) bool {
	if job.mode != decodeDCT && !(job.isStrip && job.mode == decodeFlateDCT) {
		return false
	}
	side, pixels := 8192, 10_000_000
	if job.isStrip {
		if !isTiledStripImage(job.w, job.h) {
			return false
		}
		side, pixels = 32768, 2_000_000
	}
	if !job.hasRawHash || job.colorComp != 3 || job.isGray ||
		job.hasSMask || job.decodeInverted || job.dctColorTransformZero ||
		job.contentAnalyzed || job.w < 2 || job.h < 2 || job.w > side || job.h > side || job.w*job.h > pixels ||
		len(job.rawBytes) == 0 || len(job.rawBytes) > maxWebJPEGBytes {
		return false
	}
	if job.mode == decodeFlateDCT {
		// Validate the inner stream after bounded inflation, immediately before dispatch.
		return true
	}
	return webBaselineJPEG(job, job.rawBytes)
}

func webBaselineJPEG(job *imageJob, raw []byte) bool {
	if validateBaselineJPEGWithSubsampling(raw, 3, job.w, job.h, false) != nil &&
		validateBaselineJPEGWithSubsampling(raw, 3, job.w, job.h, true) != nil {
		return false
	}
	// Only ordinary component IDs, in scan order. Exclude ICC and
	// additional scans/markers, even ones after the first SOS.
	seenAdobe := false
	return walkJPEGHeader(raw, func(marker byte, p []byte, _, end int) bool {
		switch marker {
		case 0xee:
			// HWP writes a single Adobe APP14 with explicit YCbCr transform.
			if !job.isStrip || seenAdobe || len(p) != 12 || string(p[:5]) != "Adobe" || p[11] != 1 {
				return false
			}
			seenAdobe = true
		case 0xe2:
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

// Only retain the inner JPEG for the current job. Keep the PDF stream and
// its digest intact for Go fallback and cross-pass duplicate detection.
func inflateWebJPEG(raw []byte) []byte {
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	defer zr.Close()
	jpeg, err := io.ReadAll(io.LimitReader(zr, maxWebJPEGBytes+1))
	if err != nil || len(jpeg) > maxWebJPEGBytes {
		return nil
	}
	return jpeg
}

func tryWebPhoto(job *imageJob, spec passSpec) (encodedImageResult, bool) {
	if transcodePhoto == nil || !job.webPhoto {
		return encodedImageResult{}, false
	}
	// Only grouped strips with a shared color decision can bypass Go.
	if (job.isStrip && !job.stripForceColor) || (!job.isStrip && job.contentAnalyzed) {
		return encodedImageResult{}, false
	}
	w, h := resizeDimensions(job.w, job.h, job.targetLongEdge(spec.DPI))
	raw, q := job.rawBytes, spec.Quality
	digest := hex.EncodeToString(job.rawHash[:])
	if job.isStrip {
		q = effectiveJobQuality(q, job.qualityOffset)
		if job.mode == decodeFlateDCT {
			raw = inflateWebJPEG(raw)
			if !webBaselineJPEG(job, raw) {
				return encodedImageResult{}, false
			}
			digest = "flate/" + digest
		}
	}
	requirePhoto := job.scanResolutionEligible() || job.mrcEligible
	data, err := transcodePhoto(raw, job.w, job.h, w, h, q, digest, requirePhoto, job.isStrip)
	if err != nil {
		return encodedImageResult{}, false
	}
	gray := validateBaselineJPEG(data, 3, w, h) != nil
	if gray && (job.isStrip || requirePhoto || validateBaselineJPEG(data, 1, w, h) != nil) {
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
		if j.isStrip || !j.webPhoto || j.contentAnalyzed || j.scanResolutionEligible() || j.mrcEligible || w != j.w || h != j.h {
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

// A large all-RGB cluster can skip decoding for classification by choosing
// the most protective settings for every tile. A sparse stamp can occur in
// any strip, even if all representative samples are neutral.
func alignWebColorStrips(jobs []imageJob, cluster []int, longEdge int) bool {
	if transcodePhoto == nil || len(cluster) < 8 {
		return false
	}
	hasJPEG := false
	for _, i := range cluster {
		j := &jobs[i]
		if j.webPhoto {
			hasJPEG = true
			continue
		}
		// A few lossless RGB strips can be interleaved with the JPEGs.
		// They still go through Go, with the same group-wide decisions.
		if j.mode != decodeRawOrFlate || j.hasSMask || j.decodeInverted || j.colorComp != 3 ||
			j.sdForDecode.Dict["ColorSpace"] != types.Name("DeviceRGB") || j.sdForDecode.Dict["BitsPerComponent"] != types.Integer(8) {
			return false
		}
	}
	if !hasJPEG {
		return false
	}
	for _, i := range cluster {
		j := &jobs[i]
		j.stripGroupMaxLongEdge = longEdge
		j.stripForceColor = true
		j.visualGrayChecked = true
		j.qualityOffset = 6 // highest offset from classifyImageQualityOffset
		j.contentAnalyzed = true
	}
	return true
}

// Similar-sized input streams may shrink to very different pixel counts.
// Bucket by projected area at a middle ladder rung before sampling by bytes.
// Preserve the input order (sorted by size, then object number) in each bin.
func webStripSample(jobs []imageJob, sorted []int, plan *samplePlan) bool {
	if len(sorted) < 128 {
		return false
	}
	// Reserve 0 for ordinary images, 1 for strips handled in Go. All
	// remaining bins group output areas within a factor of two.
	var bins [bits.UintSize + 2][]int
	strips := 0
	for _, i := range sorted {
		j := &jobs[i]
		bin := 0
		if j.isStrip && j.stripGroupMaxLongEdge > 0 {
			bin = 1
			if j.webPhoto && j.stripForceColor {
				w, h := resizeDimensions(j.w, j.h, j.targetLongEdge(150))
				bin = 1 + bits.Len(uint(w*h))
				strips++
			}
		}
		bins[bin] = append(bins[bin], i)
	}
	if strips*2 < len(sorted) {
		return false
	}
	for _, bin := range bins {
		if len(bin) == 0 {
			continue
		}
		// Include rare shapes, then distribute 24 extra probes by frequency.
		n := min(len(bin), 2+24*len(bin)/len(sorted))
		plan.addStrata(jobs, bin, n)
	}
	return true
}

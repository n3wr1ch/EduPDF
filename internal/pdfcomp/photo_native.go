//go:build !js || !wasm

package pdfcomp

import "crypto/sha256"

func webImageDigest(data []byte) [sha256.Size]byte { return sha256.Sum256(data) }

// The native encoder remains the only path outside browser builds.
func tryWebPhoto(*imageJob, passSpec) (encodedImageResult, bool) {
	return encodedImageResult{}, false
}

func alignWebColorStrips([]imageJob, []int, int) bool { return false }
func canTranscodePhoto(*imageJob) bool                { return false }
func webFullSizePhotos([]imageJob) bool               { return false }
func webUniformPhotos([]imageJob) bool                { return false }
func webProbeQuality([]imageJob, *samplePlan, passSpec, passSpec, int64, int64, int64) (int, []encodedImageResult, int64) {
	return 0, nil, 0
}

func webStripSample([]imageJob, []int, *samplePlan) bool { return false }

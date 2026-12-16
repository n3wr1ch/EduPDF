package pdfcomp

import (
	"crypto/sha256"
	"image"
	"slices"
	"sync"
	"sync/atomic"
)

// This is an upper bound. Only the PDF writer can decide whether image
// dictionaries with matching JPEG bytes are equivalent.
func repeatedStripBytes(jobs []imageJob) int64 {
	seen := make(map[[sha256.Size]byte]bool)
	var savings int64
	for i := range jobs {
		j := &jobs[i]
		if !j.isStrip || !j.webPhoto || j.mode != decodeDCT {
			continue
		}
		if seen[j.rawHash] {
			savings += int64(j.origRawLen)
		}
		seen[j.rawHash] = true
	}
	return savings
}

// alignPageStripGroups harmonizes grayscale detection, qualityOffset, and resize
// scale across tiled horizontal/vertical strips (e.g. HWP/Office photo splits)
// that belong to the same PDF page and share the same orientation and comparable
// long-edge dimensions (>=70% ratio), so adjacent tiles never show tone or scale
// seams while unrelated narrow bars/logos on the same page are not over-shrunk.
func alignPageStripGroups(jobs []imageJob, useDecodedCache bool) {
	type orientKey struct {
		pageNr     int
		horizontal bool
	}
	byPageOrient := make(map[orientKey][]int)
	for i := range jobs {
		if jobs[i].isStrip && jobs[i].pageNr > 0 {
			k := orientKey{pageNr: jobs[i].pageNr, horizontal: jobs[i].w >= jobs[i].h}
			byPageOrient[k] = append(byPageOrient[k], i)
		}
	}

	var grouped []int
	var groups [][]int
	for _, idxs := range byPageOrient {
		if len(idxs) < 2 {
			continue
		}
		// Sort by long edge descending and partition into clusters within >=70% of cluster max.
		slices.SortFunc(idxs, func(a, b int) int {
			la, lb := max(jobs[a].w, jobs[a].h), max(jobs[b].w, jobs[b].h)
			if la != lb {
				if la > lb {
					return -1
				}
				return 1
			}
			return jobs[a].objNr - jobs[b].objNr
		})
		start := 0
		for start < len(idxs) {
			clusterMax := max(jobs[idxs[start]].w, jobs[idxs[start]].h)
			end := start + 1
			for end < len(idxs) {
				le := max(jobs[idxs[end]].w, jobs[idxs[end]].h)
				if le*10 >= clusterMax*7 {
					end++
				} else {
					break
				}
			}
			if end-start >= 2 {
				cluster := idxs[start:end]
				if !alignWebColorStrips(jobs, cluster, clusterMax) {
					groups = append(groups, cluster)
					grouped = append(grouped, cluster...)
				}
			}
			start = end
		}
	}
	if len(groups) == 0 {
		return
	}

	type stripInfo struct {
		ok        bool
		isGray    bool
		qOffset   int
		origImg   image.Image
		grayImg   image.Image
		converted bool
	}
	infos := make(map[int]*stripInfo, len(grouped))
	for _, idx := range grouped {
		infos[idx] = &stripInfo{}
	}

	// Pre-analyze grouped strips in parallel with memory-budget gating and panic recovery.
	workers := effectiveParallelWorkers(len(grouped))
	limit := decodedCacheLimit()
	available := limit
	budget := sync.NewCond(&sync.Mutex{})
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				k := int(next.Add(1) - 1)
				if k >= len(grouped) {
					return
				}
				idx := grouped[k]
				job := &jobs[idx]
				info := infos[idx]

				weight := min(job.decodedBytes(), limit)
				budget.L.Lock()
				for weight > available {
					budget.Wait()
				}
				available -= weight
				budget.L.Unlock()

				func() {
					defer func() {
						if recover() != nil {
							info.ok = false
							info.origImg = nil
							info.grayImg = nil
						}
						budget.L.Lock()
						available += weight
						budget.Broadcast()
						budget.L.Unlock()
					}()

					img, isGray, ok := decodeJobImage(job)
					if !ok {
						job.decodeFailed = true
						if useDecodedCache {
							job.decodeTried = true
							job.decodeOK = false
						}
						return
					}
					info.ok = true
					info.origImg = img
					if isGray {
						info.isGray = true
						info.grayImg = img
					} else {
						gImg, vGray := convertIfVisuallyGrayscale(img)
						info.isGray = vGray
						info.converted = vGray
						if vGray {
							info.grayImg = gImg
						}
					}
					analyzeImg := img
					if info.isGray && info.grayImg != nil {
						analyzeImg = info.grayImg
					}
					info.qOffset = classifyImageQualityOffset(analyzeImg, info.isGray)
					if !useDecodedCache {
						info.origImg = nil
						info.grayImg = nil
					}
				}()
			}
		}()
	}
	wg.Wait()

	// Synchronize group-wide invariants per cluster.
	for _, idxs := range groups {
		hasColor := false
		maxQOffset := -1000
		maxLongEdge := 0
		anyOK := false

		for _, idx := range idxs {
			info := infos[idx]
			if !info.ok {
				continue
			}
			job := &jobs[idx]
			if le := max(job.w, job.h); le > maxLongEdge {
				maxLongEdge = le
			}
			anyOK = true
			if !info.isGray {
				hasColor = true
			}
			if info.qOffset > maxQOffset {
				maxQOffset = info.qOffset
			}
		}
		if !anyOK {
			continue
		}

		for _, idx := range idxs {
			job := &jobs[idx]
			info := infos[idx]
			if !info.ok {
				continue
			}
			job.stripGroupMaxLongEdge = maxLongEdge
			job.qualityOffset = maxQOffset
			job.contentAnalyzed = true
			if hasColor && !job.isGray {
				job.stripForceColor = true
				job.visualGrayChecked = true
				job.visualGray = false
				if useDecodedCache && info.origImg != nil {
					job.decoded = info.origImg
					job.decodedGray = false
					job.decodeOK = true
					job.decodeTried = true
				}
			} else {
				job.visualGrayChecked = true
				job.visualGray = info.isGray
				if useDecodedCache {
					if info.isGray && info.grayImg != nil {
						job.decoded = info.grayImg
						job.decodedGray = true
					} else if info.origImg != nil {
						job.decoded = info.origImg
						job.decodedGray = info.isGray
					}
					if job.decoded != nil {
						job.decodeOK = true
						job.decodeTried = true
					}
				}
			}
		}
	}
}

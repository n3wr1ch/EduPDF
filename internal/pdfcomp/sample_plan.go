package pdfcomp

import (
	"crypto/sha256"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	samplePlanMinJobs = 16
	samplePlanMinN    = 8
	samplePlanMaxN    = 16
)

type sampleStratum struct {
	repIdx      int
	origSum     int64
	repOrigLen  int64
	memberCount int
}

type samplePlan struct {
	strata          []sampleStratum
	sampleJobs      []int // indices into jobs
	uniqueTotalOrig int64
}

// buildStratifiedSample selects unique representative jobs stratified across
// the origRawLen distribution so heavy photo pages and light scan/text pages are
// both proportionally represented. Exact raw-byte duplicates are folded into one
// unique representative so repeated headers/logos do not skew predictions.
func buildStratifiedSample(jobs []imageJob) (samplePlan, bool) {
	type rawKey struct {
		hash                  [sha256.Size]byte
		w, h                  int
		colorComp             int
		mode                  imageDecodeMode
		isGray                bool
		hasSMask              bool
		decodeInverted        bool
		dctColorTransformZero bool
		stripGroupMaxLongEdge int
		stripForceColor       bool
		stripQualityOffset    int
	}
	seen := make(map[rawKey]bool, len(jobs))
	uniqueIdx := make([]int, 0, len(jobs))
	var uniqueTotalOrig int64

	// Sort deterministically by objNr before deduplicating so map order in XRefTable
	// cannot affect which object becomes the representative.
	order := make([]int, len(jobs))
	for i := range jobs {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return jobs[a].objNr - jobs[b].objNr })

	for _, i := range order {
		var raw []byte
		if len(jobs[i].rawBytes) > 0 {
			raw = jobs[i].rawBytes
		} else {
			raw = jobs[i].sdForDecode.Raw
		}
		digest := jobs[i].rawHash
		if runtime.GOOS != "js" || !jobs[i].hasRawHash {
			digest = sha256.Sum256(raw)
		}
		key := rawKey{
			hash:                  digest,
			w:                     jobs[i].w,
			h:                     jobs[i].h,
			colorComp:             jobs[i].colorComp,
			mode:                  jobs[i].mode,
			isGray:                jobs[i].isGray,
			hasSMask:              jobs[i].hasSMask,
			decodeInverted:        jobs[i].decodeInverted,
			dctColorTransformZero: jobs[i].dctColorTransformZero,
		}
		if runtime.GOOS == "js" && jobs[i].isStrip {
			key.stripGroupMaxLongEdge = jobs[i].stripGroupMaxLongEdge
			key.stripForceColor = jobs[i].stripForceColor
			key.stripQualityOffset = jobs[i].qualityOffset
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		uniqueIdx = append(uniqueIdx, i)
		uniqueTotalOrig += int64(jobs[i].origRawLen)
	}

	if len(uniqueIdx) < samplePlanMinJobs {
		return samplePlan{}, false
	}

	// Deterministic sort by (origRawLen, objNr) ascending.
	slices.SortFunc(uniqueIdx, func(a, b int) int {
		if jobs[a].origRawLen != jobs[b].origRawLen {
			if jobs[a].origRawLen < jobs[b].origRawLen {
				return -1
			}
			return 1
		}
		if jobs[a].objNr < jobs[b].objNr {
			return -1
		}
		if jobs[a].objNr > jobs[b].objNr {
			return 1
		}
		return 0
	})

	minSamples := samplePlanMinN
	if runtime.GOOS == "js" && len(uniqueIdx) <= 36 && webUniformPhotos(jobs) {
		// One probe image per desktop decoder. Keep all size strata for
		// heterogeneous, large, or scan-heavy PDFs.
		minSamples = 6
	}
	k := max(minSamples, min(samplePlanMaxN, len(uniqueIdx)/6))
	if k > len(uniqueIdx) {
		k = len(uniqueIdx)
	}

	plan := samplePlan{uniqueTotalOrig: uniqueTotalOrig}
	if runtime.GOOS != "js" || !webStripSample(jobs, uniqueIdx, &plan) {
		plan.addStrata(jobs, uniqueIdx, k)
	}
	return plan, len(plan.strata) >= minSamples
}

func (plan *samplePlan) addStrata(jobs []imageJob, uniqueIdx []int, k int) {
	n := len(uniqueIdx)
	for s := range k {
		lo := s * n / k
		hi := (s + 1) * n / k
		if lo >= hi {
			continue
		}
		var origSum int64
		for j := lo; j < hi; j++ {
			origSum += int64(jobs[uniqueIdx[j]].origRawLen)
		}
		// Pick the byte-mass median so heavy outliers at the top of a size-cliff
		// stratum are faithfully represented rather than masked by small files.
		rep := uniqueIdx[(lo+hi)/2]
		half := origSum / 2
		var acc int64
		for j := lo; j < hi; j++ {
			acc += int64(jobs[uniqueIdx[j]].origRawLen)
			if acc >= half {
				rep = uniqueIdx[j]
				break
			}
		}
		plan.strata = append(plan.strata, sampleStratum{
			repIdx:      rep,
			origSum:     origSum,
			repOrigLen:  int64(jobs[rep].origRawLen),
			memberCount: hi - lo,
		})
		plan.sampleJobs = append(plan.sampleJobs, rep)
	}
}

func (sp *samplePlan) predictImageBytes(jobs []imageJob, sampleResults []encodedImageResult) int64 {
	var total int64
	for i, st := range sp.strata {
		r := &sampleResults[i]
		var eff int64
		if r.changed {
			eff = r.payloadBytes()
		} else {
			eff = int64(jobs[st.repIdx].origRawLen)
		}
		if st.repOrigLen > 0 {
			total += int64(math.Round(float64(eff) * (float64(st.origSum) / float64(st.repOrigLen))))
		} else {
			total += eff * int64(st.memberCount)
		}
	}
	return total
}

// runSampleSubsetParallel encodes only the sampled job indices at spec using
// a worker pool whose budget accounts for any already-retained sample decoded bitmaps.
func runSampleSubsetParallel(jobs []imageJob, sampleIndices []int, spec passSpec, keepDecoded []bool, reservedBytes int64) []encodedImageResult {
	out := make([]encodedImageResult, len(sampleIndices))
	cacheFor := func(si int) bool {
		return si < len(keepDecoded) && keepDecoded[si]
	}
	workers := effectiveParallelWorkers(len(sampleIndices))
	if workers <= 1 {
		for i, jobIdx := range sampleIndices {
			out[i] = encodeOneJob(&jobs[jobIdx], spec, cacheFor(i))
		}
		return out
	}

	limit := decodedCacheLimit()
	// Deduct retained sample decoded bitmaps from the active worker budget so
	// total live bitmaps stay within decodedCacheLimit() (critical for 64 MiB WASM).
	workerCap := max(int64(1), limit-reservedBytes)
	available := workerCap
	budget := sync.NewCond(&sync.Mutex{})
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				si := int(next.Add(1) - 1)
				if si >= len(sampleIndices) {
					return
				}
				jobIdx := sampleIndices[si]
				rawWeight := jobs[jobIdx].parallelWorkBytes(spec.DPI)
				if cacheFor(si) && jobs[jobIdx].decodeTried {
					// Decoded source is already accounted for in reservedBytes.
					rawWeight = max(int64(1), rawWeight-jobs[jobIdx].decodedBytes())
				}
				weight := min(rawWeight, workerCap)
				budget.L.Lock()
				for weight > available {
					budget.Wait()
				}
				available -= weight
				budget.L.Unlock()
				func() {
					pw := profEnterWorker()
					defer func() {
						profLeaveWorker(pw)
						_ = recover()
						budget.L.Lock()
						available += weight
						budget.Broadcast()
						budget.L.Unlock()
					}()
					out[si] = encodeOneJob(&jobs[jobIdx], spec, cacheFor(si))
				}()
			}
		}()
	}
	wg.Wait()
	return out
}

func clearSampleDecodedCache(jobs []imageJob, sampleIndices []int) {
	resetSampleCaches(jobs, sampleIndices, runtime.GOOS == "js")
}

func resetSampleCaches(jobs []imageJob, sampleIndices []int, resetEncoded bool) {
	for _, idx := range sampleIndices {
		jobs[idx].decoded = nil
		jobs[idx].decodeTried = false
		jobs[idx].mrc.bg = nil
		jobs[idx].mrc.sealCrops = nil
		if resetEncoded {
			// Reset whole cache structs so ok/tried can never remain true with nil g4/maskG4.
			jobs[idx].mrc = mrcCache{}
			jobs[idx].bilevel = bilevelCache{}
		}
	}
}

// selectSampleDecodedCache chooses which sampled jobs may keep decoded bitmaps
// across probe passes so that retained bitmaps plus the largest non-retained
// sampled job's decoded bitmap never exceed limit. On 64 MiB WASM, decoded
// retention is disabled so workers always have the full budget.
func selectSampleDecodedCache(jobs []imageJob, sampleIndices []int, limit int64, isWasm bool) ([]bool, int64) {
	keep := make([]bool, len(sampleIndices))
	if isWasm || limit <= 0 {
		return keep, 0
	}
	halfLimit := limit / 2
	var keptBytes int64
	for si, idx := range sampleIndices {
		b := jobs[idx].decodedBytes()
		if keptBytes+b > halfLimit {
			continue
		}
		// Ensure the largest remaining non-retained sample still fits in (limit - newKept).
		maxOther := int64(0)
		for oi, oidx := range sampleIndices {
			if oi == si || keep[oi] {
				continue
			}
			if ob := jobs[oidx].decodedBytes(); ob > maxOther {
				maxOther = ob
			}
		}
		if keptBytes+b+maxOther > limit {
			continue
		}
		keep[si] = true
		keptBytes += b
	}
	return keep, keptBytes
}

// encodePassWithPrecomputed encodes all jobs for spec, reusing already-computed
// results for any sampled jobs so they are not decoded/encoded twice.
func encodePassWithPrecomputed(
	jobs []imageJob,
	spec passSpec,
	useDecodedCache bool,
	precomputed map[int]encodedImageResult,
	onJobDone func(done, total int),
) ([]encodedImageResult, int64) {
	if len(precomputed) == 0 {
		return encodePassParallelWithProgress(jobs, spec, useDecodedCache, onJobDone)
	}
	results := make([]encodedImageResult, len(jobs))
	todo := make([]int, 0, len(jobs)-len(precomputed))
	for i := range jobs {
		if r, ok := precomputed[i]; ok {
			results[i] = r
		} else {
			todo = append(todo, i)
		}
	}

	total := len(jobs)
	doneBase := len(jobs) - len(todo)
	if onJobDone != nil && doneBase > 0 {
		onJobDone(doneBase, total)
	}

	workers := effectiveParallelWorkers(len(todo))
	if workers <= 1 {
		for ti, idx := range todo {
			results[idx] = encodeOneJob(&jobs[idx], spec, useDecodedCache)
			if onJobDone != nil {
				onJobDone(doneBase+ti+1, total)
			}
		}
	} else {
		limit := decodedCacheLimit()
		available := limit
		budget := sync.NewCond(&sync.Mutex{})
		var next atomic.Int64
		var completed atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					ti := int(next.Add(1) - 1)
					if ti >= len(todo) {
						return
					}
					idx := todo[ti]
					weight := min(jobs[idx].parallelWorkBytes(spec.DPI), limit)
					budget.L.Lock()
					for weight > available {
						budget.Wait()
					}
					available -= weight
					budget.L.Unlock()
					func() {
						pw := profEnterWorker()
						defer func() {
							profLeaveWorker(pw)
							_ = recover()
							budget.L.Lock()
							available += weight
							budget.Broadcast()
							budget.L.Unlock()
							if onJobDone != nil {
								onJobDone(doneBase+int(completed.Add(1)), total)
							}
						}()
						results[idx] = encodeOneJob(&jobs[idx], spec, useDecodedCache)
					}()
				}
			}()
		}
		wg.Wait()
	}

	updatePassDuplicates(jobs, results)
	return results, effectiveImageBytes(jobs, results)
}

// optimizePDFPassesSampled uses stratified sampling to
// predict the winning (DPI, Quality) — including sample-guided quality refinement
// even for large documents whose decoded bitmaps exceed cacheLimit — and then
// encodes all remaining images in 1 pass (with calibrated adjacent correction if
// actual size still exceeds targetBytes).
func optimizePDFPassesSampled(
	jobs []imageJob,
	passes []passSpec,
	nonImageOverhead *int64,
	targetBytes int64,
	margin int64,
	onProgress ProgressFunc,
	writePass func(name string, spec passSpec, results []encodedImageResult) (passCandidate, bool),
) (passCandidate, int, bool) {
	return optimizePDFPassesSampledWithCompact(jobs, passes, nonImageOverhead, targetBytes, margin, false, onProgress, writePass)
}

func optimizePDFPassesSampledWithCompact(
	jobs []imageJob,
	passes []passSpec,
	nonImageOverhead *int64,
	targetBytes int64,
	margin int64,
	compactMode bool,
	onProgress ProgressFunc,
	writePass func(name string, spec passSpec, results []encodedImageResult) (passCandidate, bool),
) (passCandidate, int, bool) {
	plan, ok := buildStratifiedSample(jobs)
	if !ok {
		return passCandidate{}, 0, false
	}

	reportProgress(onProgress, 20, fmt.Sprintf("표본 %d개 이미지로 최적 해상도·품질 예측 중...", len(plan.sampleJobs)))

	keepSampleDecoded, keptBytes := selectSampleDecodedCache(jobs, plan.sampleJobs, decodedCacheLimit(), runtime.GOOS == "js")
	defer clearSampleDecodedCache(jobs, plan.sampleJobs)

	// Reserve slight safety headroom for sample variance so the first full pass fits cleanly.
	safeGoal := targetBytes - max(margin, targetBytes*4/100)
	if safeGoal < targetBytes*85/100 {
		safeGoal = targetBytes * 85 / 100
	}

	// Probe pass-by-pass and stop as soon as safeGoal is met so Pass-0-fitting
	// documents (e.g. MRC/G4 scans) never waste time probing lower DPIs.
	perPassSamples := make([][]encodedImageResult, len(passes))
	predImg := make([]int64, len(passes))
	predTotal := make([]int64, len(passes))
	fitIdx := -1
	var predictedQuality int
	for p, spec := range passes {
		perPassSamples[p] = runSampleSubsetParallel(jobs, plan.sampleJobs, spec, keepSampleDecoded, keptBytes)
		predImg[p] = plan.predictImageBytes(jobs, perPassSamples[p])
		predTotal[p] = *nonImageOverhead + predImg[p]
		if predTotal[p] <= safeGoal {
			fitIdx = p
			break
		}
		if runtime.GOOS == "js" && !compactMode && p == 1 && spec.DPI == 200 &&
			predTotal[p]-safeGoal <= safeGoal/2 && webFullSizePhotos(jobs) {
			// The first two rungs differ only in quality. Try the predicted
			// full-size JPEG before spending a pass on downsampling.
			q, samples, size := webProbeQuality(jobs, &plan, passes[0], spec, predImg[0], predImg[1], safeGoal-*nonImageOverhead)
			if q > 0 {
				fitIdx, predictedQuality = p, q
				perPassSamples[p], predImg[p] = samples, size
				break
			}
		}
	}
	if fitIdx < 0 {
		for p := range passes {
			if perPassSamples[p] != nil && predTotal[p] <= targetBytes {
				fitIdx = p
				break
			}
		}
	}
	if fitIdx < 0 {
		fitIdx = len(passes) - 1
	}

	chosenSpec := passes[fitIdx]
	if predictedQuality != 0 {
		chosenSpec.Quality = predictedQuality
	}
	chosenPredImg := predImg[fitIdx]
	chosenSampleRes := perPassSamples[fitIdx]

	// Sample-guided quality refinement: recover unused budget even on huge documents!
	if !compactMode && predictedQuality == 0 && fitIdx > 0 && *nonImageOverhead+chosenPredImg < targetBytes*92/100 {
		reportProgress(onProgress, 30, "표본 기반 세부 화질 최적화 중...")
		refineSample := func(dpi, lo, hi int, seedQ int, seedTotal int64) (passSpec, int64, []encodedImageResult, bool) {
			var bestSpec passSpec
			var bestPredImg int64
			var bestRes []encodedImageResult
			found := false

			hasObs1 := seedTotal > 0
			obs1Q, obs1Size := seedQ, seedTotal
			hasObs2 := false
			var obs2Q int
			var obs2Size int64
			tried := make(map[int]bool, 4)

			recordObs := func(q int, sz int64) {
				if sz <= 0 {
					return
				}
				if !hasObs1 {
					hasObs1, obs1Q, obs1Size = true, q, sz
				} else if q != obs1Q {
					hasObs2, obs2Q, obs2Size = true, q, sz
				}
			}

			for step := 0; step < 4 && lo <= hi; step++ {
				mid := (lo + hi) / 2
				if hasObs1 && hasObs2 {
					if pred, ok := predictQualityForBudget(obs1Q, obs1Size, obs2Q, obs2Size, safeGoal, lo, hi); ok && !tried[pred] {
						mid = pred
					}
				}
				for tried[mid] && mid < hi {
					mid++
				}
				if tried[mid] {
					mid = (lo + hi) / 2
					if tried[mid] {
						break
					}
				}
				tried[mid] = true
				spec := passSpec{DPI: dpi, Quality: mid, TargetBytes: targetBytes}
				sRes := runSampleSubsetParallel(jobs, plan.sampleJobs, spec, keepSampleDecoded, keptBytes)
				pImg := plan.predictImageBytes(jobs, sRes)
				pTotal := *nonImageOverhead + pImg
				recordObs(mid, pTotal)
				if pTotal <= safeGoal {
					bestSpec = spec
					bestPredImg = pImg
					bestRes = sRes
					found = true
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			return bestSpec, bestPredImg, bestRes, found
		}

		prev, fit := passes[fitIdx-1], passes[fitIdx]
		if spec, pImg, sRes, ok := refineSample(prev.DPI, minQualityForDPI(prev.DPI), prev.Quality-1, prev.Quality, predTotal[fitIdx-1]); ok {
			chosenSpec, chosenPredImg, chosenSampleRes = spec, pImg, sRes
		} else if *nonImageOverhead+chosenPredImg < targetBytes*88/100 {
			if spec, pImg, sRes, ok := refineSample(fit.DPI, fit.Quality+1, min(85, prev.Quality), fit.Quality, predTotal[fitIdx]); ok {
				chosenSpec, chosenPredImg, chosenSampleRes = spec, pImg, sRes
			}
		}
	}

	// Free sample decoded bitmaps before full pass so workers have the entire memory budget.
	clearSampleDecodedCache(jobs, plan.sampleJobs)

	var best passCandidate
	passesRun := 0

	runFullPass := func(spec passSpec, sampleRes []encodedImageResult, startPct, endPct int, tag string) (passCandidate, int64, bool) {
		passesRun++
		var label string
		if spec.DPI == 0 {
			label = fmt.Sprintf("최적화 %s 진행 중 (원본 해상도 보존 · 품질 %d", tag, spec.Quality)
		} else {
			label = fmt.Sprintf("최적화 %s 진행 중 (해상도 %d DPI · 품질 %d", tag, spec.DPI, spec.Quality)
		}
		reportProgress(onProgress, startPct, label+")...")

		var pre map[int]encodedImageResult
		if len(sampleRes) == len(plan.sampleJobs) {
			pre = make(map[int]encodedImageResult, len(sampleRes))
			for i, jobIdx := range plan.sampleJobs {
				pre[jobIdx] = sampleRes[i]
			}
		}

		onJobDone := makeThrottledImageProgress(onProgress, len(jobs), startPct, endPct, label)
		results, _ := encodePassWithPrecomputed(jobs, spec, false, pre, onJobDone)
		measured, ok := writePass(fmt.Sprintf("pass_sampled_%d.pdf", passesRun), spec, results)
		// Compute actualImgBytes AFTER writePass so OptimizeContext duplicate removal is reflected.
		actualImgBytes := effectiveImageBytes(jobs, results)
		if !ok {
			return passCandidate{}, actualImgBytes, false
		}
		if !best.hasResult || measured.size < best.size {
			best = measured
		}
		return measured, actualImgBytes, true
	}

	measured, actualImgBytes, ok := runFullPass(chosenSpec, chosenSampleRes, 35, 82, "본압축")
	if ok && best.size <= targetBytes {
		return best, passesRun, true
	}

	// Calibrated adjacent correction: use post-OptimizeContext actual/predicted scale.
	scale := 1.0
	if chosenPredImg > 0 && actualImgBytes > 0 {
		scale = float64(actualImgBytes) / float64(chosenPredImg)
		if scale < 0.5 {
			scale = 0.5
		}
		if scale > 4.0 {
			scale = 4.0
		}
	}

	// Determine next ladder index strictly below chosenSpec.
	nextIdx := fitIdx + 1
	for p, spec := range passes {
		if (chosenSpec.DPI == 0 && spec.DPI > 0) ||
			(chosenSpec.DPI > 0 && spec.DPI > 0 && spec.DPI < chosenSpec.DPI) ||
			(spec.DPI == chosenSpec.DPI && spec.Quality < chosenSpec.Quality) {
			nextIdx = p
			break
		}
	}

	// Try a calibrated quality reduction at the same DPI if it predicts a comfortable fit.
	if ok && measured.size > targetBytes && chosenSpec.Quality > minQualityForDPI(chosenSpec.DPI) {
		adjGoal := int64(float64(max(0, targetBytes-*nonImageOverhead)) / scale * 0.94)
		if adjGoal > 0 {
			minQ := minQualityForDPI(chosenSpec.DPI)
			// Try 1 calibrated step on the sample to see if staying at chosenSpec.DPI fits.
			loSpec := passSpec{DPI: chosenSpec.DPI, Quality: minQ, TargetBytes: targetBytes}
			loRes := runSampleSubsetParallel(jobs, plan.sampleJobs, loSpec, nil, 0)
			loPred := plan.predictImageBytes(jobs, loRes)
			if loPred <= adjGoal {
				// Pick quality proportional to log-size ratio between chosenSpec and loSpec.
				tryQ := minQ
				if predQ, okQ := predictQualityForBudget(chosenSpec.Quality, actualImgBytes, minQ, int64(float64(loPred)*scale), max(1, targetBytes-*nonImageOverhead-margin), minQ, chosenSpec.Quality-1); okQ {
					tryQ = predQ
				}
				trySpec := passSpec{DPI: chosenSpec.DPI, Quality: tryQ, TargetBytes: targetBytes}
				var preRes []encodedImageResult
				if tryQ == minQ {
					preRes = loRes
				}
				if _, _, ok2 := runFullPass(trySpec, preRes, 82, 90, "보정"); ok2 && best.size <= targetBytes {
					return best, passesRun, true
				}
			}
		}
	}

	// Walk remaining lower ladder steps using the calibrated prediction, guaranteeing hard target compliance.
	for p := nextIdx; p < len(passes); p++ {
		spec := passes[p]
		if perPassSamples[p] == nil {
			perPassSamples[p] = runSampleSubsetParallel(jobs, plan.sampleJobs, spec, nil, 0)
			predImg[p] = plan.predictImageBytes(jobs, perPassSamples[p])
		}
		calPredTotal := *nonImageOverhead + int64(float64(predImg[p])*scale)
		isFinal := p == len(passes)-1
		if !isFinal && calPredTotal-targetBytes > margin {
			continue
		}
		if _, _, okStep := runFullPass(spec, perPassSamples[p], 82, 90, "추가 보정"); okStep && best.size <= targetBytes {
			return best, passesRun, true
		}
	}

	return best, passesRun, best.hasResult
}

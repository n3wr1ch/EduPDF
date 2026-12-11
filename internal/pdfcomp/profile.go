package pdfcomp

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// CompressProfile captures stage-by-stage timing and concurrency metrics during profiling runs.
// In production activeProfile is nil so instrumentation adds only a single atomic pointer check.
type CompressProfile struct {
	OpenCtxNs           atomic.Int64
	CollectJobsNs       atomic.Int64
	DisplaySizesNs      atomic.Int64
	XObjectRefsNs       atomic.Int64
	DecodeNs            atomic.Int64
	ResizeNs            atomic.Int64
	JpegEncodeNs        atomic.Int64
	JpegEncodeCalls     atomic.Int64
	MrcTotalNs          atomic.Int64
	MrcJpegNs           atomic.Int64
	MrcCalls            atomic.Int64
	BilevelNs           atomic.Int64
	BilevelCalls        atomic.Int64
	ApplyContextNs      atomic.Int64
	PruneNs             atomic.Int64
	SubsetFontsNs       atomic.Int64
	OptimizeCtxNs       atomic.Int64
	WriteOutNs          atomic.Int64
	ReparsePagesNs      atomic.Int64
	TotalJobEncodes     atomic.Int64
	TotalImageDecodes   atomic.Int64
	LiveWorkers         atomic.Int64
	MaxConcurrentWorker atomic.Int64
}

var activeProfile atomic.Pointer[CompressProfile]

func setActiveProfile(p *CompressProfile) func() {
	prev := activeProfile.Swap(p)
	return func() {
		activeProfile.Store(prev)
	}
}

type profSpan struct {
	p     *CompressProfile
	start time.Time
}

func startProf() profSpan {
	p := activeProfile.Load()
	if p == nil {
		return profSpan{}
	}
	return profSpan{p: p, start: time.Now()}
}

func (s profSpan) add(dst func(*CompressProfile) *atomic.Int64) {
	if s.p != nil {
		dst(s.p).Add(time.Since(s.start).Nanoseconds())
	}
}

func profEnterWorker() *CompressProfile {
	p := activeProfile.Load()
	if p == nil {
		return nil
	}
	cur := p.LiveWorkers.Add(1)
	for {
		old := p.MaxConcurrentWorker.Load()
		if cur <= old || p.MaxConcurrentWorker.CompareAndSwap(old, cur) {
			break
		}
	}
	return p
}

func profLeaveWorker(p *CompressProfile) {
	if p != nil {
		p.LiveWorkers.Add(-1)
	}
}

func (p *CompressProfile) Summary() string {
	ms := func(ns int64) float64 { return float64(ns) / 1e6 }
	var b strings.Builder
	fmt.Fprintf(&b, "workers_max=%d job_encodes=%d image_decodes=%d jpeg_calls=%d mrc_calls=%d bilevel_calls=%d\n",
		p.MaxConcurrentWorker.Load(),
		p.TotalJobEncodes.Load(),
		p.TotalImageDecodes.Load(),
		p.JpegEncodeCalls.Load(),
		p.MrcCalls.Load(),
		p.BilevelCalls.Load(),
	)
	mrcCompute := max(0, p.MrcTotalNs.Load()-p.MrcJpegNs.Load())
	fmt.Fprintf(&b, "  CPU-sum(ms): openCtx=%.1f collect=%.1f(ctm=%.1f xobj=%.1f) decode=%.1f resize=%.1f jpeg=%.1f mrc_compute=%.1f mrc_jpeg=%.1f bilevel=%.1f\n",
		ms(p.OpenCtxNs.Load()),
		ms(p.CollectJobsNs.Load()),
		ms(p.DisplaySizesNs.Load()),
		ms(p.XObjectRefsNs.Load()),
		ms(p.DecodeNs.Load()),
		ms(p.ResizeNs.Load()),
		ms(p.JpegEncodeNs.Load()),
		ms(mrcCompute),
		ms(p.MrcJpegNs.Load()),
		ms(p.BilevelNs.Load()),
	)
	fmt.Fprintf(&b, "  Write/Opt(ms): apply=%.1f(prune=%.1f subset=%.1f opt=%.1f) writeOut=%.1f(reparse=%.1f)",
		ms(p.ApplyContextNs.Load()),
		ms(p.PruneNs.Load()),
		ms(p.SubsetFontsNs.Load()),
		ms(p.OptimizeCtxNs.Load()),
		ms(p.WriteOutNs.Load()),
		ms(p.ReparsePagesNs.Load()),
	)
	return b.String()
}

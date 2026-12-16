//go:build js && wasm

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"syscall/js"

	"edufine-10mb/internal/pdfcomp"
)

func main() {
	debug.SetGCPercent(25)

	registerExternalJPEGEncoder()
	registerImageDigest()

	apiObj := js.Global().Get("Object").New()
	apiObj.Set("inspectFile", makePromiseFunc(handleInspectFile))
	apiObj.Set("mergeInputs", makePromiseFunc(handleMergeInputs))
	apiObj.Set("compressInputs", makePromiseFunc(handleCompressInputs))
	apiObj.Set("planRasterPages", makePromiseFunc(handlePlanRasterPages))
	apiObj.Set("replacePagesWithJPEGs", makePromiseFunc(handleReplacePagesWithJPEGs))
	apiObj.Set("buildPDFFromJPEGs", makePromiseFunc(handleBuildPDFFromJPEGs))
	apiObj.Set("getHeapStats", js.FuncOf(handleGetHeapStats))

	js.Global().Set("__edupdfWasm", apiObj)
	if ready := js.Global().Get("__edupdfWasmReady"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}

	select {}
}

func registerImageDigest() {
	crypto := js.Global().Get("crypto")
	if !crypto.Truthy() {
		return
	}
	subtle := crypto.Get("subtle")
	if !subtle.Truthy() || subtle.Get("digest").Type() != js.TypeFunction {
		return
	}
	pdfcomp.SetImageDigest(func(data []byte) (sum [sha256.Size]byte) {
		// Some hosts expose crypto but reject the call synchronously.
		defer func() {
			if recover() != nil {
				sum = sha256.Sum256(data)
			}
		}()
		buf, err := awaitPromise(subtle.Call("digest", "SHA-256", bytesToJSUint8Array(data)))
		if err != nil || buf.Get("byteLength").Int() != sha256.Size {
			return sha256.Sum256(data)
		}
		js.CopyBytesToGo(sum[:], js.Global().Get("Uint8Array").New(buf))
		return sum
	})
}

func registerExternalJPEGEncoder() {
	pdfcomp.SetPhotoTranscoder(func(data []byte, w, h, dstW, dstH, quality int, digest string, requirePhoto, strip bool) (out []byte, err error) {
		// A synchronous JS exception must retry the same tile in Go, just
		// like a rejected Promise or a worker timeout.
		defer func() {
			if recover() != nil {
				out, err = nil, errors.New("photo worker call failed")
			}
		}()
		// Ports attach after Go reports ready. Look up the optional hook at use time.
		fn := js.Global().Get("__edupdfTranscodePhoto")
		if fn.Type() != js.TypeFunction {
			return nil, errors.New("photo workers unavailable")
		}
		val, err := awaitPromise(fn.Invoke(bytesToJSUint8Array(data), w, h, dstW, dstH, quality, digest, requirePhoto, strip))
		if err != nil {
			return nil, err
		}
		return jsUint8ArrayToBytes(val)
	})

	asyncFn := js.Global().Get("__edupdfEncodeJPEGAsync")
	if asyncFn.Type() == js.TypeFunction {
		pdfcomp.SetExternalJPEGEncoder(func(rgba []byte, width, height, quality int) ([]byte, error) {
			jsArr := bytesToJSUint8Array(rgba)
			promise := asyncFn.Invoke(jsArr, width, height, quality)
			val, err := awaitPromise(promise)
			if err != nil {
				return nil, err
			}
			return jsUint8ArrayToBytes(val)
		})
	}

	async444Fn := js.Global().Get("__edupdfEncodeJPEG444Async")
	if async444Fn.Type() == js.TypeFunction {
		pdfcomp.SetExternalJPEG444Encoder(func(rgba []byte, width, height, quality int) ([]byte, error) {
			jsArr := bytesToJSUint8Array(rgba)
			promise := async444Fn.Invoke(jsArr, width, height, quality)
			val, err := awaitPromise(promise)
			if err != nil {
				return nil, err
			}
			return jsUint8ArrayToBytes(val)
		})
	}

	if asyncFn.Type() != js.TypeFunction {
		syncFn := js.Global().Get("__edupdfEncodeJPEGSync")
		if syncFn.Type() == js.TypeFunction {
			pdfcomp.SetExternalJPEGEncoder(func(rgba []byte, width, height, quality int) ([]byte, error) {
				jsArr := bytesToJSUint8Array(rgba)
				val := syncFn.Invoke(jsArr, width, height, quality)
				return jsUint8ArrayToBytes(val)
			})
		}
	}
}

func awaitPromise(promise js.Value) (js.Value, error) {
	type outcome struct {
		val js.Value
		err error
	}
	ch := make(chan outcome, 1)
	var onFulfilled, onRejected js.Func
	onFulfilled = js.FuncOf(func(_ js.Value, args []js.Value) any {
		var v js.Value
		if len(args) > 0 {
			v = args[0]
		}
		ch <- outcome{val: v}
		return nil
	})
	onRejected = js.FuncOf(func(_ js.Value, args []js.Value) any {
		msg := "jpegli encoding failed"
		if len(args) > 0 {
			if args[0].Type() == js.TypeString {
				msg = args[0].String()
			} else if m := args[0].Get("message"); m.Type() == js.TypeString {
				msg = m.String()
			}
		}
		ch <- outcome{err: errors.New(msg)}
		return nil
	})
	defer onFulfilled.Release()
	defer onRejected.Release()

	promise.Call("then", onFulfilled, onRejected)
	res := <-ch
	return res.val, res.err
}

func makePromiseFunc(fn func(args []js.Value) (any, error)) js.Func {
	return js.FuncOf(func(_ js.Value, fnArgs []js.Value) any {
		copiedArgs := append([]js.Value(nil), fnArgs...)
		var executor js.Func
		executor = js.FuncOf(func(_ js.Value, pArgs []js.Value) any {
			resolve, reject := pArgs[0], pArgs[1]
			go func() {
				defer func() {
					if r := recover(); r != nil {
						reject.Invoke(js.Global().Get("Error").New(fmt.Sprintf("wasm panic: %v", r)))
					}
				}()
				res, err := fn(copiedArgs)
				if err != nil {
					reject.Invoke(js.Global().Get("Error").New(err.Error()))
					return
				}
				resolve.Invoke(res)
			}()
			return nil
		})
		defer executor.Release()
		return js.Global().Get("Promise").New(executor)
	})
}

func handleInspectFile(args []js.Value) (any, error) {
	if len(args) < 2 {
		return nil, errors.New("inspectFile requires (name, data)")
	}
	name := args[0].String()
	data, err := jsUint8ArrayToBytes(args[1])
	if err != nil {
		return nil, err
	}
	info, err := pdfcomp.InspectBytes(name, data)
	if err != nil {
		return nil, err
	}
	return structToJS(info)
}

func handleMergeInputs(args []js.Value) (any, error) {
	if len(args) < 1 {
		return nil, errors.New("mergeInputs requires inputs array")
	}
	inputs, err := parseMemoryInputs(args[0])
	if err != nil {
		return nil, err
	}
	merged, err := pdfcomp.MergeBytes(inputs)
	if err != nil {
		return nil, err
	}
	return bytesToJSUint8Array(merged), nil
}

func handleCompressInputs(args []js.Value) (any, error) {
	if len(args) < 2 {
		return nil, errors.New("compressInputs requires (inputs, targetBytes)")
	}
	inputs, err := parseMemoryInputs(args[0])
	if err != nil {
		return nil, err
	}
	targetBytes := int64(args[1].Float())
	var onProgress pdfcomp.ProgressFunc
	if len(args) >= 3 && args[2].Type() == js.TypeFunction {
		cb := args[2]
		onProgress = func(percent int, message string) {
			cb.Invoke(percent, message)
		}
	}

	pdfBytes, result, err := pdfcomp.CompressBytesWithTarget(inputs, targetBytes, onProgress)
	if err != nil {
		return nil, err
	}
	resJS, err := structToJS(result)
	if err != nil {
		return nil, err
	}
	out := js.Global().Get("Object").New()
	out.Set("pdfBytes", bytesToJSUint8Array(pdfBytes))
	out.Set("result", resJS)
	return out, nil
}

func handlePlanRasterPages(args []js.Value) (any, error) {
	if len(args) < 2 {
		return nil, errors.New("planRasterPages requires (pdfBytes, targetBytes)")
	}
	pdfBytes, err := jsUint8ArrayToBytes(args[0])
	if err != nil {
		return nil, err
	}
	targetBytes := int64(args[1].Float())
	plan, err := pdfcomp.PlanRasterPagesBytes(pdfBytes, targetBytes)
	if err != nil {
		return nil, err
	}
	return structToJS(plan)
}

func handleReplacePagesWithJPEGs(args []js.Value) (any, error) {
	if len(args) < 4 {
		return nil, errors.New("replacePagesWithJPEGs requires (srcPdfBytes, reps, originalSize, targetBytes)")
	}
	srcBytes, err := jsUint8ArrayToBytes(args[0])
	if err != nil {
		return nil, err
	}
	repsArr := args[1]
	repsLen := repsArr.Length()
	reps := make([]pdfcomp.PageReplacement, repsLen)
	for i := 0; i < repsLen; i++ {
		item := repsArr.Index(i)
		jpegBytes, err := jsUint8ArrayToBytes(item.Get("jpegBytes"))
		if err != nil {
			return nil, err
		}
		dimVal := item.Get("dim")
		reps[i] = pdfcomp.PageReplacement{
			PageNr: item.Get("pageNr").Int(),
			JPEG:   jpegBytes,
			Dim: pdfcomp.PageDim{
				WidthPt:  dimVal.Get("widthPt").Float(),
				HeightPt: dimVal.Get("heightPt").Float(),
			},
		}
	}
	originalSize := int64(args[2].Float())
	targetBytes := int64(args[3].Float())

	pdfBytes, result, err := pdfcomp.ReplacePagesWithJPEGsBytes(srcBytes, reps, originalSize, targetBytes)
	if err != nil {
		return nil, err
	}
	resJS, err := structToJS(result)
	if err != nil {
		return nil, err
	}
	out := js.Global().Get("Object").New()
	out.Set("pdfBytes", bytesToJSUint8Array(pdfBytes))
	out.Set("result", resJS)
	return out, nil
}

func handleBuildPDFFromJPEGs(args []js.Value) (any, error) {
	if len(args) < 4 {
		return nil, errors.New("buildPDFFromJPEGs requires (jpegPages, pageDims, originalSize, targetBytes)")
	}
	pagesVal := args[0]
	pagesLen := pagesVal.Length()
	jpegPages := make([][]byte, pagesLen)
	for i := 0; i < pagesLen; i++ {
		b, err := jsUint8ArrayToBytes(pagesVal.Index(i))
		if err != nil {
			return nil, err
		}
		jpegPages[i] = b
	}
	dimsVal := args[1]
	dimsLen := dimsVal.Length()
	dims := make([]pdfcomp.PageDim, dimsLen)
	for i := 0; i < dimsLen; i++ {
		d := dimsVal.Index(i)
		dims[i] = pdfcomp.PageDim{
			WidthPt:  d.Get("widthPt").Float(),
			HeightPt: d.Get("heightPt").Float(),
		}
	}
	originalSize := int64(args[2].Float())
	targetBytes := int64(args[3].Float())

	pdfBytes, result, err := pdfcomp.BuildPDFFromJPEGsBytes(jpegPages, dims, originalSize, targetBytes)
	if err != nil {
		return nil, err
	}
	resJS, err := structToJS(result)
	if err != nil {
		return nil, err
	}
	out := js.Global().Get("Object").New()
	out.Set("pdfBytes", bytesToJSUint8Array(pdfBytes))
	out.Set("result", resJS)
	return out, nil
}

func handleGetHeapStats(_ js.Value, _ []js.Value) any {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	obj := js.Global().Get("Object").New()
	obj.Set("alloc", float64(ms.Alloc))
	obj.Set("sys", float64(ms.Sys))
	return obj
}

func parseMemoryInputs(arr js.Value) ([]pdfcomp.MemoryInput, error) {
	n := arr.Length()
	inputs := make([]pdfcomp.MemoryInput, n)
	for i := 0; i < n; i++ {
		item := arr.Index(i)
		data, err := jsUint8ArrayToBytes(item.Get("data"))
		if err != nil {
			return nil, err
		}
		inputs[i] = pdfcomp.MemoryInput{
			Name: item.Get("name").String(),
			Data: data,
		}
	}
	return inputs, nil
}

func jsUint8ArrayToBytes(val js.Value) ([]byte, error) {
	if val.IsUndefined() || val.IsNull() {
		return nil, errors.New("expected Uint8Array, got null/undefined")
	}
	length := val.Get("byteLength").Int()
	out := make([]byte, length)
	if length > 0 {
		js.CopyBytesToGo(out, val)
	}
	return out, nil
}

func bytesToJSUint8Array(data []byte) js.Value {
	arr := js.Global().Get("Uint8Array").New(len(data))
	if len(data) > 0 {
		js.CopyBytesToJS(arr, data)
	}
	return arr
}

func structToJS(v any) (js.Value, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return js.Undefined(), err
	}
	return js.Global().Get("JSON").Call("parse", string(b)), nil
}

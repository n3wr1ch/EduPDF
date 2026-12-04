package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"slices"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

const (
	maxICCProfileBytes     = 8 << 20
	maxImageMetadataBytes  = 4096
	minFlateRecompressSize = 1024
)

// pruneAndNormalizePDF strips non-visual bloat (/PieceInfo, /Thumb, oversized image /Metadata),
// normalizes standard sRGB /ICCBased profiles to /DeviceRGB, deduplicates remaining ICC profiles,
// and recompresses eligible streams with zlib.BestCompression before OptimizeContext runs.
func pruneAndNormalizePDF(ctx *model.Context, skipStreamObjs map[int]bool) {
	if ctx == nil || ctx.XRefTable == nil {
		return
	}

	// Materialize lazy object stream entries before mutating dictionaries in place.
	objNrs := make([]int, 0, len(ctx.Table))
	for nr, entry := range ctx.Table {
		if entry != nil && !entry.Free {
			objNrs = append(objNrs, nr)
		}
	}
	slices.Sort(objNrs)

	for _, nr := range objNrs {
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		if _, lazy := entry.Object.(types.LazyObjectStreamObject); lazy {
			obj, err := ctx.Dereference(*types.NewIndirectRef(nr, *entry.Generation))
			if err != nil {
				continue
			}
			entry.Object = obj
		}
	}

	if root, err := ctx.Catalog(); err == nil && root != nil {
		root.Delete("PieceInfo")
	}

	for _, nr := range objNrs {
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		switch obj := entry.Object.(type) {
		case types.Dict:
			if t := obj.Type(); t != nil && *t == "Page" {
				obj.Delete("PieceInfo")
				obj.Delete("Thumb")
			}
		case types.StreamDict:
			if t := obj.Subtype(); t != nil {
				switch *t {
				case "Form":
					obj.Delete("PieceInfo")
				case "Image":
					pruneOversizedImageMetadata(ctx, &obj)
				}
			}
		}
	}

	normalizeICCProfiles(ctx, objNrs)
	recompressFlateStreams(ctx, objNrs, skipStreamObjs)
}

func pruneOversizedImageMetadata(ctx *model.Context, sd *types.StreamDict) {
	metaObj, found := sd.Dict.Find("Metadata")
	if !found || metaObj == nil {
		return
	}
	metaSD, _, err := ctx.DereferenceStreamDict(metaObj)
	if err != nil || metaSD == nil {
		return
	}
	if len(metaSD.Raw) > maxImageMetadataBytes {
		sd.Delete("Metadata")
	}
}

type iccInspectResult struct {
	isStandardSRGB bool
	hash           [sha256.Size]byte
	valid          bool
}

func inspectICCStream(ctx *model.Context, ref types.IndirectRef, cache map[int]iccInspectResult) iccInspectResult {
	nr := ref.ObjectNumber.Value()
	if res, ok := cache[nr]; ok {
		return res
	}
	res := iccInspectResult{}
	sd, _, err := ctx.DereferenceStreamDict(ref)
	if err != nil || sd == nil {
		cache[nr] = res
		return res
	}
	if len(sd.Raw) == 0 || len(sd.Raw) > maxICCProfileBytes {
		cache[nr] = res
		return res
	}
	raw, err := decodeSingleFlateOrRaw(sd)
	if err != nil || len(raw) == 0 || len(raw) > maxICCProfileBytes {
		cache[nr] = res
		return res
	}
	res.valid = true
	res.hash = sha256.Sum256(raw)

	nVal := sd.IntEntry("N")
	if nVal != nil && *nVal == 3 && iccAltAllowsDeviceRGB(ctx, sd) && isStandardSRGBProfile(raw) {
		res.isStandardSRGB = true
	}
	cache[nr] = res
	return res
}

func iccAltAllowsDeviceRGB(ctx *model.Context, sd *types.StreamDict) bool {
	alt, found := sd.Dict.Find("Alternate")
	if !found || alt == nil {
		return true
	}
	deref, err := ctx.Dereference(alt)
	if err != nil {
		return false
	}
	name, ok := deref.(types.Name)
	return ok && name == "DeviceRGB"
}

func isStandardSRGBProfile(icc []byte) bool {
	if len(icc) < 128 {
		return false
	}
	// ICC header fields: device class "mntr", color space "RGB ", PCS "XYZ ".
	if string(icc[12:16]) != "mntr" || string(icc[16:20]) != "RGB " || string(icc[20:24]) != "XYZ " {
		return false
	}
	return bytes.Contains(icc[128:], []byte("sRGB"))
}

func normalizeICCProfiles(ctx *model.Context, objNrs []int) {
	iccCache := make(map[int]iccInspectResult)
	canonical := make(map[[sha256.Size]byte]types.IndirectRef)

	rewriteColorSpaceObj := func(obj types.Object) (types.Object, bool) {
		arr, ok := obj.(types.Array)
		if !ok {
			if ref, isRef := obj.(types.IndirectRef); isRef {
				deref, err := ctx.Dereference(ref)
				if err != nil {
					return obj, false
				}
				arr, ok = deref.(types.Array)
			}
		}
		if !ok || len(arr) < 2 {
			return obj, false
		}
		csName, ok := arr[0].(types.Name)
		if !ok || csName != "ICCBased" {
			return obj, false
		}
		iccRef, ok := arr[1].(types.IndirectRef)
		if !ok {
			return obj, false
		}
		info := inspectICCStream(ctx, iccRef, iccCache)
		if !info.valid {
			return obj, false
		}
		if info.isStandardSRGB {
			return types.Name("DeviceRGB"), true
		}
		if canon, seen := canonical[info.hash]; seen {
			if canon.ObjectNumber != iccRef.ObjectNumber {
				return types.Array{types.Name("ICCBased"), canon}, true
			}
			return obj, false
		}
		canonical[info.hash] = iccRef
		return obj, false
	}

	var walkDict func(d types.Dict)
	walkDict = func(d types.Dict) {
		for k, v := range d {
			switch child := v.(type) {
			case types.Dict:
				walkDict(child)
			default:
				if k == "ColorSpace" || k == "CS" {
					if next, changed := rewriteColorSpaceObj(v); changed {
						d[k] = next
					}
				}
			}
		}
		if resObj, ok := d["Resources"]; ok {
			if resDict, err := ctx.DereferenceDict(resObj); err == nil && resDict != nil {
				if csObj, hasCS := resDict["ColorSpace"]; hasCS {
					if csDict, err := ctx.DereferenceDict(csObj); err == nil && csDict != nil {
						for csName, csVal := range csDict {
							if next, changed := rewriteColorSpaceObj(csVal); changed {
								csDict[csName] = next
							}
						}
					}
				}
			}
		}
	}

	for _, nr := range objNrs {
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		switch obj := entry.Object.(type) {
		case types.Dict:
			walkDict(obj)
		case types.StreamDict:
			walkDict(obj.Dict)
		}
	}
}

func decodeSingleFlateOrRaw(sd *types.StreamDict) ([]byte, error) {
	fpl := nonCryptFilters(sd)
	if len(fpl) == 0 {
		return sd.Raw, nil
	}
	if len(fpl) == 1 && fpl[0].Name == "FlateDecode" && fpl[0].DecodeParms == nil {
		return decompressZlib(sd.Raw)
	}
	return nil, nil
}

func recompressFlateStreams(ctx *model.Context, objNrs []int, skipStreamObjs map[int]bool) {
	for _, nr := range objNrs {
		if skipStreamObjs[nr] {
			continue
		}
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		sd, ok := entry.Object.(types.StreamDict)
		if !ok || len(sd.Raw) < minFlateRecompressSize {
			continue
		}
		if sub := sd.Subtype(); sub != nil && (*sub == "XML" || *sub == "Image") {
			// Skip XML metadata streams; image streams are handled by image compression or skipStreamObjs.
			continue
		}
		if t := sd.Type(); t != nil && (*t == "XRef" || *t == "ObjStm") {
			continue
		}
		raw, err := decodeSingleFlateOrRaw(&sd)
		if err != nil || len(raw) == 0 {
			continue
		}
		var buf bytes.Buffer
		zw, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
		if err != nil {
			continue
		}
		if _, err := zw.Write(raw); err != nil {
			_ = zw.Close()
			continue
		}
		if err := zw.Close(); err != nil {
			continue
		}
		if buf.Len()+256 <= len(sd.Raw) {
			setEncodedStream(&sd, buf.Bytes(), "FlateDecode", nil)
			entry.Object = sd
		}
	}
}

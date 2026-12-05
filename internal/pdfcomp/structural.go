package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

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
	n              int
	rangeSig       string
	altSig         string
	valid          bool
}

type iccDedupKey struct {
	hash     [sha256.Size]byte
	n        int
	rangeSig string
	altSig   string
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
	nVal := sd.IntEntry("N")
	if nVal == nil || *nVal <= 0 {
		cache[nr] = res
		return res
	}
	res.valid = true
	res.hash = sha256.Sum256(raw)
	res.n = *nVal
	rangeSig, customRange := iccRangeSignature(ctx, sd, *nVal, nr)
	res.rangeSig = rangeSig
	res.altSig = iccAltSignature(ctx, sd, nr)

	if *nVal == 3 && !customRange && iccAltAllowsDeviceRGB(ctx, sd) && isStandardSRGBProfile(raw) {
		res.isStandardSRGB = true
	}
	cache[nr] = res
	return res
}

func pdfNumberFloat(obj types.Object) (float64, bool) {
	switch v := obj.(type) {
	case types.Integer:
		return float64(v.Value()), true
	case types.Float:
		return v.Value(), true
	default:
		return 0, false
	}
}

func iccRangeSignature(ctx *model.Context, sd *types.StreamDict, n, objNr int) (string, bool) {
	rObj, found := sd.Dict.Find("Range")
	if !found || rObj == nil {
		return "", false
	}
	arr, err := ctx.DereferenceArray(rObj)
	if err != nil || len(arr) != 2*n {
		return fmt.Sprintf("raw:%d", objNr), true
	}
	var vals []float64
	isDefault := true
	for i, item := range arr {
		deref, err := ctx.Dereference(item)
		if err != nil {
			return fmt.Sprintf("raw:%d", objNr), true
		}
		f, ok := pdfNumberFloat(deref)
		if !ok {
			return fmt.Sprintf("raw:%d", objNr), true
		}
		vals = append(vals, f)
		want := 0.0
		if i%2 == 1 {
			want = 1.0
		}
		if f != want {
			isDefault = false
		}
	}
	if isDefault {
		return "", false
	}
	var b strings.Builder
	for i, f := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		if f == 0 {
			f = 0
		} // Canonicalize negative zero.
		b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
	}
	return b.String(), true
}

func iccAltSignature(ctx *model.Context, sd *types.StreamDict, objNr int) string {
	alt, found := sd.Dict.Find("Alternate")
	if !found || alt == nil {
		return ""
	}
	deref, err := ctx.Dereference(alt)
	if err != nil || deref == nil {
		return fmt.Sprintf("raw:%d", objNr)
	}
	switch v := deref.(type) {
	case types.Name:
		return "N:" + v.Value()
	default:
		return fmt.Sprintf("obj:%d:%s", objNr, v.PDFString())
	}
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

func readICCS15Fixed16(b []byte) float64 {
	v := int32(binary.BigEndian.Uint32(b))
	return float64(v) / 65536.0
}

// iccXYZTolerance covers s15Fixed16 rounding and the small differences
// between published sRGB primaries (e.g. 0.4361 vs 0.43607). A wider margin
// would accept custom primaries; the red Z of sRGB is only 0.0139.
const iccXYZTolerance = 0.002

func checkICCXYZ(tagData []byte, wantX, wantY, wantZ float64) bool {
	if len(tagData) < 20 || string(tagData[0:4]) != "XYZ " {
		return false
	}
	x := readICCS15Fixed16(tagData[8:12])
	y := readICCS15Fixed16(tagData[12:16])
	z := readICCS15Fixed16(tagData[16:20])
	return math.Abs(x-wantX) <= iccXYZTolerance && math.Abs(y-wantY) <= iccXYZTolerance && math.Abs(z-wantZ) <= iccXYZTolerance
}

func srgbEOTF(x float64) float64 {
	if x <= 0.04045 {
		return x / 12.92
	}
	return math.Pow((x+0.055)/1.055, 2.4)
}

func checkICCSRGBTRC(tagData []byte) bool {
	if len(tagData) < 12 {
		return false
	}
	switch string(tagData[0:4]) {
	case "para":
		if len(tagData) < 16 {
			return false
		}
		funcType := binary.BigEndian.Uint16(tagData[8:10])
		if funcType != 3 || len(tagData) < 32 {
			return false
		}
		g := readICCS15Fixed16(tagData[12:16])
		a := readICCS15Fixed16(tagData[16:20])
		b := readICCS15Fixed16(tagData[20:24])
		c := readICCS15Fixed16(tagData[24:28])
		d := readICCS15Fixed16(tagData[28:32])
		if math.Abs(g-2.4) > 0.05 || math.Abs(a-0.947867) > 0.02 ||
			math.Abs(b-0.052133) > 0.02 || math.Abs(c-0.077399) > 0.02 || math.Abs(d-0.04045) > 0.02 {
			return false
		}
		for i := 0; i <= 64; i++ {
			x := float64(i) / 64
			y := c * x
			if x >= d {
				y = math.Pow(a*x+b, g)
			}
			if math.IsNaN(y) || math.Abs(y-srgbEOTF(x)) > 0.005 {
				return false
			}
		}
		return true
	case "curv":
		count := int(binary.BigEndian.Uint32(tagData[8:12]))
		if count < 16 || count > 65536 || 12+count*2 > len(tagData) {
			return false
		}
		// 16-bit samples of the standard curve are within half a code value.
		// Allow a small encoder margin, but treat shadow differences relative
		// to the expected light so clipped or lifted dark tones stay custom.
		const quantum = 1.0 / 65535
		for i := range count {
			x := float64(i) / float64(count-1)
			got := float64(binary.BigEndian.Uint16(tagData[12+2*i:])) / 65535
			want := srgbEOTF(x)
			diff := math.Abs(got - want)
			if diff > 0.002 || diff > 0.05*want+4*quantum {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isStandardSRGBProfile(icc []byte) bool {
	if len(icc) < 132 {
		return false
	}
	// ICC header: signature "acsp", class "mntr", color space "RGB ", PCS "XYZ ", D50 illuminant.
	if string(icc[36:40]) != "acsp" || string(icc[12:16]) != "mntr" || string(icc[16:20]) != "RGB " || string(icc[20:24]) != "XYZ " {
		return false
	}
	pcsX := readICCS15Fixed16(icc[68:72])
	pcsY := readICCS15Fixed16(icc[72:76])
	pcsZ := readICCS15Fixed16(icc[76:80])
	if math.Abs(pcsX-0.9642) > 0.01 || math.Abs(pcsY-1.0) > 0.01 || math.Abs(pcsZ-0.8249) > 0.01 {
		return false
	}

	tagCount := int(binary.BigEndian.Uint32(icc[128:132]))
	if tagCount <= 0 || tagCount > 256 || 132+tagCount*12 > len(icc) {
		return false
	}
	tags := make(map[string][]byte, tagCount)
	for i := range tagCount {
		rec := icc[132+i*12 : 132+(i+1)*12]
		sig := string(rec[0:4])
		off := binary.BigEndian.Uint32(rec[4:8])
		size := binary.BigEndian.Uint32(rec[8:12])
		if off < 132 || uint64(off)+uint64(size) > uint64(len(icc)) {
			return false
		}
		tags[sig] = icc[off : off+size]
	}

	if _, hasA2B := tags["A2B0"]; hasA2B {
		return false
	}
	if _, hasB2A := tags["B2A0"]; hasB2A {
		return false
	}
	if !checkICCXYZ(tags["rXYZ"], 0.4361, 0.2225, 0.0139) ||
		!checkICCXYZ(tags["gXYZ"], 0.3851, 0.7169, 0.0971) ||
		!checkICCXYZ(tags["bXYZ"], 0.1431, 0.0606, 0.7141) {
		return false
	}
	if !checkICCSRGBTRC(tags["rTRC"]) ||
		!checkICCSRGBTRC(tags["gTRC"]) ||
		!checkICCSRGBTRC(tags["bTRC"]) {
		return false
	}
	return true
}

// Inspect direct containers recursively. Indirect objects are visited by the table scan.
func containsDefaultRGB(ctx *model.Context, obj types.Object) bool {
	switch v := obj.(type) {
	case types.StreamDict:
		return containsDefaultRGB(ctx, v.Dict)
	case types.Dict:
		if resObj := v["Resources"]; resObj != nil {
			if res, err := ctx.DereferenceDict(resObj); err == nil && res != nil {
				if cs, err := ctx.DereferenceDict(res["ColorSpace"]); err == nil && cs.HasEntry("DefaultRGB") {
					return true
				}
			}
		}
		for _, child := range v {
			if containsDefaultRGB(ctx, child) {
				return true
			}
		}
	case types.Array:
		for _, child := range v {
			if containsDefaultRGB(ctx, child) {
				return true
			}
		}
	}
	return false
}

func normalizeICCProfiles(ctx *model.Context, objNrs []int) {
	iccCache := make(map[int]iccInspectResult)
	canonical := make(map[iccDedupKey]types.IndirectRef)

	hasDefaultRGB := false
	for _, nr := range objNrs {
		if entry := ctx.Table[nr]; entry != nil && !entry.Free && containsDefaultRGB(ctx, entry.Object) {
			hasDefaultRGB = true
			break
		}
	}

	rewriteColorSpaceObj := func(obj types.Object, allowDeviceShortcut bool) (types.Object, bool) {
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
		if allowDeviceShortcut && !hasDefaultRGB && info.isStandardSRGB {
			return types.Name("DeviceRGB"), true
		}
		key := iccDedupKey{
			hash:     info.hash,
			n:        info.n,
			rangeSig: info.rangeSig,
			altSig:   info.altSig,
		}
		if canon, seen := canonical[key]; seen {
			if canon.ObjectNumber != iccRef.ObjectNumber {
				return types.Array{types.Name("ICCBased"), canon}, true
			}
			return obj, false
		}
		canonical[key] = iccRef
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
					if next, changed := rewriteColorSpaceObj(v, true); changed {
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
							allowShortcut := csName != "DefaultRGB" && csName != "DefaultGray" && csName != "DefaultCMYK"
							if next, changed := rewriteColorSpaceObj(csVal, allowShortcut); changed {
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

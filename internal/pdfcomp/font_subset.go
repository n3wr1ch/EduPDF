package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

var minFontBytesToSubset = 64 * 1024

type sfntTable struct {
	tag    string
	offset uint32
	length uint32
	data   []byte
}

func sfntChecksum(data []byte) uint32 {
	var sum uint32
	n := len(data)
	for i := 0; i+4 <= n; i += 4 {
		sum += binary.BigEndian.Uint32(data[i : i+4])
	}
	if rem := n % 4; rem != 0 {
		var tail [4]byte
		copy(tail[:], data[n-rem:])
		sum += binary.BigEndian.Uint32(tail[:])
	}
	return sum
}

// subsetTrueTypeRetainGIDs strips unused glyph outlines from a TrueType SFNT font while
// preserving original GIDs (like HarfBuzz HB_SUBSET_FLAGS_RETAIN_GIDS), so PDF content
// streams, /CIDToGIDMap, /W arrays, and /ToUnicode CMaps stay valid without rewriting.
func subsetTrueTypeRetainGIDs(ttf []byte, usedGIDs map[uint16]bool) ([]byte, error) {
	if len(ttf) < 12 {
		return nil, errors.New("sfnt header too short")
	}
	sfntVer := binary.BigEndian.Uint32(ttf[0:4])
	if sfntVer != 0x00010000 && sfntVer != 0x74727565 {
		return nil, fmt.Errorf("unsupported sfnt version 0x%08x", sfntVer)
	}
	numTables := int(binary.BigEndian.Uint16(ttf[4:6]))
	if numTables <= 0 || 12+numTables*16 > len(ttf) {
		return nil, errors.New("invalid sfnt table directory")
	}

	tables := make(map[string]*sfntTable, numTables)
	for i := range numTables {
		rec := ttf[12+i*16 : 12+(i+1)*16]
		tag := string(rec[0:4])
		offset := binary.BigEndian.Uint32(rec[8:12])
		length := binary.BigEndian.Uint32(rec[12:16])
		if uint64(offset)+uint64(length) > uint64(len(ttf)) {
			return nil, fmt.Errorf("table %q out of bounds", tag)
		}
		tables[tag] = &sfntTable{
			tag:    tag,
			offset: offset,
			length: length,
			data:   ttf[offset : offset+length],
		}
	}

	headTbl, okHead := tables["head"]
	maxpTbl, okMaxp := tables["maxp"]
	locaTbl, okLoca := tables["loca"]
	glyfTbl, okGlyf := tables["glyf"]
	if !okHead || !okMaxp || !okLoca || !okGlyf {
		return nil, errors.New("missing required TrueType tables (head/maxp/loca/glyf)")
	}
	if len(headTbl.data) < 54 || len(maxpTbl.data) < 6 {
		return nil, errors.New("truncated head or maxp table")
	}

	numGlyphs := int(binary.BigEndian.Uint16(maxpTbl.data[4:6]))
	if numGlyphs <= 0 {
		return nil, errors.New("empty font glyph count")
	}
	locFmt := int16(binary.BigEndian.Uint16(headTbl.data[50:52]))
	offsets, err := parseLocaTable(locaTbl.data, numGlyphs, locFmt, uint32(len(glyfTbl.data)))
	if err != nil {
		return nil, err
	}

	retained := make(map[uint16]bool, len(usedGIDs)+1)
	retained[0] = true // Always retain .notdef
	var queue []uint16
	queue = append(queue, 0)
	for gid := range usedGIDs {
		if int(gid) < numGlyphs && !retained[gid] {
			retained[gid] = true
			queue = append(queue, gid)
		}
	}
	if err := expandCompositeGIDs(glyfTbl.data, offsets, numGlyphs, retained, queue); err != nil {
		return nil, err
	}

	var newGlyf bytes.Buffer
	newLoca := make([]byte, (numGlyphs+1)*4)
	for g := range numGlyphs {
		binary.BigEndian.PutUint32(newLoca[g*4:], uint32(newGlyf.Len()))
		start, end := offsets[g], offsets[g+1]
		if retained[uint16(g)] && end > start {
			newGlyf.Write(glyfTbl.data[start:end])
			for newGlyf.Len()%4 != 0 {
				newGlyf.WriteByte(0)
			}
		}
	}
	if newGlyf.Len() == 0 {
		newGlyf.Write([]byte{0, 0, 0, 0})
	}
	binary.BigEndian.PutUint32(newLoca[numGlyphs*4:], uint32(newGlyf.Len()))

	newHead := slices.Clone(headTbl.data)
	binary.BigEndian.PutUint32(newHead[8:12], 0)  // Clear checkSumAdjustment before computing font checksum.
	binary.BigEndian.PutUint16(newHead[50:52], 1) // Always emit long 32-bit loca offsets.

	outTables := make([]sfntTable, 0, len(tables))
	for tag, tbl := range tables {
		if tag == "DSIG" {
			continue
		}
		var data []byte
		switch tag {
		case "head":
			data = newHead
		case "loca":
			data = newLoca
		case "glyf":
			data = newGlyf.Bytes()
		default:
			data = tbl.data
		}
		outTables = append(outTables, sfntTable{tag: tag, data: data})
	}
	sort.Slice(outTables, func(i, j int) bool { return outTables[i].tag < outTables[j].tag })

	return assembleSFNT(sfntVer, outTables)
}

func parseLocaTable(loca []byte, numGlyphs int, locFmt int16, glyfLen uint32) ([]uint32, error) {
	offsets := make([]uint32, numGlyphs+1)
	switch locFmt {
	case 0:
		if len(loca) < (numGlyphs+1)*2 {
			return nil, errors.New("short loca table truncated")
		}
		for i := range numGlyphs + 1 {
			offsets[i] = uint32(binary.BigEndian.Uint16(loca[i*2:])) * 2
		}
	case 1:
		if len(loca) < (numGlyphs+1)*4 {
			return nil, errors.New("long loca table truncated")
		}
		for i := range numGlyphs + 1 {
			offsets[i] = binary.BigEndian.Uint32(loca[i*4:])
		}
	default:
		return nil, fmt.Errorf("invalid head.indexToLocFormat %d", locFmt)
	}
	for i := range numGlyphs {
		if offsets[i] > offsets[i+1] || offsets[i+1] > glyfLen {
			return nil, errors.New("invalid loca glyph offset ordering")
		}
	}
	return offsets, nil
}

func expandCompositeGIDs(glyf []byte, offsets []uint32, numGlyphs int, retained map[uint16]bool, queue []uint16) error {
	for len(queue) > 0 {
		gid := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if int(gid) >= numGlyphs {
			continue
		}
		gData := glyf[offsets[gid]:offsets[gid+1]]
		if len(gData) < 10 {
			continue
		}
		numContours := int16(binary.BigEndian.Uint16(gData[0:2]))
		if numContours >= 0 {
			continue
		}
		pos := 10
		for {
			if pos+4 > len(gData) {
				return errors.New("truncated composite glyph record")
			}
			flags := binary.BigEndian.Uint16(gData[pos : pos+2])
			compGID := binary.BigEndian.Uint16(gData[pos+2 : pos+4])
			pos += 4
			if int(compGID) < numGlyphs && !retained[compGID] {
				retained[compGID] = true
				queue = append(queue, compGID)
			}
			if flags&0x0001 != 0 {
				pos += 4
			} else {
				pos += 2
			}
			switch {
			case flags&0x0008 != 0:
				pos += 2
			case flags&0x0040 != 0:
				pos += 4
			case flags&0x0080 != 0:
				pos += 8
			}
			if pos > len(gData) {
				return errors.New("composite glyph arguments out of bounds")
			}
			if flags&0x0020 == 0 {
				break
			}
		}
	}
	return nil
}

func assembleSFNT(sfntVer uint32, tables []sfntTable) ([]byte, error) {
	n := len(tables)
	if n == 0 {
		return nil, errors.New("no sfnt tables")
	}
	maxPow2 := 1
	entrySelector := 0
	for maxPow2*2 <= n {
		maxPow2 *= 2
		entrySelector++
	}
	searchRange := maxPow2 * 16
	rangeShift := n*16 - searchRange

	headerSize := 12 + n*16
	totalSize := headerSize
	for i := range tables {
		totalSize += (len(tables[i].data) + 3) &^ 3
	}

	out := make([]byte, totalSize)
	binary.BigEndian.PutUint32(out[0:4], sfntVer)
	binary.BigEndian.PutUint16(out[4:6], uint16(n))
	binary.BigEndian.PutUint16(out[6:8], uint16(searchRange))
	binary.BigEndian.PutUint16(out[8:10], uint16(entrySelector))
	binary.BigEndian.PutUint16(out[10:12], uint16(rangeShift))

	curOffset := headerSize
	headOffset := -1
	for i, tbl := range tables {
		copy(out[curOffset:], tbl.data)
		rec := out[12+i*16 : 12+(i+1)*16]
		copy(rec[0:4], tbl.tag)
		binary.BigEndian.PutUint32(rec[4:8], sfntChecksum(tbl.data))
		binary.BigEndian.PutUint32(rec[8:12], uint32(curOffset))
		binary.BigEndian.PutUint32(rec[12:16], uint32(len(tbl.data)))
		if tbl.tag == "head" {
			headOffset = curOffset
		}
		curOffset += (len(tbl.data) + 3) &^ 3
	}
	if headOffset < 0 {
		return nil, errors.New("missing head table during assembly")
	}
	adj := uint32(0xB1B0AFBA) - sfntChecksum(out)
	binary.BigEndian.PutUint32(out[headOffset+8:headOffset+12], adj)
	return out, nil
}

// subsetEmbeddedFonts subsets oversized embedded TrueType /CIDFontType2 fonts using RETAIN_GIDS.
func subsetEmbeddedFonts(ctx *model.Context) {
	if ctx == nil || ctx.XRefTable == nil || ctx.PageCount <= 0 {
		return
	}

	// Materialize lazy object stream entries so all font dictionaries are inspectable.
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
			gen := 0
			if entry.Generation != nil {
				gen = *entry.Generation
			}
			if obj, err := ctx.Dereference(*types.NewIndirectRef(nr, gen)); err == nil && obj != nil {
				entry.Object = obj
			}
		}
	}

	protectedFonts := collectProtectedFormFonts(ctx)
	usedByFont := make(map[int][][]byte)
	unsafeFonts := make(map[int]bool)

	c := context.Background()
	callStack := make(map[int]bool)
	visitedForms := make(map[string]bool)
	scannedResSub := make(map[int]bool)
	pageIndex, indexErr := collectPageIndex(ctx)
	for p := 1; p <= ctx.PageCount; p++ {
		var pageDict types.Dict
		if indexErr == nil {
			pageDict = pageIndex[p-1].dict
		} else {
			var err error
			pageDict, _, _, err = ctx.PageDict(c, p, false)
			if err != nil || pageDict == nil {
				continue
			}
		}
		if pageDict == nil {
			continue
		}
		pageRes := mergedPageResources(ctx, pageDict)
		scanResourceSubStreamsForFonts(ctx, pageRes, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)

		contents := collectPageContentStreams(ctx, pageDict)
		if len(contents) > 0 {
			scanContentStreamsForFonts(ctx, contents, pageRes, 0, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
		} else if pageDict.HasEntry("Contents") {
			markContextAndSubFormsUnsafe(ctx, pageRes, unsafeFonts)
		}

		scanPageAnnotationAppearances(ctx, pageDict, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
	}

	type type0Candidate struct {
		type0Dict   types.Dict
		cidFontDict types.Dict
		fdDict      types.Dict
		ff2Ref      types.IndirectRef
		cidToGID    []byte
		chunks      [][]byte
	}

	ff2Protected := make(map[int]bool)
	ff2Candidates := make(map[int][]type0Candidate)
	knownType0CIDChildren := make(map[int]bool)

	extractFDAndFF2 := func(fontDict types.Dict) (types.Dict, types.IndirectRef, bool) {
		fdObj, ok := fontDict["FontDescriptor"]
		if !ok {
			return nil, types.IndirectRef{}, false
		}
		fdDict, err := ctx.DereferenceDict(fdObj)
		if err != nil || fdDict == nil {
			return nil, types.IndirectRef{}, false
		}
		ff2Obj, ok := fdDict["FontFile2"]
		if !ok {
			return fdDict, types.IndirectRef{}, false
		}
		ff2Ref, ok := ff2Obj.(types.IndirectRef)
		if !ok {
			return fdDict, types.IndirectRef{}, false
		}
		return fdDict, ff2Ref, true
	}

	for _, nr := range objNrs {
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		fontDict, ok := entry.Object.(types.Dict)
		if !ok {
			continue
		}
		if t := fontDict.Type(); t != nil && *t != "Font" {
			continue
		}
		if sub, _ := resolveNameKind(ctx, fontDict, "Subtype"); sub != "Type0" {
			continue
		}

		descArrObj, hasDesc := fontDict["DescendantFonts"]
		if !hasDesc {
			continue
		}
		descArr, err := ctx.DereferenceArray(descArrObj)
		if err != nil || len(descArr) == 0 {
			continue
		}
		var cidRefNr int
		if r, isRef := descArr[0].(types.IndirectRef); isRef {
			cidRefNr = r.ObjectNumber.Value()
			knownType0CIDChildren[cidRefNr] = true
		}
		cidFontDict, err := ctx.DereferenceDict(descArr[0])
		if err != nil || cidFontDict == nil {
			continue
		}
		fdDict, ff2Ref, hasFF2 := extractFDAndFF2(cidFontDict)
		if !hasFF2 {
			continue
		}
		ff2Nr := ff2Ref.ObjectNumber.Value()

		if protectedFonts[nr] || (cidRefNr > 0 && protectedFonts[cidRefNr]) || unsafeFonts[nr] || (cidRefNr > 0 && unsafeFonts[cidRefNr]) {
			ff2Protected[ff2Nr] = true
			continue
		}
		if len(descArr) != 1 || !isEligibleType0IdentityCID2(ctx, fontDict, cidFontDict) {
			ff2Protected[ff2Nr] = true
			continue
		}
		cidToGID, okMap := resolveCIDToGIDMap(ctx, cidFontDict)
		if !okMap {
			ff2Protected[ff2Nr] = true
			continue
		}
		chunks, used := usedByFont[nr]
		if !used || len(chunks) == 0 {
			continue
		}
		if !validateType0Chunks(chunks, cidToGID) {
			ff2Protected[ff2Nr] = true
			continue
		}
		ff2Candidates[ff2Nr] = append(ff2Candidates[ff2Nr], type0Candidate{
			type0Dict:   fontDict,
			cidFontDict: cidFontDict,
			fdDict:      fdDict,
			ff2Ref:      ff2Ref,
			cidToGID:    cidToGID,
			chunks:      chunks,
		})
	}

	// Any non-Type0 font (e.g., simple TrueType or standalone CIDFontType2) sharing a FontFile2 protects it.
	for _, nr := range objNrs {
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		fontDict, ok := entry.Object.(types.Dict)
		if !ok {
			continue
		}
		if t := fontDict.Type(); t != nil && *t != "Font" {
			continue
		}
		// A font whose /Subtype is missing or cannot be resolved still draws
		// with its FontFile2, so it protects the file like any other simple font.
		sub, state := resolveNameKind(ctx, fontDict, "Subtype")
		if state == kindEntryResolved && sub == "Type0" {
			continue
		}
		if state == kindEntryResolved && sub == "CIDFontType2" && knownType0CIDChildren[nr] {
			continue
		}
		if _, ff2Ref, hasFF2 := extractFDAndFF2(fontDict); hasFF2 {
			ff2Protected[ff2Ref.ObjectNumber.Value()] = true
		}
	}

	ff2Nrs := make([]int, 0, len(ff2Candidates))
	for ff2Nr := range ff2Candidates {
		ff2Nrs = append(ff2Nrs, ff2Nr)
	}
	slices.Sort(ff2Nrs)

	for _, ff2Nr := range ff2Nrs {
		if ff2Protected[ff2Nr] {
			continue
		}
		cands := ff2Candidates[ff2Nr]
		if len(cands) == 0 {
			continue
		}
		ff2Ref := cands[0].ff2Ref
		ff2SD, _, err := ctx.DereferenceStreamDict(ff2Ref)
		if err != nil || ff2SD == nil || len(ff2SD.Raw) < 4096 {
			continue
		}
		ttfBytes, err := decodeSingleFlateOrRaw(ff2SD)
		if err != nil || len(ttfBytes) < minFontBytesToSubset {
			continue
		}

		usedGIDs := make(map[uint16]bool)
		for _, cand := range cands {
			collectCandidateGIDs(cand.chunks, cand.cidToGID, usedGIDs)
		}
		if len(usedGIDs) == 0 {
			continue
		}

		subsetTTF, err := subsetTrueTypeRetainGIDs(ttfBytes, usedGIDs)
		if err != nil {
			continue
		}
		var compBuf bytes.Buffer
		zw, err := zlib.NewWriterLevel(&compBuf, zlib.BestCompression)
		if err != nil {
			continue
		}
		if _, err := zw.Write(subsetTTF); err != nil {
			_ = zw.Close()
			continue
		}
		if err := zw.Close(); err != nil {
			continue
		}
		compBytes := compBuf.Bytes()
		if len(compBytes)+2048 >= len(ff2SD.Raw) {
			continue
		}

		setEncodedStream(ff2SD, compBytes, "FlateDecode", nil)
		ff2SD.Update("Length1", types.Integer(len(subsetTTF)))
		if entry := ctx.Table[ff2Nr]; entry != nil {
			entry.Object = *ff2SD
		}

		tag := subsetFontTag(compBytes)
		for _, cand := range cands {
			cand.fdDict.Delete("CIDSet")
			applySubsetTag(cand.type0Dict, "BaseFont", tag)
			applySubsetTag(cand.cidFontDict, "BaseFont", tag)
			applySubsetTag(cand.fdDict, "FontName", tag)
		}
	}
}

func collectProtectedFormFonts(ctx *model.Context) map[int]bool {
	protected := make(map[int]bool)
	markFontsFromResources := func(resObj types.Object) {
		resDict, err := ctx.DereferenceDict(resObj)
		if err != nil || resDict == nil {
			return
		}
		for _, nr := range resolveFontMap(ctx, resDict) {
			protected[nr] = true
		}
	}
	if root, err := ctx.Catalog(); err == nil && root != nil {
		if afObj, ok := root["AcroForm"]; ok {
			if afDict, err := ctx.DereferenceDict(afObj); err == nil && afDict != nil {
				if dr, ok := afDict["DR"]; ok {
					markFontsFromResources(dr)
				}
			}
		}
	}
	// Widgets and fields inherit /DR from their /Parent field chain (PDF.js
	// searches parents when choosing the font for edited text), so every /DR on
	// that chain protects its fonts. visited prevents loops in malformed trees.
	visited := make(map[int]bool)
	var markFieldChain func(obj types.Object)
	markFieldChain = func(obj types.Object) {
		// Like PDF.js, follow /Parent to the root; only indirect references
		// can form a loop, and visited breaks those.
		for obj != nil {
			if ref, isRef := obj.(types.IndirectRef); isRef {
				nr := ref.ObjectNumber.Value()
				if visited[nr] {
					return
				}
				visited[nr] = true
			}
			d, err := ctx.DereferenceDict(obj)
			if err != nil || d == nil {
				return
			}
			if dr, ok := d["DR"]; ok {
				markFontsFromResources(dr)
			}
			obj = d["Parent"]
		}
	}
	var walkFields func(obj types.Object, depth int)
	walkFields = func(obj types.Object, depth int) {
		if obj == nil || depth > 64 {
			return
		}
		if ref, isRef := obj.(types.IndirectRef); isRef {
			if visited[ref.ObjectNumber.Value()] {
				return
			}
		}
		d, err := ctx.DereferenceDict(obj)
		if err != nil || d == nil {
			return
		}
		markFieldChain(obj)
		if kids, err := ctx.DereferenceArray(d["Kids"]); err == nil {
			for _, kid := range kids {
				walkFields(kid, depth+1)
			}
		}
	}
	needAppearances := false
	if root, err := ctx.Catalog(); err == nil && root != nil {
		if afDict, err := ctx.DereferenceDict(root["AcroForm"]); err == nil && afDict != nil {
			if v, err := ctx.Dereference(afDict["NeedAppearances"]); err == nil {
				if b, ok := v.(types.Boolean); ok && bool(b) {
					needAppearances = true
				}
			}
			if fields, err := ctx.DereferenceArray(afDict["Fields"]); err == nil {
				for _, f := range fields {
					walkFields(f, 0)
				}
			}
		}
	}
	for nr, entry := range ctx.Table {
		if entry == nil || entry.Free {
			continue
		}
		d, ok := entry.Object.(types.Dict)
		if !ok {
			continue
		}
		// /Subtype may be an indirect reference to the Name /Widget; PDF.js
		// dereferences it, so classify the annotation the same way.
		if isWidgetAnnotation(ctx, d) {
			if dr, ok := d["DR"]; ok {
				markFontsFromResources(dr)
			}
			// PDF.js also merges the normal appearance stream's /Resources when it
			// picks the font for newly typed text, so an editable widget's /AP/N
			// fonts (direct stream or per-state sub-dictionary) must stay whole.
			// With /NeedAppearances true it also rebuilds ReadOnly text/choice
			// appearances from /V with those resources.
			if isEditableWidget(ctx, d, needAppearances) {
				markNormalAppearanceFonts(ctx, d, markFontsFromResources)
			}
			if !visited[nr] {
				visited[nr] = true
				markFieldChain(d["Parent"])
			}
		}
	}
	return protected
}

// isWidgetAnnotation reports whether d's /Subtype, direct or through an
// indirect reference, is the Name /Widget.
func isWidgetAnnotation(ctx *model.Context, d types.Dict) bool {
	obj, ok := d["Subtype"]
	if !ok || obj == nil {
		return false
	}
	v, err := ctx.Dereference(obj)
	if err != nil {
		return false
	}
	name, ok := v.(types.Name)
	return ok && name == "Widget"
}

// inheritedFieldEntry returns key from the widget or the nearest /Parent field
// that defines it. Like PDF.js it follows the chain to the root with no depth
// limit; seen indirect references break loops.
func inheritedFieldEntry(ctx *model.Context, widget types.Dict, key string) types.Object {
	seen := make(map[int]bool)
	var obj types.Object = widget
	for obj != nil {
		if ref, isRef := obj.(types.IndirectRef); isRef {
			if seen[ref.ObjectNumber.Value()] {
				return nil
			}
			seen[ref.ObjectNumber.Value()] = true
		}
		d, err := ctx.DereferenceDict(obj)
		if err != nil || d == nil {
			return nil
		}
		if v, ok := d[key]; ok && v != nil {
			return v
		}
		obj = d["Parent"]
	}
	return nil
}

// isEditableWidget reports whether a widget belongs to a text or choice field
// whose appearance a viewer regenerates: one without the ReadOnly flag, or any
// such field when the form sets /NeedAppearances true.
func isEditableWidget(ctx *model.Context, widget types.Dict, needAppearances bool) bool {
	ftObj, err := ctx.Dereference(inheritedFieldEntry(ctx, widget, "FT"))
	if err != nil {
		return false
	}
	ft, ok := ftObj.(types.Name)
	if !ok || (ft != "Tx" && ft != "Ch") {
		return false
	}
	if needAppearances {
		return true
	}
	if ffObj := inheritedFieldEntry(ctx, widget, "Ff"); ffObj != nil {
		if v, err := ctx.Dereference(ffObj); err == nil {
			// PDF.js treats a negative /Ff as 0 (no flags), so only a
			// non-negative value can carry the ReadOnly bit.
			if ff, ok := v.(types.Integer); ok && int(ff) >= 0 && int(ff)&1 != 0 {
				return false
			}
		}
	}
	return true
}

// markNormalAppearanceFonts marks the /Resources/Font entries of a widget's
// normal appearance: either a single Form stream or a dictionary of states.
func markNormalAppearanceFonts(ctx *model.Context, widget types.Dict, mark func(types.Object)) {
	apDict, err := ctx.DereferenceDict(widget["AP"])
	if err != nil || apDict == nil {
		return
	}
	markStream := func(obj types.Object) bool {
		sd, _, err := ctx.DereferenceStreamDict(obj)
		if err != nil || sd == nil {
			return false
		}
		if res, ok := sd.Dict["Resources"]; ok {
			mark(res)
		}
		return true
	}
	normal := apDict["N"]
	if normal == nil || markStream(normal) {
		return
	}
	states, err := ctx.DereferenceDict(normal)
	if err != nil || states == nil {
		return
	}
	for _, state := range states {
		markStream(state)
	}
}

func mergedPageResources(ctx *model.Context, pageDict types.Dict) types.Dict {
	var chain []types.Dict
	cur := pageDict
	for cur != nil {
		if resObj, ok := cur["Resources"]; ok {
			if resDict, err := ctx.DereferenceDict(resObj); err == nil && resDict != nil {
				chain = append(chain, resDict)
			}
		}
		parentObj, ok := cur["Parent"]
		if !ok {
			break
		}
		parentDict, err := ctx.DereferenceDict(parentObj)
		if err != nil {
			break
		}
		cur = parentDict
	}
	if len(chain) == 0 {
		return nil
	}
	if len(chain) == 1 {
		return chain[0]
	}
	merged := types.Dict{}
	for i := len(chain) - 1; i >= 0; i-- {
		for k, v := range chain[i] {
			merged[k] = v
		}
	}
	return merged
}

func resolveSubDictRefs(ctx *model.Context, resDict types.Dict, key string) map[string]int {
	out := make(map[string]int)
	if resDict == nil {
		return out
	}
	subObj, ok := resDict[key]
	if !ok || subObj == nil {
		return out
	}
	subDict, err := ctx.DereferenceDict(subObj)
	if err != nil || subDict == nil {
		return out
	}
	for name, val := range subDict {
		if ref, ok := val.(types.IndirectRef); ok {
			out[name] = ref.ObjectNumber.Value()
		}
	}
	return out
}

func resolveFontMap(ctx *model.Context, resDict types.Dict) map[string]int {
	return resolveSubDictRefs(ctx, resDict, "Font")
}

func collectPageContentStreams(ctx *model.Context, pageDict types.Dict) [][]byte {
	cObj, ok := pageDict["Contents"]
	if !ok || cObj == nil {
		return nil
	}
	deref, err := ctx.Dereference(cObj)
	if err != nil || deref == nil {
		return nil
	}
	var refs []types.Object
	switch v := deref.(type) {
	case types.StreamDict:
		refs = []types.Object{v}
	case types.Array:
		refs = v
	default:
		refs = []types.Object{cObj}
	}

	var out [][]byte
	for _, item := range refs {
		sd, _, err := ctx.DereferenceStreamDict(item)
		if err != nil || sd == nil {
			return nil
		}
		raw, err := decodeSingleFlateOrRaw(sd)
		if err != nil || raw == nil {
			return nil
		}
		out = append(out, raw)
	}
	return out
}

func scanPageAnnotationAppearances(
	ctx *model.Context,
	pageDict types.Dict,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) {
	annotsObj, ok := pageDict["Annots"]
	if !ok || annotsObj == nil {
		return
	}
	annotsArr, err := ctx.DereferenceArray(annotsObj)
	if err != nil || len(annotsArr) == 0 {
		return
	}
	var walkAP func(obj types.Object)
	walkAP = func(obj types.Object) {
		if ref, isRef := obj.(types.IndirectRef); isRef {
			nr := ref.ObjectNumber.Value()
			if sd, _, err := ctx.DereferenceStreamDict(ref); err == nil && sd != nil {
				scanFormStreamForFonts(ctx, nr, sd, nil, 0, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
				return
			}
		}
		if d, err := ctx.DereferenceDict(obj); err == nil && d != nil {
			for _, child := range d {
				walkAP(child)
			}
		}
	}
	for _, item := range annotsArr {
		annotDict, err := ctx.DereferenceDict(item)
		if err != nil || annotDict == nil {
			continue
		}
		if ap, ok := annotDict["AP"]; ok {
			walkAP(ap)
		}
	}
}

func refMapSignature(refs map[string]int) string {
	if len(refs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%q=%d;", k, refs[k])
	}
	return b.String()
}

func scanResourceSubStreamsForFonts(
	ctx *model.Context,
	resDict types.Dict,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) {
	if resDict == nil {
		return
	}

	// Scan tiling patterns (/PatternType 1).
	for _, nr := range resolveSubDictRefs(ctx, resDict, "Pattern") {
		if scannedResSub[nr] {
			continue
		}
		ref := *types.NewIndirectRef(nr, 0)
		sd, _, err := ctx.DereferenceStreamDict(ref)
		if err != nil || sd == nil {
			continue
		}
		pt, state := resolvePatternType(ctx, sd.Dict)
		if state == kindEntryUnresolved {
			// The pattern may be a tiling pattern drawing text; without its kind
			// the glyphs it shows are unknown, so keep every font it can reach.
			markContextAndSubFormsUnsafe(ctx, resDict, unsafeFonts)
			continue
		}
		if state != kindEntryResolved || pt != 1 {
			continue
		}
		if sd.Dict["Resources"] != nil {
			scannedResSub[nr] = true
		}
		scanFormStreamForFonts(ctx, nr, sd, resDict, 0, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
	}

	// Scan ExtGState /SMask /G transparency group streams.
	states, _ := ctx.DereferenceDict(resDict["ExtGState"])
	for _, gsObj := range states {
		gsDict, err := ctx.DereferenceDict(gsObj)
		if err != nil || gsDict == nil {
			continue
		}
		smObj, ok := gsDict["SMask"]
		if !ok || smObj == nil {
			continue
		}
		smDict, err := ctx.DereferenceDict(smObj)
		if err != nil || smDict == nil {
			continue
		}
		gObj, ok := smDict["G"]
		if !ok || gObj == nil {
			continue
		}
		gRef, isRef := gObj.(types.IndirectRef)
		if !isRef {
			continue
		}
		gNr := gRef.ObjectNumber.Value()
		if gSD, _, err := ctx.DereferenceStreamDict(gRef); err == nil && gSD != nil {
			// A mask group without resources may borrow different maps at each use.
			if ref, ok := gsObj.(types.IndirectRef); ok && gSD.Dict["Resources"] != nil {
				nr := ref.ObjectNumber.Value()
				if scannedResSub[nr] {
					continue
				}
				scannedResSub[nr] = true
			}
			scanFormStreamForFonts(ctx, gNr, gSD, resDict, 0, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
		}
	}

	// Scan Type3 font CharProcs streams (or mark their referenced Type0 fonts unsafe if unreadable).
	for _, fNr := range resolveType3EntryFonts(ctx, resDict) {
		if scannedResSub[fNr] {
			continue
		}
		fDict, err := ctx.DereferenceDict(*types.NewIndirectRef(fNr, 0))
		if err != nil || fDict == nil {
			continue
		}
		sub, state := resolveNameKind(ctx, fDict, "Subtype")
		if state == kindEntryUnresolved {
			// An unreadable kind may hide a Type3 font whose CharProcs draw text.
			markContextAndSubFormsUnsafe(ctx, resDict, unsafeFonts, fNr)
			continue
		}
		if state != kindEntryResolved || sub != "Type3" {
			continue
		}
		procResources := resDict
		if t3ResObj, hasRes := fDict["Resources"]; hasRes {
			if t3Res, err := ctx.DereferenceDict(t3ResObj); err == nil && t3Res != nil {
				scannedResSub[fNr] = true
				procResources = t3Res
				scanResourceSubStreamsForFonts(ctx, t3Res, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
			}
		}
		cpObj, hasCP := fDict["CharProcs"]
		if !hasCP {
			continue
		}
		cpDict, err := ctx.DereferenceDict(cpObj)
		if err != nil || cpDict == nil {
			markContextAndSubFormsUnsafe(ctx, procResources, unsafeFonts)
			continue
		}
		for _, procObj := range cpDict {
			sd, _, err := ctx.DereferenceStreamDict(procObj)
			if err != nil || sd == nil {
				markContextAndSubFormsUnsafe(ctx, procResources, unsafeFonts)
				continue
			}
			raw, err := decodeSingleFlateOrRaw(sd)
			if err != nil || raw == nil {
				markContextAndSubFormsUnsafe(ctx, procResources, unsafeFonts)
				continue
			}
			scanContentStreamsForFonts(ctx, [][]byte{raw}, procResources, 0, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
		}
	}
}

// resolveType3EntryFonts lists the fonts a content stream using resDict can
// select: the /Font map and the fonts named by ExtGState /Font entries. A Type3
// font selected through "gs" draws its CharProcs just like one selected by Tf.
func resolveType3EntryFonts(ctx *model.Context, resDict types.Dict) []int {
	seen := make(map[int]bool)
	var nrs []int
	add := func(nr int) {
		if nr > 0 && !seen[nr] {
			seen[nr] = true
			nrs = append(nrs, nr)
		}
	}
	for _, nr := range resolveFontMap(ctx, resDict) {
		add(nr)
	}
	states, _ := ctx.DereferenceDict(resDict["ExtGState"])
	for _, gsObj := range states {
		gsDict, err := ctx.DereferenceDict(gsObj)
		if err != nil || gsDict == nil {
			continue
		}
		arr, err := ctx.DereferenceArray(gsDict["Font"])
		if err != nil || len(arr) == 0 {
			continue
		}
		if ref, ok := arr[0].(types.IndirectRef); ok {
			add(ref.ObjectNumber.Value())
		}
	}
	slices.Sort(nrs)
	return nrs
}

func scanFormStreamForFonts(
	ctx *model.Context,
	objNr int,
	sd *types.StreamDict,
	resources types.Dict,
	initialFont int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) {
	if objNr > 0 {
		if callStack[objNr] {
			return
		}
		callStack[objNr] = true
		defer delete(callStack, objNr)
	}

	hasOwnRes := false
	if resObj, ok := sd.Dict["Resources"]; ok {
		if resDict, err := ctx.DereferenceDict(resObj); err == nil && resDict != nil {
			resources = resDict
			hasOwnRes = true
			scanResourceSubStreamsForFonts(ctx, resDict, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
		}
	}

	if objNr > 0 {
		var visitKey string
		if hasOwnRes {
			visitKey = fmt.Sprintf("%d:own:%d", objNr, initialFont)
		} else {
			// ExtGState is the original immutable resource dictionary. Its identity
			// distinguishes even direct state values without an object number.
			fontMap := resolveFontMap(ctx, resources)
			xobjMap := resolveSubDictRefs(ctx, resources, "XObject")
			extGStates, _ := ctx.DereferenceDict(resources["ExtGState"])
			visitKey = fmt.Sprintf("%d:inh:%d:%q:%q:%p", objNr, initialFont, refMapSignature(fontMap), refMapSignature(xobjMap), extGStates)
		}
		if visitedForms[visitKey] {
			return
		}
		visitedForms[visitKey] = true
	}

	raw, err := decodeSingleFlateOrRaw(sd)
	if err != nil || raw == nil {
		markContextAndSubFormsUnsafe(ctx, resources, unsafeFonts, initialFont)
		return
	}
	scanContentStreamsForFonts(ctx, [][]byte{raw}, resources, initialFont, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
}

// Once a content stream is unreadable, a later Do may use any reachable
// resource. Walk resource dictionaries without decoding the child streams.
func markContextAndSubFormsUnsafe(ctx *model.Context, resources types.Dict, unsafe map[int]bool, selected ...int) {
	for _, nr := range selected {
		if nr > 0 {
			unsafe[nr] = true
		}
	}
	visited := make(map[int]bool)
	var walk func(types.Dict)
	visit := func(obj types.Object) {
		ref, ok := obj.(types.IndirectRef)
		if !ok || visited[ref.ObjectNumber.Value()] {
			return
		}
		visited[ref.ObjectNumber.Value()] = true
		obj, _ = ctx.Dereference(ref)
		var nested types.Object
		switch d := obj.(type) {
		case types.StreamDict: // Form, tiling pattern, or soft-mask group
			nested = d.Dict["Resources"]
		case types.Dict: // Type3 font
			nested = d["Resources"]
		}
		if child, _ := ctx.DereferenceDict(nested); child != nil {
			walk(child)
		}
		// Streams borrowing resources are covered by their caller's walk.
	}
	markFont := func(obj types.Object) {
		if ref, ok := obj.(types.IndirectRef); ok {
			unsafe[ref.ObjectNumber.Value()] = true
			visit(ref)
		}
	}
	walk = func(res types.Dict) {
		fonts, _ := ctx.DereferenceDict(res["Font"])
		for _, font := range fonts {
			markFont(font)
		}
		states, _ := ctx.DereferenceDict(res["ExtGState"])
		for _, gs := range states {
			d, _ := ctx.DereferenceDict(gs)
			arr, _ := ctx.DereferenceArray(d["Font"])
			if len(arr) > 0 {
				markFont(arr[0])
			}
			mask, _ := ctx.DereferenceDict(d["SMask"])
			visit(mask["G"])
		}
		for _, key := range []string{"XObject", "Pattern"} {
			children, _ := ctx.DereferenceDict(res[key])
			for _, obj := range children {
				visit(obj)
			}
		}
	}
	walk(resources)
}

func scanContentStreamsForFonts(
	ctx *model.Context,
	streams [][]byte,
	resources types.Dict,
	initialFont int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) {
	if len(streams) == 0 {
		return
	}
	// Readers disagree on whether adjacent /Contents streams join tokens
	// (PDF.js concatenates the bytes as-is). Scan both readings so glyphs shown
	// by an operator split across a stream boundary stay in the used set.
	readings := [][]byte{bytes.Join(streams, []byte{' '})}
	if len(streams) > 1 {
		readings = append(readings, bytes.Join(streams, nil))
	}
	for _, combined := range readings {
		scanContentBytesForFonts(ctx, combined, resources, initialFont, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
	}
}

func scanContentBytesForFonts(
	ctx *model.Context,
	combined []byte,
	resources types.Dict,
	initialFont int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) {
	fontMap := resolveFontMap(ctx, resources)
	xobjMap := resolveSubDictRefs(ctx, resources, "XObject")
	extGStates, _ := ctx.DereferenceDict(resources["ExtGState"])
	activeFont := initialFont
	var fontStack []int
	var lastName string
	var lastStrings [][]byte

	contextMarked := false
	markContextUnsafe := func() {
		if !contextMarked {
			markContextAndSubFormsUnsafe(ctx, resources, unsafeFonts, initialFont, activeFont)
			contextMarked = true
		}
	}

	i := 0
	n := len(combined)
	for i < n {
		b := combined[i]
		if isPDFWhitespace(b) {
			i++
			continue
		}
		if b == '%' {
			for i < n && combined[i] != '\n' && combined[i] != '\r' {
				i++
			}
			continue
		}
		if b == '(' {
			s, next, ok := readPDFLiteralString(combined, i)
			if !ok {
				markContextUnsafe()
				return
			}
			lastStrings = append(lastStrings[:0], s)
			i = next
			continue
		}
		if b == '<' {
			if i+1 < n && combined[i+1] == '<' {
				i += 2
				continue
			}
			s, next, ok := readPDFHexString(combined, i)
			if !ok {
				markContextUnsafe()
				return
			}
			lastStrings = append(lastStrings[:0], s)
			i = next
			continue
		}
		if b == '>' && i+1 < n && combined[i+1] == '>' {
			i += 2
			continue
		}
		if b == '[' {
			strs, next, ok := readPDFTJArray(combined, i)
			if !ok {
				markContextUnsafe()
				return
			}
			lastStrings = strs
			i = next
			continue
		}
		if b == '/' {
			name, next := readPDFName(combined, i+1)
			decoded, err := types.DecodeName(name)
			if err != nil {
				markContextUnsafe()
				return
			}
			lastName = decoded
			i = next
			continue
		}
		if b == '\'' || b == '"' {
			if len(lastStrings) > 0 {
				if activeFont > 0 {
					usedByFont[activeFont] = append(usedByFont[activeFont], lastStrings...)
				} else {
					markContextUnsafe()
				}
			}
			lastStrings = nil
			i++
			continue
		}
		if isPDFDelimiter(b) {
			i++
			continue
		}
		tokStart := i
		for i < n && !isPDFWhitespace(combined[i]) && !isPDFDelimiter(combined[i]) {
			i++
		}
		tok := string(combined[tokStart:i])
		switch tok {
		case "BI":
			lexer := contentLexer{data: combined, pos: i}
			if !lexer.skipInlineImage() {
				markContextUnsafe()
				return
			}
			i = lexer.pos
			lastName, lastStrings = "", nil
		case "gs":
			d, err := ctx.DereferenceDict(extGStates[lastName])
			if err != nil || d == nil {
				markContextUnsafe()
				return
			}
			callerFont := activeFont
			if obj, ok := d["Font"]; ok {
				arr, err := ctx.DereferenceArray(obj)
				if err != nil || len(arr) != 2 {
					markContextUnsafe()
					return
				}
				size, err := ctx.Dereference(arr[1])
				if _, ok := pdfNumberFloat(size); err != nil || !ok {
					markContextUnsafe()
					return
				}
				ref, ok := arr[0].(types.IndirectRef)
				if !ok {
					markContextUnsafe()
					return
				}
				font, err := ctx.DereferenceDict(ref)
				if err != nil || font == nil {
					markContextUnsafe()
					return
				}
				activeFont = ref.ObjectNumber.Value()
			}
			// A soft-mask group is drawn with a clone of the caller's graphics
			// state, so text in it may use the caller's selected font. Viewers
			// apply ExtGState keys in dictionary order, so both the font before
			// and after this state's own /Font entry are possible callers.
			if smObj, ok := d["SMask"]; ok && smObj != nil {
				if !scanSoftMaskGroupWithCallerFonts(ctx, smObj, resources, []int{callerFont, activeFont}, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub) {
					markContextUnsafe()
				}
			}
			lastStrings = nil
		case "q":
			fontStack = append(fontStack, activeFont)
			lastStrings = nil
		case "Q":
			if len(fontStack) > 0 {
				activeFont = fontStack[len(fontStack)-1]
				fontStack = fontStack[:len(fontStack)-1]
			} else {
				activeFont = 0
				markContextUnsafe()
			}
			lastStrings = nil
		case "Tf":
			if nr, ok := fontMap[lastName]; ok {
				activeFont = nr
			} else {
				activeFont = 0
			}
			lastStrings = nil
		case "Tj", "TJ":
			if len(lastStrings) > 0 {
				if activeFont > 0 {
					usedByFont[activeFont] = append(usedByFont[activeFont], lastStrings...)
				} else {
					markContextUnsafe()
				}
			}
			lastStrings = nil
		case "Do":
			if objNr, ok := xobjMap[lastName]; ok {
				ref := *types.NewIndirectRef(objNr, 0)
				if sd, _, err := ctx.DereferenceStreamDict(ref); err == nil && sd != nil {
					switch sub, state := resolveNameKind(ctx, sd.Dict, "Subtype"); {
					case state == kindEntryUnresolved:
						// Possibly a Form drawing with the caller's fonts.
						markContextUnsafe()
					case state == kindEntryResolved && sub == "Form":
						scanFormStreamForFonts(ctx, objNr, sd, resources, activeFont, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
					}
				}
			}
			lastStrings = nil
		case "BT", "ET":
			lastStrings = nil
		}
	}
}

// scanSoftMaskGroupWithCallerFonts scans an ExtGState /SMask /G group once per
// caller font. It reports false when the mask cannot be resolved, so the caller
// protects its fonts instead of guessing which glyphs the group draws.
func scanSoftMaskGroupWithCallerFonts(
	ctx *model.Context,
	smObj types.Object,
	resources types.Dict,
	callerFonts []int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	callStack map[int]bool,
	visitedForms map[string]bool,
	scannedResSub map[int]bool,
) bool {
	smDeref, err := ctx.Dereference(smObj)
	if err != nil || smDeref == nil {
		return false
	}
	if name, ok := smDeref.(types.Name); ok {
		return name == "None"
	}
	smDict, ok := smDeref.(types.Dict)
	if !ok {
		return false
	}
	gRef, ok := smDict["G"].(types.IndirectRef)
	if !ok {
		return false
	}
	gSD, _, err := ctx.DereferenceStreamDict(gRef)
	if err != nil || gSD == nil {
		return false
	}
	gNr := gRef.ObjectNumber.Value()
	for i, font := range callerFonts {
		if slices.Contains(callerFonts[:i], font) {
			continue
		}
		// The visit key includes the caller font, so the same group is
		// rescanned for each distinct font that can reach it.
		scanFormStreamForFonts(ctx, gNr, gSD, resources, font, usedByFont, unsafeFonts, callStack, visitedForms, scannedResSub)
	}
	return true
}

// kindEntryState reports how a kind-selecting entry such as /Subtype or
// /PatternType was read.
type kindEntryState int

const (
	kindEntryMissing kindEntryState = iota
	kindEntryResolved
	kindEntryUnresolved
)

// resolveKindEntry reads d[key], following an indirect reference. Viewers
// resolve references when they look up these entries, so "/Subtype 12 0 R"
// selects the same kind as a direct value. An entry that is present but cannot
// be resolved reports kindEntryUnresolved so callers can protect its fonts.
func resolveKindEntry(ctx *model.Context, d types.Dict, key string) (types.Object, kindEntryState) {
	raw, ok := d[key]
	if !ok || raw == nil {
		return nil, kindEntryMissing
	}
	v, err := ctx.Dereference(raw)
	if err != nil || v == nil {
		return nil, kindEntryUnresolved
	}
	return v, kindEntryResolved
}

// resolveNameKind resolves a Name-valued kind entry such as /Subtype.
func resolveNameKind(ctx *model.Context, d types.Dict, key string) (string, kindEntryState) {
	v, state := resolveKindEntry(ctx, d, key)
	if state != kindEntryResolved {
		return "", state
	}
	name, ok := v.(types.Name)
	if !ok {
		return "", kindEntryUnresolved
	}
	return string(name), kindEntryResolved
}

// resolvePatternType resolves /PatternType, accepting any integral number.
func resolvePatternType(ctx *model.Context, d types.Dict) (int, kindEntryState) {
	v, state := resolveKindEntry(ctx, d, "PatternType")
	if state != kindEntryResolved {
		return 0, state
	}
	f, ok := pdfNumberFloat(v)
	if !ok || f != math.Trunc(f) {
		return 0, kindEntryUnresolved
	}
	return int(f), kindEntryResolved
}

func isPDFWhitespace(b byte) bool {
	return b == 0 || b == '\t' || b == '\n' || b == '\f' || b == '\r' || b == ' '
}

func isPDFDelimiter(b byte) bool {
	switch b {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

func readPDFName(src []byte, pos int) (string, int) {
	start := pos
	for pos < len(src) && !isPDFWhitespace(src[pos]) && !isPDFDelimiter(src[pos]) {
		pos++
	}
	return string(src[start:pos]), pos
}

func readPDFLiteralString(src []byte, pos int) ([]byte, int, bool) {
	if pos >= len(src) || src[pos] != '(' {
		return nil, pos, false
	}
	pos++
	depth := 1
	var out []byte
	for pos < len(src) && depth > 0 {
		ch := src[pos]
		pos++
		switch ch {
		case '(':
			depth++
			out = append(out, ch)
		case ')':
			depth--
			if depth > 0 {
				out = append(out, ch)
			}
		case '\\':
			if pos >= len(src) {
				return nil, pos, false
			}
			esc := src[pos]
			pos++
			switch esc {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '\r':
				if pos < len(src) && src[pos] == '\n' {
					pos++
				}
			case '\n':
			default:
				if esc >= '0' && esc <= '7' {
					val := int(esc - '0')
					for k := 0; k < 2 && pos < len(src) && src[pos] >= '0' && src[pos] <= '7'; k++ {
						val = val*8 + int(src[pos]-'0')
						pos++
					}
					out = append(out, byte(val))
				} else {
					out = append(out, esc)
				}
			}
		default:
			out = append(out, ch)
		}
	}
	if depth != 0 {
		return nil, pos, false
	}
	return out, pos, true
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func readPDFHexString(src []byte, pos int) ([]byte, int, bool) {
	if pos >= len(src) || src[pos] != '<' {
		return nil, pos, false
	}
	pos++
	var out []byte
	haveHigh := false
	var high byte
	for pos < len(src) {
		ch := src[pos]
		pos++
		if ch == '>' {
			if haveHigh {
				out = append(out, high<<4)
			}
			return out, pos, true
		}
		if isPDFWhitespace(ch) {
			continue
		}
		nib, ok := hexNibble(ch)
		if !ok {
			return nil, pos, false
		}
		if !haveHigh {
			high = nib
			haveHigh = true
		} else {
			out = append(out, (high<<4)|nib)
			haveHigh = false
		}
	}
	return nil, pos, false
}

func readPDFTJArray(src []byte, pos int) ([][]byte, int, bool) {
	if pos >= len(src) || src[pos] != '[' {
		return nil, pos, false
	}
	pos++
	var strs [][]byte
	for pos < len(src) {
		ch := src[pos]
		if ch == ']' {
			return strs, pos + 1, true
		}
		if isPDFWhitespace(ch) {
			pos++
			continue
		}
		if ch == '%' {
			// Comments run to the end of the line, as in the outer scanner.
			for pos < len(src) && src[pos] != '\n' && src[pos] != '\r' {
				pos++
			}
			continue
		}
		if ch == '(' {
			s, next, ok := readPDFLiteralString(src, pos)
			if !ok {
				return nil, next, false
			}
			strs = append(strs, s)
			pos = next
			continue
		}
		if ch == '<' {
			s, next, ok := readPDFHexString(src, pos)
			if !ok {
				return nil, next, false
			}
			strs = append(strs, s)
			pos = next
			continue
		}
		pos++
	}
	return nil, pos, false
}

func isEligibleType0IdentityCID2(ctx *model.Context, type0Dict, cidFontDict types.Dict) bool {
	encObj, ok := type0Dict["Encoding"]
	if !ok {
		return false
	}
	encDeref, err := ctx.Dereference(encObj)
	if err != nil {
		return false
	}
	encName, ok := encDeref.(types.Name)
	if !ok || (encName != "Identity-H" && encName != "Identity-V") {
		return false
	}
	if sub, _ := resolveNameKind(ctx, cidFontDict, "Subtype"); sub != "CIDFontType2" {
		return false
	}
	return true
}

func resolveCIDToGIDMap(ctx *model.Context, cidFontDict types.Dict) ([]byte, bool) {
	mapObj, hasMap := cidFontDict["CIDToGIDMap"]
	if !hasMap || mapObj == nil {
		return nil, true
	}
	deref, err := ctx.Dereference(mapObj)
	if err != nil {
		return nil, false
	}
	switch m := deref.(type) {
	case types.Name:
		return nil, m == "Identity"
	case types.StreamDict:
		decoded, err := decodeSingleFlateOrRaw(&m)
		if err != nil || len(decoded) == 0 {
			return nil, false
		}
		return decoded, true
	default:
		return nil, false
	}
}

func validateType0Chunks(chunks [][]byte, cidToGID []byte) bool {
	for _, chunk := range chunks {
		if len(chunk)%2 != 0 {
			return false
		}
		if cidToGID != nil {
			for j := 0; j < len(chunk); j += 2 {
				cid := binary.BigEndian.Uint16(chunk[j : j+2])
				if int(cid)*2+2 > len(cidToGID) {
					return false
				}
			}
		}
	}
	return true
}

func collectCandidateGIDs(chunks [][]byte, cidToGID []byte, usedGIDs map[uint16]bool) {
	for _, chunk := range chunks {
		for j := 0; j < len(chunk); j += 2 {
			cid := binary.BigEndian.Uint16(chunk[j : j+2])
			gid := cid
			if cidToGID != nil {
				idx := int(cid) * 2
				gid = binary.BigEndian.Uint16(cidToGID[idx : idx+2])
			}
			usedGIDs[gid] = true
		}
	}
}

func subsetFontTag(data []byte) string {
	sum := sha256.Sum256(data)
	var tag [6]byte
	for i := range 6 {
		tag[i] = 'A' + (sum[i] % 26)
	}
	return string(tag[:])
}

func applySubsetTag(d types.Dict, key, tag string) {
	v, ok := d[key]
	if !ok {
		return
	}
	name, ok := v.(types.Name)
	if !ok {
		return
	}
	s := name.Value()
	if len(s) > 7 && s[6] == '+' {
		validPrefix := true
		for i := range 6 {
			if s[i] < 'A' || s[i] > 'Z' {
				validPrefix = false
				break
			}
		}
		if validPrefix {
			return
		}
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[idx+1:]
	}
	d[key] = types.Name(tag + "+" + s)
}

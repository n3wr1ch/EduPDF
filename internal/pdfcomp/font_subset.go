package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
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

	protectedFonts := collectProtectedFormFonts(ctx)
	usedByFont := make(map[int][][]byte)
	unsafeFonts := make(map[int]bool)

	c := context.Background()
	visitedForms := make(map[int]bool)
	for p := 1; p <= ctx.PageCount; p++ {
		pageDict, _, _, err := ctx.PageDict(c, p, false)
		if err != nil || pageDict == nil {
			continue
		}
		pageRes := mergedPageResources(ctx, pageDict)
		fontMap := resolveFontMap(ctx, pageRes)
		xobjMap := resolveSubDictRefs(ctx, pageRes, "XObject")

		contents := collectPageContentStreams(ctx, pageDict)
		if len(contents) > 0 {
			scanContentStreamsForFonts(ctx, contents, fontMap, xobjMap, usedByFont, unsafeFonts, visitedForms)
		} else if pageDict.HasEntry("Contents") {
			for _, nr := range fontMap {
				unsafeFonts[nr] = true
			}
		}

		scanPageAnnotationAppearances(ctx, pageDict, usedByFont, unsafeFonts, visitedForms)
	}

	objNrs := make([]int, 0, len(ctx.Table))
	for nr, entry := range ctx.Table {
		if entry != nil && !entry.Free {
			objNrs = append(objNrs, nr)
		}
	}
	slices.Sort(objNrs)

	for _, nr := range objNrs {
		if protectedFonts[nr] || unsafeFonts[nr] {
			continue
		}
		entry := ctx.Table[nr]
		if entry == nil || entry.Free {
			continue
		}
		fontDict, ok := entry.Object.(types.Dict)
		if !ok {
			if _, isLazy := entry.Object.(types.LazyObjectStreamObject); isLazy {
				gen := 0
				if entry.Generation != nil {
					gen = *entry.Generation
				}
				var err error
				fontDict, err = ctx.DereferenceDict(*types.NewIndirectRef(nr, gen))
				ok = err == nil && fontDict != nil
			}
		}
		if !ok {
			continue
		}
		if t := fontDict.Type(); t != nil && *t != "Font" {
			continue
		}
		if sub := fontDict.Subtype(); sub == nil || *sub != "Type0" {
			continue
		}
		chunks, used := usedByFont[nr]
		if !used || len(chunks) == 0 {
			continue
		}
		trySubsetType0TrueTypeFont(ctx, fontDict, chunks)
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
	for _, entry := range ctx.Table {
		if entry == nil || entry.Free {
			continue
		}
		d, ok := entry.Object.(types.Dict)
		if !ok {
			continue
		}
		if sub := d.Subtype(); sub != nil && *sub == "Widget" {
			if dr, ok := d["DR"]; ok {
				markFontsFromResources(dr)
			}
		}
	}
	return protected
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
	visitedForms map[int]bool,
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
				scanFormStreamForFonts(ctx, nr, sd, nil, nil, usedByFont, unsafeFonts, visitedForms)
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

func scanFormStreamForFonts(
	ctx *model.Context,
	objNr int,
	sd *types.StreamDict,
	parentFonts map[string]int,
	parentXObjs map[string]int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	visitedForms map[int]bool,
) {
	if objNr > 0 {
		if visitedForms[objNr] {
			return
		}
		visitedForms[objNr] = true
	}
	fontMap := parentFonts
	xobjMap := parentXObjs
	if resObj, ok := sd.Dict["Resources"]; ok {
		if resDict, err := ctx.DereferenceDict(resObj); err == nil && resDict != nil {
			fontMap = resolveFontMap(ctx, resDict)
			xobjMap = resolveSubDictRefs(ctx, resDict, "XObject")
		}
	}
	raw, err := decodeSingleFlateOrRaw(sd)
	if err != nil || raw == nil {
		for _, nr := range fontMap {
			unsafeFonts[nr] = true
		}
		return
	}
	scanContentStreamsForFonts(ctx, [][]byte{raw}, fontMap, xobjMap, usedByFont, unsafeFonts, visitedForms)
}

func scanContentStreamsForFonts(
	ctx *model.Context,
	streams [][]byte,
	fontMap map[string]int,
	xobjMap map[string]int,
	usedByFont map[int][][]byte,
	unsafeFonts map[int]bool,
	visitedForms map[int]bool,
) {
	if len(streams) == 0 {
		return
	}
	combined := bytes.Join(streams, []byte{' '})
	activeFont := 0
	var lastName string
	var lastStrings [][]byte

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
				for _, nr := range fontMap {
					unsafeFonts[nr] = true
				}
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
				for _, nr := range fontMap {
					unsafeFonts[nr] = true
				}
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
				for _, nr := range fontMap {
					unsafeFonts[nr] = true
				}
				return
			}
			lastStrings = strs
			i = next
			continue
		}
		if b == '/' {
			name, next := readPDFName(combined, i+1)
			lastName = name
			i = next
			continue
		}
		if b == '\'' || b == '"' {
			if activeFont > 0 && len(lastStrings) > 0 {
				usedByFont[activeFont] = append(usedByFont[activeFont], lastStrings...)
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
		case "Tf":
			if nr, ok := fontMap[lastName]; ok {
				activeFont = nr
			} else {
				activeFont = 0
			}
			lastStrings = nil
		case "Tj", "TJ":
			if activeFont > 0 && len(lastStrings) > 0 {
				usedByFont[activeFont] = append(usedByFont[activeFont], lastStrings...)
			}
			lastStrings = nil
		case "Do":
			if objNr, ok := xobjMap[lastName]; ok {
				ref := *types.NewIndirectRef(objNr, 0)
				if sd, _, err := ctx.DereferenceStreamDict(ref); err == nil && sd != nil {
					if sub := sd.Subtype(); sub != nil && *sub == "Form" {
						scanFormStreamForFonts(ctx, objNr, sd, fontMap, xobjMap, usedByFont, unsafeFonts, visitedForms)
					}
				}
			}
			lastStrings = nil
		case "BT", "ET":
			lastStrings = nil
		}
	}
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

func trySubsetType0TrueTypeFont(ctx *model.Context, type0Dict types.Dict, chunks [][]byte) {
	encObj, ok := type0Dict["Encoding"]
	if !ok {
		return
	}
	encDeref, err := ctx.Dereference(encObj)
	if err != nil {
		return
	}
	encName, ok := encDeref.(types.Name)
	if !ok || (encName != "Identity-H" && encName != "Identity-V") {
		return
	}

	descArrObj, ok := type0Dict["DescendantFonts"]
	if !ok {
		return
	}
	descArr, err := ctx.DereferenceArray(descArrObj)
	if err != nil || len(descArr) != 1 {
		return
	}
	cidFontDict, err := ctx.DereferenceDict(descArr[0])
	if err != nil || cidFontDict == nil {
		return
	}
	if sub := cidFontDict.Subtype(); sub == nil || *sub != "CIDFontType2" {
		return
	}

	var cidToGID []byte
	if mapObj, hasMap := cidFontDict["CIDToGIDMap"]; hasMap && mapObj != nil {
		deref, err := ctx.Dereference(mapObj)
		if err != nil {
			return
		}
		switch m := deref.(type) {
		case types.Name:
			if m != "Identity" {
				return
			}
		case types.StreamDict:
			decoded, err := decodeSingleFlateOrRaw(&m)
			if err != nil || len(decoded) == 0 {
				return
			}
			cidToGID = decoded
		default:
			return
		}
	}

	fdObj, ok := cidFontDict["FontDescriptor"]
	if !ok {
		return
	}
	fdDict, err := ctx.DereferenceDict(fdObj)
	if err != nil || fdDict == nil {
		return
	}
	ff2Obj, ok := fdDict["FontFile2"]
	if !ok {
		return
	}
	ff2Ref, ok := ff2Obj.(types.IndirectRef)
	if !ok {
		return
	}
	ff2SD, _, err := ctx.DereferenceStreamDict(ff2Ref)
	if err != nil || ff2SD == nil || len(ff2SD.Raw) < 4096 {
		return
	}

	ttfBytes, err := decodeSingleFlateOrRaw(ff2SD)
	if err != nil || len(ttfBytes) < minFontBytesToSubset {
		return
	}

	usedGIDs := make(map[uint16]bool)
	for _, chunk := range chunks {
		if len(chunk)%2 != 0 {
			return
		}
		for j := 0; j < len(chunk); j += 2 {
			cid := binary.BigEndian.Uint16(chunk[j : j+2])
			gid := cid
			if cidToGID != nil {
				idx := int(cid) * 2
				if idx+2 > len(cidToGID) {
					return
				}
				gid = binary.BigEndian.Uint16(cidToGID[idx : idx+2])
			}
			usedGIDs[gid] = true
		}
	}
	if len(usedGIDs) == 0 {
		return
	}

	subsetTTF, err := subsetTrueTypeRetainGIDs(ttfBytes, usedGIDs)
	if err != nil {
		return
	}

	var compBuf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&compBuf, zlib.BestCompression)
	if err != nil {
		return
	}
	if _, err := zw.Write(subsetTTF); err != nil {
		_ = zw.Close()
		return
	}
	if err := zw.Close(); err != nil {
		return
	}
	compBytes := compBuf.Bytes()
	if len(compBytes)+2048 >= len(ff2SD.Raw) {
		return
	}

	setEncodedStream(ff2SD, compBytes, "FlateDecode", nil)
	ff2SD.Update("Length1", types.Integer(len(subsetTTF)))
	if entry := ctx.Table[ff2Ref.ObjectNumber.Value()]; entry != nil {
		entry.Object = *ff2SD
	}

	fdDict.Delete("CIDSet")
	tag := subsetFontTag(compBytes)
	applySubsetTag(type0Dict, "BaseFont", tag)
	applySubsetTag(cidFontDict, "BaseFont", tag)
	applySubsetTag(fdDict, "FontName", tag)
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

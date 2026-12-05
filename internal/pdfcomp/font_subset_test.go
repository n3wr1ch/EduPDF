package pdfcomp

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func buildSyntheticTrueTypeFont(numGlyphs int, seed uint32) []byte {
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:4], 0x00010000)
	binary.BigEndian.PutUint16(head[18:20], 1000) // unitsPerEm
	binary.BigEndian.PutUint16(head[50:52], 1)    // long loca

	maxp := make([]byte, 6)
	binary.BigEndian.PutUint32(maxp[0:4], 0x00005000)
	binary.BigEndian.PutUint16(maxp[4:6], uint16(numGlyphs))

	var glyf bytes.Buffer
	loca := make([]byte, (numGlyphs+1)*4)

	for g := range numGlyphs {
		binary.BigEndian.PutUint32(loca[g*4:], uint32(glyf.Len()))
		switch {
		case g == 0:
			// Simple empty .notdef box (12 bytes).
			var buf [12]byte
			binary.BigEndian.PutUint16(buf[0:2], 1)
			glyf.Write(buf[:])
		case g == 2:
			// Composite glyph referencing component glyph #3 (flags: 0x0001 word args -> 10 + 4 + 4 = 18 bytes).
			var buf [18]byte
			binary.BigEndian.PutUint16(buf[0:2], 0xffff) // -1 composite
			binary.BigEndian.PutUint16(buf[10:12], 0x0001)
			binary.BigEndian.PutUint16(buf[12:14], 3) // references GID 3
			glyf.Write(buf[:])
		default:
			// Heavy incompressible glyph outline (~512 bytes) so compressed TTF stays >64 KB.
			var buf [512]byte
			binary.BigEndian.PutUint16(buf[0:2], 1)
			state := uint32(g*747796405+2891336453) ^ seed
			for i := 10; i < len(buf); i++ {
				state = state*1664525 + 1013904223
				buf[i] = byte(state >> 24)
			}
			glyf.Write(buf[:])
		}
	}
	binary.BigEndian.PutUint32(loca[numGlyphs*4:], uint32(glyf.Len()))

	tables := []sfntTable{
		{tag: "glyf", data: glyf.Bytes()},
		{tag: "head", data: head},
		{tag: "loca", data: loca},
		{tag: "maxp", data: maxp},
	}
	ttf, err := assembleSFNT(0x00010000, tables)
	if err != nil {
		panic(err)
	}
	return ttf
}

func TestSubsetTrueTypeRetainGIDsPreservesUsedAndComposite(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 1) // ~132 KB
	if len(ttf) < 100*1024 {
		t.Fatalf("expected heavy synthetic TTF, got %d bytes", len(ttf))
	}

	sub, err := subsetTrueTypeRetainGIDs(ttf, map[uint16]bool{1: true, 2: true})
	if err != nil {
		t.Fatalf("subsetTrueTypeRetainGIDs failed: %v", err)
	}
	if len(sub) >= len(ttf)/10 {
		t.Fatalf("expected >90%% reduction, got %d -> %d bytes", len(ttf), len(sub))
	}

	// Verify head checksum and that GID 0, 1, 2, and composite component GID 3 stayed non-empty while GID 4+ collapsed to 0.
	if gotSum := sfntChecksum(sub); gotSum != 0xB1B0AFBA {
		t.Fatalf("invalid SFNT total checksum 0x%08x, want 0xB1B0AFBA", gotSum)
	}
	numTables := int(binary.BigEndian.Uint16(sub[4:6]))
	var locaData, glyfData []byte
	for i := range numTables {
		rec := sub[12+i*16 : 12+(i+1)*16]
		tag := string(rec[0:4])
		off := binary.BigEndian.Uint32(rec[8:12])
		length := binary.BigEndian.Uint32(rec[12:16])
		switch tag {
		case "loca":
			locaData = sub[off : off+length]
		case "glyf":
			glyfData = sub[off : off+length]
		}
	}
	offsets, err := parseLocaTable(locaData, 260, 1, uint32(len(glyfData)))
	if err != nil {
		t.Fatalf("parseLocaTable failed: %v", err)
	}
	for _, wantNonEmpty := range []int{0, 1, 2, 3} {
		if offsets[wantNonEmpty+1] == offsets[wantNonEmpty] {
			t.Fatalf("retained GID %d unexpectedly emptied", wantNonEmpty)
		}
	}
	for g := 4; g < 260; g++ {
		if offsets[g+1] != offsets[g] {
			t.Fatalf("unused GID %d was not emptied", g)
		}
	}
}

func TestSubsetEmbeddedFontsInPDFAndRespectsAcroForm(t *testing.T) {
	ttfDoc := buildSyntheticTrueTypeFont(260, 1)
	ttfForm := buildSyntheticTrueTypeFont(260, 2)
	jpg, err := encodeJPEG(jpegScanColor(64, 64), 75)
	if err != nil {
		t.Fatal(err)
	}
	basePDF, _, err := BuildPDFFromJPEGsBytes([][]byte{jpg}, []PageDim{{WidthPt: 595, HeightPt: 842}}, 1000, TargetEdufineBytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := readPDFContextBytes(basePDF)
	if err != nil {
		t.Fatal(err)
	}

	makeEmbeddedType0Font := func(baseName string, ttf []byte) (types.IndirectRef, types.IndirectRef, types.IndirectRef) {
		ff2 := types.StreamDict{Dict: types.Dict{"Length1": types.Integer(len(ttf))}}
		setEncodedStream(&ff2, compressZlibTest(t, ttf), "FlateDecode", nil)
		ff2Ref, err := ctx.IndRefForNewObject(ff2)
		if err != nil {
			t.Fatal(err)
		}
		cidSet := types.StreamDict{Dict: types.Dict{}}
		setEncodedStream(&cidSet, []byte{0xff, 0xff}, "FlateDecode", nil)
		cidSetRef, err := ctx.IndRefForNewObject(cidSet)
		if err != nil {
			t.Fatal(err)
		}
		fd := types.Dict{
			"Type":      types.Name("FontDescriptor"),
			"FontName":  types.Name(baseName),
			"Flags":     types.Integer(4),
			"FontBBox":  types.NewIntegerArray(0, 0, 1000, 1000),
			"FontFile2": *ff2Ref,
			"CIDSet":    *cidSetRef,
		}
		fdRef, err := ctx.IndRefForNewObject(fd)
		if err != nil {
			t.Fatal(err)
		}
		cidFont := types.Dict{
			"Type":           types.Name("Font"),
			"Subtype":        types.Name("CIDFontType2"),
			"BaseFont":       types.Name(baseName),
			"CIDSystemInfo":  types.Dict{"Registry": types.StringLiteral("Adobe"), "Ordering": types.StringLiteral("Identity"), "Supplement": types.Integer(0)},
			"FontDescriptor": *fdRef,
			"CIDToGIDMap":    types.Name("Identity"),
		}
		cidFontRef, err := ctx.IndRefForNewObject(cidFont)
		if err != nil {
			t.Fatal(err)
		}
		type0 := types.Dict{
			"Type":            types.Name("Font"),
			"Subtype":         types.Name("Type0"),
			"BaseFont":        types.Name(baseName),
			"Encoding":        types.Name("Identity-H"),
			"DescendantFonts": types.Array{*cidFontRef},
		}
		type0Ref, err := ctx.IndRefForNewObject(type0)
		if err != nil {
			t.Fatal(err)
		}
		return *type0Ref, *fdRef, *ff2Ref
	}

	docFontRef, docFDRef, docFF2Ref := makeEmbeddedType0Font("NanumGothic", ttfDoc)
	formFontRef, _, formFF2Ref := makeEmbeddedType0Font("EditableFormFont", ttfForm)

	docOrigLen := len(ctx.Table[docFF2Ref.ObjectNumber.Value()].Object.(types.StreamDict).Raw)
	formOrigLen := len(ctx.Table[formFF2Ref.ObjectNumber.Value()].Object.(types.StreamDict).Raw)

	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	page1Ref, err := ctx.PageDictIndRef(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	fieldRef, err := ctx.IndRefForNewObject(types.Dict{
		"Type":    types.Name("Annot"),
		"Subtype": types.Name("Widget"),
		"Rect":    types.RectForDim(20, 10).Array(),
		"FT":      types.Name("Tx"),
		"T":       types.StringLiteral("FormField"),
		"P":       *page1Ref,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Protect formFontRef via Catalog /AcroForm /DR.
	ctx.RootDict.Update("AcroForm", types.Dict{
		"Fields": types.Array{*fieldRef},
		"DA":     types.StringLiteral("/F2 12 Tf 0 g"),
		"DR":     types.Dict{"Font": types.Dict{"F2": formFontRef}},
	})

	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <00010002> Tj /F2 12 Tf <0005> Tj ET")), "FlateDecode", nil)
	contentRef, err := ctx.IndRefForNewObject(content)
	if err != nil {
		t.Fatal(err)
	}
	pageDict.Update("Annots", types.Array{*fieldRef})
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{
		"Font": types.Dict{"F1": docFontRef, "F2": formFontRef},
	})

	var srcBuf bytes.Buffer
	if err := api.WriteContext(context.Background(), ctx, &srcBuf); err != nil {
		t.Fatal(err)
	}

	outBytes, res, err := CompressBytesWithTarget([]MemoryInput{{Name: "hwp_font.pdf", Data: srcBuf.Bytes()}}, TargetEdufineBytes, nil)
	if err != nil {
		t.Fatalf("CompressBytesWithTarget failed: %v", err)
	}
	if res.CompressedSize >= int64(srcBuf.Len()) {
		t.Fatalf("expected compressed PDF to shrink, got %d >= %d", res.CompressedSize, srcBuf.Len())
	}

	outCtx, err := readPDFContextBytes(outBytes)
	if err != nil {
		t.Fatalf("compressed PDF failed ReadAndValidate: %v", err)
	}
	_ = docFDRef
	_ = docOrigLen
	_ = formOrigLen

	// Inspect fonts in the written PDF by BaseFont suffix.
	var foundDocSubset, foundFormFull bool
	for nr, entry := range outCtx.Table {
		if entry == nil || entry.Free {
			continue
		}
		obj := entry.Object
		if _, lazy := obj.(types.LazyObjectStreamObject); lazy {
			obj, err = outCtx.Dereference(*types.NewIndirectRef(nr, *entry.Generation))
			if err != nil {
				continue
			}
		}
		d, ok := obj.(types.Dict)
		if !ok {
			continue
		}
		if sub := d.Subtype(); sub == nil || *sub != "Type0" {
			continue
		}
		bf, _ := d["BaseFont"].(types.Name)
		descArr, _ := outCtx.DereferenceArray(d["DescendantFonts"])
		cidD, _ := outCtx.DereferenceDict(descArr[0])
		fdD, _ := outCtx.DereferenceDict(cidD["FontDescriptor"])
		ff2SD, _, _ := outCtx.DereferenceStreamDict(fdD["FontFile2"])
		switch {
		case len(bf.Value()) > 7 && bf.Value()[6] == '+' && bf.Value()[7:] == "NanumGothic":
			foundDocSubset = true
			if fdD.HasEntry("CIDSet") {
				t.Fatal("stale /CIDSet was not removed from subsetted font descriptor")
			}
			if len(ff2SD.Raw) >= docOrigLen/4 {
				t.Fatalf("expected document FontFile2 to shrink dramatically, got %d vs orig %d", len(ff2SD.Raw), docOrigLen)
			}
		case bf.Value() == "EditableFormFont":
			foundFormFull = true
			len1 := ff2SD.IntEntry("Length1")
			if len1 == nil || *len1 != len(ttfForm) {
				t.Fatalf("protected AcroForm font Length1 changed: got %v, want %d", len1, len(ttfForm))
			}
			if len(ff2SD.Raw) < formOrigLen-4096 {
				t.Fatalf("protected AcroForm font should not be subsetted: got %d vs orig %d", len(ff2SD.Raw), formOrigLen)
			}
		}
	}
	if !foundDocSubset || !foundFormFull {
		t.Fatalf("missing expected fonts in output: docSubset=%v, formFull=%v", foundDocSubset, foundFormFull)
	}
}

func makeTestFontPDFContext(t *testing.T) *model.Context {
	t.Helper()
	jpg, err := encodeJPEG(jpegScanColor(32, 32), 75)
	if err != nil {
		t.Fatal(err)
	}
	basePDF, _, err := BuildPDFFromJPEGsBytes([][]byte{jpg}, []PageDim{{WidthPt: 595, HeightPt: 842}}, 1000, TargetEdufineBytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := readPDFContextBytes(basePDF)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func addTestType0WithFF2(t *testing.T, ctx *model.Context, baseName, encoding string, ff2Ref types.IndirectRef) types.IndirectRef {
	t.Helper()
	fd := types.Dict{
		"Type":      types.Name("FontDescriptor"),
		"FontName":  types.Name(baseName),
		"Flags":     types.Integer(4),
		"FontBBox":  types.NewIntegerArray(0, 0, 1000, 1000),
		"FontFile2": ff2Ref,
	}
	fdRef, err := ctx.IndRefForNewObject(fd)
	if err != nil {
		t.Fatal(err)
	}
	cidFont := types.Dict{
		"Type":           types.Name("Font"),
		"Subtype":        types.Name("CIDFontType2"),
		"BaseFont":       types.Name(baseName),
		"CIDSystemInfo":  types.Dict{"Registry": types.StringLiteral("Adobe"), "Ordering": types.StringLiteral("Identity"), "Supplement": types.Integer(0)},
		"FontDescriptor": *fdRef,
		"CIDToGIDMap":    types.Name("Identity"),
	}
	cidFontRef, err := ctx.IndRefForNewObject(cidFont)
	if err != nil {
		t.Fatal(err)
	}
	type0 := types.Dict{
		"Type":            types.Name("Font"),
		"Subtype":         types.Name("Type0"),
		"BaseFont":        types.Name(baseName),
		"Encoding":        types.Name(encoding),
		"DescendantFonts": types.Array{*cidFontRef},
	}
	type0Ref, err := ctx.IndRefForNewObject(type0)
	if err != nil {
		t.Fatal(err)
	}
	return *type0Ref
}

func addTestFF2(t *testing.T, ctx *model.Context, ttf []byte) types.IndirectRef {
	t.Helper()
	ff2 := types.StreamDict{Dict: types.Dict{"Length1": types.Integer(len(ttf))}}
	setEncodedStream(&ff2, compressZlibTest(t, ttf), "FlateDecode", nil)
	ff2Ref, err := ctx.IndRefForNewObject(ff2)
	if err != nil {
		t.Fatal(err)
	}
	return *ff2Ref
}

func readSubsetOffsets(t *testing.T, ctx *model.Context, ff2Ref types.IndirectRef, numGlyphs int) []uint32 {
	t.Helper()
	ff2SD, _, err := ctx.DereferenceStreamDict(ff2Ref)
	if err != nil || ff2SD == nil {
		t.Fatalf("failed to dereference FontFile2: %v", err)
	}
	sub, err := decodeSingleFlateOrRaw(ff2SD)
	if err != nil || len(sub) == 0 {
		t.Fatalf("failed to decode FontFile2: %v", err)
	}
	numTables := int(binary.BigEndian.Uint16(sub[4:6]))
	var locaData, glyfData []byte
	for i := range numTables {
		rec := sub[12+i*16 : 12+(i+1)*16]
		tag := string(rec[0:4])
		off := binary.BigEndian.Uint32(rec[8:12])
		length := binary.BigEndian.Uint32(rec[12:16])
		switch tag {
		case "loca":
			locaData = sub[off : off+length]
		case "glyf":
			glyfData = sub[off : off+length]
		}
	}
	headOff := uint32(0)
	for i := range numTables {
		rec := sub[12+i*16 : 12+(i+1)*16]
		if string(rec[0:4]) == "head" {
			headOff = binary.BigEndian.Uint32(rec[8:12])
		}
	}
	locFmt := int16(binary.BigEndian.Uint16(sub[headOff+50 : headOff+52]))
	offsets, err := parseLocaTable(locaData, numGlyphs, locFmt, uint32(len(glyfData)))
	if err != nil {
		t.Fatalf("parseLocaTable failed: %v", err)
	}
	return offsets
}

func TestSubsetProtectsFontFileSharedWithAcroForm(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 11)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "SharedDocFont", "Identity-H", ff2Ref)
	f2Ref := addTestType0WithFF2(t, ctx, "SharedFormFont", "Identity-H", ff2Ref)

	ctx.RootDict.Update("AcroForm", types.Dict{
		"Fields": types.Array{},
		"DR":     types.Dict{"Font": types.Dict{"F2": f2Ref}},
	})
	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <0001> Tj ET")), "FlateDecode", nil)
	contentRef, _ := ctx.IndRefForNewObject(content)
	pageDict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{"Font": types.Dict{"F1": f1Ref}})

	subsetEmbeddedFonts(ctx)
	offsets := readSubsetOffsets(t, ctx, ff2Ref, 260)
	if offsets[6] == offsets[5] {
		t.Fatal("shared FontFile2 used by AcroForm had unused GID 5 stripped")
	}
}

func TestSubsetSharedDescendantFontUnionsGlyphs(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 12)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "SharedH", "Identity-H", ff2Ref)
	f2Ref := addTestType0WithFF2(t, ctx, "SharedV", "Identity-V", ff2Ref)

	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <00040005> Tj /F2 12 Tf <001E> Tj ET")), "FlateDecode", nil)
	contentRef, _ := ctx.IndRefForNewObject(content)
	pageDict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{"Font": types.Dict{"F1": f1Ref, "F2": f2Ref}})

	subsetEmbeddedFonts(ctx)
	offsets := readSubsetOffsets(t, ctx, ff2Ref, 260)
	for _, gid := range []int{0, 4, 5, 30} {
		if offsets[gid+1] == offsets[gid] {
			t.Fatalf("expected unioned GID %d to be retained", gid)
		}
	}
	if offsets[11] != offsets[10] {
		t.Fatal("expected unused GID 10 to be stripped")
	}
}

func TestSubsetRestoresTextFontAfterQ(t *testing.T) {
	ttfA := buildSyntheticTrueTypeFont(260, 13)
	ttfB := buildSyntheticTrueTypeFont(260, 14)
	ctx := makeTestFontPDFContext(t)
	ff2A := addTestFF2(t, ctx, ttfA)
	ff2B := addTestFF2(t, ctx, ttfB)
	f1Ref := addTestType0WithFF2(t, ctx, "FontA", "Identity-H", ff2A)
	f2Ref := addTestType0WithFF2(t, ctx, "FontB", "Identity-H", ff2B)

	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <0005> Tj ET q BT /F2 12 Tf <0007> Tj ET Q BT <0009> Tj ET")), "FlateDecode", nil)
	contentRef, _ := ctx.IndRefForNewObject(content)
	pageDict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{"Font": types.Dict{"F1": f1Ref, "F2": f2Ref}})

	subsetEmbeddedFonts(ctx)
	offsetsA := readSubsetOffsets(t, ctx, ff2A, 260)
	if offsetsA[6] == offsetsA[5] || offsetsA[10] == offsetsA[9] {
		t.Fatal("expected FontA GID 5 and GID 9 (after Q) to be retained")
	}
}

func TestSubsetRetainsGlyphsUsedByTilingPattern(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 15)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "PatternFont", "Identity-H", ff2Ref)

	pat := types.StreamDict{Dict: types.Dict{
		"Type":        types.Name("Pattern"),
		"PatternType": types.Integer(1),
		"PaintType":   types.Integer(1),
		"TilingType":  types.Integer(1),
		"BBox":        types.NewIntegerArray(0, 0, 50, 50),
		"XStep":       types.Integer(50),
		"YStep":       types.Integer(50),
		"Resources":   types.Dict{"Font": types.Dict{"F1": f1Ref}},
	}}
	setEncodedStream(&pat, compressZlibTest(t, []byte("BT /F1 10 Tf <0005> Tj ET")), "FlateDecode", nil)
	patRef, _ := ctx.IndRefForNewObject(pat)

	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <0001> Tj ET")), "FlateDecode", nil)
	contentRef, _ := ctx.IndRefForNewObject(content)
	pageDict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{
		"Font":    types.Dict{"F1": f1Ref},
		"Pattern": types.Dict{"P1": *patRef},
	})

	subsetEmbeddedFonts(ctx)
	offsets := readSubsetOffsets(t, ctx, ff2Ref, 260)
	if offsets[2] == offsets[1] || offsets[6] == offsets[5] {
		t.Fatal("expected both page GID 1 and tiling pattern GID 5 to be retained")
	}
}

func TestSubsetRevisitsFormForEachBorrowedFontMap(t *testing.T) {
	ttfA := buildSyntheticTrueTypeFont(260, 16)
	ttfB := buildSyntheticTrueTypeFont(260, 17)
	ctx := makeTestFontPDFContext(t)
	ff2A := addTestFF2(t, ctx, ttfA)
	ff2B := addTestFF2(t, ctx, ttfB)
	fARef := addTestType0WithFF2(t, ctx, "Page1Font", "Identity-H", ff2A)
	fBRef := addTestType0WithFF2(t, ctx, "Page2Font", "Identity-H", ff2B)

	sharedForm := types.StreamDict{Dict: types.Dict{
		"Type":     types.Name("XObject"),
		"Subtype":  types.Name("Form"),
		"FormType": types.Integer(1),
		"BBox":     types.NewIntegerArray(0, 0, 100, 100),
	}}
	setEncodedStream(&sharedForm, compressZlibTest(t, []byte("BT /F 12 Tf <0005> Tj ET")), "FlateDecode", nil)
	formRef, _ := ctx.IndRefForNewObject(sharedForm)

	c1 := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&c1, compressZlibTest(t, []byte("BT /F 12 Tf <0001> Tj ET /Fm Do")), "FlateDecode", nil)
	c1Ref, _ := ctx.IndRefForNewObject(c1)
	p1Dict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	p1Dict.Update("Contents", *c1Ref)
	p1Dict.Update("Resources", types.Dict{
		"Font":    types.Dict{"F": fARef},
		"XObject": types.Dict{"Fm": *formRef},
	})

	// Insert page 2 using the same form with a different /F font mapping.
	c2 := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&c2, compressZlibTest(t, []byte("BT /F 12 Tf <0001> Tj ET /Fm Do")), "FlateDecode", nil)
	c2Ref, _ := ctx.IndRefForNewObject(c2)
	p2Dict := types.Dict{
		"Type":      types.Name("Page"),
		"Parent":    p1Dict["Parent"],
		"MediaBox":  types.NewIntegerArray(0, 0, 595, 842),
		"Contents":  *c2Ref,
		"Resources": types.Dict{"Font": types.Dict{"F": fBRef}, "XObject": types.Dict{"Fm": *formRef}},
	}
	p2Ref, _ := ctx.IndRefForNewObject(p2Dict)
	pagesDict, _ := ctx.DereferenceDict(p1Dict["Parent"])
	kids := pagesDict["Kids"].(types.Array)
	pagesDict["Kids"] = append(kids, *p2Ref)
	pagesDict["Count"] = types.Integer(2)
	ctx.PageCount = 2

	subsetEmbeddedFonts(ctx)
	offA := readSubsetOffsets(t, ctx, ff2A, 260)
	offB := readSubsetOffsets(t, ctx, ff2B, 260)
	if offA[6] == offA[5] || offB[6] == offB[5] {
		t.Fatal("expected GID 5 from borrowed-resource Form to be retained on both FontA and FontB")
	}
}

func TestSubsetFormInheritsCallerFont(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 18)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "InheritFont", "Identity-H", ff2Ref)

	form := types.StreamDict{Dict: types.Dict{
		"Type":     types.Name("XObject"),
		"Subtype":  types.Name("Form"),
		"FormType": types.Integer(1),
		"BBox":     types.NewIntegerArray(0, 0, 100, 100),
	}}
	setEncodedStream(&form, compressZlibTest(t, []byte("BT <0009> Tj ET")), "FlateDecode", nil)
	formRef, _ := ctx.IndRefForNewObject(form)

	content := types.StreamDict{Dict: types.Dict{}}
	setEncodedStream(&content, compressZlibTest(t, []byte("BT /F1 12 Tf <0005> Tj ET /X Do")), "FlateDecode", nil)
	contentRef, _ := ctx.IndRefForNewObject(content)
	pageDict, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{
		"Font":    types.Dict{"F1": f1Ref},
		"XObject": types.Dict{"X": *formRef},
	})

	subsetEmbeddedFonts(ctx)
	offsets := readSubsetOffsets(t, ctx, ff2Ref, 260)
	if offsets[6] == offsets[5] || offsets[10] == offsets[9] {
		t.Fatal("expected Form XObject inheriting caller activeFont to retain GID 9")
	}
}

func testFontStream(t *testing.T, ctx *model.Context, dict types.Dict, content string) types.IndirectRef {
	t.Helper()
	sd := types.StreamDict{Dict: dict}
	setEncodedStream(&sd, compressZlibTest(t, []byte(content)), "FlateDecode", nil)
	ref, err := ctx.IndRefForNewObject(sd)
	if err != nil {
		t.Fatal(err)
	}
	return *ref
}

func requireGlyph(t *testing.T, ctx *model.Context, file types.IndirectRef, gid int) {
	t.Helper()
	off := readSubsetOffsets(t, ctx, file, 260)
	if off[gid] == off[gid+1] {
		t.Fatalf("missing GID %d in font file %v", gid, file)
	}
}

func TestSubsetIgnoresInlineImageBytesWhenRestoringFont(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	a := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 23))
	b := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 24))
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"Font": types.Dict{
		"A": addTestType0WithFF2(t, ctx, "FontA", "Identity-H", a),
		"B": addTestType0WithFF2(t, ctx, "FontB", "Identity-H", b),
	}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /A 10 Tf <0001> Tj ET q BT /B 10 Tf <0002> Tj ET BI /W 3 /H 1 /CS /G /BPC 8 ID  q  EI Q BT <0009> Tj ET")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, a, 9)
}

func TestSubsetRevisitsFormForChangedBorrowedXObjectMap(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 26))
	fonts := types.Dict{"F": addTestType0WithFF2(t, ctx, "SharedFont", "Identity-H", file)}
	form := func(content string, res types.Dict) types.IndirectRef {
		d := types.Dict{"Type": types.Name("XObject"), "Subtype": types.Name("Form"), "BBox": types.NewIntegerArray(0, 0, 100, 100)}
		if res != nil {
			d["Resources"] = res
		}
		return testFontStream(t, ctx, d, content)
	}
	shared := form("/Child Do", nil)
	parent := func(text string) types.IndirectRef {
		return form("/Shared Do", types.Dict{"Font": fonts, "XObject": types.Dict{"Shared": shared, "Child": form(text, nil)}})
	}
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"XObject": types.Dict{"P": parent("BT /F 10 Tf <0005> Tj ET"), "Q": parent("BT /F 10 Tf <0009> Tj ET")}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "/P Do /Q Do")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 5)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetTracksFontSelectedByExtGState(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	a := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 28))
	b := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 29))
	fb := addTestType0WithFF2(t, ctx, "FontB", "Identity-H", b)
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"Font": types.Dict{"A": addTestType0WithFF2(t, ctx, "FontA", "Identity-H", a), "B": fb},
		"ExtGState": types.Dict{"Switch": types.Dict{"Font": types.Array{fb, types.Integer(10)}}}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /B 10 Tf <0001> Tj /A 10 Tf <0002> Tj /Switch gs <0009> Tj ET")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, b, 9)
}

func TestSubsetReadsSoftMaskFromDirectExtGStateDictionary(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 30))
	fonts := types.Dict{"F": addTestType0WithFF2(t, ctx, "MaskFont", "Identity-H", file)}
	group := testFontStream(t, ctx, types.Dict{"Subtype": types.Name("Form"), "Resources": types.Dict{"Font": fonts}}, "BT /F 10 Tf <0009> Tj ET")
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"Font": fonts, "ExtGState": types.Dict{"Mask": types.Dict{"SMask": types.Dict{"G": group, "S": types.Name("Alpha")}}}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "/Mask gs BT /F 10 Tf <0001> Tj ET")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetProtectsExtGStateFontOnUnreadableOperators(t *testing.T) {
	for _, op := range []string{"/Bad gs", "BI /F /Fl ID x EI"} {
		t.Run(op, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			a := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 41))
			b := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 42))
			fb := addTestType0WithFF2(t, ctx, "StateOnly", "Identity-H", b)
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			page["Resources"] = types.Dict{"Font": types.Dict{"A": addTestType0WithFF2(t, ctx, "Normal", "Identity-H", a)},
				"ExtGState": types.Dict{"B": types.Dict{"Font": types.Array{fb, types.Integer(10)}}, "Bad": types.Dict{"Font": types.Array{fb, types.Name("unknown-size")}}}}
			page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /B gs <0001> Tj /A 12 Tf <0002> Tj ET "+op)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, b, 17)
		})
	}
}

func TestSubsetPreservesGlyphsInLaterForm(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"filtered inline image", "/P Do BI /W 1 /H 1 /CS /G /BPC 8 /F /AHx ID 00> EI /Fm Do"},
		{"unknown graphics state", "/P Do /Unknown gs /Fm Do"},
		{"escaped form name", "/P Do /F#6D Do"},
		{"escaped hash", "/P Do /F#236D Do"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 26))
			res := types.Dict{"Font": types.Dict{"F": addTestType0WithFF2(t, ctx, "Shared", "Identity-H", file)}}
			form := func(res types.Dict, content string) types.IndirectRef {
				return testFontStream(t, ctx, types.Dict{"Subtype": types.Name("Form"), "Resources": res}, content)
			}
			later := form(res, "BT /F 10 Tf <0009> Tj ET")
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			laterName := "Fm"
			if tc.name == "escaped hash" {
				laterName = "F#6D" // pdfcpu has already decoded the dictionary key.
			}
			page["Resources"] = types.Dict{"XObject": types.Dict{
				"P":       form(res, "BT /F 10 Tf <0005> Tj ET"),
				laterName: form(types.Dict{"XObject": types.Dict{"Child": later}}, "/Child Do"),
			}}
			page["Contents"] = testFontStream(t, ctx, types.Dict{}, tc.body)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, file, 5)
			requireGlyph(t, ctx, file, 9)
		})
	}
}

func TestSubsetPreservesStateOnlyFontInASCIIHexForm(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 26))
	f := addTestType0WithFF2(t, ctx, "StateOnly", "Identity-H", file)
	gs := types.Dict{"S": types.Dict{"Font": types.Array{f, types.Integer(10)}}}
	form := types.StreamDict{Dict: types.Dict{"Subtype": types.Name("Form"), "Resources": types.Dict{"ExtGState": gs}}}
	setEncodedStream(&form, []byte("4254202f53206773203c303030393e20546a204554>"), "ASCIIHexDecode", nil)
	ref, err := ctx.IndRefForNewObject(form)
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"ExtGState": gs, "XObject": types.Dict{"Fm": *ref}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "q BT /S gs <0005> Tj ET Q /Fm Do")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 5)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetRetainsCallerFontInSoftMaskGroup(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 31))
	fonts := types.Dict{"F": addTestType0WithFF2(t, ctx, "CallerMaskFont", "Identity-H", file)}
	group := testFontStream(t, ctx, types.Dict{
		"Subtype":   types.Name("Form"),
		"BBox":      types.NewIntegerArray(0, 0, 100, 100),
		"Group":     types.Dict{"S": types.Name("Transparency")},
		"Resources": types.Dict{},
	}, "BT <0009> Tj ET")
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"Font": fonts, "ExtGState": types.Dict{"Mask": types.Dict{"SMask": types.Dict{"G": group, "S": types.Name("Alpha")}}}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F 10 Tf <0005> Tj ET /Mask gs 0 0 100 100 re f")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 5)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetTJSkipsClosingBracketInsideComment(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 32))
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"Font": types.Dict{"F": addTestType0WithFF2(t, ctx, "CommentTJ", "Identity-H", file)}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F 10 Tf [<0005> % ]\n<0009>] TJ ET")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 5)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetScansCharProcsOfType3SelectedByExtGState(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 31))
	fonts := types.Dict{"F": addTestType0WithFF2(t, ctx, "Type3InnerFont", "Identity-H", file)}
	glyph := testFontStream(t, ctx, types.Dict{}, "600 0 d0 BT /F 12 Tf <0009> Tj ET")
	t3Ref, err := ctx.IndRefForNewObject(types.Dict{
		"Type":       types.Name("Font"),
		"Subtype":    types.Name("Type3"),
		"FontBBox":   types.NewIntegerArray(0, 0, 1000, 1000),
		"FontMatrix": types.Array{types.Float(0.001), types.Integer(0), types.Integer(0), types.Float(0.001), types.Integer(0), types.Integer(0)},
		"CharProcs":  types.Dict{"A": glyph},
		"Encoding":   types.Dict{"Type": types.Name("Encoding"), "Differences": types.Array{types.Integer(65), types.Name("A")}},
		"FirstChar":  types.Integer(65),
		"LastChar":   types.Integer(65),
		"Widths":     types.Array{types.Integer(600)},
		"Resources":  types.Dict{"Font": fonts},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	// The page /Font map lists only F; the Type3 font is reachable only through /S gs.
	page["Resources"] = types.Dict{"Font": fonts, "ExtGState": types.Dict{"S": types.Dict{"Font": types.Array{*t3Ref, types.Integer(12)}}}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F 12 Tf <0005> Tj /S gs (A) Tj ET")
	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, file, 5)
	requireGlyph(t, ctx, file, 9)
}

func TestSubsetRetainsGlyphShownBySplitTextOperator(t *testing.T) {
	cases := []struct {
		name    string
		streams []string
	}{
		{name: "single-stream-control", streams: []string{"BT /F 10 Tf <0005> Tj <0009> Tj ET"}},
		// Readers such as PDF.js join /Contents array streams without a separator,
		// so the operator split across the boundary still shows GID 9.
		{name: "split-across-contents", streams: []string{"BT /F 10 Tf <0005> Tj <0009> T", "j ET"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			file := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 33))
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			page["Resources"] = types.Dict{"Font": types.Dict{"F": addTestType0WithFF2(t, ctx, "SplitTj", "Identity-H", file)}}
			contents := types.Array{}
			for _, s := range tc.streams {
				contents = append(contents, testFontStream(t, ctx, types.Dict{}, s))
			}
			page["Contents"] = contents
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, file, 5)
			requireGlyph(t, ctx, file, 9)
			if off := readSubsetOffsets(t, ctx, file, 260); off[20] != off[21] {
				t.Fatal("expected the font to be subset (unused GID 20 stripped)")
			}
		})
	}
}

func TestSubsetProtectsInheritedFieldDRFontFile(t *testing.T) {
	ttf := buildSyntheticTrueTypeFont(260, 34)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "InheritDocFont", "Identity-H", ff2Ref)
	f2Ref := addTestType0WithFF2(t, ctx, "InheritFormFont", "Identity-H", ff2Ref)

	parentRef, err := ctx.IndRefForNewObject(types.Dict{
		"FT": types.Name("Tx"),
		"T":  types.StringLiteral("name"),
		"DA": types.StringLiteral("/F2 12 Tf 0 g"),
		"DR": types.Dict{"Font": types.Dict{"F2": f2Ref}},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	widgetRef, err := ctx.IndRefForNewObject(types.Dict{
		"Type":    types.Name("Annot"),
		"Subtype": types.Name("Widget"),
		"Parent":  *parentRef,
		"Rect":    types.NewIntegerArray(0, 0, 100, 30),
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := ctx.DereferenceDict(*parentRef)
	if err != nil {
		t.Fatal(err)
	}
	parent["Kids"] = types.Array{*widgetRef}
	ctx.RootDict.Update("AcroForm", types.Dict{"Fields": types.Array{*parentRef}})
	page["Annots"] = types.Array{*widgetRef}
	page["Resources"] = types.Dict{"Font": types.Dict{"F1": f1Ref}}
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F1 12 Tf <0001> Tj ET")

	subsetEmbeddedFonts(ctx)
	requireGlyph(t, ctx, ff2Ref, 5)
	ff2SD, _, err := ctx.DereferenceStreamDict(ff2Ref)
	if err != nil || ff2SD == nil {
		t.Fatalf("FontFile2: %v", err)
	}
	if got := ff2SD.IntEntry("Length1"); got == nil || *got != len(ttf) {
		t.Fatalf("Length1 = %v, want original %d", got, len(ttf))
	}
}

type appearanceFieldFixture struct {
	asWidget, stateDict bool
	// intermediate is the number of field dictionaries between the widget and
	// the field that carries /FT, none of them defining /FT, /Ff or /DR.
	intermediate   int
	fieldType      types.Name
	fieldFlags     int
	needAppearance bool
	// indirectSubtype declares the widget's /Subtype as "n 0 R" pointing at
	// the Name object /Widget instead of a direct Name.
	indirectSubtype bool
}

func buildAppearanceFieldFixture(t *testing.T, fx appearanceFieldFixture) (*model.Context, types.IndirectRef) {
	t.Helper()
	ttf := buildSyntheticTrueTypeFont(260, 35)
	ctx := makeTestFontPDFContext(t)
	ff2Ref := addTestFF2(t, ctx, ttf)
	f1Ref := addTestType0WithFF2(t, ctx, "AppearanceDocFont", "Identity-H", ff2Ref)
	f2Ref := addTestType0WithFF2(t, ctx, "AppearanceFormFont", "Identity-H", ff2Ref)
	formRef := testFontStream(t, ctx, types.Dict{
		"Type":      types.Name("XObject"),
		"Subtype":   types.Name("Form"),
		"BBox":      types.NewIntegerArray(0, 0, 100, 30),
		"Resources": types.Dict{"Font": types.Dict{"F2": f2Ref}},
	}, "BT /F2 12 Tf <0001> Tj ET")
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	pageContent := "BT /F1 12 Tf <0001> Tj ET"
	pageRes := types.Dict{"Font": types.Dict{"F1": f1Ref}}
	if fx.asWidget {
		var normal types.Object = formRef
		if fx.stateDict {
			normal = types.Dict{"On": formRef}
		}
		fieldType := fx.fieldType
		if fieldType == "" {
			fieldType = "Tx"
		}
		// The parent field carries no /DR; the editing font is reachable only
		// through the normal appearance stream's /Resources/Font.
		top := types.Dict{
			"FT": fieldType,
			"T":  types.StringLiteral("name"),
			"DA": types.StringLiteral("/F2 12 Tf 0 g"),
		}
		if fx.fieldFlags != 0 {
			top["Ff"] = types.Integer(fx.fieldFlags)
		}
		parentRef, err := ctx.IndRefForNewObject(top)
		if err != nil {
			t.Fatal(err)
		}
		topRef := *parentRef
		for i := 0; i < fx.intermediate; i++ {
			midRef, err := ctx.IndRefForNewObject(types.Dict{
				"T":      types.StringLiteral(fmt.Sprintf("m%d", i)),
				"Parent": *parentRef,
			})
			if err != nil {
				t.Fatal(err)
			}
			upper, err := ctx.DereferenceDict(*parentRef)
			if err != nil {
				t.Fatal(err)
			}
			upper["Kids"] = types.Array{*midRef}
			parentRef = midRef
		}
		var subtype types.Object = types.Name("Widget")
		if fx.indirectSubtype {
			subtypeRef, err := ctx.IndRefForNewObject(types.Name("Widget"))
			if err != nil {
				t.Fatal(err)
			}
			subtype = *subtypeRef
		}
		widgetRef, err := ctx.IndRefForNewObject(types.Dict{
			"Type":    types.Name("Annot"),
			"Subtype": subtype,
			"Parent":  *parentRef,
			"Rect":    types.NewIntegerArray(0, 0, 100, 30),
			"AP":      types.Dict{"N": normal},
		})
		if err != nil {
			t.Fatal(err)
		}
		parent, err := ctx.DereferenceDict(*parentRef)
		if err != nil {
			t.Fatal(err)
		}
		parent["Kids"] = types.Array{*widgetRef}
		acroForm := types.Dict{"Fields": types.Array{topRef}}
		if fx.needAppearance {
			acroForm["NeedAppearances"] = types.Boolean(true)
		}
		ctx.RootDict.Update("AcroForm", acroForm)
		page["Annots"] = types.Array{*widgetRef}
	} else {
		// Control: the same Form drawn only as an ordinary page XObject.
		pageRes["XObject"] = types.Dict{"Fm": formRef}
		pageContent += " /Fm Do"
	}
	page["Resources"] = pageRes
	page["Contents"] = testFontStream(t, ctx, types.Dict{}, pageContent)
	return ctx, ff2Ref
}

func requireGlyphSubsetAway(t *testing.T, ctx *model.Context, ff2Ref types.IndirectRef, gid int, why string) {
	t.Helper()
	if off := readSubsetOffsets(t, ctx, ff2Ref, 260); off[gid] != off[gid+1] {
		t.Fatalf("expected unused GID %d to be subset away %s", gid, why)
	}
}

func TestSubsetProtectsEditableWidgetAppearanceResourceFont(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stateDict bool
	}{{"direct-normal-stream", false}, {"normal-state-subdictionary", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, stateDict: tc.stateDict})
			requireGlyph(t, ctx, ff2Ref, 5)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2Ref, 5)
			requireGlyph(t, ctx, ff2Ref, 1)
		})
	}
	t.Run("page-form-xobject-control", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{})
		requireGlyph(t, ctx, ff2Ref, 5)
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "when the Form is only a page XObject")
	})
	// Negative controls: appearances a viewer never regenerates from typed input
	// keep only the glyphs they draw.
	t.Run("readonly-text-field-is-subset", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldFlags: 1})
		requireGlyph(t, ctx, ff2Ref, 5)
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "for a ReadOnly text field")
	})
	t.Run("button-field-is-subset", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldType: "Btn"})
		requireGlyph(t, ctx, ff2Ref, 5)
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "for a button field")
	})
	// With /NeedAppearances true PDF.js rebuilds even ReadOnly text/choice
	// appearances from /V using the /AP/N resources, so those fonts stay whole.
	for _, ft := range []types.Name{"Tx", "Ch"} {
		t.Run("readonly-"+string(ft)+"-with-need-appearances-is-protected", func(t *testing.T) {
			ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldType: ft, fieldFlags: 1, needAppearance: true})
			requireGlyph(t, ctx, ff2Ref, 5)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2Ref, 5)
			requireGlyph(t, ctx, ff2Ref, 1)
		})
	}
	t.Run("button-field-with-need-appearances-is-subset", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldType: "Btn", needAppearance: true})
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "for a button field even with NeedAppearances")
	})
}

// PDF.js normalizes a negative /Ff to 0 before testing ReadOnly, so a text
// field whose inherited /Ff is -1 stays editable and its /AP/N font must keep
// every glyph; the positive ReadOnly control still subsets.
func TestSubsetProtectsWidgetAppearanceWithNegativeFieldFlags(t *testing.T) {
	t.Run("negative-field-flags-is-protected", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldType: "Tx", fieldFlags: -1})
		requireGlyph(t, ctx, ff2Ref, 5)
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 5)
		requireGlyph(t, ctx, ff2Ref, 1)
	})
	t.Run("readonly-field-flags-control-is-subset", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, fieldType: "Tx", fieldFlags: 1})
		requireGlyph(t, ctx, ff2Ref, 5)
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "for a ReadOnly text field")
	})
}

// A widget may declare /Subtype through an indirect reference ("/Subtype 7 0 R"
// with "7 0 obj /Widget"). PDF.js dereferences it and still treats the
// annotation as an editable text widget, so its /AP/N font must stay whole
// exactly like the direct /Subtype /Widget control.
func TestSubsetProtectsEditableWidgetWithIndirectSubtype(t *testing.T) {
	for _, tc := range []struct {
		name     string
		indirect bool
	}{{"direct-subtype", false}, {"indirect-subtype", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, indirectSubtype: tc.indirect})
			requireGlyph(t, ctx, ff2Ref, 5)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2Ref, 5)
			requireGlyph(t, ctx, ff2Ref, 1)
		})
	}
	t.Run("indirect-subtype-readonly-control-is-subset", func(t *testing.T) {
		ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, indirectSubtype: true, fieldFlags: 1})
		subsetEmbeddedFonts(ctx)
		requireGlyph(t, ctx, ff2Ref, 1)
		requireGlyphSubsetAway(t, ctx, ff2Ref, 5, "for a ReadOnly text field with an indirect /Subtype")
	})
}

func TestSubsetProtectsAppearanceFontWithDeepInheritedFieldType(t *testing.T) {
	// The widget is distance 1 from its immediate parent, so n intermediate
	// fields put the /FT-bearing field at distance n+1 (63 → 64, 64 → 65).
	for _, intermediate := range []int{62, 63, 64} {
		t.Run(fmt.Sprintf("parent-distance-%d", intermediate+1), func(t *testing.T) {
			ctx, ff2Ref := buildAppearanceFieldFixture(t, appearanceFieldFixture{asWidget: true, intermediate: intermediate})
			requireGlyph(t, ctx, ff2Ref, 5)
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2Ref, 5)
			requireGlyph(t, ctx, ff2Ref, 1)
		})
	}
}

// TestSubsetScansIndirectResourceKinds stores the kind entries of a Form, a
// tiling pattern and a Type3 font as indirect objects. Viewers resolve those
// references, so the glyphs drawn only inside each must survive subsetting;
// a kind that cannot be resolved protects the fonts it might reach.
func TestSubsetScansIndirectResourceKinds(t *testing.T) {
	type kindMode int
	const (
		direct kindMode = iota
		indirect
		unresolvable
	)
	kindValue := func(t *testing.T, ctx *model.Context, mode kindMode, v types.Object) types.Object {
		t.Helper()
		switch mode {
		case indirect:
			ref, err := ctx.IndRefForNewObject(v)
			if err != nil {
				t.Fatal(err)
			}
			return *ref
		case unresolvable:
			return *types.NewIndirectRef(99999, 0)
		}
		return v
	}
	modes := []struct {
		name string
		mode kindMode
	}{{"direct", direct}, {"indirect", indirect}, {"unresolvable", unresolvable}}

	for _, m := range modes {
		t.Run("form/"+m.name, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			ff2 := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 18))
			f1 := addTestType0WithFF2(t, ctx, "IndirectFormFont", "Identity-H", ff2)
			form := testFontStream(t, ctx, types.Dict{
				"Type":     types.Name("XObject"),
				"Subtype":  kindValue(t, ctx, m.mode, types.Name("Form")),
				"FormType": types.Integer(1),
				"BBox":     types.NewIntegerArray(0, 0, 100, 100),
			}, "BT <0009> Tj ET")
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			page["Resources"] = types.Dict{"Font": types.Dict{"F1": f1}, "XObject": types.Dict{"X": form}}
			page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F1 12 Tf <0005> Tj ET /X Do")
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2, 5)
			requireGlyph(t, ctx, ff2, 9)
			if m.mode != unresolvable {
				requireGlyphSubsetAway(t, ctx, ff2, 20, "when the Form kind is "+m.name)
			}
		})

		t.Run("pattern/"+m.name, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			ff2 := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 15))
			f1 := addTestType0WithFF2(t, ctx, "IndirectPatternFont", "Identity-H", ff2)
			pat := testFontStream(t, ctx, types.Dict{
				"Type":        types.Name("Pattern"),
				"PatternType": kindValue(t, ctx, m.mode, types.Integer(1)),
				"PaintType":   types.Integer(1),
				"TilingType":  types.Integer(1),
				"BBox":        types.NewIntegerArray(0, 0, 50, 50),
				"XStep":       types.Integer(50),
				"YStep":       types.Integer(50),
				"Resources":   types.Dict{"Font": types.Dict{"F1": f1}},
			}, "BT /F1 10 Tf <0005> Tj ET")
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			page["Resources"] = types.Dict{"Font": types.Dict{"F1": f1}, "Pattern": types.Dict{"P1": pat}}
			page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F1 12 Tf <0001> Tj ET /Pattern cs /P1 scn 0 0 50 50 re f")
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2, 1)
			requireGlyph(t, ctx, ff2, 5)
			if m.mode != unresolvable {
				requireGlyphSubsetAway(t, ctx, ff2, 20, "when the pattern kind is "+m.name)
			}
		})

		t.Run("type3/"+m.name, func(t *testing.T) {
			ctx := makeTestFontPDFContext(t)
			ff2 := addTestFF2(t, ctx, buildSyntheticTrueTypeFont(260, 31))
			fonts := types.Dict{"F": addTestType0WithFF2(t, ctx, "IndirectType3Inner", "Identity-H", ff2)}
			glyph := testFontStream(t, ctx, types.Dict{}, "600 0 d0 BT /F 12 Tf <0009> Tj ET")
			t3Ref, err := ctx.IndRefForNewObject(types.Dict{
				"Type":       types.Name("Font"),
				"Subtype":    kindValue(t, ctx, m.mode, types.Name("Type3")),
				"FontBBox":   types.NewIntegerArray(0, 0, 1000, 1000),
				"FontMatrix": types.Array{types.Float(0.001), types.Integer(0), types.Integer(0), types.Float(0.001), types.Integer(0), types.Integer(0)},
				"CharProcs":  types.Dict{"A": glyph},
				"Encoding":   types.Dict{"Type": types.Name("Encoding"), "Differences": types.Array{types.Integer(65), types.Name("A")}},
				"FirstChar":  types.Integer(65),
				"LastChar":   types.Integer(65),
				"Widths":     types.Array{types.Integer(600)},
				"Resources":  types.Dict{"Font": fonts},
			})
			if err != nil {
				t.Fatal(err)
			}
			page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
			page["Resources"] = types.Dict{"Font": fonts, "ExtGState": types.Dict{"S": types.Dict{"Font": types.Array{*t3Ref, types.Integer(12)}}}}
			page["Contents"] = testFontStream(t, ctx, types.Dict{}, "BT /F 12 Tf <0005> Tj /S gs (A) Tj ET")
			subsetEmbeddedFonts(ctx)
			requireGlyph(t, ctx, ff2, 5)
			requireGlyph(t, ctx, ff2, 9)
			if m.mode != unresolvable {
				requireGlyphSubsetAway(t, ctx, ff2, 20, "when the Type3 kind is "+m.name)
			}
		})
	}
}

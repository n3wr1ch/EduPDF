package pdfcomp

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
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
			state := uint32(g*747796405 + 2891336453) ^ seed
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

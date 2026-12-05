package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

func compressZlibTest(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func putS15Fixed16(dst []byte, v float64) {
	binary.BigEndian.PutUint32(dst, uint32(int32(math.Round(v*65536.0))))
}

func makeValidSRGBICCProfile(desc string) []byte {
	type iccTag struct {
		sig  string
		data []byte
	}
	makeXYZ := func(x, y, z float64) []byte {
		b := make([]byte, 20)
		copy(b[0:4], "XYZ ")
		putS15Fixed16(b[8:12], x)
		putS15Fixed16(b[12:16], y)
		putS15Fixed16(b[16:20], z)
		return b
	}
	para := make([]byte, 32)
	copy(para[0:4], "para")
	binary.BigEndian.PutUint16(para[8:10], 3)
	putS15Fixed16(para[12:16], 2.4)
	putS15Fixed16(para[16:20], 0.947867)
	putS15Fixed16(para[20:24], 0.052133)
	putS15Fixed16(para[24:28], 0.077399)
	putS15Fixed16(para[28:32], 0.04045)

	descTag := make([]byte, 12+len(desc)+1)
	copy(descTag[0:4], "desc")
	binary.BigEndian.PutUint32(descTag[8:12], uint32(len(desc)+1))
	copy(descTag[12:], desc)

	tags := []iccTag{
		{sig: "desc", data: descTag},
		{sig: "rXYZ", data: makeXYZ(0.4361, 0.2225, 0.0139)},
		{sig: "gXYZ", data: makeXYZ(0.3851, 0.7169, 0.0971)},
		{sig: "bXYZ", data: makeXYZ(0.1431, 0.0606, 0.7141)},
		{sig: "rTRC", data: para},
		{sig: "gTRC", data: para},
		{sig: "bTRC", data: para},
	}

	headerAndDir := 132 + len(tags)*12
	total := headerAndDir
	for _, tg := range tags {
		total += (len(tg.data) + 3) &^ 3
	}
	buf := make([]byte, total)
	binary.BigEndian.PutUint32(buf[0:4], uint32(total))
	copy(buf[12:16], "mntr")
	copy(buf[16:20], "RGB ")
	copy(buf[20:24], "XYZ ")
	copy(buf[36:40], "acsp")
	putS15Fixed16(buf[68:72], 0.9642)
	putS15Fixed16(buf[72:76], 1.0000)
	putS15Fixed16(buf[76:80], 0.8249)
	binary.BigEndian.PutUint32(buf[128:132], uint32(len(tags)))

	cur := headerAndDir
	for i, tg := range tags {
		rec := buf[132+i*12 : 132+(i+1)*12]
		copy(rec[0:4], tg.sig)
		binary.BigEndian.PutUint32(rec[4:8], uint32(cur))
		binary.BigEndian.PutUint32(rec[8:12], uint32(len(tg.data)))
		copy(buf[cur:], tg.data)
		cur += (len(tg.data) + 3) &^ 3
	}
	return buf
}

func makeCustomPrimariesSRGBNamedProfile(desc string) []byte {
	// Valid ICC structure carrying "sRGB" in description, but Adobe RGB-like primaries.
	icc := makeValidSRGBICCProfile(desc)
	tagCount := int(binary.BigEndian.Uint32(icc[128:132]))
	for i := range tagCount {
		rec := icc[132+i*12 : 132+(i+1)*12]
		if string(rec[0:4]) == "gXYZ" {
			off := int(binary.BigEndian.Uint32(rec[4:8]))
			putS15Fixed16(icc[off+8:off+12], 0.2053)
			putS15Fixed16(icc[off+12:off+16], 0.6257)
			putS15Fixed16(icc[off+16:off+20], 0.0609)
		}
	}
	return icc
}

func makeMinimalICCProfile(deviceClass, colorSpace, pcs, desc string) []byte {
	buf := make([]byte, 256)
	copy(buf[12:16], deviceClass)
	copy(buf[16:20], colorSpace)
	copy(buf[20:24], pcs)
	copy(buf[36:40], "acsp")
	copy(buf[128:], desc)
	return buf
}

func TestStructuralPruneNormalizeAndFlate(t *testing.T) {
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

	// Catalog PieceInfo (strip) vs Metadata (keep).
	ctx.RootDict.Update("PieceInfo", types.Dict{"HWP": types.Dict{"Private": types.StringLiteral("junk")}})
	catMeta := types.StreamDict{Dict: types.Dict{"Type": types.Name("Metadata"), "Subtype": types.Name("XML")}}
	setEncodedStream(&catMeta, compressZlibTest(t, bytes.Repeat([]byte("<x/>"), 1500)), "FlateDecode", nil)
	catMetaRef, err := ctx.IndRefForNewObject(catMeta)
	if err != nil {
		t.Fatal(err)
	}
	ctx.RootDict.Update("Metadata", *catMetaRef)

	// Duplicate CMYK ICC profiles -> should deduplicate without normalizing to DeviceRGB.
	cmykBytes := compressZlibTest(t, makeMinimalICCProfile("prtr", "CMYK", "Lab ", "CMYK-Profile"))
	icc1 := types.StreamDict{Dict: types.Dict{"N": types.Integer(4)}}
	setEncodedStream(&icc1, cmykBytes, "FlateDecode", nil)
	icc1Ref, err := ctx.IndRefForNewObject(icc1)
	if err != nil {
		t.Fatal(err)
	}
	icc2 := types.StreamDict{Dict: types.Dict{"N": types.Integer(4)}}
	setEncodedStream(&icc2, cmykBytes, "FlateDecode", nil)
	icc2Ref, err := ctx.IndRefForNewObject(icc2)
	if err != nil {
		t.Fatal(err)
	}

	// Standard sRGB ICC -> should normalize to DeviceRGB.
	srgbBytes := compressZlibTest(t, makeValidSRGBICCProfile("sRGB IEC61966-2.1"))
	srgbStream := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
	setEncodedStream(&srgbStream, srgbBytes, "FlateDecode", nil)
	srgbRef, err := ctx.IndRefForNewObject(srgbStream)
	if err != nil {
		t.Fatal(err)
	}

	// Oversized image Metadata (strip) + sRGB ColorSpace.
	imgMeta := types.StreamDict{Dict: types.Dict{"Type": types.Name("Metadata"), "Subtype": types.Name("XML")}}
	setEncodedStream(&imgMeta, bytes.Repeat([]byte("M"), maxImageMetadataBytes+100), "FlateDecode", nil)
	imgMetaRef, err := ctx.IndRefForNewObject(imgMeta)
	if err != nil {
		t.Fatal(err)
	}

	img1 := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(10), "Height": types.Integer(10),
		"BitsPerComponent": types.Integer(8),
		"ColorSpace":       types.Array{types.Name("ICCBased"), *srgbRef},
		"Metadata":         *imgMetaRef,
	}}
	setEncodedStream(&img1, compressZlibTest(t, bytes.Repeat([]byte{0x42}, 300)), "FlateDecode", nil)
	img1Ref, err := ctx.IndRefForNewObject(img1)
	if err != nil {
		t.Fatal(err)
	}

	img2 := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(10), "Height": types.Integer(10),
		"BitsPerComponent": types.Integer(8),
		"ColorSpace":       types.Array{types.Name("ICCBased"), *icc2Ref},
	}}
	setEncodedStream(&img2, compressZlibTest(t, bytes.Repeat([]byte{0x11}, 400)), "FlateDecode", nil)
	img2Ref, err := ctx.IndRefForNewObject(img2)
	if err != nil {
		t.Fatal(err)
	}

	// Uncompressed large content stream (should be Flate-compressed).
	uncompressedContent := bytes.Repeat([]byte("q 1 0 0 1 0 0 cm /Im1 Do Q\n"), 200)
	contentLen := int64(len(uncompressedContent))
	contentSD := types.StreamDict{
		Dict:         types.Dict{"Length": types.Integer(contentLen)},
		Raw:          uncompressedContent,
		StreamLength: &contentLen,
	}
	contentRef, err := ctx.IndRefForNewObject(contentSD)
	if err != nil {
		t.Fatal(err)
	}

	// Form XObject with PieceInfo and ColorSpace resource using icc1Ref.
	formSD := types.StreamDict{Dict: types.Dict{
		"Type":      types.Name("XObject"),
		"Subtype":   types.Name("Form"),
		"FormType":  types.Integer(1),
		"BBox":      types.NewIntegerArray(0, 0, 100, 100),
		"PieceInfo": types.Dict{"AI": types.Integer(1)},
		"Resources": types.Dict{"ColorSpace": types.Dict{"CS0": types.Array{types.Name("ICCBased"), *icc1Ref}}},
	}}
	setEncodedStream(&formSD, compressZlibTest(t, []byte("q Q")), "FlateDecode", nil)
	formRef, err := ctx.IndRefForNewObject(formSD)
	if err != nil {
		t.Fatal(err)
	}

	thumb := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(4), "Height": types.Integer(4),
		"BitsPerComponent": types.Integer(8), "ColorSpace": types.Name("DeviceGray"),
	}}
	setEncodedStream(&thumb, make([]byte, 16), "FlateDecode", nil)
	thumbRef, err := ctx.IndRefForNewObject(thumb)
	if err != nil {
		t.Fatal(err)
	}

	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	pageDict.Update("PieceInfo", types.Dict{"HWP": types.Integer(1)})
	pageDict.Update("Thumb", *thumbRef)
	pageDict.Update("Contents", *contentRef)
	pageDict.Update("Resources", types.Dict{
		"XObject": types.Dict{
			"Im1": *img1Ref,
			"Im2": *img2Ref,
			"Fm1": *formRef,
		},
	})

	pruneAndNormalizePDF(ctx, nil)
	if err := api.OptimizeContext(context.Background(), ctx); err != nil {
		t.Fatal(err)
	}

	if ctx.RootDict.HasEntry("PieceInfo") {
		t.Fatal("Catalog /PieceInfo was not stripped")
	}
	if !ctx.RootDict.HasEntry("Metadata") {
		t.Fatal("Catalog /Metadata should be preserved")
	}
	if pageDict.HasEntry("PieceInfo") || pageDict.HasEntry("Thumb") {
		t.Fatal("Page /PieceInfo or /Thumb was not stripped")
	}

	gotImg1, _, _ := ctx.DereferenceStreamDict(*img1Ref)
	if gotImg1.HasEntry("Metadata") {
		t.Fatal("Oversized image /Metadata was not stripped")
	}
	if cs, ok := gotImg1.Dict["ColorSpace"].(types.Name); !ok || cs != "DeviceRGB" {
		t.Fatalf("sRGB image ColorSpace = %#v, want DeviceRGB", gotImg1.Dict["ColorSpace"])
	}

	gotForm, _, _ := ctx.DereferenceStreamDict(*formRef)
	if gotForm.HasEntry("PieceInfo") {
		t.Fatal("Form /PieceInfo was not stripped")
	}
	formCS := gotForm.Dict["Resources"].(types.Dict)["ColorSpace"].(types.Dict)["CS0"].(types.Array)
	gotImg2, _, _ := ctx.DereferenceStreamDict(*img2Ref)
	csArr2, ok := gotImg2.Dict["ColorSpace"].(types.Array)
	if !ok || len(csArr2) < 2 {
		t.Fatalf("CMYK image ColorSpace unexpected: %#v", gotImg2.Dict["ColorSpace"])
	}
	ref1, ok1 := formCS[1].(types.IndirectRef)
	ref2, ok2 := csArr2[1].(types.IndirectRef)
	if !ok1 || !ok2 || ref1.ObjectNumber != ref2.ObjectNumber {
		t.Fatalf("CMYK ICC was not deduplicated: form=%#v, img2=%#v", formCS[1], csArr2[1])
	}

	gotContent, _, _ := ctx.DereferenceStreamDict(*contentRef)
	if len(gotContent.Raw) >= len(uncompressedContent) {
		t.Fatalf("content stream was not compressed: got %d >= %d", len(gotContent.Raw), len(uncompressedContent))
	}
	zr, err := zlib.NewReader(bytes.NewReader(gotContent.Raw))
	if err != nil {
		t.Fatalf("recompressed content stream invalid zlib: %v", err)
	}
	_ = zr.Close()

	var out bytes.Buffer
	if err := api.WriteContext(context.Background(), ctx, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := readPDFContextBytes(out.Bytes()); err != nil {
		t.Fatalf("output PDF failed ReadAndValidate: %v", err)
	}
}

func TestNormalizeDoesNotIdentifySRGBFromDescription(t *testing.T) {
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

	customICC := compressZlibTest(t, makeCustomPrimariesSRGBNamedProfile("Wide Gamut sRGB-compatible"))
	iccStream := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
	setEncodedStream(&iccStream, customICC, "FlateDecode", nil)
	iccRef, err := ctx.IndRefForNewObject(iccStream)
	if err != nil {
		t.Fatal(err)
	}

	img := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(10), "Height": types.Integer(10),
		"BitsPerComponent": types.Integer(8),
		"ColorSpace":       types.Array{types.Name("ICCBased"), *iccRef},
	}}
	setEncodedStream(&img, compressZlibTest(t, bytes.Repeat([]byte{0x42}, 300)), "FlateDecode", nil)
	imgRef, err := ctx.IndRefForNewObject(img)
	if err != nil {
		t.Fatal(err)
	}

	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	pageDict.Update("Resources", types.Dict{"XObject": types.Dict{"Im1": *imgRef}})

	pruneAndNormalizePDF(ctx, nil)

	gotImg, _, _ := ctx.DereferenceStreamDict(*imgRef)
	csArr, ok := gotImg.Dict["ColorSpace"].(types.Array)
	if !ok || len(csArr) < 2 {
		t.Fatalf("expected custom primaries ICCBased ColorSpace preserved, got %#v", gotImg.Dict["ColorSpace"])
	}
	gotRef, ok := csArr[1].(types.IndirectRef)
	if !ok || gotRef.ObjectNumber != iccRef.ObjectNumber {
		t.Fatalf("expected original ICC ref %v, got %#v", iccRef, csArr[1])
	}
}

func TestNormalizePreservesDefaultRGB(t *testing.T) {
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

	srgbBytes := compressZlibTest(t, makeValidSRGBICCProfile("sRGB IEC61966-2.1"))
	iccStream := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
	setEncodedStream(&iccStream, srgbBytes, "FlateDecode", nil)
	iccRef, err := ctx.IndRefForNewObject(iccStream)
	if err != nil {
		t.Fatal(err)
	}

	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	pageDict.Update("Resources", types.Dict{
		"ColorSpace": types.Dict{
			"DefaultRGB": types.Array{types.Name("ICCBased"), *iccRef},
		},
	})

	pruneAndNormalizePDF(ctx, nil)

	resDict := pageDict["Resources"].(types.Dict)
	csDict := resDict["ColorSpace"].(types.Dict)
	defArr, ok := csDict["DefaultRGB"].(types.Array)
	if !ok || len(defArr) < 2 {
		t.Fatalf("DefaultRGB must stay CIE-based ICCBased array, got %#v", csDict["DefaultRGB"])
	}
}

func TestICCDedupPreservesDistinctComponentRanges(t *testing.T) {
	checkDistinctICCRanges(t, 1, 0.5)
}

func TestICCDedupDoesNotRoundDistinctRangesIntoSameKey(t *testing.T) {
	checkDistinctICCRanges(t, 0.5000001, 0.5000002)
}

func checkDistinctICCRanges(t *testing.T, upper1, upper2 float64) {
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

	profBytes := compressZlibTest(t, makeCustomPrimariesSRGBNamedProfile("Custom-Range"))
	icc1 := types.StreamDict{Dict: types.Dict{
		"N":     types.Integer(3),
		"Range": types.NewNumberArray(0, upper1, 0, 1, 0, 1),
	}}
	setEncodedStream(&icc1, profBytes, "FlateDecode", nil)
	icc1Ref, err := ctx.IndRefForNewObject(icc1)
	if err != nil {
		t.Fatal(err)
	}

	icc2 := types.StreamDict{Dict: types.Dict{
		"N":     types.Integer(3),
		"Range": types.NewNumberArray(0, upper2, 0, 1, 0, 1),
	}}
	setEncodedStream(&icc2, profBytes, "FlateDecode", nil)
	icc2Ref, err := ctx.IndRefForNewObject(icc2)
	if err != nil {
		t.Fatal(err)
	}

	img1 := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(10), "Height": types.Integer(10),
		"BitsPerComponent": types.Integer(8),
		"ColorSpace":       types.Array{types.Name("ICCBased"), *icc1Ref},
	}}
	setEncodedStream(&img1, compressZlibTest(t, bytes.Repeat([]byte{0x11}, 300)), "FlateDecode", nil)
	img1Ref, err := ctx.IndRefForNewObject(img1)
	if err != nil {
		t.Fatal(err)
	}

	img2 := types.StreamDict{Dict: types.Dict{
		"Type": types.Name("XObject"), "Subtype": types.Name("Image"),
		"Width": types.Integer(10), "Height": types.Integer(10),
		"BitsPerComponent": types.Integer(8),
		"ColorSpace":       types.Array{types.Name("ICCBased"), *icc2Ref},
	}}
	setEncodedStream(&img2, compressZlibTest(t, bytes.Repeat([]byte{0x22}, 300)), "FlateDecode", nil)
	img2Ref, err := ctx.IndRefForNewObject(img2)
	if err != nil {
		t.Fatal(err)
	}

	pageDict, _, _, err := ctx.PageDict(context.Background(), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	pageDict.Update("Resources", types.Dict{
		"XObject": types.Dict{"Im1": *img1Ref, "Im2": *img2Ref},
	})

	pruneAndNormalizePDF(ctx, nil)

	got1, _, _ := ctx.DereferenceStreamDict(*img1Ref)
	got2, _, _ := ctx.DereferenceStreamDict(*img2Ref)
	r1 := got1.Dict["ColorSpace"].(types.Array)[1].(types.IndirectRef)
	r2 := got2.Dict["ColorSpace"].(types.Array)[1].(types.IndirectRef)
	if r1.ObjectNumber == r2.ObjectNumber {
		t.Fatalf("ICC profiles with distinct /Range merged into same object %d", r1.ObjectNumber)
	}
}

func TestNormalizePreservesExplicitSRGBUnderDifferentDefaultRGB(t *testing.T) {
	ctx := makeTestFontPDFContext(t)
	profile := func(data []byte) types.Array {
		sd := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
		setEncodedStream(&sd, compressZlibTest(t, data), "FlateDecode", nil)
		ref, err := ctx.IndRefForNewObject(sd)
		if err != nil {
			t.Fatal(err)
		}
		return types.Array{types.Name("ICCBased"), *ref}
	}
	explicit := profile(makeValidSRGBICCProfile("sRGB"))
	custom := profile(makeCustomPrimariesSRGBNamedProfile("custom"))
	img := types.StreamDict{Dict: types.Dict{"Subtype": types.Name("Image"), "ColorSpace": explicit}}
	ref, _ := ctx.IndRefForNewObject(img)
	page, _, _, _ := ctx.PageDict(context.Background(), 1, false)
	page["Resources"] = types.Dict{"ColorSpace": types.Dict{"DefaultRGB": custom}, "XObject": types.Dict{"Im": *ref}}
	pruneAndNormalizePDF(ctx, nil)
	got, _, _ := ctx.DereferenceStreamDict(*ref)
	arr, ok := got.Dict["ColorSpace"].(types.Array)
	if !ok || arr[1] != explicit[1] {
		t.Fatalf("explicit ICC changed to %v", got.Dict["ColorSpace"])
	}
}

func TestNormalizePreservesCustomTRCBetweenProbePoints(t *testing.T) {
	data := makeValidSRGBICCProfile("sRGB")
	off := len(data)
	curve := make([]byte, 12+2*101)
	copy(curve, "curv")
	binary.BigEndian.PutUint32(curve[8:], 101)
	for i := 0; i <= 100; i++ {
		binary.BigEndian.PutUint16(curve[12+2*i:], uint16(math.Round(65535*srgbEOTF(float64(i)/100))))
	}
	data = append(data, curve...)
	binary.BigEndian.PutUint32(data, uint32(len(data)))
	for i := 0; i < int(binary.BigEndian.Uint32(data[128:])); i++ {
		rec := data[132+12*i:]
		if string(rec[1:4]) == "TRC" {
			binary.BigEndian.PutUint32(rec[4:], uint32(off))
			binary.BigEndian.PutUint32(rec[8:], uint32(len(curve)))
		}
	}
	if !isStandardSRGBProfile(data) {
		t.Fatal("standard LUT rejected")
	}
	for i := 51; i < 75; i++ {
		copy(data[off+12+2*i:], curve[112:114])
	}
	if isStandardSRGBProfile(data) {
		t.Fatal("custom LUT incorrectly eligible for DeviceRGB")
	}
}

func TestNormalizePreservesParametricProfileWithDifferentRedEndpoint(t *testing.T) {
	data := makeValidSRGBICCProfile("sRGB")
	for i := range int(binary.BigEndian.Uint32(data[128:])) {
		rec := data[132+12*i:]
		if string(rec[:4]) == "rTRC" {
			tag := data[binary.BigEndian.Uint32(rec[4:]):]
			putS15Fixed16(tag[16:], 0.929)
			if endpoint := math.Pow(readICCS15Fixed16(tag[16:])+readICCS15Fixed16(tag[20:]), readICCS15Fixed16(tag[12:])); math.Abs(1-endpoint) < 0.04 {
				t.Fatalf("unexpected fixture endpoint %g", endpoint)
			}
		}
	}
	ctx := makeTestFontPDFContext(t)
	profile := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
	setEncodedStream(&profile, compressZlibTest(t, data), "FlateDecode", nil)
	ref, err := ctx.IndRefForNewObject(profile)
	if err != nil {
		t.Fatal(err)
	}
	img := types.StreamDict{Dict: types.Dict{"Subtype": types.Name("Image"), "ColorSpace": types.Array{types.Name("ICCBased"), *ref}}}
	imgRef, err := ctx.IndRefForNewObject(img)
	if err != nil {
		t.Fatal(err)
	}
	pruneAndNormalizePDF(ctx, nil)
	got, _, _ := ctx.DereferenceStreamDict(*imgRef)
	if arr, ok := got.Dict["ColorSpace"].(types.Array); !ok || arr[1] != *ref {
		t.Fatalf("ICC reference changed to %v", got.Dict["ColorSpace"])
	}
}

func TestNormalizePreservesSampledProfileWithClippedShadows(t *testing.T) {
	data := makeValidSRGBICCProfile("sRGB")
	off := len(data)
	curve := make([]byte, 12+2*101)
	copy(curve, "curv")
	binary.BigEndian.PutUint32(curve[8:], 101)
	for i := 0; i <= 100; i++ {
		v := math.Max(0, (srgbEOTF(float64(i)/100)-0.015)/0.985)
		binary.BigEndian.PutUint16(curve[12+2*i:], uint16(math.Round(65535*v)))
	}
	if got := binary.BigEndian.Uint16(curve[12+2*10:]); got != 0 {
		t.Fatalf("fixture input 0.10 = %d, want clipped 0", got)
	}
	if got := binary.BigEndian.Uint16(curve[12+2*100:]); got != 65535 {
		t.Fatalf("fixture input 1.0 = %d, want 65535", got)
	}
	data = append(data, curve...)
	binary.BigEndian.PutUint32(data, uint32(len(data)))
	for i := 0; i < int(binary.BigEndian.Uint32(data[128:])); i++ {
		rec := data[132+12*i:]
		if string(rec[1:4]) == "TRC" {
			binary.BigEndian.PutUint32(rec[4:], uint32(off))
			binary.BigEndian.PutUint32(rec[8:], uint32(len(curve)))
		}
	}
	ctx := makeTestFontPDFContext(t)
	profile := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
	setEncodedStream(&profile, compressZlibTest(t, data), "FlateDecode", nil)
	ref, err := ctx.IndRefForNewObject(profile)
	if err != nil {
		t.Fatal(err)
	}
	img := types.StreamDict{Dict: types.Dict{"Subtype": types.Name("Image"), "ColorSpace": types.Array{types.Name("ICCBased"), *ref}}}
	imgRef, err := ctx.IndRefForNewObject(img)
	if err != nil {
		t.Fatal(err)
	}
	pruneAndNormalizePDF(ctx, nil)
	got, _, _ := ctx.DereferenceStreamDict(*imgRef)
	if arr, ok := got.Dict["ColorSpace"].(types.Array); !ok || len(arr) < 2 || arr[1] != *ref {
		t.Fatalf("ICC reference changed to %v", got.Dict["ColorSpace"])
	}
}

func TestNormalizePreservesCustomRedPrimaryWithSameWhitePoint(t *testing.T) {
	setXYZZ := func(data []byte, sig string, z float64) {
		for i := range int(binary.BigEndian.Uint32(data[128:])) {
			rec := data[132+12*i:]
			if string(rec[:4]) == sig {
				putS15Fixed16(data[binary.BigEndian.Uint32(rec[4:])+16:], z)
				return
			}
		}
		t.Fatalf("missing %s tag", sig)
	}
	for _, custom := range []bool{false, true} {
		name := "standard sRGB control"
		if custom {
			name = "red primary Z 0.0139 to 0.0009"
		}
		t.Run(name, func(t *testing.T) {
			data := makeValidSRGBICCProfile("sRGB")
			if custom {
				// Moving Z from red to green keeps the white point sum (0.8251)
				// and all three TRCs, but pure red loses 0.013 of its Z.
				setXYZZ(data, "rXYZ", 0.0009)
				setXYZZ(data, "gXYZ", 0.1101)
			}
			ctx := makeTestFontPDFContext(t)
			profile := types.StreamDict{Dict: types.Dict{"N": types.Integer(3)}}
			setEncodedStream(&profile, compressZlibTest(t, data), "FlateDecode", nil)
			ref, err := ctx.IndRefForNewObject(profile)
			if err != nil {
				t.Fatal(err)
			}
			img := types.StreamDict{Dict: types.Dict{"Subtype": types.Name("Image"), "ColorSpace": types.Array{types.Name("ICCBased"), *ref}}}
			imgRef, err := ctx.IndRefForNewObject(img)
			if err != nil {
				t.Fatal(err)
			}
			pruneAndNormalizePDF(ctx, nil)
			got, _, _ := ctx.DereferenceStreamDict(*imgRef)
			if custom {
				if arr, ok := got.Dict["ColorSpace"].(types.Array); !ok || len(arr) != 2 || arr[1] != *ref {
					t.Fatalf("custom primary ICC reference changed to %v", got.Dict["ColorSpace"])
				}
			} else if cs, ok := got.Dict["ColorSpace"].(types.Name); !ok || cs != "DeviceRGB" {
				t.Fatalf("standard sRGB ColorSpace = %v, want DeviceRGB", got.Dict["ColorSpace"])
			}
		})
	}
}

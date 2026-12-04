package pdfcomp

import (
	"bytes"
	"compress/zlib"
	"context"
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

func makeMinimalICCProfile(deviceClass, colorSpace, pcs, desc string) []byte {
	buf := make([]byte, 256)
	copy(buf[12:16], deviceClass)
	copy(buf[16:20], colorSpace)
	copy(buf[20:24], pcs)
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
	srgbBytes := compressZlibTest(t, makeMinimalICCProfile("mntr", "RGB ", "XYZ ", "sRGB IEC61966-2.1"))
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

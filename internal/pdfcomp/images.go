package pdfcomp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

const maxImagePixels = 100_000_000

func exceedsPixelLimit(w, h int) bool {
	return h > 0 && w > maxImagePixels/h
}

func pixelLimitError(path string) error {
	return fmt.Errorf("이미지가 %d 픽셀 한도를 초과합니다 (%s)", maxImagePixels, filepath.Base(path))
}

// IsSupportedImageExt reports whether path has a supported image file extension.
func IsSupportedImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".bmp", ".tif", ".tiff", ".gif":
		return true
	default:
		return false
	}
}

// IsSupportedInputFile reports whether path is a supported PDF or image file.
func IsSupportedInputFile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".pdf") || IsSupportedImageExt(path)
}

func isJPEGExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".jpg" || ext == ".jpeg"
}

func hasJPEGMagic(b []byte) bool {
	return len(b) >= 2 && b[0] == 0xff && b[1] == 0xd8
}

// Decode JPEGs with the standard library regardless of image.RegisterFormat order.
func decodeImageConfigAny(r io.Reader) (image.Config, error) {
	var magic [2]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return image.Config{}, err
	}
	if seeker, ok := r.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return image.Config{}, err
		}
	} else {
		r = io.MultiReader(bytes.NewReader(magic[:]), r)
	}
	if hasJPEGMagic(magic[:]) {
		return jpeg.DecodeConfig(r)
	}
	cfg, _, err := image.DecodeConfig(r)
	return cfg, err
}

func decodeImageConfigBytes(raw []byte) (image.Config, error) {
	return decodeImageConfigAny(bytes.NewReader(raw))
}

func decodeImageBytes(raw []byte) (image.Image, error) {
	if !hasJPEGMagic(raw) {
		img, _, err := image.Decode(bytes.NewReader(raw))
		return img, err
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	transform, hasAdobe := effectiveAdobeColorTransform(raw)
	if !hasAdobe {
		return img, nil
	}
	// JFIF or component IDs can make Go assign the wrong color space to
	// the three decoded planes. Adobe specifies how to interpret them.
	switch src := img.(type) {
	case *image.YCbCr:
		if transform == 0 {
			return ycbcrPlanesAsRGBA(src), nil
		}
	case *image.RGBA:
		if transform != 0 {
			return rgbaPlanesAsYCbCr(src), nil
		}
	}
	return img, nil
}

func effectiveAdobeColorTransform(data []byte) (byte, bool) {
	preTransform, hasPreAdobe, lastTransform, hasPostAdobe := scanJPEGAdobeAPP14(data)
	if hasPreAdobe {
		return preTransform, true
	}
	return lastTransform, hasPostAdobe
}

func ycbcrPlanesAsRGBA(src *image.YCbCr) *image.RGBA {
	bounds := src.Bounds()
	dst := image.NewRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			yi, ci := src.YOffset(x, y), src.COffset(x, y)
			dst.SetRGBA(x, y, color.RGBA{R: src.Y[yi], G: src.Cb[ci], B: src.Cr[ci], A: 255})
		}
	}
	return dst
}

func rgbaPlanesAsYCbCr(src *image.RGBA) *image.RGBA {
	bounds := src.Bounds()
	dst := image.NewRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			p := src.RGBAAt(x, y)
			r, g, b := color.YCbCrToRGB(p.R, p.G, p.B)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return dst
}

// walkJPEGHeader visits the segments after SOI through the first SOS. start
// points to the marker's final FF prefix and end is the first byte after the
// segment. False indicates a malformed header or a visitor that stopped early.
func walkJPEGHeader(raw []byte, visit func(marker byte, payload []byte, start, end int) bool) bool {
	if !hasJPEGMagic(raw) {
		return false
	}
	for pos := 2; pos < len(raw); {
		if raw[pos] != 0xff {
			return false
		}
		for pos < len(raw) && raw[pos] == 0xff {
			pos++
		}
		if pos == len(raw) {
			return false
		}
		start := pos - 1
		marker := raw[pos]
		pos++
		switch {
		case marker == 0 || marker == 0xd8 || marker == 0xd9:
			return false
		case marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7):
			if !visit(marker, nil, start, pos) {
				return false
			}
			continue
		}
		if len(raw)-pos < 2 {
			return false
		}
		length := int(binary.BigEndian.Uint16(raw[pos:]))
		if length < 2 || length > len(raw)-pos {
			return false
		}
		end := pos + length
		if !visit(marker, raw[pos+2:end], start, end) {
			return false
		}
		if marker == 0xda {
			return true
		}
		pos = end
	}
	return false
}

type jpegPDFPage struct {
	data []byte
	cfg  image.Config
	dim  types.Dim
}

type embeddedJPEG struct {
	cfg  image.Config
	data []byte
	ref  *types.IndirectRef
}

type jpegImageRefs map[[sha256.Size]byte][]embeddedJPEG

func a4PageDim(w, h int) types.Dim {
	dim := *types.PaperSize["A4"]
	if w > h {
		dim.Width, dim.Height = dim.Height, dim.Width
	}
	return dim
}

func newJPEGPDFPage(data []byte) (jpegPDFPage, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return jpegPDFPage{}, err
	}
	return jpegPDFPage{data: data, cfg: cfg, dim: a4PageDim(cfg.Width, cfg.Height)}, nil
}

// Embed the original DCT bytes. Using pdfcpu's image reader here would dispatch
// JPEG configuration to the first decoder in Go's process-wide image registry.
func (p jpegPDFPage) imageRef(ctx *model.Context, refs jpegImageRefs) (*types.IndirectRef, error) {
	w, h := p.cfg.Width, p.cfg.Height
	limits := ctx.Configuration.Limits
	pixels := int64(w) * int64(h) // JPEG dimensions are at most 65535.
	if w <= 0 || h <= 0 || pixels > limits.MaxImagePixels || pixels > limits.MaxImageBytes/4 || int64(len(p.data)) > limits.MaxStreamBytes {
		return nil, fmt.Errorf("JPEG 이미지가 삽입 한도를 초과합니다 (%d×%d, %d바이트)", w, h, len(p.data))
	}

	var hash [sha256.Size]byte
	if refs != nil {
		hash = sha256.Sum256(p.data)
		for _, existing := range refs[hash] {
			if existing.cfg == p.cfg && bytes.Equal(existing.data, p.data) {
				return existing.ref, nil
			}
		}
	}

	var cs string
	switch p.cfg.ColorModel {
	case color.GrayModel:
		cs = model.DeviceGrayCS
	case color.YCbCrModel, color.RGBAModel:
		cs = model.DeviceRGBCS
	case color.CMYKModel:
		cs = model.DeviceCMYKCS
	default:
		return nil, fmt.Errorf("지원하지 않는 JPEG 색상 모델입니다")
	}
	sd, err := model.CreateDCTImageStreamDict(ctx.XRefTable, p.data, w, h, 8, cs)
	if err != nil {
		return nil, err
	}
	if cs == model.DeviceRGBCS {
		transform, hasAdobe := effectiveAdobeColorTransform(p.data)
		if (hasAdobe && transform == 0) || (!hasAdobe && p.cfg.ColorModel == color.RGBAModel) {
			sd.Dict["DecodeParms"] = types.Dict{"ColorTransform": types.Integer(0)}
		}
	}
	imageRef, err := ctx.IndRefForNewObject(*sd)
	if err != nil {
		return nil, err
	}
	if refs != nil {
		refs[hash] = append(refs[hash], embeddedJPEG{p.cfg, p.data, imageRef})
	}
	return imageRef, nil
}

func (p jpegPDFPage) appendTo(ctx *model.Context, parent *types.IndirectRef, tree types.Dict, scale float64, refs jpegImageRefs) error {
	imageRef, err := p.imageRef(ctx, refs)
	if err != nil {
		return err
	}
	box := types.RectForDim(p.dim.Width, p.dim.Height)
	imageBox := types.RectForDim(float64(p.cfg.Width), float64(p.cfg.Height))
	width, height, _, _, _ := types.BestFitRectIntoRect(imageBox, box, false, true)
	width, height = width*scale, height*scale
	at := model.LowerLeftCorner(box, width, height, types.Center)
	content := fmt.Sprintf("q %.5f 0 0 %.5f %.5f %.5f cm /Im0 Do Q", width, height, at.X, at.Y)
	contentRef, err := ctx.StreamDictIndRef([]byte(content))
	if err != nil {
		return err
	}
	pageRef, err := ctx.IndRefForNewObject(types.Dict{
		"Type":      types.Name("Page"),
		"Parent":    *parent,
		"MediaBox":  box.Array(),
		"Resources": types.Dict{"XObject": types.Dict{"Im0": *imageRef}},
		"Contents":  *contentRef,
	})
	if err != nil {
		return err
	}
	if err := model.AppendPageTree(pageRef, 1, tree); err != nil {
		return err
	}
	ctx.PageCount++
	return nil
}

func openJPEGImportContext(outPath string, dim *types.Dim) (*model.Context, error) {
	// As with ImportImagesFile, an existing destination receives appended pages.
	conf := newRelaxedConfig()
	conf.Cmd = model.IMPORTIMAGES
	f, err := os.Open(outPath)
	if os.IsNotExist(err) {
		return pdfcpu.CreateContextWithXRefTable(conf, dim)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return api.ReadAndValidate(context.Background(), f, conf)
}

func appendJPEGPagesToContext(ctx *model.Context, pages []jpegPDFPage, scale float64) error {
	parent, err := ctx.Pages()
	if err != nil {
		return err
	}
	tree, err := ctx.DereferenceDict(*parent)
	if err != nil {
		return err
	}
	var refs jpegImageRefs
	if len(pages) > 1 {
		refs = make(jpegImageRefs)
	}
	for i, page := range pages {
		if err := page.appendTo(ctx, parent, tree, scale, refs); err != nil {
			return fmt.Errorf("페이지 %d JPEG 삽입 실패: %w", i+1, err)
		}
	}
	return nil
}

func importJPEGPagesToPDF(pages []jpegPDFPage, outPath string, scale float64) error {
	ctx, err := openJPEGImportContext(outPath, &pages[0].dim)
	if err != nil {
		return err
	}
	if err := appendJPEGPagesToContext(ctx, pages, scale); err != nil {
		return err
	}
	return api.WriteContextFile(context.Background(), ctx, outPath)
}

func importJPEGPagesToBytes(pages []jpegPDFPage, scale float64) ([]byte, error) {
	conf := newRelaxedConfig()
	conf.Cmd = model.IMPORTIMAGES
	ctx, err := pdfcpu.CreateContextWithXRefTable(conf, &pages[0].dim)
	if err != nil {
		return nil, err
	}
	if err := appendJPEGPagesToContext(ctx, pages, scale); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := api.WriteContext(context.Background(), ctx, &out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ReadJPEGExifOrientation extracts the EXIF Orientation tag (1..8) from raw JPEG bytes, defaulting to 1.
func ReadJPEGExifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}

	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			pos++
			continue
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++

		// Start of Scan (0xDA) or End of Image (0xD9) marks end of metadata headers.
		if marker == 0xDA || marker == 0xD9 {
			break
		}
		// Standalone markers without payload length.
		if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			break
		}

		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			break
		}

		if marker == 0xE1 && segLen >= 8 {
			payload := data[pos+2 : pos+segLen]
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				if orient := parseTIFFOrientation(payload[6:]); orient >= 1 && orient <= 8 {
					return orient
				}
			}
		}
		pos += segLen
	}

	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}

	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}

	if order.Uint16(tiff[2:4]) != 42 {
		return 1
	}

	ifd0 := int(order.Uint32(tiff[4:8]))
	if ifd0 < 8 || ifd0+2 > len(tiff) {
		return 1
	}

	count := int(order.Uint16(tiff[ifd0 : ifd0+2]))
	for i := 0; i < count; i++ {
		entry := ifd0 + 2 + i*12
		if entry+12 > len(tiff) {
			break
		}
		tag := order.Uint16(tiff[entry : entry+2])
		if tag != 0x0112 {
			continue
		}
		typ := order.Uint16(tiff[entry+2 : entry+4])
		cnt := order.Uint32(tiff[entry+4 : entry+8])
		if typ == 3 && cnt == 1 {
			val := int(order.Uint16(tiff[entry+8 : entry+10]))
			if val >= 1 && val <= 8 {
				return val
			}
		}
	}

	return 1
}

// ApplyExifOrientation transforms img according to EXIF orientation (1..8).
func ApplyExifOrientation(img image.Image, orientation int) image.Image {
	if orientation <= 1 || orientation > 8 {
		return img
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return img
	}

	var dstW, dstH int
	if orientation >= 5 {
		dstW, dstH = h, w
	} else {
		dstW, dstH = w, h
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := 0; dy < dstH; dy++ {
		for dx := 0; dx < dstW; dx++ {
			var sx, sy int
			switch orientation {
			case 2: // Flip horizontal
				sx, sy = w-1-dx, dy
			case 3: // Rotate 180
				sx, sy = w-1-dx, h-1-dy
			case 4: // Flip vertical
				sx, sy = dx, h-1-dy
			case 5: // Transpose
				sx, sy = dy, dx
			case 6: // Rotate 90 CW
				sx, sy = dy, h-1-dx
			case 7: // Transverse
				sx, sy = w-1-dy, h-1-dx
			case 8: // Rotate 270 CW (90 CCW)
				sx, sy = w-1-dy, dx
			}
			dst.Set(dx, dy, img.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst
}

func flattenToWhiteRGBA(img image.Image) *image.RGBA {
	b := img.Bounds()
	dstRect := image.Rect(0, 0, b.Dx(), b.Dy())
	dst := image.NewRGBA(dstRect)
	xdraw.Draw(dst, dstRect, image.NewUniform(color.White), image.Point{}, xdraw.Src)
	xdraw.Draw(dst, dstRect, img, b.Min, xdraw.Over)
	return dst
}

func prepareImageForA4PDF(name string, raw []byte) (prepared []byte, w, h int, err error) {
	base := filepath.Base(name)
	cfg, err := decodeImageConfigBytes(raw)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("이미지 크기를 확인하지 못했습니다 (%s): %w", base, err)
	}
	if exceedsPixelLimit(cfg.Width, cfg.Height) {
		return nil, 0, 0, pixelLimitError(name)
	}
	img, err := decodeImageBytes(raw)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("이미지 형식을 해독하지 못했습니다 (%s): %w", base, err)
	}

	isJPG := isJPEGExt(name)
	orientation := 1
	if isJPG {
		orientation = ReadJPEGExifOrientation(raw)
	}
	_, isCMYK := img.(*image.CMYK)

	oriented := ApplyExifOrientation(img, orientation)
	bounds := oriented.Bounds()
	w, h = bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, 0, 0, fmt.Errorf("올바르지 않은 이미지 크기입니다 (%s)", base)
	}

	prepared = raw
	if !isJPG || orientation != 1 || isCMYK {
		prepared, err = encodeJPEG(flattenToWhiteRGBA(oriented), 92)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("이미지 인코딩 실패 (%s): %w", base, err)
		}
	}
	return prepared, w, h, nil
}

func a4ImportConfig(w, h int) (*pdfcpu.Import, *model.Configuration) {
	dim := a4PageDim(w, h)
	imp := api.DefaultImportConfig()
	imp.PageDim = &dim
	imp.UserDim = true
	imp.Pos = types.Center
	imp.Scale = 0.96
	conf := newRelaxedConfig()
	conf.Cmd = model.IMPORTIMAGES
	return imp, conf
}

// ConvertImageToA4PDF converts an image file into a single A4 portrait/landscape PDF page.
func ConvertImageToA4PDF(imgPath string, outPDFPath string) error {
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		return fmt.Errorf("이미지 파일을 읽지 못했습니다 (%s): %w", filepath.Base(imgPath), err)
	}
	if err := api.ValidateImportImagesOutput([]string{imgPath}, outPDFPath); err != nil {
		return fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(imgPath), err)
	}

	prepared, w, h, err := prepareImageForA4PDF(imgPath, raw)
	if err != nil {
		return err
	}

	if hasJPEGMagic(prepared) {
		var page jpegPDFPage
		page, err = newJPEGPDFPage(prepared)
		if err == nil {
			err = importJPEGPagesToPDF([]jpegPDFPage{page}, outPDFPath, 0.96)
		}
	} else {
		// A non-JPEG stored with a JPEG extension keeps its original lossless import.
		imp, conf := a4ImportConfig(w, h)
		err = api.ImportImagesFile(context.Background(), []string{imgPath}, outPDFPath, imp, conf)
	}
	if err != nil {
		return fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(imgPath), err)
	}
	return nil
}

// ConvertImageBytesToA4PDF converts in-memory image bytes into a single A4 portrait/landscape PDF page.
func ConvertImageBytesToA4PDF(name string, raw []byte) ([]byte, error) {
	prepared, w, h, err := prepareImageForA4PDF(name, raw)
	if err != nil {
		return nil, err
	}
	if hasJPEGMagic(prepared) {
		page, err := newJPEGPDFPage(prepared)
		if err != nil {
			return nil, fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(name), err)
		}
		out, err := importJPEGPagesToBytes([]jpegPDFPage{page}, 0.96)
		if err != nil {
			return nil, fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(name), err)
		}
		return out, nil
	}
	imp, conf := a4ImportConfig(w, h)
	var out bytes.Buffer
	if err := api.ImportImages(context.Background(), nil, &out, []io.Reader{bytes.NewReader(raw)}, imp, conf); err != nil {
		return nil, fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(name), err)
	}
	return out.Bytes(), nil
}

// PrepareInputPDFs converts any image entries in inputPaths to A4 PDFs inside workDir while preserving exact order.
func PrepareInputPDFs(inputPaths []string, workDir string) ([]string, error) {
	resolved := make([]string, len(inputPaths))
	type imgTask struct {
		idx     int
		srcPath string
		outPath string
	}

	var tasks []imgTask
	for i, p := range inputPaths {
		if IsSupportedImageExt(p) {
			outPDF := filepath.Join(workDir, fmt.Sprintf("img_%04d.pdf", i+1))
			resolved[i] = outPDF
			tasks = append(tasks, imgTask{idx: i, srcPath: p, outPath: outPDF})
		} else {
			resolved[i] = p
		}
	}

	if len(tasks) == 0 {
		return resolved, nil
	}
	if len(tasks) == 1 {
		if err := ConvertImageToA4PDF(tasks[0].srcPath, tasks[0].outPath); err != nil {
			return nil, err
		}
		return resolved, nil
	}

	workers := 2
	if len(tasks) < workers {
		workers = len(tasks)
	}

	ch := make(chan imgTask, len(tasks))
	for _, t := range tasks {
		ch <- t
	}
	close(ch)

	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for t := range ch {
				if err := ConvertImageToA4PDF(t.srcPath, t.outPath); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	return resolved, nil
}

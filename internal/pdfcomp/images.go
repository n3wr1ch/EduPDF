package pdfcomp

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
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

// ConvertImageToA4PDF converts an image file into a single A4 portrait/landscape PDF page.
func ConvertImageToA4PDF(imgPath string, outPDFPath string) error {
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		return fmt.Errorf("이미지 파일을 읽지 못했습니다 (%s): %w", filepath.Base(imgPath), err)
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("이미지 크기를 확인하지 못했습니다 (%s): %w", filepath.Base(imgPath), err)
	}
	if exceedsPixelLimit(cfg.Width, cfg.Height) {
		return pixelLimitError(imgPath)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("이미지 형식을 해독하지 못했습니다 (%s): %w", filepath.Base(imgPath), err)
	}

	isJPG := isJPEGExt(imgPath)
	orientation := 1
	if isJPG {
		orientation = ReadJPEGExifOrientation(raw)
	}
	_, isCMYK := img.(*image.CMYK)

	readyImgPath := imgPath
	var tempImgPath string
	defer func() {
		if tempImgPath != "" {
			_ = os.Remove(tempImgPath)
		}
	}()

	oriented := ApplyExifOrientation(img, orientation)
	bounds := oriented.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("올바르지 않은 이미지 크기입니다 (%s)", filepath.Base(imgPath))
	}

	// Reuse original baseline/RGB JPEG directly when no rotation or color flattening is needed.
	if !isJPG || orientation != 1 || isCMYK {
		flattened := flattenToWhiteRGBA(oriented)
		tmpFile, err := os.CreateTemp(filepath.Dir(outPDFPath), "edupdf-img-*.jpg")
		if err != nil {
			return fmt.Errorf("임시 이미지 생성 실패: %w", err)
		}
		tempImgPath = tmpFile.Name()
		encErr := jpeg.Encode(tmpFile, flattened, &jpeg.Options{Quality: 92})
		closeErr := tmpFile.Close()
		if encErr != nil {
			return fmt.Errorf("이미지 인코딩 실패 (%s): %w", filepath.Base(imgPath), encErr)
		}
		if closeErr != nil {
			return fmt.Errorf("임시 이미지 저장 실패: %w", closeErr)
		}
		readyImgPath = tempImgPath
	}

	a4 := types.PaperSize["A4"]
	var pageDim *types.Dim
	if w > h {
		pageDim = &types.Dim{Width: a4.Height, Height: a4.Width}
	} else {
		pageDim = &types.Dim{Width: a4.Width, Height: a4.Height}
	}

	imp := api.DefaultImportConfig()
	imp.PageDim = pageDim
	imp.UserDim = true
	imp.Pos = types.Center
	imp.Scale = 0.96
	imp.ScaleAbs = false
	imp.InpUnit = types.POINTS

	conf := newRelaxedConfig()
	conf.Cmd = model.IMPORTIMAGES

	if err := api.ImportImagesFile(context.Background(), []string{readyImgPath}, outPDFPath, imp, conf); err != nil {
		return fmt.Errorf("이미지 PDF 변환 실패 (%s): %w", filepath.Base(imgPath), err)
	}
	return nil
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

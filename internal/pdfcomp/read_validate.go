package pdfcomp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/fault"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

const maxVersionEscalationAttempts = 8

// readAndValidatePDF reads and validates a PDF, escalating the declared header
// version only when validation fails solely because an element requires a newer
// PDF version (for example, a PDF 1.4 file containing a PDF 1.5 Square BE entry).
func readAndValidatePDF(c context.Context, rs io.ReadSeeker, conf *model.Configuration) (*model.Context, error) {
	if conf == nil {
		conf = newRelaxedConfig()
	}

	var minVersion *model.Version
	for attempt := 0; attempt < maxVersionEscalationAttempts; attempt++ {
		if attempt > 0 {
			if _, err := rs.Seek(0, io.SeekStart); err != nil {
				return nil, fmt.Errorf("read context: seek start: %w", err)
			}
		}

		var (
			ctx *model.Context
			err error
		)
		if minVersion == nil {
			ctx, err = api.ReadAndValidate(c, rs, conf.Clone())
		} else {
			ctx, err = readAndValidateWithMinVersion(c, rs, conf.Clone(), *minVersion)
		}
		if err == nil {
			return ctx, nil
		}

		var versionErr *model.VersionRequirementError
		if !errors.As(err, &versionErr) {
			return nil, err
		}

		nextVersion := versionErr.RequiredVersion
		if nextVersion < model.V10 || nextVersion > model.V20 || nextVersion <= versionErr.ActualVersion {
			return nil, err
		}
		if minVersion != nil && nextVersion <= *minVersion {
			return nil, err
		}
		v := nextVersion
		minVersion = &v
	}

	return nil, fmt.Errorf("read context: exceeded version escalation attempts")
}

func readAndValidateWithMinVersion(c context.Context, rs io.ReadSeeker, conf *model.Configuration, minVersion model.Version) (ctx *model.Context, err error) {
	defer fault.Catch(&err)

	ctx, err = api.ReadContext(c, rs, conf)
	if err != nil {
		return nil, fmt.Errorf("read context: %w", err)
	}

	// Raise HeaderVersion rather than RootVersion because ValidateContext's
	// validateRootVersion overwrites RootVersion if the catalog declares /Version.
	if ctx.XRefTable.HeaderVersion == nil || *ctx.XRefTable.HeaderVersion < minVersion {
		v := minVersion
		ctx.XRefTable.HeaderVersion = &v
	}

	if err := api.ValidateContext(c, ctx); err != nil {
		return nil, fmt.Errorf("validation error: %w", err)
	}

	return ctx, nil
}

func countPagesReadSeekerRelaxed(rs io.ReadSeeker) (int, error) {
	ctx, err := readAndValidatePDF(context.Background(), rs, newRelaxedConfig())
	if err != nil {
		return 0, fmt.Errorf("page count: %w", err)
	}
	return ctx.PageCount, nil
}

func mergeConfigForCreate(conf *model.Configuration) *model.Configuration {
	if conf == nil {
		conf = newRelaxedConfig()
	} else {
		conf = conf.Clone()
	}
	conf.Cmd = model.MERGECREATE
	return conf
}

func prepareMergeDestContext(c context.Context, rs io.ReadSeeker, label string, conf *model.Configuration) (*model.Context, error) {
	ctxDest, err := readAndValidatePDF(c, rs, conf)
	if err != nil {
		return nil, fmt.Errorf("merge destination %s: read and validate: %w", label, err)
	}

	if conf.CreateBookmarks && conf.MergeBookmarkMode != model.MergeBookmarkModePreserve {
		if err := pdfcpu.EnsureOutlines(c, ctxDest, label, false); err != nil {
			return nil, fmt.Errorf("merge destination %s: ensure outlines: %w", label, err)
		}
	}

	if ctxDest.XRefTable.Version() < model.V20 {
		ctxDest.EnsureVersionForWriting()
	}
	return ctxDest, nil
}

func appendMergeSource(c context.Context, rs io.ReadSeeker, label string, ctxDest *model.Context) error {
	ctxSource, err := readAndValidatePDF(c, rs, ctxDest.Configuration)
	if err != nil {
		return fmt.Errorf("merge source %s: read and validate: %w", label, err)
	}

	if ctxDest.XRefTable.Version() < model.V20 && ctxSource.XRefTable.Version() == model.V20 {
		return fmt.Errorf("merge source %s: validate version: %w", label, pdfcpu.ErrUnsupportedVersion)
	}

	if err := pdfcpu.MergeXRefTables(c, label, ctxSource, ctxDest, false, false); err != nil {
		return fmt.Errorf("merge source %s: append pages: %w", label, err)
	}
	return nil
}

func mergePDFFiles(c context.Context, paths []string, outPath string, conf *model.Configuration) (err error) {
	defer fault.Catch(&err)

	if len(paths) == 0 {
		return fmt.Errorf("병합할 파일이 없습니다")
	}
	conf = mergeConfigForCreate(conf)

	var ctxDest *model.Context
	destFile, err := os.Open(paths[0])
	if err != nil {
		return fmt.Errorf("merge destination: open %s: %w", paths[0], err)
	}
	ctxDest, destReadErr := prepareMergeDestContext(c, destFile, filepath.Base(paths[0]), conf)
	closeErr := destFile.Close()
	if destReadErr != nil {
		return destReadErr
	}
	if closeErr != nil {
		return fmt.Errorf("merge destination: close input: %w", closeErr)
	}

	for _, p := range paths[1:] {
		f, err := os.Open(p)
		if err != nil {
			return fmt.Errorf("merge source: open %s: %w", p, err)
		}
		appendErr := appendMergeSource(c, f, filepath.Base(p), ctxDest)
		closeErr := f.Close()
		if appendErr != nil {
			return appendErr
		}
		if closeErr != nil {
			return fmt.Errorf("merge source: close input: %w", closeErr)
		}
	}

	if conf.OptimizeBeforeWriting {
		if err := api.OptimizeContext(c, ctxDest); err != nil {
			return fmt.Errorf("merge: optimize context: %w", err)
		}
	}

	if err := api.WriteContextFile(c, ctxDest, outPath); err != nil {
		return fmt.Errorf("merge: write output: %w", err)
	}
	return nil
}

func mergePDFBuffers(c context.Context, pdfSlices [][]byte, conf *model.Configuration) (_ []byte, err error) {
	defer fault.Catch(&err)

	if len(pdfSlices) == 0 {
		return nil, fmt.Errorf("병합할 파일이 없습니다")
	}
	conf = mergeConfigForCreate(conf)
	conf.CreateBookmarks = false

	ctxDest, err := readAndValidatePDF(c, bytes.NewReader(pdfSlices[0]), conf)
	if err != nil {
		return nil, fmt.Errorf("merge source 0: read and validate: %w", err)
	}
	ctxDest.EnsureVersionForWriting()

	for i, b := range pdfSlices[1:] {
		if err := appendMergeSource(c, bytes.NewReader(b), fmt.Sprintf("%d", i+1), ctxDest); err != nil {
			return nil, err
		}
	}

	if conf.OptimizeBeforeWriting {
		if err := api.OptimizeContext(c, ctxDest); err != nil {
			return nil, fmt.Errorf("merge: optimize context: %w", err)
		}
	}

	var out bytes.Buffer
	if runtime.GOOS == "js" && ctxDest.Optimize != nil {
		// A growing bytes.Buffer keeps both copies live while it doubles.
		// Reserve once only when retained images already account for most
		// input bytes. Duplicate-heavy merges can be much smaller.
		var inputBytes, imageBytes int64
		for _, data := range pdfSlices {
			inputBytes += int64(len(data))
		}
		for _, im := range ctxDest.Optimize.ImageObjects {
			if im != nil && im.ImageDict != nil {
				imageBytes += int64(len(im.ImageDict.Raw))
			}
		}
		if inputBytes >= 8<<20 && inputBytes <= 512<<20 && imageBytes >= inputBytes*9/10 {
			out.Grow(int(inputBytes + inputBytes/32))
		}
	}
	if err := api.WriteContext(c, ctxDest, &out); err != nil {
		return nil, fmt.Errorf("merge: write output: %w", err)
	}
	return out.Bytes(), nil
}

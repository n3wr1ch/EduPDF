package pdfcomp

import (
	"bytes"
	"fmt"
	"image"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"golang.org/x/image/ccitt"
)

type ccittDecodeParms struct {
	subFormat ccitt.SubFormat
	align     bool
	blackIs1  bool
}

// parseCCITTDecodeParms extracts supported ITU-T T.4 (Group 3 1D, K==0) and
// T.6 (Group 4, K<0) parameters from a PDF image stream's /DecodeParms.
func parseCCITTDecodeParms(ctx *model.Context, sd *types.StreamDict, fl *types.PDFFilter, w, h int) (ccittDecodeParms, bool) {
	var d types.Dict
	if fl != nil && fl.DecodeParms != nil {
		d = fl.DecodeParms
	} else if obj, found := sd.Dict.Find("DecodeParms"); found && obj != nil {
		deref, err := ctx.Dereference(obj)
		if err != nil {
			return ccittDecodeParms{}, false
		}
		switch v := deref.(type) {
		case types.Dict:
			d = v
		case types.Array:
			if len(v) == 1 && v[0] != nil {
				if sub, err := ctx.DereferenceDict(v[0]); err == nil {
					d = sub
				}
			}
		}
	}

	k := 0
	cols := 1728
	rows := 0
	endOfLine := false
	encodedByteAlign := false
	blackIs1 := false
	damaged := 0

	if d != nil {
		if v, err := derefOptInt(ctx, d, "K"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			k = *v
		}
		if v, err := derefOptInt(ctx, d, "Columns"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			cols = *v
		}
		if v, err := derefOptInt(ctx, d, "Rows"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			rows = *v
		}
		if v, err := derefOptBool(ctx, d, "EndOfLine"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			endOfLine = *v
		}
		if v, err := derefOptBool(ctx, d, "EncodedByteAlign"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			encodedByteAlign = *v
		}
		if v, err := derefOptBool(ctx, d, "BlackIs1"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			blackIs1 = *v
		}
		if v, err := derefOptInt(ctx, d, "DamagedRowsBeforeError"); err != nil {
			return ccittDecodeParms{}, false
		} else if v != nil {
			damaged = *v
		}
	}

	if cols != w || rows < 0 || (rows > 0 && rows != h) || endOfLine || damaged != 0 {
		return ccittDecodeParms{}, false
	}

	var sf ccitt.SubFormat
	switch {
	case k < 0:
		sf = ccitt.Group4
	case k == 0:
		sf = ccitt.Group3
	default:
		// Mixed 2D Group 3 (K > 0) falls back cleanly.
		return ccittDecodeParms{}, false
	}

	return ccittDecodeParms{
		subFormat: sf,
		align:     encodedByteAlign,
		blackIs1:  blackIs1,
	}, true
}

func derefOptInt(ctx *model.Context, d types.Dict, key string) (*int, error) {
	obj, found := d.Find(key)
	if !found || obj == nil {
		return nil, nil
	}
	v, err := ctx.DereferenceInteger(obj)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	n := v.Value()
	return &n, nil
}

func derefOptBool(ctx *model.Context, d types.Dict, key string) (*bool, error) {
	obj, found := d.Find(key)
	if !found || obj == nil {
		return nil, nil
	}
	v, err := ctx.Dereference(obj)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	bv, ok := v.(types.Boolean)
	if !ok {
		return nil, fmt.Errorf("non-boolean CCITT %s: %T", key, v)
	}
	b := bv.Value()
	return &b, nil
}

func decodeCCITTImage(raw []byte, w, h int, parms ccittDecodeParms, decodeInverted bool) (*image.Gray, bool) {
	if len(raw) == 0 || w <= 0 || h <= 0 {
		return nil, false
	}
	dst := image.NewGray(image.Rect(0, 0, w, h))
	invert := parms.blackIs1 != decodeInverted
	err := ccitt.DecodeIntoGray(dst, bytes.NewReader(raw), ccitt.MSB, parms.subFormat, &ccitt.Options{
		Align:  parms.align,
		Invert: invert,
	})
	if err != nil {
		return nil, false
	}
	return dst, true
}

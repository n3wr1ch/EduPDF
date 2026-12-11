package pdfcomp

import (
	"bytes"
	"context"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"unsafe"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

type imageDisplaySize struct {
	wPt, hPt float64
}

// PDF matrices map a row vector (x,y,1) to (ax+cy+e,bx+dy+f,1).
type pdfMatrix [6]float64

func matrixMul(m, n pdfMatrix) pdfMatrix {
	return pdfMatrix{
		m[0]*n[0] + m[1]*n[2], m[0]*n[1] + m[1]*n[3],
		m[2]*n[0] + m[3]*n[2], m[2]*n[1] + m[3]*n[3],
		m[4]*n[0] + m[5]*n[2] + n[4], m[4]*n[1] + m[5]*n[3] + n[5],
	}
}

const (
	maxType3Depth      = 8
	maxType3Expansions = 4096
)

type displaySizeCollector struct {
	ctx         *model.Context
	curPageNr   int
	sizes       map[int]imageDisplaySize
	pages       map[int]int
	unknown     map[int]bool
	activeForms map[int]bool
	badForms    map[int]bool
	abortAll    bool
	// All pages share this budget, including repeated calls to the same Form.
	formBytesLeft int
	activeFonts   map[type3Scope]bool
	fontHeights   map[type3Scope]int
	type3Expanded int
	root          resourceWalk
}

// PDF dictionaries may be direct objects. Use their map identities only as
// keys; a resource-less font can borrow different XObjects at each use.
type type3Scope struct {
	ref      types.IndirectRef
	direct   unsafe.Pointer
	borrowed unsafe.Pointer
}

// Each walk drains its stream queue at a single Type 3 depth. Only entering
// a font starts a child walk; Forms, patterns and CharProcs keep this depth.
type resourceWalk struct {
	depth, height int
	cyclic        bool
	seenStreams   map[int]bool
	// A subtree clipped by a cycle is complete only with these font ancestors.
	cyclicFonts map[type3Scope]bool
}

func collectImageDisplaySizes(ctx *model.Context) map[int]imageDisplaySize {
	sizes, _ := collectDisplaySizesAndPagesWithFormBudget(ctx, maxStreamDecodeBytes)
	return sizes
}

func collectImageDisplaySizesAndPages(ctx *model.Context) (map[int]imageDisplaySize, map[int]int) {
	return collectDisplaySizesAndPagesWithFormBudget(ctx, maxStreamDecodeBytes)
}

func collectDisplaySizesWithFormBudget(ctx *model.Context, formBudget int) map[int]imageDisplaySize {
	sizes, _ := collectDisplaySizesAndPagesWithFormBudget(ctx, formBudget)
	return sizes
}

func collectDisplaySizesAndPagesWithFormBudget(ctx *model.Context, formBudget int) (map[int]imageDisplaySize, map[int]int) {
	c := displaySizeCollector{
		ctx:           ctx,
		sizes:         make(map[int]imageDisplaySize),
		pages:         make(map[int]int),
		unknown:       make(map[int]bool),
		activeForms:   make(map[int]bool),
		badForms:      make(map[int]bool),
		formBytesLeft: formBudget,
		activeFonts:   make(map[type3Scope]bool),
		fontHeights:   make(map[type3Scope]int),
	}
	pageIndex, indexErr := collectPageIndex(ctx)
	for pageNr := 1; pageNr <= ctx.PageCount && !c.abortAll; pageNr++ {
		c.curPageNr = pageNr
		var (
			page  types.Dict
			attrs *model.InheritedPageAttrs
			err   error
		)
		if indexErr == nil {
			page = pageIndex[pageNr-1].dict
			attrs = &pageIndex[pageNr-1].attrs
		} else {
			page, _, attrs, err = ctx.PageDict(context.Background(), pageNr, false)
			if err != nil || attrs == nil {
				return nil, nil
			}
		}
		xObjects := c.dictEntry(attrs.Resources, "XObject")
		c.markAuxiliary(attrs.Resources, xObjects, c.appearanceStreams(page))
		if c.abortAll || len(xObjects) == 0 {
			continue
		}
		unit := 1.0
		if obj, found := page.Find("UserUnit"); found {
			unit, err = ctx.DereferenceNumber(obj)
			if err != nil || !(unit > 0) || math.IsInf(unit, 0) {
				c.markUnknown(xObjects)
				continue
			}
		}
		data, breaks, ok := c.pageContents(page)
		ctm := pdfMatrix{unit, 0, 0, unit, 0, 0}
		ok = ok && c.scan(data, xObjects, ctm)
		if ok && len(breaks) > 0 {
			// Readers disagree on whether adjacent streams join tokens. Both readings
			// add to the same max-merged placements, so the larger one is kept.
			ok = c.scan(withBoundarySpaces(data, breaks), xObjects, ctm)
		}
		if !ok {
			c.markUnknown(xObjects)
		}
	}
	if c.abortAll {
		return nil, nil
	}
	for n := range c.unknown {
		delete(c.sizes, n)
		delete(c.pages, n)
	}
	return c.sizes, c.pages
}

func (c *displaySizeCollector) dict(obj types.Object) types.Dict {
	d, err := c.ctx.DereferenceDict(obj)
	if err != nil || d == nil {
		c.abortAll = true
	}
	return d
}

func (c *displaySizeCollector) dictEntry(d types.Dict, key string) types.Dict {
	obj, found := d.Find(key)
	if !found || obj == nil {
		return nil
	}
	return c.dict(obj)
}

func (c *displaySizeCollector) resolve(obj types.Object) types.Object {
	resolved, err := c.ctx.Dereference(obj)
	if err != nil {
		c.abortAll = true
	}
	return resolved
}

func (c *displaySizeCollector) appearanceStreams(page types.Dict) []types.Object {
	obj, _ := page.Find("Annots")
	annots, err := c.ctx.DereferenceArray(obj)
	if err != nil {
		c.abortAll = true
		return nil
	}
	var streams []types.Object
	for _, annot := range annots {
		ap := c.dictEntry(c.dict(annot), "AP")
		for _, key := range []string{"N", "R", "D"} {
			appearance, _ := ap.Find(key)
			switch entry := c.resolve(appearance).(type) {
			case types.StreamDict:
				streams = append(streams, appearance)
			case types.Dict:
				streams = slices.AppendSeq(streams, maps.Values(entry))
			case nil:
			default:
				c.abortAll = true
			}
		}
	}
	return streams
}

func (c *displaySizeCollector) markAuxiliary(resources, xObjects types.Dict, appearances []types.Object) {
	streams := append(appearances, c.auxiliaryStreams(&c.root, resources)...)
	c.markUnknownStreams(&c.root, streams, xObjects)
}

func (c *displaySizeCollector) visitFont(w *resourceWalk, fontObj types.Object, caller types.Dict) {
	font, ok := c.resolve(fontObj).(types.Dict)
	if !ok || c.abortAll {
		return
	}
	subtype, _ := font.Find("Subtype")
	_, hasCharProcs := font.Find("CharProcs")
	if name, _ := c.resolve(subtype).(types.Name); name != "Type3" && !hasCharProcs {
		return
	}

	var scope type3Scope
	if ref, ok := fontObj.(types.IndirectRef); ok {
		scope.ref = ref
	} else {
		scope.direct = reflect.ValueOf(font).UnsafePointer()
	}
	var resources, xObjects types.Dict
	if obj, own := font.Find("Resources"); own {
		resources = c.dict(obj)
		xObjects = c.dictEntry(resources, "XObject")
	} else {
		xObjects = c.dictEntry(caller, "XObject")
		scope.borrowed = reflect.ValueOf(xObjects).UnsafePointer()
	}
	if c.activeFonts[scope] {
		w.cyclic = true
		return
	}
	if w.cyclicFonts[scope] {
		return
	}
	if height := c.fontHeights[scope]; height > 0 {
		w.height = max(w.height, height)
		if w.depth+height > maxType3Depth {
			c.abortAll = true
		}
		return
	}
	if w.depth >= maxType3Depth || c.type3Expanded >= maxType3Expansions {
		c.abortAll = true
		return
	}

	c.type3Expanded++
	c.activeFonts[scope] = true
	child := resourceWalk{depth: w.depth + 1}
	c.markGlyphs(&child, font, resources, xObjects)
	delete(c.activeFonts, scope)
	height := 1 + child.height
	w.height = max(w.height, height)
	if child.cyclic {
		w.cyclic = true
		if w.cyclicFonts == nil {
			w.cyclicFonts = make(map[type3Scope]bool)
		}
		w.cyclicFonts[scope] = true
	} else if !c.abortAll {
		c.fontHeights[scope] = height
	}
}

func (c *displaySizeCollector) markGlyphs(w *resourceWalk, font, resources, xObjects types.Dict) {
	streams := c.auxiliaryStreams(w, resources)
	for _, proc := range c.dictEntry(font, "CharProcs") {
		if c.abortAll {
			return
		}
		if sd, ok := c.resolve(proc).(types.StreamDict); ok {
			if _, found := sd.Find("Resources"); found {
				streams = append(streams, proc)
			}
		}
	}
	// All sibling XObjects in the glyph's effective resource scope are
	// already included, even for a Form without its own Resources.
	c.markUnknownStreams(w, slices.AppendSeq(streams, maps.Values(xObjects)), nil)
}

// Tiling patterns, soft-mask groups and Type 3 glyphs paint outside the Do scan.
func (c *displaySizeCollector) auxiliaryStreams(w *resourceWalk, resources types.Dict) []types.Object {
	if c.abortAll {
		return nil
	}
	var streams []types.Object
	for _, pattern := range c.dictEntry(resources, "Pattern") {
		if _, tiling := c.resolve(pattern).(types.StreamDict); tiling {
			streams = append(streams, pattern)
		}
	}
	for _, gs := range c.dictEntry(resources, "ExtGState") {
		state := c.dict(gs)
		mask, _ := state.Find("SMask")
		if d, ok := c.resolve(mask).(types.Dict); ok {
			if group, found := d.Find("G"); found {
				streams = append(streams, group)
			}
		}
		font, _ := state.Find("Font")
		if arr, ok := c.resolve(font).(types.Array); ok && len(arr) > 0 {
			c.visitFont(w, arr[0], resources)
		}
		if c.abortAll {
			return nil
		}
	}
	fonts, _ := resources.Find("Font")
	if fontDict, ok := c.resolve(fonts).(types.Dict); ok {
		for _, font := range fontDict {
			c.visitFont(w, font, resources)
			if c.abortAll {
				return nil
			}
		}
	}
	return streams
}

func contentBytes(sd *types.StreamDict, limit int) ([]byte, bool) {
	if sd == nil || limit <= 0 || sd.DecodeWithLimit(int64(limit)) != nil || len(sd.Content) > limit {
		return nil, false
	}
	return sd.Content, true
}

// pageContents joins a Contents array without separators, because a token may
// span two streams. breaks lists offsets where two regular characters meet,
// where a reader may instead see whitespace between the streams.
func (c *displaySizeCollector) pageContents(page types.Dict) (data []byte, breaks []int, ok bool) {
	obj, _ := page.Find("Contents")
	obj, err := c.ctx.Dereference(obj)
	if err != nil {
		return nil, nil, false
	}
	switch v := obj.(type) {
	case nil:
		return nil, nil, true
	case types.StreamDict:
		data, ok = contentBytes(&v, maxStreamDecodeBytes)
		return data, nil, ok
	case types.Array:
		var buf bytes.Buffer
		for _, item := range v {
			sd, _, err := c.ctx.DereferenceStreamDict(item)
			if err != nil {
				return nil, nil, false
			}
			part, ok := contentBytes(sd, maxStreamDecodeBytes-buf.Len())
			if !ok {
				return nil, nil, false
			}
			if len(part) > 0 && buf.Len() > 0 && contentRegular(buf.Bytes()[buf.Len()-1]) && contentRegular(part[0]) {
				breaks = append(breaks, buf.Len())
			}
			buf.Write(part)
		}
		return buf.Bytes(), breaks, true
	}
	return nil, nil, false
}

// withBoundarySpaces inserts one space at each offset in breaks (ascending).
func withBoundarySpaces(data []byte, breaks []int) []byte {
	out := make([]byte, 0, len(data)+len(breaks))
	prev := 0
	for _, off := range breaks {
		out = append(out, data[prev:off]...)
		out = append(out, ' ')
		prev = off
	}
	return append(out, data[prev:]...)
}

// An unreadable placement could be larger than a known placement of the same image.
// Keep the fallback for all images reachable from the unreadable scope.
func (c *displaySizeCollector) markUnknown(xObjects types.Dict) {
	c.markUnknownStreams(&c.root, slices.Collect(maps.Values(xObjects)), nil)
}

func (c *displaySizeCollector) markUnknownStreams(w *resourceWalk, streams []types.Object, inherited types.Dict) {
	for len(streams) > 0 && !c.abortAll {
		var next []types.Object
		for _, obj := range streams {
			if c.abortAll {
				return
			}
			sd, ok := c.resolve(obj).(types.StreamDict)
			if !ok {
				c.abortAll = true
				return
			}
			res, ownResources := sd.Find("Resources")
			// A resource-less appearance may use a different caller on each page.
			// Descendants already have all their siblings queued below.
			if !ownResources && !sd.Image() && inherited != nil {
				next = slices.AppendSeq(next, maps.Values(inherited))
				inherited = nil
			}
			if ref, ok := obj.(types.IndirectRef); ok {
				n := ref.ObjectNumber.Value()
				if w.seenStreams[n] {
					continue
				}
				if w.seenStreams == nil {
					w.seenStreams = make(map[int]bool)
				}
				w.seenStreams[n] = true
				c.unknown[n] = true
			}
			if ownResources {
				resources := c.dict(res)
				next = slices.AppendSeq(next, maps.Values(c.dictEntry(resources, "XObject")))
				next = append(next, c.auxiliaryStreams(w, resources)...)
			}
		}
		streams, inherited = next, nil
	}
}

func (c *displaySizeCollector) draw(name string, xObjects types.Dict, ctm pdfMatrix) {
	ref := xObjects.IndirectRefEntry(name)
	if ref == nil {
		return
	}
	n := ref.ObjectNumber.Value()
	sd, _, err := c.ctx.DereferenceStreamDict(*ref)
	if err != nil || sd == nil {
		return
	}
	subtypeObj, found := sd.Dict.Find("Subtype")
	if !found {
		return
	}
	deref, err := c.ctx.Dereference(subtypeObj)
	if err != nil {
		c.abortAll = true
		return
	}
	subtype, ok := deref.(types.Name)
	if !ok {
		return
	}
	switch string(subtype) {
	case "Image":
		w, h := math.Hypot(ctm[0], ctm[1]), math.Hypot(ctm[2], ctm[3])
		if math.IsNaN(w) || math.IsNaN(h) || math.IsInf(w, 0) || math.IsInf(h, 0) {
			c.unknown[n] = true
		} else if w > 0 && h > 0 {
			prev := c.sizes[n]
			c.sizes[n] = imageDisplaySize{max(prev.wPt, w), max(prev.hPt, h)}
			if prevPage, had := c.pages[n]; !had {
				c.pages[n] = c.curPageNr
			} else if prevPage != c.curPageNr {
				c.pages[n] = -1
			}
		}
	case "Form":
		if obj, found := sd.Dict.Find("Resources"); found {
			resources := c.dict(obj)
			xObjects = c.dictEntry(resources, "XObject")
			c.markAuxiliary(resources, xObjects, nil)
		}
		if c.abortAll || len(xObjects) == 0 {
			return
		}
		if c.activeForms[n] || c.badForms[n] || len(c.activeForms) >= 16 || c.formBytesLeft <= 0 {
			c.markUnknown(xObjects)
			return
		}
		if obj, found := sd.Dict.Find("Matrix"); found {
			arr, err := c.ctx.DereferenceArray(obj)
			if err != nil || len(arr) != 6 {
				c.markUnknown(xObjects)
				return
			}
			var m pdfMatrix
			for i, v := range arr {
				m[i], err = c.ctx.DereferenceNumber(v)
				if err != nil {
					c.markUnknown(xObjects)
					return
				}
			}
			ctm = matrixMul(m, ctm)
		}
		data, ok := contentBytes(sd, c.formBytesLeft)
		if !ok {
			// The decoder may have consumed the entire remaining allowance before failing.
			c.formBytesLeft = 0
			c.markUnknown(xObjects)
			return
		}
		c.formBytesLeft -= max(1, len(data))
		c.activeForms[n] = true
		if !c.scan(data, xObjects, ctm) {
			c.badForms[n] = true
			c.markUnknown(xObjects)
		}
		delete(c.activeForms, n)
	}
}

func (c *displaySizeCollector) scan(data []byte, xObjects types.Dict, ctm pdfMatrix) bool {
	lexer := contentLexer{data: data}
	var stack []pdfMatrix
	var args [6][]byte
	count := 0
	for {
		token, ok := lexer.next()
		if !ok || token == nil {
			return ok && len(stack) == 0 && count == 0
		}
		switch string(token) {
		case "q":
			if count != 0 || len(stack) >= 64 {
				return false
			}
			stack = append(stack, ctm)
		case "Q":
			if count != 0 || len(stack) == 0 {
				return false
			}
			ctm = stack[len(stack)-1]
			stack = stack[:len(stack)-1]
		case "cm":
			if count != 6 {
				return false
			}
			var m pdfMatrix
			for i, arg := range args {
				v, err := strconv.ParseFloat(string(arg), 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					return false
				}
				m[i] = v
			}
			ctm = matrixMul(m, ctm)
		case "Do":
			if count != 1 || args[0][0] != '/' {
				return false
			}
			name, err := types.DecodeName(string(args[0][1:]))
			if err != nil {
				return false
			}
			c.draw(name, xObjects, ctm)
			if c.abortAll {
				return false
			}
		case "BI":
			if count != 0 || !lexer.skipInlineImage() {
				return false
			}
		default:
			ch := token[0]
			if ch == '/' || ch == '(' || ch == '<' || ch == '[' || ch == '+' || ch == '-' || ch == '.' ||
				(ch >= '0' && ch <= '9') || string(token) == "true" || string(token) == "false" || string(token) == "null" {
				if count < len(args) {
					args[count] = token
				}
				count++
				continue
			}
		}
		count = 0
	}
}

type contentLexer struct {
	data []byte
	pos  int
}

// An unfiltered inline image has byte-aligned rows. Skip its exact payload
// before reading EI, since binary samples can contain any operator text.
func (l *contentLexer) skipInlineImage() bool {
	var w, h, bpc, components int
	var mask string
	for {
		key, ok := l.next()
		if !ok || len(key) == 0 {
			return false
		}
		if string(key) == "ID" {
			break
		}
		if key[0] != '/' {
			return false
		}
		name, err := types.DecodeName(string(key[1:]))
		value, ok := l.next()
		if err != nil || !ok || len(value) == 0 || string(value) == "ID" {
			return false
		}
		var field *int
		switch name {
		case "F", "Filter":
			return false
		case "W", "Width":
			field = &w
		case "H", "Height":
			field = &h
		case "BPC", "BitsPerComponent":
			field = &bpc
		case "CS", "ColorSpace":
			if components != 0 || value[0] != '/' {
				return false
			}
			cs, err := types.DecodeName(string(value[1:]))
			if err != nil {
				return false
			}
			switch cs {
			case "G", "DeviceGray":
				components = 1
			case "RGB", "DeviceRGB":
				components = 3
			case "CMYK", "DeviceCMYK":
				components = 4
			default:
				return false
			}
		case "IM", "ImageMask":
			if mask != "" || (string(value) != "true" && string(value) != "false") {
				return false
			}
			mask = string(value)
		}
		if field != nil {
			n, err := strconv.Atoi(string(value))
			if err != nil || n <= 0 || *field != 0 {
				return false
			}
			*field = n
		}
	}
	if mask == "true" {
		if components != 0 || bpc > 1 {
			return false
		}
		components, bpc = 1, 1
	}
	switch bpc {
	case 1, 2, 4, 8, 16:
	default:
		return false
	}
	if w == 0 || h == 0 || components == 0 || w > (math.MaxInt-7)/(components*bpc) {
		return false
	}
	rowBytes := (w*components*bpc + 7) / 8
	if l.pos == len(l.data) || !contentSpace(l.data[l.pos]) {
		return false
	}
	if bytes.HasPrefix(l.data[l.pos:], []byte("\r\n")) {
		l.pos += 2
	} else {
		l.pos++
	}
	if h > (len(l.data)-l.pos)/rowBytes {
		return false
	}
	l.pos += rowBytes * h
	if l.pos == len(l.data) || !contentSpace(l.data[l.pos]) {
		return false
	}
	end, ok := l.next()
	return ok && string(end) == "EI"
}

func contentSpace(ch byte) bool {
	switch ch {
	case 0, '\t', '\n', '\f', '\r', ' ':
		return true
	}
	return false
}

func contentDelimiter(ch byte) bool {
	switch ch {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func contentRegular(ch byte) bool {
	return !contentSpace(ch) && !contentDelimiter(ch)
}

func (l *contentLexer) skipSpace() {
	for l.pos < len(l.data) {
		switch ch := l.data[l.pos]; {
		case contentSpace(ch):
			l.pos++
		case ch == '%':
			for l.pos < len(l.data) && l.data[l.pos] != '\n' && l.data[l.pos] != '\r' {
				l.pos++
			}
		default:
			return
		}
	}
}

func (l *contentLexer) next() ([]byte, bool) {
	l.skipSpace()
	if l.pos == len(l.data) {
		return nil, true
	}
	start := l.pos
	if !l.skipToken(0) {
		return nil, false
	}
	return l.data[start:l.pos], true
}

func (l *contentLexer) skipToken(depth int) bool {
	if depth > 64 {
		return false
	}
	ch := l.data[l.pos]
	l.pos++
	switch ch {
	case '(':
		for nesting := 1; l.pos < len(l.data); {
			ch = l.data[l.pos]
			l.pos++
			switch ch {
			case '\\':
				if l.pos < len(l.data) {
					l.pos++
				}
			case '(':
				nesting++
			case ')':
				nesting--
				if nesting == 0 {
					return true
				}
			}
		}
		return false
	case '<':
		if l.pos < len(l.data) && l.data[l.pos] == '<' {
			l.pos++
			return l.skipContainer(depth, '>')
		}
		for l.pos < len(l.data) {
			ch = l.data[l.pos]
			l.pos++
			if ch == '>' {
				return true
			}
			if !contentSpace(ch) && !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F') {
				return false
			}
		}
		return false
	case '[':
		return l.skipContainer(depth, ']')
	case ')', ']', '>', '{', '}':
		return false
	default:
		for l.pos < len(l.data) && !contentSpace(l.data[l.pos]) && !contentDelimiter(l.data[l.pos]) {
			l.pos++
		}
		return true
	}
}

func (l *contentLexer) skipContainer(depth int, end byte) bool {
	for {
		l.skipSpace()
		if l.pos == len(l.data) {
			return false
		}
		if l.data[l.pos] == end {
			l.pos++
			if end == '>' {
				if l.pos == len(l.data) || l.data[l.pos] != '>' {
					return false
				}
				l.pos++
			}
			return true
		}
		if !l.skipToken(depth + 1) {
			return false
		}
	}
}

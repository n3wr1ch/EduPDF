package pdfcomp

// faxCode holds the low nbits of an ITU-T T.4/T.6 codeword, sent MSB first.
type faxCode struct {
	code  uint16
	nbits uint8
}

// ITU-T T.4 tables 2 and 3. Terminating codes are indexed by run length.
var whiteTerminating = [...]faxCode{
	{0x35, 8}, {0x07, 6}, {0x07, 4}, {0x08, 4}, {0x0b, 4}, {0x0c, 4}, {0x0e, 4}, {0x0f, 4},
	{0x13, 5}, {0x14, 5}, {0x07, 5}, {0x08, 5}, {0x08, 6}, {0x03, 6}, {0x34, 6}, {0x35, 6},
	{0x2a, 6}, {0x2b, 6}, {0x27, 7}, {0x0c, 7}, {0x08, 7}, {0x17, 7}, {0x03, 7}, {0x04, 7},
	{0x28, 7}, {0x2b, 7}, {0x13, 7}, {0x24, 7}, {0x18, 7}, {0x02, 8}, {0x03, 8}, {0x1a, 8},
	{0x1b, 8}, {0x12, 8}, {0x13, 8}, {0x14, 8}, {0x15, 8}, {0x16, 8}, {0x17, 8}, {0x28, 8},
	{0x29, 8}, {0x2a, 8}, {0x2b, 8}, {0x2c, 8}, {0x2d, 8}, {0x04, 8}, {0x05, 8}, {0x0a, 8},
	{0x0b, 8}, {0x52, 8}, {0x53, 8}, {0x54, 8}, {0x55, 8}, {0x24, 8}, {0x25, 8}, {0x58, 8},
	{0x59, 8}, {0x5a, 8}, {0x5b, 8}, {0x4a, 8}, {0x4b, 8}, {0x32, 8}, {0x33, 8}, {0x34, 8},
}

var blackTerminating = [...]faxCode{
	{0x37, 10}, {0x02, 3}, {0x03, 2}, {0x02, 2}, {0x03, 3}, {0x03, 4}, {0x02, 4}, {0x03, 5},
	{0x05, 6}, {0x04, 6}, {0x04, 7}, {0x05, 7}, {0x07, 7}, {0x04, 8}, {0x07, 8}, {0x18, 9},
	{0x17, 10}, {0x18, 10}, {0x08, 10}, {0x67, 11}, {0x68, 11}, {0x6c, 11}, {0x37, 11}, {0x28, 11},
	{0x17, 11}, {0x18, 11}, {0xca, 12}, {0xcb, 12}, {0xcc, 12}, {0xcd, 12}, {0x68, 12}, {0x69, 12},
	{0x6a, 12}, {0x6b, 12}, {0xd2, 12}, {0xd3, 12}, {0xd4, 12}, {0xd5, 12}, {0xd6, 12}, {0xd7, 12},
	{0x6c, 12}, {0x6d, 12}, {0xda, 12}, {0xdb, 12}, {0x54, 12}, {0x55, 12}, {0x56, 12}, {0x57, 12},
	{0x64, 12}, {0x65, 12}, {0x52, 12}, {0x53, 12}, {0x24, 12}, {0x37, 12}, {0x38, 12}, {0x27, 12},
	{0x28, 12}, {0x58, 12}, {0x59, 12}, {0x2b, 12}, {0x2c, 12}, {0x5a, 12}, {0x66, 12}, {0x67, 12},
}

// Make-up codes are indexed by run/64 - 1 (64..1728).
var whiteMakeup = [...]faxCode{
	{0x1b, 5}, {0x12, 5}, {0x17, 6}, {0x37, 7}, {0x36, 8}, {0x37, 8}, {0x64, 8}, {0x65, 8},
	{0x68, 8}, {0x67, 8}, {0xcc, 9}, {0xcd, 9}, {0xd2, 9}, {0xd3, 9}, {0xd4, 9}, {0xd5, 9},
	{0xd6, 9}, {0xd7, 9}, {0xd8, 9}, {0xd9, 9}, {0xda, 9}, {0xdb, 9}, {0x98, 9}, {0x99, 9},
	{0x9a, 9}, {0x18, 6}, {0x9b, 9},
}

var blackMakeup = [...]faxCode{
	{0x0f, 10}, {0xc8, 12}, {0xc9, 12}, {0x5b, 12}, {0x33, 12}, {0x34, 12}, {0x35, 12}, {0x6c, 13},
	{0x6d, 13}, {0x4a, 13}, {0x4b, 13}, {0x4c, 13}, {0x4d, 13}, {0x72, 13}, {0x73, 13}, {0x74, 13},
	{0x75, 13}, {0x76, 13}, {0x77, 13}, {0x52, 13}, {0x53, 13}, {0x54, 13}, {0x55, 13}, {0x5a, 13},
	{0x5b, 13}, {0x64, 13}, {0x65, 13},
}

// ITU-T T.4 table 4 is shared by both colors (1792..2560).
var extendedMakeup = [...]faxCode{
	{0x08, 11}, {0x0c, 11}, {0x0d, 11}, {0x12, 12}, {0x13, 12}, {0x14, 12}, {0x15, 12},
	{0x16, 12}, {0x17, 12}, {0x1c, 12}, {0x1d, 12}, {0x1e, 12}, {0x1f, 12},
}

// VL3..VR3, indexed by a1-b1+3.
var verticalCodes = [...]faxCode{{2, 7}, {2, 6}, {2, 3}, {1, 1}, {3, 3}, {3, 6}, {3, 7}}

type faxWriter struct {
	data []byte
	acc  uint64
	n    uint8
}

func (f *faxWriter) put(c faxCode) {
	f.acc = f.acc<<c.nbits | uint64(c.code)
	f.n += c.nbits
	for f.n >= 8 {
		f.n -= 8
		f.data = append(f.data, byte(f.acc>>f.n))
	}
}

func (f *faxWriter) run(length int, white bool) {
	for length >= 2560 {
		f.put(extendedMakeup[len(extendedMakeup)-1])
		length -= 2560
	}
	units := length / 64
	switch {
	case units >= 28:
		f.put(extendedMakeup[units-28])
	case units > 0 && white:
		f.put(whiteMakeup[units-1])
	case units > 0:
		f.put(blackMakeup[units-1])
	}
	if white {
		f.put(whiteTerminating[length%64])
	} else {
		f.put(blackTerminating[length%64])
	}
}

// Transition 0 enters black, transition 1 enters white, and so on. Repeating
// the end position lets both colors find b1 and b2 even on a uniform row.
func faxTransitions(row []byte, w int, dst []int) []int {
	prevWhite := true
	for x := 0; x < w; x++ {
		white := row[x/8]&(0x80>>uint(x%8)) != 0
		if white != prevWhite {
			dst = append(dst, x)
			prevWhite = white
		}
	}
	return append(dst, w, w, w)
}

func (f *faxWriter) row(current, reference []int, w int) {
	cur, ref := 0, 0
	for a0 := -1; a0 < w; {
		for reference[ref] <= a0 {
			ref++
		}
		// Match the color entered at a1. ref itself never skips ahead of a0.
		b := ref
		if (cur^ref)&1 != 0 {
			b++
		}
		a1, b1, b2 := current[cur], reference[b], reference[b+1]
		switch offset := a1 - b1; {
		case b2 < a1:
			f.put(faxCode{1, 4}) // Pass
			a0 = b2
		case offset >= -3 && offset <= 3:
			f.put(verticalCodes[offset+3])
			a0 = a1
			cur++
		default:
			f.put(faxCode{1, 3}) // Horizontal
			a2 := current[cur+1]
			f.run(a1-max(0, a0), cur%2 == 0)
			f.run(a2-a1, cur%2 != 0)
			a0 = a2
			cur += 2
		}
	}
}

// encodeG4 encodes a packed bilevel bitmap (MSB-first rows, 1 = white) as ITU-T T.6.
func encodeG4(bits []byte, w, h, stride int) []byte {
	f := faxWriter{data: make([]byte, 0, w*h/32)}
	reference := []int{w, w, w} // virtual white row
	var current []int
	for y := 0; y < h; y++ {
		current = faxTransitions(bits[y*stride:], w, current[:0])
		f.row(current, reference, w)
		current, reference = reference, current
	}
	f.put(faxCode{1, 12})
	f.put(faxCode{1, 12})
	if f.n > 0 {
		f.data = append(f.data, byte(f.acc<<(8-f.n)))
	}
	return f.data
}

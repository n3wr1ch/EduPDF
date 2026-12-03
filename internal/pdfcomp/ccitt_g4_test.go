package pdfcomp

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"golang.org/x/image/ccitt"
)

// The packed decoder clears unused bits at the end of a row.
func faxBitmap(w, h int, white func(x, y int) bool) []byte {
	stride := (w + 7) / 8
	bits := make([]byte, h*stride)
	for y := range h {
		for x := range w {
			if white(x, y) {
				bits[y*stride+x/8] |= 0x80 >> uint(x%8)
			}
		}
	}
	return bits
}

func faxRoundTrip(t *testing.T, bits []byte, w, h int) []byte {
	t.Helper()
	g4 := encodeG4(bits, w, h, (w+7)/8)
	got, err := io.ReadAll(ccitt.NewReader(bytes.NewReader(g4), ccitt.MSB, ccitt.Group4, w, h, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bits) {
		t.Fatalf("%dx%d decoded %x, want %x", w, h, got, bits)
	}
	return g4
}

func TestG4RoundTripPatterns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		white func(x, y int) bool
	}{
		{"white", func(x, y int) bool { return true }},
		{"black", func(x, y int) bool { return false }},
		{"checkerboard", func(x, y int) bool { return (x+y)%2 == 0 }},
		{"topLeft", func(x, y int) bool { return x != 0 || y != 0 }},
		{"topRight", func(x, y int) bool { return x != 32 || y != 0 }},
		{"bottomLeft", func(x, y int) bool { return x != 0 || y != 12 }},
		{"bottomRight", func(x, y int) bool { return x != 32 || y != 12 }},
		{"vertical", func(x, y int) bool { return x != 16 }},
		{"stairs", func(x, y int) bool {
			start := [...]int{8, 9, 11, 14, 13, 11, 8}
			return x < start[y%7] || x >= start[y%7]+8
		}},
		{"pass", func(x, y int) bool { return y%2 != 0 || x < 6 || x > 10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faxRoundTrip(t, faxBitmap(33, 13, tc.white), 33, 13)
		})
	}
	for _, w := range []int{1, 7, 9, 1727, 2481} {
		t.Run(fmt.Sprintf("width%d", w), func(t *testing.T) {
			faxRoundTrip(t, faxBitmap(w, 1, func(x, y int) bool { return x%3 == 0 }), w, 1)
		})
	}
}

func TestG4RoundTripRunLengths(t *testing.T) {
	const w = 2600
	for run := 0; run <= w; run++ {
		bits := faxBitmap(w, 1, func(x, y int) bool { return x < run })
		faxRoundTrip(t, bits, w, 1)
	}
	// Force horizontal codes even for near-white rows and exercise several
	// consecutive 2560 make-up codes in *both* colors.
	for _, run := range []int{0, 1, 2559, 2560, 2561, 2600, 5120, 6401} {
		width := 2*run + 16
		bits := faxBitmap(width, 1, func(x, y int) bool { return x < run || x >= run*2+8 })
		faxRoundTrip(t, bits, width, 1)
	}
}

func TestG4RoundTripRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(2626))
	for range 100 {
		w, h := rng.Intn(250)+1, rng.Intn(100)+1
		bits := faxBitmap(w, h, func(x, y int) bool { return rng.Intn(2) == 0 })
		faxRoundTrip(t, bits, w, h)

		// Text-like patches repeat narrow, dark runs across several rows.
		columnWhite := make([]bool, w)
		bits = faxBitmap(w, h, func(x, y int) bool {
			if x == 0 && y%9 == 0 {
				for x := range w {
					columnWhite[x] = rng.Intn(5) != 0
				}
			}
			return y%9 >= 6 || columnWhite[x]
		})
		faxRoundTrip(t, bits, w, h)
	}
}

func TestG4EOFBAndPolarity(t *testing.T) {
	// One V0 bit per white row shifts the EOFB through every bit offset.
	for h := 1; h <= 8; h++ {
		bits := bytes.Repeat([]byte{0xff}, h)
		g4 := faxRoundTrip(t, bits, 8, h)
		var stream string
		for _, b := range g4 {
			stream += fmt.Sprintf("%08b", b)
		}
		want := "000000000001000000000001"
		if len(stream) != (h+24+7)/8*8 || stream[h:h+24] != want {
			t.Fatalf("height %d: unexpected EOFB in %s", h, stream)
		}
		for _, pad := range stream[h+24:] {
			if pad != '0' {
				t.Fatalf("nonzero pad in %s", stream)
			}
		}
		got, err := io.ReadAll(ccitt.NewReader(bytes.NewReader(g4), ccitt.MSB, ccitt.Group4, 8, ccitt.AutoDetectHeight, nil))
		if err != nil || !bytes.Equal(got, bits) {
			t.Fatalf("auto-height decoded %x (%v), want %x", got, err, bits)
		}
	}

	bits := []byte{0xe0, 0x00, 0xa0} // width 3: www, bbb, wbw
	g4 := faxRoundTrip(t, bits, 3, 3)
	inverted, err := io.ReadAll(ccitt.NewReader(bytes.NewReader(g4), ccitt.MSB, ccitt.Group4, 3, 3, &ccitt.Options{Invert: true}))
	if err != nil || !bytes.Equal(inverted, []byte{0x00, 0xe0, 0x40}) {
		t.Fatalf("inverted polarity: %x (%v)", inverted, err)
	}
}

func TestG4Modes(t *testing.T) {
	// Inspect the first code of a row with known reference transitions.
	ref := []int{9, 14, 32, 32, 32}
	for _, tc := range []struct {
		a1   int
		want string
	}{
		{5, "001"}, {6, "0000010"}, {7, "000010"}, {8, "010"}, {9, "1"},
		{10, "011"}, {11, "000011"}, {12, "0000011"}, {13, "001"}, {18, "0001"},
	} {
		f := faxWriter{}
		f.row([]int{tc.a1, 25, 32, 32, 32}, ref, 32)
		f.put(faxCode{0, 8}) // flush first byte
		first := fmt.Sprintf("%08b", f.data[0])
		if first[:len(tc.want)] != tc.want {
			t.Fatalf("a1=%d b1=9 b2=14: stream starts %s, want %s", tc.a1, first, tc.want)
		}
	}
}

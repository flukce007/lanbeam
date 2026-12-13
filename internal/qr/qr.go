package qr

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

// Pure Go QR Code Model 2 encoder (Byte mode, ECC Level M, Versions 1..6) using Go stdlib only.
// Supports up to 106 bytes (more than enough for LAN URLs like http://192.168.1.100:8765).

type verSpec struct {
	ver        int
	size       int
	dataBytes  int
	ecPerBlock int
	blocks     int
	align      []int
}

// Level M specs for Versions 1..6 (ISO/IEC 18004)
var specsM = []verSpec{
	{1, 21, 16, 10, 1, nil},
	{2, 25, 28, 16, 1, []int{6, 18}},
	{3, 29, 44, 26, 1, []int{6, 22}},
	{4, 33, 64, 18, 2, []int{6, 26}},
	{5, 37, 86, 24, 2, []int{6, 30}},
	{6, 41, 108, 16, 4, []int{6, 34}},
}

var (
	gfExp [512]byte
	gfLog [256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x >= 256 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func rsGenerator(deg int) []byte {
	poly := []byte{1}
	for i := 0; i < deg; i++ {
		next := make([]byte, len(poly)+1)
		root := gfExp[i]
		for j, p := range poly {
			next[j] ^= p
			next[j+1] ^= gfMul(p, root)
		}
		poly = next
	}
	return poly
}

func rsEncode(data []byte, ecLen int) []byte {
	gen := rsGenerator(ecLen)
	rem := make([]byte, ecLen)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		for i := 0; i < ecLen; i++ {
			rem[i] ^= gfMul(gen[i+1], factor)
		}
	}
	return rem
}

type bitBuf struct {
	bits []byte
}

func (bb *bitBuf) appendBits(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		bb.bits = append(bb.bits, byte((val>>uint(i))&1))
	}
}

func (bb *bitBuf) bytes() []byte {
	out := make([]byte, (len(bb.bits)+7)/8)
	for i, b := range bb.bits {
		if b != 0 {
			out[i/8] |= 1 << uint(7-(i%8))
		}
	}
	return out
}

func EncodePNG(text string, targetPx int) ([]byte, error) {
	raw := []byte(text)
	var spec *verSpec
	for i := range specsM {
		// Byte mode overhead: 4 bits mode + 8 bits len + 4 bits terminator = 2 bytes
		if len(raw)+2 <= specsM[i].dataBytes {
			spec = &specsM[i]
			break
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("QR payload too long (%d bytes)", len(raw))
	}

	// Build data codewords
	var bb bitBuf
	bb.appendBits(0b0100, 4) // Byte mode
	bb.appendBits(uint32(len(raw)), 8)
	for _, b := range raw {
		bb.appendBits(uint32(b), 8)
	}
	capBits := spec.dataBytes * 8
	term := capBits - len(bb.bits)
	if term > 4 {
		term = 4
	}
	bb.appendBits(0, term)
	for len(bb.bits)%8 != 0 {
		bb.appendBits(0, 1)
	}
	data := bb.bytes()
	pad := []byte{0xec, 0x11}
	for i := 0; len(data) < spec.dataBytes; i++ {
		data = append(data, pad[i%2])
	}

	// Split into blocks & interleave (all versions 1..6 Level M have equal block sizes)
	blkSize := spec.dataBytes / spec.blocks
	dataBlocks := make([][]byte, spec.blocks)
	ecBlocks := make([][]byte, spec.blocks)
	for i := 0; i < spec.blocks; i++ {
		db := data[i*blkSize : (i+1)*blkSize]
		dataBlocks[i] = db
		ecBlocks[i] = rsEncode(db, spec.ecPerBlock)
	}
	var finalCodewords []byte
	for i := 0; i < blkSize; i++ {
		for b := 0; b < spec.blocks; b++ {
			finalCodewords = append(finalCodewords, dataBlocks[b][i])
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for b := 0; b < spec.blocks; b++ {
			finalCodewords = append(finalCodewords, ecBlocks[b][i])
		}
	}

	n := spec.size
	modules := make([][]bool, n)
	isFunc := make([][]bool, n)
	for r := 0; r < n; r++ {
		modules[r] = make([]bool, n)
		isFunc[r] = make([]bool, n)
	}

	setFunc := func(r, c int, dark bool) {
		if r >= 0 && r < n && c >= 0 && c < n {
			modules[r][c] = dark
			isFunc[r][c] = true
		}
	}

	// Finder patterns + separators
	drawFinder := func(tr, tc int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				r, c := tr+dr, tc+dc
				if r < 0 || r >= n || c < 0 || c >= n {
					continue
				}
				dark := false
				if dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 {
					if dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4) {
						dark = true
					}
				}
				setFunc(r, c, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, n-7)
	drawFinder(n-7, 0)

	// Timing patterns
	for i := 8; i < n-8; i++ {
		dark := (i % 2) == 0
		setFunc(6, i, dark)
		setFunc(i, 6, dark)
	}

	// Alignment patterns
	for _, r := range spec.align {
		for _, c := range spec.align {
			if isFunc[r][c] {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					dist := maxInt(absInt(dr), absInt(dc))
					setFunc(r+dr, c+dc, dist != 1)
				}
			}
		}
	}

	// Reserve format info areas + dark module
	for i := 0; i <= 8; i++ {
		if !isFunc[8][i] {
			setFunc(8, i, false)
		}
		if !isFunc[i][8] {
			setFunc(i, 8, false)
		}
	}
	for i := n - 8; i < n; i++ {
		setFunc(8, i, false)
		setFunc(i, 8, false)
	}
	setFunc(n-8, 8, true) // Dark module

	// Place data bits in zigzag
	bitIdx := 0
	totalBits := len(finalCodewords) * 8
	upward := true
	for col := n - 1; col >= 1; col -= 2 {
		if col == 6 {
			col = 5
		}
		for i := 0; i < n; i++ {
			r := i
			if upward {
				r = n - 1 - i
			}
			for dx := 0; dx < 2; dx++ {
				c := col - dx
				if isFunc[r][c] {
					continue
				}
				dark := false
				if bitIdx < totalBits {
					dark = ((finalCodewords[bitIdx/8] >> uint(7-(bitIdx%8))) & 1) != 0
				}
				// Apply Mask 0: (r + c) % 2 == 0
				if (r+c)%2 == 0 {
					dark = !dark
				}
				modules[r][c] = dark
				bitIdx++
			}
		}
		upward = !upward
	}

	// Format bits for ECC Level M (00) + Mask 0 (000) -> data=00000 -> BCH=00000_0000000000 ^ 0x5412 = 0x5412
	const formatBits uint32 = 0x5412
	// Place format info (bit 14 = MSB near top-left)
	for i := 0; i <= 5; i++ {
		bit := ((formatBits >> uint(14-i)) & 1) != 0
		modules[8][i] = bit
		modules[n-1-i][8] = bit
	}
	modules[8][7] = ((formatBits >> 8) & 1) != 0
	modules[8][8] = ((formatBits >> 7) & 1) != 0
	modules[7][8] = ((formatBits >> 6) & 1) != 0
	modules[n-7][8] = ((formatBits >> 8) & 1) != 0
	modules[8][n-8] = ((formatBits >> 7) & 1) != 0
	modules[8][n-7] = ((formatBits >> 6) & 1) != 0

	for i := 0; i <= 5; i++ {
		bit := ((formatBits >> uint(5-i)) & 1) != 0
		modules[5-i][8] = bit
		modules[8][n-6+i] = bit
	}

	// Render PNG with 4-module quiet zone
	const quiet = 4
	grid := n + quiet*2
	scale := targetPx / grid
	if scale < 4 {
		scale = 4
	}
	imgSize := grid * scale
	img := image.NewGray(image.Rect(0, 0, imgSize, imgSize))
	white := color.Gray{Y: 255}
	black := color.Gray{Y: 0}
	for y := 0; y < imgSize; y++ {
		for x := 0; x < imgSize; x++ {
			img.SetGray(x, y, white)
		}
	}
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if !modules[r][c] {
				continue
			}
			x0 := (c + quiet) * scale
			y0 := (r + quiet) * scale
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetGray(x0+dx, y0+dy, black)
				}
			}
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

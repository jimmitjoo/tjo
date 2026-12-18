package images

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
)

const (
	maxWebPDimension = 16384
	maxVP8LLen       = 4096
	maxHuffmanBits   = 15
)

// WebPEncoderFunc encodes img into WebP format written to w. quality is 1-100
// (used by lossy encoders such as CWebPEncoder; ignored by lossless VP8L).
type WebPEncoderFunc func(ctx context.Context, w io.Writer, img image.Image, quality int) error

// DefaultWebPEncoder returns CWebPEncoder("cwebp") when cwebp is installed on
// PATH (providing lossy WebP compression honoring Variant.Quality), and falls
// back to pure-Go compressed lossless EncodeWebPLossless otherwise.
func DefaultWebPEncoder() WebPEncoderFunc {
	fn, _ := defaultWebPEncoderNamed()
	return fn
}

func defaultWebPEncoderNamed() (WebPEncoderFunc, string) {
	if p, err := exec.LookPath("cwebp"); err == nil && p != "" {
		return CWebPEncoder(p), "cwebp"
	}
	return EncodeWebPLossless, "vp8l-lossless"
}

// scanVP8L walks pixels once using greedy LZ77 backward references at distance 1
// (left pixel) and distance width (pixel above), invoking onRef or onLit without
// allocating an intermediate token slice.
func scanVP8L(
	pixels []uint32,
	width int,
	onRef func(lenCode int, extra uint32, nbits uint, distCode int),
	onLit func(r, g, b, a uint8),
) {
	total := len(pixels)
	for i := 0; i < total; {
		bestLen := 0
		bestDistCode := 0

		// Horizontal run: distance = 1 (VP8L plane code 2 -> prefix symbol 1).
		if i > 0 && pixels[i] == pixels[i-1] {
			l := matchLen(pixels, i, i-1, maxVP8LLen)
			if l >= 2 && l > bestLen {
				bestLen = l
				bestDistCode = 1
			}
		}
		// Vertical / row match: distance = width (VP8L plane code 1 -> prefix symbol 0).
		if i >= width && pixels[i] == pixels[i-width] {
			l := matchLen(pixels, i, i-width, maxVP8LLen)
			if l >= 2 && l > bestLen {
				bestLen = l
				bestDistCode = 0
			}
		}

		if bestLen >= 2 {
			lc, extra, nbits := vp8lLengthCode(bestLen)
			onRef(lc, extra, nbits, bestDistCode)
			i += bestLen
			continue
		}

		px := pixels[i]
		onLit(uint8(px), uint8(px>>8), uint8(px>>16), uint8(px>>24))
		i++
	}
}

// EncodeWebPLossless encodes img as a standard RFC 9649 WebP lossless (VP8L)
// image in pure Go with zero cgo or external binary dependencies, using the
// SubtractGreen transform, two-pass LZ77 backward references (horizontal and
// vertical scanline runs with zero token-slice allocation), and canonical
// Huffman prefix coding.
func EncodeWebPLossless(_ context.Context, w io.Writer, img image.Image, _ int) error {
	if img == nil {
		return errors.New("images: cannot encode nil image")
	}
	b := img.Bounds()
	width, height := b.Dx(), b.Dy()
	if width <= 0 || height <= 0 {
		return errors.New("images: image dimensions must be positive")
	}
	if width > maxWebPDimension || height > maxWebPDimension {
		return fmt.Errorf("images: WebP dimension %dx%d exceeds VP8L maximum %d", width, height, maxWebPDimension)
	}

	nrgba := toNRGBA(img)
	hasAlpha := imageHasAlpha(nrgba)
	total := width * height

	// Flatten pixels into packed uint32 (R|G<<8|B<<16|A<<24) after applying
	// SubtractGreen (R -= G, B -= G) for fast equality comparisons in LZ77.
	pixels := make([]uint32, total)
	for y := 0; y < height; y++ {
		srcRow := nrgba.Pix[y*nrgba.Stride : y*nrgba.Stride+width*4]
		dstRow := pixels[y*width : (y+1)*width]
		for x := 0; x < width; x++ {
			off := x * 4
			g := srcRow[off+1]
			r := srcRow[off] - g
			bl := srcRow[off+2] - g
			a := uint8(255)
			if hasAlpha {
				a = srcRow[off+3]
			}
			dstRow[x] = uint32(r) | uint32(g)<<8 | uint32(bl)<<16 | uint32(a)<<24
		}
	}

	// Pass 1: count symbol frequencies for all 5 Huffman alphabets without
	// materializing a token slice.
	var (
		freqG [280]int
		freqR [256]int
		freqB [256]int
		freqA [256]int
		freqD [40]int
	)
	scanVP8L(pixels, width,
		func(lenCode int, _ uint32, _ uint, distCode int) {
			freqG[256+lenCode]++
			freqD[distCode]++
		},
		func(r, g, bl, a uint8) {
			freqG[g]++
			freqR[r]++
			freqB[bl]++
			freqA[a]++
		},
	)

	codeG := buildVP8LCode(freqG[:])
	codeR := buildVP8LCode(freqR[:])
	codeB := buildVP8LCode(freqB[:])
	codeA := buildVP8LCode(freqA[:])
	codeD := buildVP8LCode(freqD[:])

	var bw lsbBitWriter
	// VP8L signature byte (0x2f).
	bw.writeBits(0x2f, 8)
	// 14-bit width-1, 14-bit height-1, 1-bit alpha_is_used, 3-bit version (0).
	bw.writeBits(uint64(width-1), 14)
	bw.writeBits(uint64(height-1), 14)
	if hasAlpha {
		bw.writeBits(1, 1)
	} else {
		bw.writeBits(0, 1)
	}
	bw.writeBits(0, 3)

	// Transforms: 1 = present, 2 = SUBTRACT_GREEN_TRANSFORM, 0 = no more transforms.
	bw.writeBits(1, 1)
	bw.writeBits(2, 2)
	bw.writeBits(0, 1)

	// No color cache (0), no meta prefix codes (0).
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)

	// Write the five canonical Huffman prefix code trees in VP8L order.
	writeVP8LPrefixCode(&bw, codeG)
	writeVP8LPrefixCode(&bw, codeR)
	writeVP8LPrefixCode(&bw, codeB)
	writeVP8LPrefixCode(&bw, codeA)
	writeVP8LPrefixCode(&bw, codeD)

	// Pass 2: stream encoded symbols directly into the bit writer.
	scanVP8L(pixels, width,
		func(lenCode int, extra uint32, nbits uint, distCode int) {
			sym := 256 + lenCode
			bw.writeBits(uint64(codeG.codes[sym]), uint(codeG.lengths[sym]))
			if nbits > 0 {
				bw.writeBits(uint64(extra), nbits)
			}
			bw.writeBits(uint64(codeD.codes[distCode]), uint(codeD.lengths[distCode]))
		},
		func(r, g, bl, a uint8) {
			bw.writeBits(uint64(codeG.codes[g]), uint(codeG.lengths[g]))
			bw.writeBits(uint64(codeR.codes[r]), uint(codeR.lengths[r]))
			bw.writeBits(uint64(codeB.codes[bl]), uint(codeB.lengths[bl]))
			bw.writeBits(uint64(codeA.codes[a]), uint(codeA.lengths[a]))
		},
	)

	vp8l := bw.bytes()
	pad := len(vp8l) & 1
	riffSize := uint32(4 + 8 + len(vp8l) + pad)

	var hdr [20]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], riffSize)
	copy(hdr[8:12], "WEBP")
	copy(hdr[12:16], "VP8L")
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(vp8l)))

	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.Write(vp8l); err != nil {
		return err
	}
	if pad == 1 {
		if _, err := w.Write([]byte{0}); err != nil {
			return err
		}
	}
	return nil
}

func matchLen(pix []uint32, cur, ref, limit int) int {
	maxL := len(pix) - cur
	if maxL > limit {
		maxL = limit
	}
	l := 0
	for l < maxL && pix[cur+l] == pix[ref+l] {
		l++
	}
	return l
}

// vp8lLengthCode encodes a copy length in [1..4096] into RFC 9649 prefix code
// [0..23] and extra bits.
func vp8lLengthCode(length int) (code int, extra uint32, nbits uint) {
	v := length - 1
	if v < 4 {
		return v, 0, 0
	}
	hb := bits.Len(uint(v)) - 1 // highest bit index (>= 2)
	nbits = uint(hb - 1)
	secondBit := (v >> nbits) & 1
	code = 2*hb + secondBit
	extra = uint32(v & ((1 << nbits) - 1))
	return code, extra, nbits
}

type vp8lPrefixCode struct {
	alphabetSize int
	lengths      []uint8
	codes        []uint16 // LSB-first bit-reversed canonical codes
	usedSyms     []int
}

func buildVP8LCode(freqs []int) vp8lPrefixCode {
	n := len(freqs)
	var used []int
	for i, f := range freqs {
		if f > 0 {
			used = append(used, i)
		}
	}
	pc := vp8lPrefixCode{
		alphabetSize: n,
		lengths:      make([]uint8, n),
		codes:        make([]uint16, n),
		usedSyms:     used,
	}
	if len(used) == 0 {
		pc.usedSyms = []int{0}
		return pc
	}
	if len(used) == 1 {
		// Single symbol uses 0 bits in the stream.
		return pc
	}
	if len(used) == 2 {
		pc.lengths[used[0]] = 1
		pc.lengths[used[1]] = 1
		pc.codes[used[0]] = 0
		pc.codes[used[1]] = 1
		return pc
	}

	lengths := buildLengthLimitedHuffman(freqs, maxHuffmanBits)
	pc.lengths = lengths
	assignCanonicalCodes(pc.lengths, pc.codes)
	return pc
}

type huffNode struct {
	freq  int
	sym   int
	left  *huffNode
	right *huffNode
}

type huffHeap []*huffNode

func (h huffHeap) Len() int           { return len(h) }
func (h huffHeap) Less(i, j int) bool { return h[i].freq < h[j].freq }
func (h huffHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *huffHeap) Push(x any)        { *h = append(*h, x.(*huffNode)) }
func (h *huffHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func buildLengthLimitedHuffman(freqs []int, maxBits int) []uint8 {
	n := len(freqs)
	lengths := make([]uint8, n)

	h := make(huffHeap, 0, n)
	for sym, f := range freqs {
		if f > 0 {
			h = append(h, &huffNode{freq: f, sym: sym})
		}
	}
	heap.Init(&h)
	for h.Len() > 1 {
		a := heap.Pop(&h).(*huffNode)
		b := heap.Pop(&h).(*huffNode)
		heap.Push(&h, &huffNode{freq: a.freq + b.freq, sym: -1, left: a, right: b})
	}
	var walk func(node *huffNode, depth int)
	walk = func(node *huffNode, depth int) {
		if node.sym >= 0 {
			if depth == 0 {
				depth = 1
			}
			lengths[node.sym] = uint8(depth)
			return
		}
		walk(node.left, depth+1)
		walk(node.right, depth+1)
	}
	walk(h[0], 0)

	// Clamp any code length > maxBits and restore exact Kraft sum == 1<<maxBits.
	exceeded := false
	for i, l := range lengths {
		if int(l) > maxBits {
			lengths[i] = uint8(maxBits)
			exceeded = true
		}
	}
	if !exceeded {
		return lengths
	}

	target := 1 << maxBits
	kraft := 0
	for _, l := range lengths {
		if l > 0 {
			kraft += 1 << (maxBits - int(l))
		}
	}
	// If over-subscribed (kraft > target), lengthen shortest codes of least-frequent symbols.
	type symFreq struct {
		sym  int
		freq int
	}
	var syms []symFreq
	for i, l := range lengths {
		if l > 0 {
			syms = append(syms, symFreq{sym: i, freq: freqs[i]})
		}
	}
	sort.Slice(syms, func(i, j int) bool { return syms[i].freq < syms[j].freq })
	for kraft > target {
		for _, sf := range syms {
			l := int(lengths[sf.sym])
			if l < maxBits {
				delta := 1 << (maxBits - l - 1)
				lengths[sf.sym] = uint8(l + 1)
				kraft -= delta
				if kraft <= target {
					break
				}
			}
		}
	}
	// If under-subscribed (kraft < target), shorten codes of most-frequent symbols.
	for kraft < target {
		for i := len(syms) - 1; i >= 0; i-- {
			sf := syms[i]
			l := int(lengths[sf.sym])
			if l > 1 {
				delta := 1 << (maxBits - l)
				if kraft+delta <= target {
					lengths[sf.sym] = uint8(l - 1)
					kraft += delta
					if kraft == target {
						break
					}
				}
			}
		}
	}
	return lengths
}

func assignCanonicalCodes(lengths []uint8, codes []uint16) {
	var blCount [maxHuffmanBits + 1]int
	maxL := 0
	for _, l := range lengths {
		if l > 0 {
			blCount[l]++
			if int(l) > maxL {
				maxL = int(l)
			}
		}
	}
	var nextCode [maxHuffmanBits + 1]uint16
	var code uint16
	for bitsLen := 1; bitsLen <= maxL; bitsLen++ {
		code = (code + uint16(blCount[bitsLen-1])) << 1
		nextCode[bitsLen] = code
	}
	for sym, l := range lengths {
		if l == 0 {
			continue
		}
		c := nextCode[l]
		nextCode[l]++
		codes[sym] = bits.Reverse16(c) >> (16 - l)
	}
}

var vp8lCodeLengthOrder = [19]int{
	17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
}

func writeVP8LPrefixCode(bw *lsbBitWriter, pc vp8lPrefixCode) {
	// Simple prefix code for 1 or 2 symbols when all symbols fit in 8 bits.
	if len(pc.usedSyms) == 1 && pc.usedSyms[0] <= 255 {
		sym := pc.usedSyms[0]
		bw.writeBits(1, 1) // is_simple = 1
		bw.writeBits(0, 1) // 1 symbol
		if sym <= 1 {
			bw.writeBits(0, 1)
			bw.writeBits(uint64(sym), 1)
		} else {
			bw.writeBits(1, 1)
			bw.writeBits(uint64(sym), 8)
		}
		return
	}
	if len(pc.usedSyms) == 2 && pc.usedSyms[0] <= 255 && pc.usedSyms[1] <= 255 {
		s0, s1 := pc.usedSyms[0], pc.usedSyms[1]
		bw.writeBits(1, 1) // is_simple = 1
		bw.writeBits(1, 1) // 2 symbols
		if s0 <= 1 {
			bw.writeBits(0, 1)
			bw.writeBits(uint64(s0), 1)
		} else {
			bw.writeBits(1, 1)
			bw.writeBits(uint64(s0), 8)
		}
		bw.writeBits(uint64(s1), 8)
		return
	}

	// Normal prefix code: RLE-encode pc.lengths up to the last non-zero symbol.
	lastNonZero := 0
	for i := len(pc.lengths) - 1; i >= 0; i-- {
		if pc.lengths[i] > 0 {
			lastNonZero = i
			break
		}
	}
	type clTok struct {
		sym   int
		extra uint32
		nbits uint
	}
	var clTokens []clTok
	var clFreq [19]int
	for i := 0; i <= lastNonZero; {
		l := pc.lengths[i]
		if l == 0 {
			run := 1
			for i+run <= lastNonZero && pc.lengths[i+run] == 0 {
				run++
			}
			for run > 0 {
				switch {
				case run >= 11:
					take := min(run, 138)
					clTokens = append(clTokens, clTok{sym: 18, extra: uint32(take - 11), nbits: 7})
					clFreq[18]++
					run -= take
				case run >= 3:
					take := min(run, 10)
					clTokens = append(clTokens, clTok{sym: 17, extra: uint32(take - 3), nbits: 3})
					clFreq[17]++
					run -= take
				default:
					clTokens = append(clTokens, clTok{sym: 0})
					clFreq[0]++
					run--
				}
			}
			i += 0
			for i <= lastNonZero && pc.lengths[i] == 0 {
				i++
			}
			continue
		}
		clTokens = append(clTokens, clTok{sym: int(l)})
		clFreq[l]++
		i++
		// Repeat previous non-zero length using symbol 16 (3..6 times).
		run := 0
		for i+run <= lastNonZero && pc.lengths[i+run] == l {
			run++
		}
		for run >= 3 {
			take := min(run, 6)
			clTokens = append(clTokens, clTok{sym: 16, extra: uint32(take - 3), nbits: 2})
			clFreq[16]++
			i += take
			run -= take
		}
	}

	// Build length-limited (<= 7 bits) Huffman tree for the code-length alphabet.
	var clLengths [19]uint8
	var clCodes [19]uint16
	clUsed := 0
	for _, f := range clFreq {
		if f > 0 {
			clUsed++
		}
	}
	if clUsed == 1 {
		for sym, f := range clFreq {
			if f > 0 {
				clLengths[sym] = 1
			}
		}
	} else {
		built := buildLengthLimitedHuffman(clFreq[:], 7)
		copy(clLengths[:], built)
	}
	assignCanonicalCodes(clLengths[:], clCodes[:])

	numCL := 4
	for i := 18; i >= 4; i-- {
		if clLengths[vp8lCodeLengthOrder[i]] > 0 {
			numCL = i + 1
			break
		}
	}

	bw.writeBits(0, 1) // is_simple = 0 (normal code)
	bw.writeBits(uint64(numCL-4), 4)
	for i := 0; i < numCL; i++ {
		bw.writeBits(uint64(clLengths[vp8lCodeLengthOrder[i]]), 3)
	}

	// Cap token reads via use_max_symbol so trailing zero lengths need not be emitted.
	if len(clTokens) >= 2 && lastNonZero < pc.alphabetSize-1 {
		maxSymVal := len(clTokens) - 2
		nbits := uint(2)
		for (1 << nbits) <= maxSymVal {
			nbits += 2
		}
		if nbits <= 16 {
			bw.writeBits(1, 1) // use_max_symbol = 1
			bw.writeBits(uint64((nbits-2)/2), 3)
			bw.writeBits(uint64(maxSymVal), nbits)
		} else {
			bw.writeBits(0, 1)
			// Emit remaining zeros explicitly if token stream somehow exceeded 16 bits.
			for rem := pc.alphabetSize - 1 - lastNonZero; rem > 0; {
				take := min(rem, 138)
				if take >= 11 && clLengths[18] > 0 {
					clTokens = append(clTokens, clTok{sym: 18, extra: uint32(take - 11), nbits: 7})
					rem -= take
				} else {
					clTokens = append(clTokens, clTok{sym: 0})
					rem--
				}
			}
		}
	} else {
		bw.writeBits(0, 1)
		// Pad remaining symbols up to alphabetSize with zeros if lastNonZero < alphabetSize-1.
		for rem := pc.alphabetSize - 1 - lastNonZero; rem > 0; {
			switch {
			case rem >= 11 && clLengths[18] > 0:
				take := min(rem, 138)
				clTokens = append(clTokens, clTok{sym: 18, extra: uint32(take - 11), nbits: 7})
				rem -= take
			case rem >= 3 && clLengths[17] > 0:
				take := min(rem, 10)
				clTokens = append(clTokens, clTok{sym: 17, extra: uint32(take - 3), nbits: 3})
				rem -= take
			default:
				clTokens = append(clTokens, clTok{sym: 0})
				rem--
			}
		}
	}

	for _, t := range clTokens {
		bw.writeBits(uint64(clCodes[t.sym]), uint(clLengths[t.sym]))
		if t.nbits > 0 {
			bw.writeBits(uint64(t.extra), t.nbits)
		}
	}
}

type lsbBitWriter struct {
	buf   []byte
	acc   uint64
	nbits uint
}

func (b *lsbBitWriter) writeBits(val uint64, n uint) {
	if n == 0 {
		return
	}
	b.acc |= (val & ((uint64(1) << n) - 1)) << b.nbits
	b.nbits += n
	for b.nbits >= 8 {
		b.buf = append(b.buf, byte(b.acc))
		b.acc >>= 8
		b.nbits -= 8
	}
}

func (b *lsbBitWriter) bytes() []byte {
	if b.nbits > 0 {
		b.buf = append(b.buf, byte(b.acc))
		b.acc = 0
		b.nbits = 0
	}
	return b.buf
}

func imageHasAlpha(img *image.NRGBA) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 3; x < len(row); x += 4 {
			if row[x] != 255 {
				return true
			}
		}
	}
	return false
}

// CWebPEncoder returns a WebPEncoderFunc that invokes the external cwebp binary
// for lossy WebP compression. If binPath is empty, "cwebp" is looked up on PATH.
func CWebPEncoder(binPath string) WebPEncoderFunc {
	if binPath == "" {
		binPath = "cwebp"
	}
	return func(ctx context.Context, w io.Writer, img image.Image, quality int) error {
		if quality <= 0 || quality > 100 {
			quality = defaultQuality
		}
		tmpDir, err := os.MkdirTemp("", "tjo-cwebp-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		inPath := filepath.Join(tmpDir, "in.png")
		outPath := filepath.Join(tmpDir, "out.webp")

		inFile, err := os.Create(inPath)
		if err != nil {
			return err
		}
		if err := png.Encode(inFile, img); err != nil {
			_ = inFile.Close()
			return err
		}
		if err := inFile.Close(); err != nil {
			return err
		}

		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, binPath, "-quiet", "-q", strconv.Itoa(quality), inPath, "-o", outPath)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("images: cwebp failed: %w (%s)", err, stderr.String())
		}
		outFile, err := os.Open(outPath)
		if err != nil {
			return err
		}
		defer outFile.Close()
		_, err = io.Copy(w, outFile)
		return err
	}
}

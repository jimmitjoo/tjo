package images

import (
	"bytes"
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
	"strconv"
)

const maxWebPDimension = 16384

// WebPEncoderFunc encodes img into WebP format written to w. quality is 1-100
// (ignored by lossless encoders).
type WebPEncoderFunc func(ctx context.Context, w io.Writer, img image.Image, quality int) error

// EncodeWebPLossless encodes img as a standard RFC 9649 WebP lossless (VP8L)
// image in pure Go with zero cgo or external binary dependencies.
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

	// No transforms (0), no color cache (0), no meta prefix codes (0).
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)
	bw.writeBits(0, 1)

	// Five canonical Huffman prefix code trees in VP8L order:
	// 1. Green + length + cache (alphabet 280): 8-bit flat codes for 0..255.
	writeFlat8BitNormalCode(&bw, 280)
	// 2. Red (alphabet 256): 8-bit flat codes for 0..255.
	writeFlat8BitNormalCode(&bw, 256)
	// 3. Blue (alphabet 256): 8-bit flat codes for 0..255.
	writeFlat8BitNormalCode(&bw, 256)
	// 4. Alpha (alphabet 256): 8-bit flat codes if transparent, else 1-symbol 255.
	if hasAlpha {
		writeFlat8BitNormalCode(&bw, 256)
	} else {
		writeSingleSymbolCode(&bw, 255)
	}
	// 5. Distance (alphabet 40): 1-symbol 0 (unused since no backward refs).
	writeSingleSymbolCode(&bw, 0)

	// Emit raw ARGB pixels using bit-reversed 8-bit canonical Huffman codes
	// in VP8L order: Green, Red, Blue, and (if hasAlpha) Alpha.
	pix := nrgba.Pix
	stride := nrgba.Stride
	for y := 0; y < height; y++ {
		row := pix[y*stride : y*stride+width*4]
		for x := 0; x < width; x++ {
			off := x * 4
			r := bits.Reverse8(row[off])
			g := bits.Reverse8(row[off+1])
			bl := bits.Reverse8(row[off+2])
			bw.writeBits(uint64(g), 8)
			bw.writeBits(uint64(r), 8)
			bw.writeBits(uint64(bl), 8)
			if hasAlpha {
				a := bits.Reverse8(row[off+3])
				bw.writeBits(uint64(a), 8)
			}
		}
	}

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

// writeSingleSymbolCode emits a VP8L simple prefix code containing one symbol.
func writeSingleSymbolCode(bw *lsbBitWriter, sym uint8) {
	bw.writeBits(1, 1) // is_simple = 1
	bw.writeBits(0, 1) // num_symbols - 1 = 0 (1 symbol)
	if sym <= 1 {
		bw.writeBits(0, 1) // is_first_8bits = 0
		bw.writeBits(uint64(sym), 1)
	} else {
		bw.writeBits(1, 1) // is_first_8bits = 1
		bw.writeBits(uint64(sym), 8)
	}
}

// writeFlat8BitNormalCode emits a VP8L normal prefix code where symbols 0..255
// all have code length 8 and any remaining symbols (up to alphabetSize) have
// code length 0. In canonical Huffman order this maps symbol s -> reverse8(s).
func writeFlat8BitNormalCode(bw *lsbBitWriter, alphabetSize int) {
	bw.writeBits(0, 1) // is_simple = 0 (normal code)

	// Code-length-code order in RFC 9649 Section 4.1:
	// [17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15]
	// We use symbols 8 (literal length 8) and 16 (repeat previous non-zero
	// length 3..6 times). Their positions in the order are 11 and 8, so we emit
	// 12 code-length-code lengths (num_code_lengths = 12 => write 12-4 = 8):
	//   index 8 (symbol 16): code length 1 (code 1)
	//   index 11 (symbol 8): code length 1 (code 0)
	// (Canonical order: symbol 8 < symbol 16, so symbol 8 -> bit 0, symbol 16 -> bit 1.)
	bw.writeBits(12-4, 4) // num_code_lengths - 4
	for i := 0; i < 12; i++ {
		if i == 8 || i == 11 {
			bw.writeBits(1, 3)
		} else {
			bw.writeBits(0, 3)
		}
	}

	// In RFC 9649 Section 4.1, max_symbol caps how many code-length tokens are
	// read (not the symbol count). We emit 44 tokens (1 literal + 43 repeats)
	// yielding exactly 256 symbols of length 8. For alphabetSize > 256 (280),
	// set max_symbol = 44 (= 2 + 42, with length_nbits = 2 + 2*2 = 6) so the
	// decoder stops after those 44 tokens and leaves symbols 256..279 at length 0.
	if alphabetSize > 256 {
		bw.writeBits(1, 1)  // use_max_symbol = 1
		bw.writeBits(2, 3)  // length_nbits = 2 + 2*2 = 6
		bw.writeBits(42, 6) // max_symbol = 2 + 42 = 44 tokens
	} else {
		bw.writeBits(0, 1) // use_max_symbol = 0 (stops when symbol == 256)
	}

	// Emit 256 symbols of code length 8:
	// 1 literal symbol 8 (1 bit: 0), then 255 repeats via symbol 16 (bit 1 + 2-bit extra).
	// 42 * 6 = 252 repeats + 1 * 3 = 3 repeats => 1 + 252 + 3 = 256 symbols!
	bw.writeBits(0, 1) // symbol 8 -> length 8 for symbol 0
	for i := 0; i < 42; i++ {
		bw.writeBits(1, 1) // symbol 16 (repeat previous)
		bw.writeBits(3, 2) // 3 + 3 = 6 repetitions
	}
	bw.writeBits(1, 1) // symbol 16
	bw.writeBits(0, 2) // 3 + 0 = 3 repetitions (total 1 + 252 + 3 = 256)
}

type lsbBitWriter struct {
	buf   []byte
	acc   uint64
	nbits uint
}

func (b *lsbBitWriter) writeBits(val uint64, n uint) {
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
// Kept opt-in so applications without cwebp work out of the box via
// EncodeWebPLossless.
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

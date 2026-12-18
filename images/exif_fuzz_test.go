package images

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// Crafted EXIF IFD offsets near 0x7FFFFFFF or 0xFFFFFFFF must never overflow
// int arithmetic or panic (including on 32-bit architectures).
func TestReadEXIFOrientationMaxOffsetDoesNotPanic(t *testing.T) {
	for _, badOff := range []uint32{0x7FFFFFFF, 0x7FFFFFFE, 0xFFFFFFFF, 0x80000000} {
		var tiff bytes.Buffer
		tiff.WriteString("Exif\x00\x00")
		tiff.WriteString("II")
		_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
		_ = binary.Write(&tiff, binary.LittleEndian, badOff)
		tiff.Write(make([]byte, 16))

		var jpg bytes.Buffer
		jpg.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
		_ = binary.Write(&jpg, binary.BigEndian, uint16(tiff.Len()+2))
		jpg.Write(tiff.Bytes())
		jpg.Write([]byte{0xFF, 0xD9})

		if got := readEXIFOrientation(jpg.Bytes()); got != 1 {
			t.Fatalf("readEXIFOrientation(offset=0x%x) = %d, want 1", badOff, got)
		}
	}
}

func FuzzReadEXIFOrientation(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x10, 'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 0xFF, 0xFF, 0xFF, 0x7F})
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x10, 'E', 'x', 'i', 'f', 0, 0, 'M', 'M', 0, 42, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Fuzz(func(t *testing.T, data []byte) {
		got := readEXIFOrientation(data)
		if got < 1 || got > 8 {
			t.Fatalf("orientation %d out of range 1..8", got)
		}
	})
}

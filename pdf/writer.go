// Package pdf generates PDF 1.4 invoices and receipts in pure Go with zero cgo,
// zero external binaries, and zero third-party dependencies.
package pdf

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
)

// ErrUnsupportedCharacter is returned when rendered invoice or receipt text
// contains a character outside Windows-1252 (WinAnsiEncoding), preventing
// silent replacement with '?' on legal fields.
var ErrUnsupportedCharacter = errors.New("pdf: character outside Windows-1252 cannot be rendered")

const (
	pageWidthPt  = 595.28 // A4 width in points (210 mm)
	pageHeightPt = 841.89 // A4 height in points (297 mm)
	marginLeft   = 48.0
	marginRight  = 48.0
	marginTop    = 52.0
	marginBottom = 52.0
)

type fontID string

const (
	fontRegular fontID = "/F1" // Helvetica (WinAnsiEncoding)
	fontBold    fontID = "/F2" // Helvetica-Bold (WinAnsiEncoding)
)

// document builds a multi-page A4 PDF 1.4 document using standard Type1
// Helvetica fonts with WinAnsiEncoding (supporting Swedish ÅÄÖåäö and EUR).
type document struct {
	title   string
	author  string
	pages   []*bytes.Buffer
	pageIdx int
	current *bytes.Buffer
}

func newDocument(title, author string) *document {
	d := &document{title: title, author: author}
	d.addPage()
	return d
}

func (d *document) addPage() {
	buf := &bytes.Buffer{}
	d.pages = append(d.pages, buf)
	d.pageIdx = len(d.pages) - 1
	d.current = buf
}

// setPage selects page index idx, appending new pages as needed.
func (d *document) setPage(idx int) {
	for len(d.pages) <= idx {
		d.pages = append(d.pages, &bytes.Buffer{})
	}
	d.pageIdx = idx
	d.current = d.pages[idx]
}

// drawText writes a single line at (x, y) where y is measured from bottom of page.
func (d *document) drawText(f fontID, size, x, y float64, text string) {
	d.drawTextColor(f, size, x, y, 0.12, 0.14, 0.18, text)
}

func (d *document) drawTextColor(f fontID, size, x, y, r, g, b float64, text string) {
	if text == "" {
		return
	}
	fmt.Fprintf(d.current, "BT %.3f %.3f %.3f rg %s %.2f Tf %.2f %.2f Td (%s) Tj ET\n",
		r, g, b, f, size, x, y, pdfEscape(encodeWinAnsi(text)))
}

// drawRightText right-aligns text so its right edge lands at rightX.
func (d *document) drawRightText(f fontID, size, rightX, y float64, text string) {
	d.drawRightTextColor(f, size, rightX, y, 0.12, 0.14, 0.18, text)
}

func (d *document) drawRightTextColor(f fontID, size, rightX, y, r, g, b float64, text string) {
	w := estimateTextWidth(f, size, text)
	x := rightX - w
	if x < marginLeft {
		x = marginLeft
	}
	d.drawTextColor(f, size, x, y, r, g, b, text)
}

// drawRightTextFit right-aligns text ending at rightX, scaling down the font
// size as needed so the rendered text fits strictly within [minX, rightX] and
// never collides with adjacent columns.
func (d *document) drawRightTextFit(f fontID, size, minX, rightX, y float64, text string) {
	if text == "" {
		return
	}
	maxW := rightX - minX
	w := estimateTextWidth(f, size, text)
	if maxW > 0 && w > maxW {
		size = size * (maxW / w)
		if size < 3.0 {
			size = 3.0
		}
		w = estimateTextWidth(f, size, text)
	}
	x := rightX - w
	if x < minX {
		x = minX
	}
	d.drawText(f, size, x, y, text)
}

func (d *document) drawLine(x1, y1, x2, y2, width, r, g, b float64) {
	fmt.Fprintf(d.current, "q %.2f w %.3f %.3f %.3f RG %.2f %.2f m %.2f %.2f l S Q\n",
		width, r, g, b, x1, y1, x2, y2)
}

func (d *document) fillRect(x, y, w, h, r, g, b float64) {
	fmt.Fprintf(d.current, "q %.3f %.3f %.3f rg %.2f %.2f %.2f %.2f re f Q\n",
		r, g, b, x, y, w, h)
}

// bytes serializes the document into a valid, Flate-compressed PDF 1.4 file
// with an exact xref table and trailer.
func (d *document) bytes() ([]byte, error) {
	// Object numbering:
	// 1: Catalog
	// 2: Pages
	// 3: Font /F1 (Helvetica, WinAnsiEncoding)
	// 4: Font /F2 (Helvetica-Bold, WinAnsiEncoding)
	// 5: Info dictionary
	// 6 + 2*i: Page i
	// 7 + 2*i: Content stream i
	var out bytes.Buffer
	// Binary comment on line 2 per PDF 1.4 spec Section 3.4.1.
	out.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")

	numPages := len(d.pages)
	totalObjs := 5 + 2*numPages
	offsets := make([]int, totalObjs+1)

	writeObj := func(id int, body string) {
		offsets[id] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeStreamObj := func(id int, raw []byte) error {
		var compressed bytes.Buffer
		zw := zlib.NewWriter(&compressed)
		if _, err := zw.Write(raw); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		offsets[id] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", id, compressed.Len())
		out.Write(compressed.Bytes())
		out.WriteString("\nendstream\nendobj\n")
		return nil
	}

	// 1: Catalog
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")

	// 2: Pages
	var kids strings.Builder
	for i := 0; i < numPages; i++ {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", 6+2*i)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids.String(), numPages))

	// 3 & 4: Type1 standard fonts with WinAnsiEncoding
	writeObj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")

	// 5: Info dictionary (UTF-16BE with BOM per PDF 1.4 Section 3.8.1 so
	// readers decode Unicode characters such as €, ÅÄÖ, and punctuation reliably).
	var info strings.Builder
	info.WriteString("<< /Producer (Tjo PDF)")
	if d.title != "" {
		fmt.Fprintf(&info, " /Title <%s>", encodePDFUTF16BEHex(d.title))
	}
	if d.author != "" {
		fmt.Fprintf(&info, " /Author <%s>", encodePDFUTF16BEHex(d.author))
	}
	info.WriteString(" >>")
	writeObj(5, info.String())

	// Pages + compressed content streams
	for i, pageBuf := range d.pages {
		pageObjID := 6 + 2*i
		streamObjID := 7 + 2*i
		writeObj(pageObjID, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>",
			pageWidthPt, pageHeightPt, streamObjID,
		))
		if err := writeStreamObj(streamObjID, pageBuf.Bytes()); err != nil {
			return nil, err
		}
	}

	xrefPos := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", totalObjs+1)
	out.WriteString("0000000000 65535 f \n")
	for id := 1; id <= totalObjs; id++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[id])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R /Info 5 0 R >>\nstartxref\n%d\n%%%%EOF\n",
		totalObjs+1, xrefPos)

	return out.Bytes(), nil
}

// encodePDFUTF16BEHex encodes s as uppercase hex UTF-16BE with a leading BOM
// (FEFF) for PDF text string dictionary entries (/Title, /Author).
func encodePDFUTF16BEHex(s string) string {
	units := utf16.Encode([]rune(s))
	var b strings.Builder
	b.Grow(4 + len(units)*4)
	b.WriteString("FEFF")
	for _, u := range units {
		fmt.Fprintf(&b, "%04X", u)
	}
	return b.String()
}

// winAnsiHigh maps all 27 defined Windows-1252 code points in 0x80..0x9F.
var winAnsiHigh = map[rune]byte{
	'\u20AC': 0x80, // €
	'\u201A': 0x82, // ‚
	'\u0192': 0x83, // ƒ
	'\u201E': 0x84, // „
	'\u2026': 0x85, // …
	'\u2020': 0x86, // †
	'\u2021': 0x87, // ‡
	'\u02C6': 0x88, // ˆ
	'\u2030': 0x89, // ‰
	'\u0160': 0x8A, // Š
	'\u2039': 0x8B, // ‹
	'\u0152': 0x8C, // Œ
	'\u017D': 0x8E, // Ž
	'\u2018': 0x91, // ‘
	'\u2019': 0x92, // ’
	'\u201C': 0x93, // “
	'\u201D': 0x94, // ”
	'\u2022': 0x95, // •
	'\u2013': 0x96, // en-dash
	'\u2014': 0x97, // em-dash
	'\u02DC': 0x98, // ˜
	'\u2122': 0x99, // ™
	'\u0161': 0x9A, // š
	'\u203A': 0x9B, // ›
	'\u0153': 0x9C, // œ
	'\u017E': 0x9E, // ž
	'\u0178': 0x9F, // Ÿ
}

func isWinAnsiRune(r rune) bool {
	if r == '\u00A0' || r == '\u202F' || r == '\t' || r == '\r' || r == '\n' || r == '\u2212' {
		return true
	}
	if (r >= 0x20 && r <= 0x7E) || (r >= 0xA0 && r <= 0xFF) {
		return true
	}
	_, ok := winAnsiHigh[r]
	return ok
}

// validateWinAnsi verifies every rune in s can be encoded in WinAnsiEncoding
// without loss, returning ErrUnsupportedCharacter otherwise.
func validateWinAnsi(field, s string) error {
	for _, r := range s {
		if !isWinAnsiRune(r) {
			return fmt.Errorf("%w: %s contains %q (U+%04X)", ErrUnsupportedCharacter, field, string(r), r)
		}
	}
	return nil
}

// encodeWinAnsi converts UTF-8 text into Windows-1252 bytes for PDF Type1
// WinAnsiEncoding, preserving Swedish ÅÄÖåäö, Nordic characters, EUR, and
// every printable Windows-1252 code point.
func encodeWinAnsi(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r == '\u00A0' || r == '\u202F' || r == '\t' || r == '\r' || r == '\n':
			out = append(out, ' ')
		case r >= 0x20 && r <= 0x7E:
			out = append(out, byte(r))
		case r >= 0xA0 && r <= 0xFF:
			out = append(out, byte(r))
		case r == '\u2212': // Unicode minus sign emitted by money.Money.Format
			out = append(out, '-')
		default:
			if b, ok := winAnsiHigh[r]; ok {
				out = append(out, b)
			} else {
				out = append(out, '?')
			}
		}
	}
	return out
}

func pdfEscape(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw) + 8)
	for _, c := range raw {
		switch c {
		case '\\', '(', ')':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			if c >= 0x20 && c <= 0x7E {
				b.WriteByte(c)
			} else {
				// Emit octal escape for high-bit WinAnsi bytes so the PDF
				// stream stays clean 7-bit ASCII before Flate compression.
				fmt.Fprintf(&b, "\\%03o", c)
			}
		}
	}
	return b.String()
}

// Standard Adobe Type 1 AFM widths (in 1/1000 em) for WinAnsi bytes 0x20..0xFF.
var helveticaWidths = [256]uint16{
	0x20: 278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278,
	0x30: 556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	0x40: 1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778,
	0x50: 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	0x60: 333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556,
	0x70: 556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584, 350,
	0x80: 556, 556, 222, 556, 333, 1000, 556, 556, 333, 1000, 667, 333, 1000, 556, 611, 556,
	0x90: 556, 222, 222, 333, 333, 350, 556, 1000, 333, 1000, 500, 333, 944, 556, 500, 667,
	0xA0: 278, 333, 556, 556, 556, 556, 260, 556, 333, 737, 370, 556, 584, 333, 737, 333,
	0xB0: 400, 584, 333, 333, 333, 556, 537, 278, 333, 333, 365, 556, 834, 834, 834, 611,
	0xC0: 667, 667, 667, 667, 667, 667, 1000, 722, 667, 667, 667, 667, 278, 278, 278, 278,
	0xD0: 722, 722, 778, 778, 778, 778, 778, 584, 778, 722, 722, 722, 722, 667, 667, 611,
	0xE0: 556, 556, 556, 556, 556, 556, 889, 500, 556, 556, 556, 556, 278, 278, 278, 278,
	0xF0: 556, 556, 556, 556, 556, 556, 556, 584, 611, 556, 556, 556, 556, 500, 556, 500,
}

var helveticaBoldWidths = [256]uint16{
	0x20: 278, 333, 474, 556, 556, 889, 722, 238, 333, 333, 389, 584, 278, 333, 278, 278,
	0x30: 556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 333, 333, 584, 584, 584, 611,
	0x40: 975, 722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778,
	0x50: 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 333, 278, 333, 584, 556,
	0x60: 333, 556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611,
	0x70: 611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500, 389, 280, 389, 584, 350,
	0x80: 556, 556, 278, 556, 500, 1000, 556, 556, 333, 1000, 667, 333, 1000, 556, 611, 556,
	0x90: 556, 278, 278, 500, 500, 350, 556, 1000, 333, 1000, 556, 333, 944, 556, 500, 667,
	0xA0: 278, 333, 556, 556, 556, 556, 280, 556, 333, 737, 370, 556, 584, 333, 737, 333,
	0xB0: 400, 584, 333, 333, 333, 611, 556, 278, 333, 333, 365, 556, 834, 834, 834, 611,
	0xC0: 722, 722, 722, 722, 722, 722, 1000, 722, 667, 667, 667, 667, 278, 278, 278, 278,
	0xD0: 722, 722, 778, 778, 778, 778, 778, 584, 778, 722, 722, 722, 722, 667, 667, 611,
	0xE0: 556, 556, 556, 556, 556, 556, 889, 556, 556, 556, 556, 556, 278, 278, 278, 278,
	0xF0: 611, 611, 611, 611, 611, 611, 611, 584, 611, 611, 611, 611, 611, 556, 611, 556,
}

// estimateTextWidth computes the exact rendered Helvetica / Helvetica-Bold
// width in points from Adobe Type 1 AFM metrics for WinAnsiEncoding.
func estimateTextWidth(f fontID, size float64, text string) float64 {
	table := &helveticaWidths
	if f == fontBold {
		table = &helveticaBoldWidths
	}
	var sum uint64
	for _, b := range encodeWinAnsi(text) {
		w := table[b]
		if w == 0 {
			w = 556
		}
		sum += uint64(w)
	}
	return float64(sum) * size / 1000.0
}

// wrapText splits text into lines fitting within maxWidth points, preserving
// explicit line breaks ('\n') and keeping non-breaking spaces (U+00A0, U+202F)
// from money.Money.Format intact.
func wrapText(f fontID, size, maxWidth float64, text string) []string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil
	}
	paragraphs := strings.Split(normalized, "\n")
	var lines []string
	for _, para := range paragraphs {
		trimmed := strings.TrimSpace(para)
		if trimmed == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, wrapParagraph(f, size, maxWidth, trimmed)...)
	}
	return lines
}

func wrapParagraph(f fontID, size, maxWidth float64, text string) []string {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t'
	})
	var lines []string
	var cur strings.Builder
	flushLongWord := func(word string) {
		var chunk strings.Builder
		for _, r := range word {
			next := chunk.String() + string(r)
			if chunk.Len() > 0 && estimateTextWidth(f, size, next) > maxWidth {
				lines = append(lines, chunk.String())
				chunk.Reset()
			}
			chunk.WriteRune(r)
		}
		if chunk.Len() > 0 {
			cur.WriteString(chunk.String())
		}
	}
	for _, w := range words {
		if cur.Len() == 0 {
			if estimateTextWidth(f, size, w) > maxWidth {
				flushLongWord(w)
			} else {
				cur.WriteString(w)
			}
			continue
		}
		candidate := cur.String() + " " + w
		if estimateTextWidth(f, size, candidate) <= maxWidth {
			cur.WriteByte(' ')
			cur.WriteString(w)
		} else {
			lines = append(lines, cur.String())
			cur.Reset()
			if estimateTextWidth(f, size, w) > maxWidth {
				flushLongWord(w)
			} else {
				cur.WriteString(w)
			}
		}
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return lines
}

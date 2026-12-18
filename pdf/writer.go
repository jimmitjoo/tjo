// Package pdf generates PDF 1.4 invoices and receipts in pure Go with zero cgo,
// zero external binaries, and zero third-party dependencies.
package pdf

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
)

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
	d.current = buf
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

	// 5: Info dictionary
	var info strings.Builder
	info.WriteString("<< /Producer (Tjo PDF)")
	if d.title != "" {
		fmt.Fprintf(&info, " /Title (%s)", pdfEscape(encodeWinAnsi(d.title)))
	}
	if d.author != "" {
		fmt.Fprintf(&info, " /Author (%s)", pdfEscape(encodeWinAnsi(d.author)))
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

// encodeWinAnsi converts UTF-8 text into Windows-1252 bytes for PDF Type1
// WinAnsiEncoding, preserving Swedish ÅÄÖåäö, Nordic characters, and EUR.
func encodeWinAnsi(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r == '\u00A0' || r == '\u202F' || r == '\t':
			out = append(out, ' ')
		case r >= 0x20 && r <= 0x7E:
			out = append(out, byte(r))
		case r >= 0xA0 && r <= 0xFF:
			// Latin-1 supplement (includes Å 0xC5, Ä 0xC4, Ö 0xD6, å 0xE5, ä 0xE4, ö 0xF6, é, £, §).
			out = append(out, byte(r))
		case r == '\u2212': // Unicode minus sign emitted by money.Money.Format
			out = append(out, '-')
		case r == '\u20AC': // Euro sign
			out = append(out, 0x80)
		case r == '\u2013':
			out = append(out, 0x96)
		case r == '\u2014':
			out = append(out, 0x97)
		case r == '\u2018':
			out = append(out, 0x91)
		case r == '\u2019':
			out = append(out, 0x92)
		case r == '\u201C':
			out = append(out, 0x93)
		case r == '\u201D':
			out = append(out, 0x94)
		case r == '\u2022':
			out = append(out, 0x95)
		case r == '\r' || r == '\n':
			out = append(out, ' ')
		default:
			out = append(out, '?')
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

// estimateTextWidth estimates rendered Helvetica width in points with a slight
// conservative margin so wrapped lines never exceed their column bounds in any
// PDF viewer.
func estimateTextWidth(f fontID, size float64, text string) float64 {
	var units float64
	for _, r := range text {
		switch r {
		case ' ', '\u00A0', '\u202F', 'i', 'l', 'I', '!', '.', ',', ':', ';', '\'', '|', 'j':
			units += 0.30
		case 'f', 'r', 't', '(', ')', '-', '\u2212', '/', '[', ']':
			units += 0.36
		case 'm', 'w', 'M', 'W', 'Ö', 'Ä', 'Å', '€', '%', '@':
			units += 0.84
		default:
			if r >= 'A' && r <= 'Z' {
				units += 0.72
			} else if r >= '0' && r <= '9' {
				units += 0.58
			} else {
				units += 0.56
			}
		}
	}
	if f == fontBold {
		units *= 1.07
	}
	return units * size
}

// wrapText splits text into lines fitting within maxWidth points while keeping
// non-breaking spaces (U+00A0, U+202F) from money.Money.Format intact.
func wrapText(f fontID, size, maxWidth float64, text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	words := strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r'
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

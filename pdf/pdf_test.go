package pdf_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems/localfs"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/pdf"
)

// extractPDFText decompresses every FlateDecode stream in raw PDF bytes and
// decodes PDF literal string operands (including WinAnsi octal escapes) into
// UTF-8 text so tests verify generated PDF text on any OS with zero external tools.
func extractPDFText(t *testing.T, raw []byte) string {
	t.Helper()
	var out strings.Builder
	pos := 0
	for {
		idx := bytes.Index(raw[pos:], []byte("stream\n"))
		if idx < 0 {
			break
		}
		start := pos + idx + len("stream\n")
		endRel := bytes.Index(raw[start:], []byte("\nendstream"))
		if endRel < 0 {
			t.Fatal("malformed PDF stream without endstream")
		}
		streamBytes := raw[start : start+endRel]
		pos = start + endRel + len("\nendstream")

		zr, err := zlib.NewReader(bytes.NewReader(streamBytes))
		if err != nil {
			t.Fatalf("zlib.NewReader on PDF stream failed: %v", err)
		}
		plain, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			t.Fatalf("reading decompressed PDF stream: %v", err)
		}
		out.WriteString(decodePDFStrings(plain))
		out.WriteByte('\n')
	}
	return out.String()
}

func decodePDFStrings(content []byte) string {
	var out strings.Builder
	for i := 0; i < len(content); i++ {
		if content[i] != '(' {
			continue
		}
		i++
		var winAnsi []byte
		for i < len(content) && content[i] != ')' {
			if content[i] == '\\' && i+1 < len(content) {
				i++
				if content[i] >= '0' && content[i] <= '7' && i+2 < len(content) {
					v, err := strconv.ParseUint(string(content[i:i+3]), 8, 8)
					if err == nil {
						winAnsi = append(winAnsi, byte(v))
						i += 3
						continue
					}
				}
				winAnsi = append(winAnsi, content[i])
			} else {
				winAnsi = append(winAnsi, content[i])
			}
			i++
		}
		out.WriteString(winAnsiToUTF8(winAnsi))
		out.WriteByte('\n')
	}
	return out.String()
}

func winAnsiToUTF8(b []byte) string {
	var out strings.Builder
	for _, c := range b {
		switch {
		case c == 0x80:
			out.WriteRune('\u20AC')
		case c >= 0x20 && c <= 0x7E:
			out.WriteByte(c)
		case c >= 0xA0:
			out.WriteRune(rune(c))
		default:
			out.WriteByte(' ')
		}
	}
	return out.String()
}

func validateWithExternalTools(t *testing.T, pdfBytes []byte, wantSubstrings ...string) {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(tmp, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if qpdfPath, err := exec.LookPath("qpdf"); err == nil {
		if out, err := exec.Command(qpdfPath, "--check", tmp).CombinedOutput(); err != nil {
			t.Fatalf("qpdf --check failed: %v\n%s", err, out)
		}
	}
	if pdftotextPath, err := exec.LookPath("pdftotext"); err == nil {
		out, err := exec.Command(pdftotextPath, tmp, "-").CombinedOutput()
		if err != nil {
			t.Fatalf("pdftotext failed: %v\n%s", err, out)
		}
		extracted := string(out)
		for _, want := range wantSubstrings {
			if !strings.Contains(extracted, want) {
				t.Errorf("pdftotext output missing %q:\n%s", want, extracted)
			}
		}
	}
}

func sek(minor int64) money.Money { return money.New(minor, "SEK") }
func eur(minor int64) money.Money { return money.New(minor, "EUR") }

func TestSwedishLegalInvoicePDF(t *testing.T) {
	inv := pdf.Invoice{
		Locale:      "sv-SE",
		Number:      "INV-2026-0042",
		OrderNumber: "ORD-1008",
		IssueDate:   time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:     time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller: pdf.Party{
			Name:      "Hylde Handel AB",
			Address:   []string{"Storgatan 12", "114 55 Stockholm", "Sverige"},
			OrgNumber: "559123-4567",
			VATNumber: "SE559123456701",
			Email:     "faktura@hylde.example",
			Seat:      "Stockholm",
			FSkatt:    true,
		},
		Buyer: pdf.Party{
			Name:    "Åsa Österberg",
			Address: []string{"Körsbärsvägen 4", "411 03 Göteborg"},
			Email:   "asa@example.se",
		},
		Lines: []pdf.LineItem{
			{Description: "Kaffekvarn i rostfritt stål (svart)", Quantity: "1", UnitPrice: sek(100000), VATBasisPts: 2500, Total: sek(100000)},
			{Description: "Hantverksrostade bönor 500g", Quantity: "2", UnitPrice: sek(10000), VATBasisPts: 1200, Total: sek(20000)},
			{Description: "Kaffehandbok (tryckt bok)", Quantity: "1", UnitPrice: sek(20000), VATBasisPts: 600, Total: sek(20000)},
			{Description: "Kampanjrabatt", Quantity: "1", UnitPrice: sek(-10000), VATBasisPts: 2500, Total: sek(-10000)},
		},
		VATBreakdown: []pdf.VATLine{
			{BasisPts: 2500, Net: sek(90000), VAT: sek(22500), Gross: sek(112500)},
			{BasisPts: 1200, Net: sek(20000), VAT: sek(2400), Gross: sek(22400)},
			{BasisPts: 600, Net: sek(20000), VAT: sek(1200), Gross: sek(21200)},
		},
		Subtotal: sek(130000),
		VATTotal: sek(26100),
		Total:    sek(156100),
		Payment: pdf.PaymentInfo{
			Bankgiro:  "5123-4567",
			Swish:     "123 456 78 90",
			Reference: "202600428",
			Terms:     "30 dagar netto",
		},
		Notes: "Tack för din beställning! Vid frågor kontakta vår kundtjänst.",
	}

	raw, err := pdf.RenderInvoice(inv)
	if err != nil {
		t.Fatalf("RenderInvoice error = %v", err)
	}
	if !bytes.HasPrefix(raw, []byte("%PDF-1.4\n")) {
		t.Fatalf("missing PDF-1.4 header")
	}

	mustContain := []string{
		"FAKTURA",
		"SEK",
		"INV-2026-0042",
		"ORD-1008",
		"2026-12-18",
		"2027-01-17",
		"Hylde Handel AB",
		"SE559123456701",
		"Godkänd för F-skatt",
		"Åsa Österberg",
		"Körsbärsvägen 4",
		"Göteborg",
		"Kaffekvarn i rostfritt stål",
		"Hantverksrostade bönor",
		"-100,00 kr",
		"25%",
		"12%",
		"6%",
		"1 300,00 kr",
		"261,00 kr",
		"1 561,00 kr",
		"Bankgiro: 5123-4567",
		"202600428",
		"Sida 1 / 1",
	}

	extracted := extractPDFText(t, raw)
	for _, want := range mustContain {
		if !strings.Contains(extracted, want) {
			t.Errorf("extracted PDF text missing %q:\n%s", want, extracted)
		}
	}
	if strings.Contains(extracted, "?") {
		t.Errorf("unexpected replacement '?' in extracted PDF text:\n%s", extracted)
	}

	validateWithExternalTools(t, raw, mustContain...)
}

func TestReverseChargeEnglishInvoiceAndReceiptAndPagination(t *testing.T) {
	// 1. English B2B reverse charge invoice in EUR with fractional VAT rate helper.
	enInv, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:        "en-US",
		Number:        "EU-2026-09",
		IssueDate:     time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:       time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:        pdf.Party{Name: "Nordic Cloud AB", VATNumber: "SE559123456701"},
		Buyer:         pdf.Party{Name: "Berlin GmbH", VATNumber: "DE123456789"},
		Lines:         []pdf.LineItem{{Description: "Platform subscription", Quantity: "1", UnitPrice: eur(50000), VATBasisPts: 0, Total: eur(50000)}},
		Subtotal:      eur(50000),
		VATTotal:      eur(0),
		Total:         eur(50000),
		ReverseCharge: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	enText := extractPDFText(t, enInv)
	for _, want := range []string{"INVOICE", "EUR", "EU-2026-09", "DE123456789", "Reverse charge", "\u20AC500.00", "\u20AC0.00"} {
		if !strings.Contains(enText, want) {
			t.Errorf("English reverse charge PDF missing %q:\n%s", want, enText)
		}
	}
	validateWithExternalTools(t, enInv, "INVOICE", "EU-2026-09", "Reverse charge")

	// 2. Receipt PDF with fractional VAT basis points (5.5% -> 5,5% in sv-SE).
	recBytes, err := pdf.RenderReceipt(pdf.Receipt{
		Locale:        "sv-SE",
		Number:        "REC-991",
		OrderNumber:   "ORD-991",
		PaidAt:        time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC),
		PaymentMethod: "Swish",
		Seller:        pdf.Party{Name: "Hylde Handel AB", VATNumber: "SE559123456701", FSkatt: true},
		Buyer:         pdf.Party{Name: "Klara Lind"},
		Lines:         []pdf.LineItem{{Description: "Kopp", Quantity: "1", UnitPrice: sek(15000), VATBasisPts: 550, Total: sek(15000)}},
		Total:         sek(15000),
	})
	if err != nil {
		t.Fatal(err)
	}
	recText := extractPDFText(t, recBytes)
	for _, want := range []string{"KVITTO", "REC-991", "Swish", "Betalt belopp", "5,5%", "150,00 kr"} {
		if !strings.Contains(recText, want) {
			t.Errorf("Receipt PDF missing %q:\n%s", want, recText)
		}
	}
	validateWithExternalTools(t, recBytes, "KVITTO", "REC-991", "Swish")

	// 3. Multi-page invoice with 55 line items spans multiple pages cleanly.
	lines := make([]pdf.LineItem, 55)
	for i := range lines {
		lines[i] = pdf.LineItem{
			Description: fmt.Sprintf("Produktlinje nummer %d med svensk text åäö", i+1),
			Quantity:    "1",
			UnitPrice:   sek(1000),
			VATBasisPts: 2500,
			Total:       sek(1000),
		}
	}
	multi, err := pdf.RenderInvoice(pdf.Invoice{
		Locale: "sv-SE",
		Number: "MULTI-1",
		Seller: pdf.Party{Name: "Hylde Handel AB"},
		Lines:  lines,
		Total:  sek(55000),
	})
	if err != nil {
		t.Fatal(err)
	}
	multiText := extractPDFText(t, multi)
	if !strings.Contains(multiText, "Sida 1 / 2") || !strings.Contains(multiText, "Sida 2 / 2") {
		t.Fatalf("expected 2-page pagination markers, got:\n%s", multiText)
	}
	validateWithExternalTools(t, multi, "Sida 1 / 2", "Sida 2 / 2", "Produktlinje nummer 55")
}

func TestValidationRefusesMixedCurrenciesAndInvalidInputs(t *testing.T) {
	// Mixed currencies between line items and total must fail.
	_, err := pdf.RenderInvoice(pdf.Invoice{
		Number: "INV-1",
		Seller: pdf.Party{Name: "Shop AB"},
		Lines:  []pdf.LineItem{{Description: "Item", Quantity: "1", Total: sek(1000)}},
		Total:  eur(1000),
	})
	if !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("mixed currency err = %v, want money.ErrCurrencyMismatch", err)
	}

	// Negative VAT basis points must fail.
	_, err = pdf.RenderReceipt(pdf.Receipt{
		Number: "REC-1",
		Seller: pdf.Party{Name: "Shop AB"},
		Lines:  []pdf.LineItem{{Description: "Item", Quantity: "1", VATBasisPts: -500, Total: sek(1000)}},
		Total:  sek(1000),
	})
	if err == nil {
		t.Fatal("expected error for negative VAT basis points")
	}

	// Missing required fields must fail.
	if _, err := pdf.RenderInvoice(pdf.Invoice{Seller: pdf.Party{Name: "Shop AB"}, Lines: []pdf.LineItem{{Description: "X"}}}); err == nil {
		t.Fatal("expected error for empty Number")
	}
	if _, err := pdf.RenderInvoice(pdf.Invoice{Number: "1", Lines: []pdf.LineItem{{Description: "X"}}}); err == nil {
		t.Fatal("expected error for empty Seller.Name")
	}
	if _, err := pdf.RenderInvoice(pdf.Invoice{Number: "1", Seller: pdf.Party{Name: "Shop AB"}}); err == nil {
		t.Fatal("expected error for empty Lines")
	}
}

func TestStoreAndAttachHelpers(t *testing.T) {
	ctx := context.Background()
	raw, err := pdf.RenderReceipt(pdf.Receipt{
		Number: "REC-1",
		Seller: pdf.Party{Name: "Shop AB"},
		Lines:  []pdf.LineItem{{Description: "Item", Quantity: "1", Total: sek(1000)}},
		Total:  sek(1000),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Store in memfs.
	fs := memfs.New()
	key, err := pdf.Store(ctx, fs, "invoices/2026", "REC-1", raw)
	if err != nil {
		t.Fatalf("Store error = %v", err)
	}
	if key != "invoices/2026/REC-1.pdf" {
		t.Fatalf("key = %q, want invoices/2026/REC-1.pdf", key)
	}
	if !bytes.Equal(fs.File(key), raw) {
		t.Fatal("stored PDF bytes did not match rendered bytes")
	}

	// Storing again to the same key must fail with ErrAlreadyExists (archived invoices are immutable).
	if _, err := pdf.Store(ctx, fs, "invoices/2026", "REC-1", raw); !errors.Is(err, pdf.ErrAlreadyExists) {
		t.Fatalf("duplicate Store(memfs) err = %v, want pdf.ErrAlreadyExists", err)
	}

	// Same immutability guarantee on localfs.
	disk, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if _, err := pdf.Store(ctx, disk, "invoices/2026", "REC-1", raw); err != nil {
		t.Fatalf("Store(localfs) err = %v", err)
	}
	if _, err := pdf.Store(ctx, disk, "invoices/2026", "REC-1", raw); !errors.Is(err, pdf.ErrAlreadyExists) {
		t.Fatalf("duplicate Store(localfs) err = %v, want pdf.ErrAlreadyExists", err)
	}

	// Path traversal is refused.
	if _, err := pdf.Store(ctx, fs, "../escape", "a.pdf", raw); err == nil {
		t.Fatal("expected error for traversal folder")
	}

	// Attach to tjo.MailMessage and clean up cleanly.
	msg := &tjo.MailMessage{To: "buyer@example.com", Subject: "Your receipt"}
	cleanup, err := pdf.Attach(msg, "kvitto-1", raw)
	if err != nil {
		t.Fatalf("Attach error = %v", err)
	}
	if len(msg.Attachments) != 1 || !strings.HasSuffix(msg.Attachments[0], "kvitto-1.pdf") {
		t.Fatalf("unexpected Attachments: %v", msg.Attachments)
	}
	gotBytes, err := os.ReadFile(msg.Attachments[0])
	if err != nil || !bytes.Equal(gotBytes, raw) {
		t.Fatalf("attached file unreadable or mismatched: err=%v", err)
	}
	cleanup()
	if _, err := os.Stat(msg.Attachments[0]); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove temporary attachment file")
	}
}

func TestPDFHasNoExternalBinaryOrThirdPartyPDFDeps(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}
	out, err := exec.Command(gobin, "list", "-f", "{{range .Imports}}{{.}}\n{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range strings.Fields(string(out)) {
		if strings.Contains(imp, ".") && !strings.HasPrefix(imp, "github.com/jimmitjoo/tjo") {
			t.Errorf("pdf directly imports third-party package %s", imp)
		}
	}
}

type pdfTextOp struct {
	page int
	x, y float64
	size float64
	text string
}

// extractPDFTextOps parses every BT ... Tf x y Td (...) Tj ET operation from
// every page stream so tests can assert page bounds and non-overlap.
func extractPDFTextOps(t *testing.T, raw []byte) []pdfTextOp {
	t.Helper()
	var ops []pdfTextOp
	pos := 0
	page := 0
	for {
		idx := bytes.Index(raw[pos:], []byte("stream\n"))
		if idx < 0 {
			break
		}
		page++
		start := pos + idx + len("stream\n")
		endRel := bytes.Index(raw[start:], []byte("\nendstream"))
		if endRel < 0 {
			t.Fatal("malformed PDF stream")
		}
		zr, err := zlib.NewReader(bytes.NewReader(raw[start : start+endRel]))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			t.Fatal(err)
		}
		pos = start + endRel + len("\nendstream")

		for _, line := range strings.Split(string(plain), "\n") {
			if !strings.HasPrefix(line, "BT ") || !strings.Contains(line, " Td (") {
				continue
			}
			var r, g, b, size, x, y float64
			var font string
			if _, err := fmt.Sscanf(line, "BT %f %f %f rg %s %f Tf %f %f Td", &r, &g, &b, &font, &size, &x, &y); err != nil {
				continue
			}
			txt := strings.TrimSpace(decodePDFStrings([]byte(line)))
			ops = append(ops, pdfTextOp{page: page, x: x, y: y, size: size, text: txt})
		}
	}
	return ops
}

// Long buyer names, addresses, payment terms, seller footers, and multi-page
// notes must wrap cleanly and stay inside A4 printable margins on every page.
func TestLayoutNeverOverflowsOrOverlapsPageBounds(t *testing.T) {
	longNotes := strings.Repeat("Detta är en mycket lång betalnings- och leveransanteckning med åäö som måste radbrytas över flera sidor utan att falla utanför marginalerna. ", 80)
	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:      "sv-SE",
		Number:      "INV-2026-OVERFLOW-0001",
		OrderNumber: "ORD-VERY-LONG-ORDER-REFERENCE-2026-99887766",
		IssueDate:   time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:     time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller: pdf.Party{
			Name:      "Nordiska Specialkaffe och Hantverksrosteri i Stockholm Aktiebolag",
			Address:   []string{"Långa Industrigatan 123 B, Byggnad 4, Plan 5", "114 55 Stockholm, Sverige"},
			OrgNumber: "559123-4567",
			VATNumber: "SE559123456701",
			Email:     "ekonomi-och-fakturering@nordiskaspecialkaffe.example",
			Phone:     "+46 8 555 123 45",
			Seat:      "Stockholm",
			FSkatt:    true,
		},
		Buyer: pdf.Party{
			Name:      "Svenska Aktiebolaget för Extremt Långa Företagsnamn och Logistiklösningar AB",
			Address:   []string{"Att: Ekonomiavdelningen för leverantörsfakturor och mottagning", "Körsbärsallén 999, Lägenhet 1402, 411 03 Göteborg"},
			OrgNumber: "556999-8877",
			VATNumber: "SE556999887701",
			Email:     "leverantorsfakturor.ekonomi@extremtlangtforetagsnamn.example",
		},
		Lines: []pdf.LineItem{
			{Description: "Produkt med normalt namn", Quantity: "1", UnitPrice: sek(10000), VATBasisPts: 2500, Total: sek(10000)},
		},
		Subtotal: sek(10000),
		VATTotal: sek(2500),
		Total:    sek(12500),
		Payment: pdf.PaymentInfo{
			Bankgiro:  "5123-4567",
			Reference: "202600428999111222",
			Terms:     "30 dagar netto, dröjsmålsränta 8% plus gällande referensränta efter förfallodatum",
		},
		Notes: longNotes,
	})
	if err != nil {
		t.Fatalf("RenderInvoice error = %v", err)
	}

	ops := extractPDFTextOps(t, raw)
	if len(ops) == 0 {
		t.Fatal("no text ops extracted")
	}
	for _, op := range ops {
		if op.x < 47.0 {
			t.Errorf("page %d: text %q starts past left margin (x=%.2f)", op.page, op.text, op.x)
		}
		if op.y < 24.0 || op.y > 815.0 {
			t.Errorf("page %d: text %q falls outside vertical page bounds (y=%.2f)", op.page, op.text, op.y)
		}
		// Conservative rough width check so long unwrapped strings fail this test.
		approxEnd := op.x + float64(len([]rune(op.text)))*op.size*0.48
		if approxEnd > 575.0 {
			t.Errorf("page %d: text %q overflows right margin (x=%.1f approxEnd=%.1f)", op.page, op.text, op.x, approxEnd)
		}
	}
	validateWithExternalTools(t, raw, "INV-2026-OVERFLOW-0001")
}

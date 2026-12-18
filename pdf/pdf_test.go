package pdf_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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
	"github.com/jimmitjoo/tjo/tax"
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

var winAnsi80To9F = [32]rune{
	0x20AC, '?', 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, '?', 0x017D, '?',
	'?', 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, '?', 0x017E, 0x0178,
}

func winAnsiToUTF8(b []byte) string {
	var out strings.Builder
	for _, c := range b {
		switch {
		case c >= 0x80 && c <= 0x9F:
			out.WriteRune(winAnsi80To9F[c-0x80])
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
		// Totals and VAT breakdown are computed automatically via tax.Calculate.
		Lines: []pdf.LineItem{
			{Description: "Kaffekvarn i rostfritt stål (svart)", Quantity: 1, UnitPrice: sek(100000), VATRate: 2500},
			{Description: "Hantverksrostade bönor 500g", Quantity: 2, Unit: "st", UnitPrice: sek(10000), VATRate: 1200},
			{Description: "Kaffehandbok (tryckt bok)", Quantity: 1, UnitPrice: sek(20000), VATRate: 600},
			{Description: "Kampanjrabatt", Quantity: 1, UnitPrice: sek(-10000), VATRate: 2500},
		},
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

	// Expected totals computed by tax.Calculate:
	// 25%: net 900,00 kr, vat 225,00 kr, gross 1 125,00 kr
	// 12%: net 200,00 kr, vat 24,00 kr,  gross 224,00 kr
	// 6%:  net 200,00 kr, vat 12,00 kr,  gross 212,00 kr
	// Total: net 1 300,00 kr, vat 261,00 kr, gross 1 561,00 kr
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
		"2 st",
		"-100,00 kr",
		"25%",
		"12%",
		"6%",
		"900,00 kr",
		"225,00 kr",
		"1 125,00 kr",
		"24,00 kr",
		"12,00 kr",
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

func TestInclusiveAndPerOrderTaxCalculation(t *testing.T) {
	// B2C inclusive pricing: 3 lines of 100,00 kr incl. 25% VAT = 300,00 kr gross,
	// 240,00 kr net, 60,00 kr VAT.
	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-B2C-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Butik AB", VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Klara Lind"},
		Lines: []pdf.LineItem{
			{Description: "Mugg", Quantity: 3, UnitPrice: sek(10000), VATRate: 2500},
		},
		Tax: tax.Options{Inclusive: true, PerOrder: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice error = %v", err)
	}
	extracted := extractPDFText(t, raw)
	for _, want := range []string{"240,00 kr", "60,00 kr", "300,00 kr"} {
		if !strings.Contains(extracted, want) {
			t.Errorf("B2C inclusive PDF missing %q:\n%s", want, extracted)
		}
	}
	validateWithExternalTools(t, raw, "240,00 kr", "60,00 kr", "300,00 kr")
}

func TestReverseChargeEnglishInvoiceAndReceiptAndPagination(t *testing.T) {
	// 1. English B2B reverse charge invoice in EUR with inclusive price stripped of VAT.
	enInv, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "en-US",
		Number:    "EU-2026-09",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:   time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Nordic Cloud AB", VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Berlin GmbH", VATNumber: "DE123456789"},
		Lines:     []pdf.LineItem{{Description: "Platform subscription", Quantity: 1, UnitPrice: eur(62500), VATRate: 2500}},
		Tax:       tax.Options{Inclusive: true, ReverseCharge: true},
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
	validateWithExternalTools(t, enInv, "INVOICE", "EU-2026-09", "Reverse charge", "\u20AC500.00")

	// 1b. Swedish reverse charge wording must say "Omvänd betalningsskyldighet".
	svRC, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "EU-2026-10",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Nordic Cloud AB", VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Berlin GmbH", VATNumber: "DE123456789"},
		Lines:     []pdf.LineItem{{Description: "Konsulttimmar", Quantity: 2, Unit: "h", UnitPrice: sek(100000), VATRate: 2500}},
		Tax:       tax.Options{ReverseCharge: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	svRCText := extractPDFText(t, svRC)
	if !strings.Contains(svRCText, "Omvänd betalningsskyldighet") {
		t.Errorf("Swedish reverse charge PDF missing 'Omvänd betalningsskyldighet':\n%s", svRCText)
	}

	// 2. Receipt PDF with fractional VAT basis points (5.5% -> 5,5% in sv-SE), no buyer name required.
	recBytes, err := pdf.RenderReceipt(pdf.Receipt{
		Locale:        "sv-SE",
		Number:        "REC-991",
		OrderNumber:   "ORD-991",
		PaidAt:        time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC),
		PaymentMethod: "Swish",
		Seller:        pdf.Party{Name: "Hylde Handel AB", VATNumber: "SE559123456701", FSkatt: true},
		Lines:         []pdf.LineItem{{Description: "Kopp", Quantity: 1, UnitPrice: sek(15000), VATRate: 550}},
		Tax:           tax.Options{Inclusive: true},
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
			Quantity:    1,
			UnitPrice:   sek(1000),
			VATRate:     2500,
		}
	}
	multi, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "MULTI-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Hylde Handel AB", VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Kund AB"},
		Lines:     lines,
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

func TestValidationRefusesMixedCurrenciesAndMissingLegalFields(t *testing.T) {
	validDate := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	validSeller := pdf.Party{Name: "Shop AB", VATNumber: "SE559123456701"}
	validBuyer := pdf.Party{Name: "Buyer AB"}
	validLine := pdf.LineItem{Description: "Item", Quantity: 1, UnitPrice: sek(1000), VATRate: 2500}

	// Mixed currencies between line items must fail with money.ErrCurrencyMismatch.
	_, err := pdf.RenderInvoice(pdf.Invoice{
		Number:    "INV-1",
		IssueDate: validDate,
		Seller:    validSeller,
		Buyer:     validBuyer,
		Lines: []pdf.LineItem{
			{Description: "Item 1", Quantity: 1, UnitPrice: sek(1000), VATRate: 2500},
			{Description: "Item 2", Quantity: 1, UnitPrice: eur(1000), VATRate: 2500},
		},
	})
	if !errors.Is(err, money.ErrCurrencyMismatch) {
		t.Fatalf("mixed currency err = %v, want money.ErrCurrencyMismatch", err)
	}

	// Negative VAT rate must fail.
	_, err = pdf.RenderReceipt(pdf.Receipt{
		Number: "REC-1",
		PaidAt: validDate,
		Seller: validSeller,
		Lines:  []pdf.LineItem{{Description: "Item", Quantity: 1, UnitPrice: sek(1000), VATRate: -500}},
	})
	if err == nil {
		t.Fatal("expected error for negative VAT rate")
	}

	// Missing mandatory ML 17 kap. invoice fields must fail.
	cases := []struct {
		name string
		inv  pdf.Invoice
	}{
		{
			name: "empty Number",
			inv:  pdf.Invoice{IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing IssueDate",
			inv:  pdf.Invoice{Number: "INV-1", Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "empty Seller.Name",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{VATNumber: "SE559123456701"}, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "empty Buyer.Name",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Seller.VATNumber when VAT applies",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Shop AB"}, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Seller.VATNumber under ReverseCharge",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Shop AB"}, Buyer: pdf.Party{Name: "EU GmbH", VATNumber: "DE123"}, Lines: []pdf.LineItem{{Description: "Svc", Quantity: 1, UnitPrice: eur(1000)}}, Tax: tax.Options{ReverseCharge: true}},
		},
		{
			name: "missing Buyer.VATNumber under ReverseCharge",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "Svc", Quantity: 1, UnitPrice: eur(1000)}}, Tax: tax.Options{ReverseCharge: true}},
		},
		{
			name: "empty Lines",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer},
		},
		{
			name: "zero Quantity",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "X", Quantity: 0, UnitPrice: sek(100), VATRate: 2500}}},
		},
		{
			name: "empty Description",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "  ", Quantity: 1, UnitPrice: sek(100), VATRate: 2500}}},
		},
		{
			name: "unset UnitPrice currency",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "X", Quantity: 1, VATRate: 0}}},
		},
	}
	for _, tc := range cases {
		if _, err := pdf.RenderInvoice(tc.inv); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}

	// Non-VAT-registered seller issuing a 0% invoice without reverse charge is allowed without Seller.VATNumber.
	if _, err := pdf.RenderInvoice(pdf.Invoice{
		Number:    "INV-EXEMPT-1",
		IssueDate: validDate,
		Seller:    pdf.Party{Name: "Förening"},
		Buyer:     validBuyer,
		Lines:     []pdf.LineItem{{Description: "Medlemsavgift", Quantity: 1, UnitPrice: sek(50000), VATRate: 0}},
	}); err != nil {
		t.Errorf("0%% exempt invoice without VATNumber failed unexpectedly: %v", err)
	}

	// Receipt without PaidAt must fail.
	if _, err := pdf.RenderReceipt(pdf.Receipt{
		Number: "REC-1",
		Seller: validSeller,
		Lines:  []pdf.LineItem{validLine},
	}); err == nil {
		t.Error("expected error for Receipt without PaidAt")
	}
}

func TestUTF16MetadataAndFullWinAnsiAndExtremeAmounts(t *testing.T) {
	// 1. Metadata (/Title, /Author) with € and WinAnsi-ambiguous punctuation must decode
	// cleanly in pdfinfo (UTF-16BE with BOM), and all 0x80-0x9F WinAnsi glyphs must render.
	specialName := "Seller € (AB) ÅÄÖ"
	specialDesc := "Special: Š š Ž ž Œ œ Ÿ … ™ ‰ „citat“"
	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-WINANSI-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: specialName, VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Kund AB"},
		Lines: []pdf.LineItem{
			{Description: specialDesc, Quantity: 1, UnitPrice: sek(10000), VATRate: 2500},
		},
	})
	if err != nil {
		t.Fatalf("RenderInvoice error = %v", err)
	}
	extracted := extractPDFText(t, raw)
	if strings.Contains(extracted, "?") {
		t.Errorf("WinAnsi glyphs turned into '?':\n%s", extracted)
	}
	for _, want := range []string{"Š", "š", "Ž", "ž", "Œ", "œ", "Ÿ", "…", "™", "‰", "„citat“"} {
		if !strings.Contains(extracted, want) {
			t.Errorf("extracted text missing WinAnsi glyph %q:\n%s", want, extracted)
		}
	}
	validateWithExternalTools(t, raw, "Š", "š", "Ž", "ž", "Œ", "œ", "Ÿ", "…", "™", "‰")

	if pdfinfoPath, err := exec.LookPath("pdfinfo"); err == nil {
		tmp := filepath.Join(t.TempDir(), "meta.pdf")
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(pdfinfoPath, tmp).CombinedOutput()
		if err != nil {
			t.Fatalf("pdfinfo failed: %v\n%s", err, out)
		}
		info := string(out)
		if !strings.Contains(info, specialName) {
			t.Errorf("pdfinfo Author missing exact UTF-16BE string %q:\n%s", specialName, info)
		}
	}

	// 2. Extreme numeric amounts (including math.MinInt64) must shrink to fit inside their column instead of colliding with VAT column.
	huge := int64(math.MinInt64)
	rawHuge, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-HUGE-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Shop AB"},
		Buyer:     pdf.Party{Name: "Buyer AB"},
		Lines: []pdf.LineItem{
			{Description: "Huge credit", Quantity: 1, UnitPrice: sek(huge), VATRate: 0},
		},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(huge) error = %v", err)
	}
	ops := extractPDFTextOps(t, rawHuge)
	var lineY float64
	for _, op := range ops {
		if op.text == "Huge credit" {
			lineY = op.y
			break
		}
	}
	if lineY == 0 {
		t.Fatal("missing line item 'Huge credit' in PDF ops")
	}
	var checkedAmount, checkedUnit bool
	for _, op := range ops {
		if !strings.Contains(op.text, "kr") {
			continue
		}
		if math.Abs(op.y-lineY) < 0.5 {
			if op.x > 400 {
				checkedAmount = true
				// Amount cell must stay strictly to the right of the VAT column (x=442).
				if op.x < 444.0 {
					t.Errorf("huge line amount %q collided with VAT column: x=%.2f (want >= 444)", op.text, op.x)
				}
			} else if op.x > 296 {
				checkedUnit = true
				// Unit price cell must stay strictly to the right of the Qty column (x=296).
				if op.x < 300.0 {
					t.Errorf("huge unit price %q collided with Qty column: x=%.2f (want >= 300)", op.text, op.x)
				}
			}
		}
	}
	if !checkedAmount || !checkedUnit {
		t.Fatalf("expected to verify huge unit (%v) and amount (%v) cells on y=%.2f", checkedUnit, checkedAmount, lineY)
	}
	validateWithExternalTools(t, rawHuge, "INV-HUGE-1")
}

func TestStoreAndAttachHelpers(t *testing.T) {
	ctx := context.Background()
	raw, err := pdf.RenderReceipt(pdf.Receipt{
		Number: "REC-1",
		PaidAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
		Seller: pdf.Party{Name: "Shop AB"},
		Lines:  []pdf.LineItem{{Description: "Item", Quantity: 1, UnitPrice: sek(1000), VATRate: 0}},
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
			{Description: "Produkt med normalt namn", Quantity: 1, UnitPrice: sek(10000), VATRate: 2500},
		},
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
		// Sanity check against unwrapped long strings overflowing A4 right edge (595pt).
		approxEnd := op.x + float64(len([]rune(op.text)))*op.size*0.44
		if approxEnd > 575.0 {
			t.Errorf("page %d: text %q overflows right margin (x=%.1f approxEnd=%.1f)", op.page, op.text, op.x, approxEnd)
		}
	}
	validateWithExternalTools(t, raw, "INV-2026-OVERFLOW-0001")
}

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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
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

func defaultSeller() pdf.Party {
	return pdf.Party{
		Name:      "Hylde Handel AB",
		Address:   []string{"Storgatan 12", "114 55 Stockholm", "Sverige"},
		OrgNumber: "559123-4567",
		VATNumber: "SE559123456701",
		Email:     "faktura@hylde.example",
		Seat:      "Stockholm",
		FSkatt:    true,
	}
}

func defaultBuyer() pdf.Party {
	return pdf.Party{
		Name:    "Åsa Österberg",
		Address: []string{"Körsbärsvägen 4", "411 03 Göteborg"},
		Email:   "asa@example.se",
	}
}

func TestSwedishLegalInvoicePDF(t *testing.T) {
	inv := pdf.Invoice{
		Locale:      "sv-SE",
		Number:      "INV-2026-0042",
		OrderNumber: "ORD-1008",
		IssueDate:   time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:     time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:      defaultSeller(),
		Buyer:       defaultBuyer(),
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
		Notes: "Tack för din beställning!\nVid frågor kontakta vår kundtjänst.",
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

	// Explicit newline in Notes must create two distinct text ops at different y positions.
	ops := extractPDFTextOps(t, raw)
	var y1, y2 float64
	for _, op := range ops {
		if op.text == "Tack för din beställning!" {
			y1 = op.y
		}
		if op.text == "Vid frågor kontakta vår kundtjänst." {
			y2 = op.y
		}
	}
	if y1 == 0 || y2 == 0 || y1 <= y2 {
		t.Errorf("explicit newline in Notes was not preserved: y1=%.1f y2=%.1f", y1, y2)
	}

	validateWithExternalTools(t, raw, mustContain...)
}

func TestInclusiveAndPerOrderTaxCalculation(t *testing.T) {
	// B2C inclusive pricing: 3 lines of 100,00 kr incl. 25% VAT ->
	// ex-VAT unit price 80,00 kr, net 240,00 kr, VAT 60,00 kr, gross 300,00 kr.
	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-B2C-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    defaultSeller(),
		Buyer:     defaultBuyer(),
		Lines: []pdf.LineItem{
			{Description: "Mugg", Quantity: 3, UnitPrice: sek(10000), VATRate: 2500},
		},
		Tax: tax.Options{Inclusive: true, PerOrder: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice error = %v", err)
	}
	extracted := extractPDFText(t, raw)
	for _, want := range []string{"80,00 kr", "240,00 kr", "60,00 kr", "300,00 kr"} {
		if !strings.Contains(extracted, want) {
			t.Errorf("B2C inclusive PDF missing %q:\n%s", want, extracted)
		}
	}
	validateWithExternalTools(t, raw, "80,00 kr", "240,00 kr", "60,00 kr", "300,00 kr")

	// Non-divisible reverse charge + inclusive across currencies and locales:
	// 1. sv-SE SEK: 3 x 100,01 kr incl. 25% -> 80,0067 kr ex-VAT, 240,02 kr net.
	buyerDE := defaultBuyer()
	buyerDE.VATNumber = "DE123456789"
	rawRC, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-RC-NON-DIV",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    defaultSeller(),
		Buyer:     buyerDE,
		Lines:     []pdf.LineItem{{Description: "Vara", Quantity: 3, UnitPrice: sek(10001), VATRate: 2500}},
		Tax:       tax.Options{Inclusive: true, ReverseCharge: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(RC non-divisible) error = %v", err)
	}
	rcTxt := extractPDFText(t, rawRC)
	if strings.Contains(rcTxt, "100,01") && strings.Contains(rcTxt, "240,02") {
		t.Fatalf("contradictory gross unit price 100,01 next to net amount 240,02:\n%s", rcTxt)
	}
	if !strings.Contains(rcTxt, "80,0067 kr") || !strings.Contains(rcTxt, "240,02 kr") {
		t.Fatalf("expected ex-VAT unit price 80,0067 kr and net 240,02 kr, got:\n%s", rcTxt)
	}

	// 2. da-DK DKK (symbol "kr." has a dot!): 3 x 100,01 DKK incl. 25% -> 80,0067 kr., NOT 8000,6667 kr.
	rawDKK, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "da-DK",
		Number:    "INV-DKK-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    defaultSeller(),
		Buyer:     buyerDE,
		Lines:     []pdf.LineItem{{Description: "Vare", Quantity: 3, UnitPrice: money.New(10001, "DKK"), VATRate: 2500}},
		Tax:       tax.Options{Inclusive: true, ReverseCharge: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(DKK) error = %v", err)
	}
	dkkTxt := extractPDFText(t, rawDKK)
	if !strings.Contains(dkkTxt, "80,0067 kr.") || !strings.Contains(dkkTxt, "240,02 kr.") {
		t.Fatalf("DKK da-DK ex-VAT unit price mismatch, want 80,0067 kr. and 240,02 kr., got:\n%s", dkkTxt)
	}

	// 3. Unknown locale ("et-EE") falls back to English in money.Format -> "SEK 80.0067" (dot decimal, matching "SEK 240.02").
	rawET, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "et-EE",
		Number:    "INV-ET-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    defaultSeller(),
		Buyer:     buyerDE,
		Lines:     []pdf.LineItem{{Description: "Service", Quantity: 3, UnitPrice: sek(10001), VATRate: 2500}},
		Tax:       tax.Options{Inclusive: true, ReverseCharge: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(et-EE) error = %v", err)
	}
	etTxt := extractPDFText(t, rawET)
	if !strings.Contains(etTxt, "SEK 80.0067") || !strings.Contains(etTxt, "SEK 240.02") {
		t.Fatalf("unknown locale et-EE mismatch, want SEK 80.0067 and SEK 240.02, got:\n%s", etTxt)
	}

	// 4. Thousands grouping on 4-decimal path: 3 x 12 345,67 kr incl. 25% -> net 29 629,61 kr, unit 9 876,5367 kr.
	rawGrp, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-GRP-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    defaultSeller(),
		Buyer:     buyerDE,
		Lines:     []pdf.LineItem{{Description: "Maskin", Quantity: 3, UnitPrice: sek(1234567), VATRate: 2500}},
		Tax:       tax.Options{Inclusive: true, ReverseCharge: true},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(grouping) error = %v", err)
	}
	grpTxt := extractPDFText(t, rawGrp)
	if !strings.Contains(grpTxt, "9 876,5367 kr") || !strings.Contains(grpTxt, "29 629,61 kr") {
		t.Fatalf("4-decimal thousands grouping mismatch, want 9 876,5367 kr and 29 629,61 kr, got:\n%s", grpTxt)
	}
}

func TestReverseChargeEnglishInvoiceAndReceiptAndPagination(t *testing.T) {
	// 1. English B2B reverse charge invoice in EUR with inclusive price stripped of VAT.
	enInv, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "en-US",
		Number:    "EU-2026-09",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:   time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:    pdf.Party{Name: "Nordic Cloud AB", Address: []string{"Sveavägen 1", "Stockholm"}, VATNumber: "SE559123456701"},
		Buyer:     pdf.Party{Name: "Berlin GmbH", Address: []string{"Unter den Linden 1", "Berlin"}, VATNumber: "DE123456789"},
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
		Seller:    defaultSeller(),
		Buyer:     pdf.Party{Name: "Berlin GmbH", Address: []string{"Berlin"}, VATNumber: "DE123456789"},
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

	// 1c. Credit note (negative total + CreditNoteFor) renders as KREDITFAKTURA
	// with positive absolute total under "Att återbetala" and no "Förfallodatum".
	creditRaw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:        "sv-SE",
		Number:        "CRED-2026-01",
		CreditNoteFor: "INV-2026-0042",
		IssueDate:     time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:       time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:        defaultSeller(),
		Buyer:         defaultBuyer(),
		Lines:         []pdf.LineItem{{Description: "Retur kaffekvarn", Quantity: 1, UnitPrice: sek(-10000), VATRate: 2500}},
	})
	if err != nil {
		t.Fatalf("RenderInvoice(credit note): %v", err)
	}
	creditText := extractPDFText(t, creditRaw)
	for _, want := range []string{"KREDITFAKTURA", "Avser faktura", "INV-2026-0042", "Att återbetala", "125,00 kr"} {
		if !strings.Contains(creditText, want) {
			t.Errorf("credit note PDF missing %q:\n%s", want, creditText)
		}
	}
	if strings.Contains(creditText, "Att återbetala\n-125,00 kr") {
		t.Errorf("credit note printed double-negative total:\n%s", creditText)
	}
	if strings.Contains(creditText, "Förfallodatum") {
		t.Errorf("credit note should not print Förfallodatum:\n%s", creditText)
	}

	// 2. Receipt PDF with fractional VAT basis points (5.5% -> 5,5% in sv-SE), no buyer name/address required.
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
		Seller:    defaultSeller(),
		Buyer:     defaultBuyer(),
		Lines:     lines,
	})
	if err != nil {
		t.Fatal(err)
	}
	multiText := extractPDFText(t, multi)
	if !strings.Contains(multiText, "Sida 1 / ") || !strings.Contains(multiText, "Sida 2 / ") {
		t.Fatalf("expected multi-page pagination markers, got:\n%s", multiText)
	}
	validateWithExternalTools(t, multi, "Sida 1 / ", "Sida 2 / ", "Produktlinje nummer 55")
}

func TestValidationRefusesMixedCurrenciesAndMissingLegalFields(t *testing.T) {
	validDate := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	validSeller := defaultSeller()
	validBuyer := defaultBuyer()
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

	// Unknown or lowercase currency codes must fail with money.ErrUnknownCurrency.
	for _, badCur := range []string{"", "sek", "SKE"} {
		_, err := pdf.RenderInvoice(pdf.Invoice{
			Number:    "INV-CUR",
			IssueDate: validDate,
			Seller:    validSeller,
			Buyer:     validBuyer,
			Lines:     []pdf.LineItem{{Description: "X", Quantity: 1, UnitPrice: money.New(100, badCur), VATRate: 2500}},
		})
		if !errors.Is(err, money.ErrUnknownCurrency) {
			t.Errorf("currency %q err = %v, want money.ErrUnknownCurrency", badCur, err)
		}
	}

	// Characters outside Windows-1252 (e.g. Polish Łódź / zł) must return ErrUnsupportedCharacter, never silent '?'.
	_, err = pdf.RenderInvoice(pdf.Invoice{
		Locale:    "pl-PL",
		Number:    "INV-PL-1",
		IssueDate: validDate,
		Seller:    validSeller,
		Buyer:     pdf.Party{Name: "Łódź Spółka z o.o.", Address: []string{"Piotrkowska 1", "Łódź"}},
		Lines:     []pdf.LineItem{{Description: "Service", Quantity: 1, UnitPrice: money.New(10000, "PLN"), VATRate: 2500}},
	})
	if !errors.Is(err, pdf.ErrUnsupportedCharacter) {
		t.Fatalf("non-WinAnsi text err = %v, want pdf.ErrUnsupportedCharacter", err)
	}

	// Missing mandatory ML 17 kap. 24 § invoice fields must fail.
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
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Address: []string{"A"}, VATNumber: "SE559123456701"}, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Seller.Address",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Shop AB", VATNumber: "SE559123456701"}, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "empty Buyer.Name",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: pdf.Party{Address: []string{"B"}}, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Buyer.Address",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: pdf.Party{Name: "Buyer AB"}, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Seller.VATNumber when VAT applies",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Shop AB", Address: []string{"A"}}, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
		{
			name: "missing Seller.VATNumber under ReverseCharge",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Shop AB", Address: []string{"A"}}, Buyer: pdf.Party{Name: "EU GmbH", Address: []string{"B"}, VATNumber: "DE123"}, Lines: []pdf.LineItem{{Description: "Svc", Quantity: 1, UnitPrice: eur(1000)}}, Tax: tax.Options{ReverseCharge: true}},
		},
		{
			name: "missing Buyer.VATNumber under ReverseCharge",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "Svc", Quantity: 1, UnitPrice: eur(1000)}}, Tax: tax.Options{ReverseCharge: true}},
		},
		{
			name: "0% rate without ReverseCharge or VATExemptionReason",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: pdf.Party{Name: "Förening", Address: []string{"A"}}, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "Medlemsavgift", Quantity: 1, UnitPrice: sek(50000), VATRate: 0}}},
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
			name: "negative VAT rate",
			inv:  pdf.Invoice{Number: "INV-1", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "X", Quantity: 1, UnitPrice: sek(100), VATRate: -500}}},
		},
		{
			name: "negative total without CreditNoteFor",
			inv:  pdf.Invoice{Number: "CRED-NO-REF", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{{Description: "Retur", Quantity: 1, UnitPrice: sek(-10000), VATRate: 2500}}},
		},
		{
			name: "positive total with CreditNoteFor",
			inv:  pdf.Invoice{Number: "INV-BAD-REF", CreditNoteFor: "INV-0", IssueDate: validDate, Seller: validSeller, Buyer: validBuyer, Lines: []pdf.LineItem{validLine}},
		},
	}
	for _, tc := range cases {
		if _, err := pdf.RenderInvoice(tc.inv); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}

	// Non-VAT-registered seller issuing a 0% invoice WITH VATExemptionReason succeeds and prints the reason.
	exemptRaw, err := pdf.RenderInvoice(pdf.Invoice{
		Number:             "INV-EXEMPT-1",
		IssueDate:          validDate,
		Seller:             pdf.Party{Name: "Förening", Address: []string{"Gatan 1", "111 11 Stockholm"}},
		Buyer:              validBuyer,
		Lines:              []pdf.LineItem{{Description: "Medlemsavgift", Quantity: 1, UnitPrice: sek(50000), VATRate: 0}},
		VATExemptionReason: "Momsfri omsättning enligt ML 10 kap.",
	})
	if err != nil {
		t.Errorf("0%% exempt invoice with VATExemptionReason failed unexpectedly: %v", err)
	}
	if !strings.Contains(extractPDFText(t, exemptRaw), "Momsfri omsättning enligt ML 10 kap.") {
		t.Errorf("exempt invoice PDF missing VATExemptionReason")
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
	specialName := "Seller € (AB) ÅÄÖ"
	specialDesc := "Special: Š š Ž ž Œ œ Ÿ … ™ ‰ „citat“"
	seller := defaultSeller()
	seller.Name = specialName
	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:    "sv-SE",
		Number:    "INV-WINANSI-1",
		IssueDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:    seller,
		Buyer:     defaultBuyer(),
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
		if !strings.Contains(string(out), specialName) {
			t.Errorf("pdfinfo Author missing exact UTF-16BE string %q:\n%s", specialName, string(out))
		}
	}

	// Extreme numeric amounts (including math.MinInt64) must shrink to fit inside their column.
	huge := int64(math.MinInt64)
	rawHuge, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:             "sv-SE",
		Number:             "INV-HUGE-1",
		CreditNoteFor:      "INV-HUGE-0",
		IssueDate:          time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		Seller:             defaultSeller(),
		Buyer:              defaultBuyer(),
		VATExemptionReason: "Momsfri kreditering",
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
				if op.x < 444.0 {
					t.Errorf("huge line amount %q collided with VAT column: x=%.2f (want >= 444)", op.text, op.x)
				}
			} else if op.x > 296 {
				checkedUnit = true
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

type barrierFS struct {
	filesystems.FS
	wg *sync.WaitGroup
}

func (b barrierFS) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	l, err := b.FS.List(ctx, prefix)
	b.wg.Done()
	b.wg.Wait()
	return l, err
}

// nonComparableFS is a value-type filesystems.FS holding a slice (unhashable).
// Embedding it in a wrapper struct produces a type whose static
// reflect.Type.Comparable() is true while its dynamic value panics if hashed.
type nonComparableFS struct {
	inner *memfs.FS
	tags  []string
}

func (n nonComparableFS) Put(ctx context.Context, fileName, folder string) error {
	return n.inner.Put(ctx, fileName, folder)
}
func (n nonComparableFS) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	return n.inner.List(ctx, prefix)
}
func (n nonComparableFS) Delete(ctx context.Context, items []string) error {
	return n.inner.Delete(ctx, items)
}
func (n nonComparableFS) Get(ctx context.Context, dest string, items ...string) error {
	return n.inner.Get(ctx, dest, items...)
}

type wrappedNonComparableFS struct {
	filesystems.FS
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

	// Store in memfs (uses atomic PutExclusive).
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
	if _, err := pdf.Store(ctx, fs, "invoices/2026", "REC-1", raw); !errors.Is(err, pdf.ErrAlreadyExists) {
		t.Fatalf("duplicate Store(memfs) err = %v, want pdf.ErrAlreadyExists", err)
	}

	// Concurrent Store on localfs (uses atomic O_CREATE|O_EXCL PutExclusive): only 1 succeeds.
	disk, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	{
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			go func(idx int) {
				_, err := pdf.Store(ctx, disk, "invoices/2026", "CONC-LOCAL", []byte(fmt.Sprintf("%%PDF-%d", idx)))
				errs <- err
			}(i)
		}
		var ok int
		for i := 0; i < 8; i++ {
			if err := <-errs; err == nil {
				ok++
			} else if !errors.Is(err, pdf.ErrAlreadyExists) {
				t.Fatalf("unexpected concurrent localfs Store err: %v", err)
			}
		}
		if ok != 1 {
			t.Fatalf("concurrent localfs Store successes = %d, want 1", ok)
		}
	}

	// Concurrent Store on a generic wrapper without PutExclusive (barrierFS): only 1 succeeds.
	{
		mem := memfs.New()
		var wg sync.WaitGroup
		wg.Add(2)
		bfs := barrierFS{FS: mem, wg: &wg}
		errs := make(chan error, 2)
		for _, body := range []string{"%PDF-first", "%PDF-second"} {
			go func(b string) {
				_, err := pdf.Store(ctx, bfs, "invoices", "F-BARRIER.pdf", []byte(b))
				errs <- err
			}(body)
		}
		var ok int
		for i := 0; i < 2; i++ {
			if err := <-errs; err == nil {
				ok++
			} else if !errors.Is(err, pdf.ErrAlreadyExists) {
				t.Fatalf("unexpected concurrent barrierFS Store err: %v", err)
			}
		}
		if ok != 1 {
			t.Fatalf("concurrent barrierFS Store successes = %d, want 1", ok)
		}
	}

	// Non-comparable value-type wrapper (struct embedding filesystems.FS whose
	// dynamic value holds a slice) must NOT panic or deadlock storeGuardsMu.
	{
		w := wrappedNonComparableFS{FS: nonComparableFS{inner: memfs.New(), tags: []string{"a"}}}
		if _, err := pdf.Store(ctx, w, "invoices", "NON-COMP.pdf", raw); err != nil {
			t.Fatalf("Store on wrapped non-comparable FS failed: %v", err)
		}
		if _, err := pdf.Store(ctx, w, "invoices", "NON-COMP.pdf", raw); !errors.Is(err, pdf.ErrAlreadyExists) {
			t.Fatalf("duplicate Store on wrapped non-comparable FS err = %v, want ErrAlreadyExists", err)
		}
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

// Long buyer addresses (70 lines), huge seller names, huge footers, long unit
// strings, payment terms, and multi-page notes must paginate cleanly, never
// fall below y=52pt, and never overlap adjacent columns.
func TestLayoutNeverOverflowsOrOverlapsPageBounds(t *testing.T) {
	longNotes := strings.Repeat("Detta är en mycket lång betalnings- och leveransanteckning med åäö som måste radbrytas över flera sidor utan att falla utanför marginalerna. ", 80)
	buyer := defaultBuyer()
	buyer.Name = "Svenska Aktiebolaget för Extremt Långa Företagsnamn och Logistiklösningar AB"
	for i := 0; i < 70; i++ {
		buyer.Address = append(buyer.Address, fmt.Sprintf("Adressrad %d, Körsbärsallén 999, Göteborg", i+1))
	}
	seller := defaultSeller()
	seller.Name = strings.Repeat("Nordiska Specialkaffe AB ", 20)
	for i := 0; i < 20; i++ {
		seller.Address = append(seller.Address, fmt.Sprintf("Säljaradress %d, Stockholm", i+1))
	}

	raw, err := pdf.RenderInvoice(pdf.Invoice{
		Locale:      "sv-SE",
		Number:      "INV-2026-OVERFLOW-0001",
		OrderNumber: "ORD-VERY-LONG-ORDER-REFERENCE-2026-99887766",
		IssueDate:   time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		DueDate:     time.Date(2027, 1, 17, 0, 0, 0, 0, time.UTC),
		Seller:      seller,
		Buyer:       buyer,
		Lines: []pdf.LineItem{
			{Description: "Produkt med normalt namn", Quantity: 1000, Unit: "kartonger med 24 burkar à 33 cl, helpall", UnitPrice: sek(10000), VATRate: 2500},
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
		if op.y < 52.0 || op.y > 815.0 {
			t.Errorf("page %d: text %q falls outside vertical page bounds (y=%.2f, want [52, 815])", op.page, op.text, op.y)
		}
		approxEnd := op.x + float64(len([]rune(op.text)))*op.size*0.44
		if approxEnd > 575.0 {
			t.Errorf("page %d: text %q overflows right margin (x=%.1f approxEnd=%.1f)", op.page, op.text, op.x, approxEnd)
		}
	}

	// Verify with pdftotext -bbox that wrapped quantity/unit text never overlaps unit price.
	if pdftotextPath, err := exec.LookPath("pdftotext"); err == nil {
		tmp := filepath.Join(t.TempDir(), "bbox.pdf")
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(pdftotextPath, "-bbox", tmp, "-").Output()
		if err != nil {
			t.Fatalf("pdftotext -bbox failed: %v", err)
		}
		re := regexp.MustCompile(`xMin="([0-9.]+)" yMin="[0-9.]+" xMax="([0-9.]+)" yMax="[0-9.]+">([^<]*)<`)
		var qtyEnd, priceStart float64
		for _, m := range re.FindAllStringSubmatch(string(out), -1) {
			x0, _ := strconv.ParseFloat(m[1], 64)
			x1, _ := strconv.ParseFloat(m[2], 64)
			switch m[3] {
			case "helpall":
				qtyEnd = x1
			case "100,00":
				if priceStart == 0 {
					priceStart = x0
				}
			}
		}
		if qtyEnd == 0 || priceStart == 0 {
			t.Fatalf("could not locate bbox for helpall (%.1f) or 100,00 (%.1f)", qtyEnd, priceStart)
		}
		if qtyEnd > priceStart {
			t.Fatalf("quantity text ends at x=%.1f, unit price starts at x=%.1f: they overlap", qtyEnd, priceStart)
		}
	}

	// Long seller address must NOT silently drop Seller.VATNumber from the PDF!
	overflowText := extractPDFText(t, raw)
	if !strings.Contains(overflowText, "SE559123456701") {
		t.Fatalf("long seller address silently dropped Seller.VATNumber from PDF")
	}

	validateWithExternalTools(t, raw, "INV-2026-OVERFLOW-0001")
}

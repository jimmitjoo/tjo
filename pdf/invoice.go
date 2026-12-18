package pdf

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tax"
)

// Party describes the seller or buyer printed on an invoice or receipt.
type Party struct {
	Name      string
	Address   []string
	OrgNumber string // e.g. "556000-1234"
	VATNumber string // e.g. "SE556000123401"
	Email     string
	Phone     string
	FSkatt    bool   // Swedish "Godkänd för F-skatt" notice (seller)
	Seat      string // Registered seat / "Säte", e.g. "Stockholm"
}

// PaymentInfo holds optional payment instructions printed at the bottom of an invoice.
type PaymentInfo struct {
	Bankgiro  string
	Plusgiro  string
	IBAN      string
	BIC       string
	Swish     string
	Reference string // OCR or invoice reference
	Terms     string // e.g. "30 dagar netto" / "Net 30 days"
}

// LineItem is a single line on an invoice or receipt. Line totals, the per-rate
// VAT table, and document totals are computed automatically via tax.Calculate.
type LineItem struct {
	Description string
	Quantity    int64       // required, non-zero (e.g. 2)
	Unit        string      // optional display unit appended to Quantity (e.g. "st", "h", "kg")
	UnitPrice   money.Money // unit price (excl. VAT when Tax.Inclusive is false, incl. VAT when true)
	VATRate     tax.Rate    // VAT rate in basis points (e.g. 2500 for 25%, 1200 for 12%, 600 for 6%, 0 for 0%)
}

// Invoice describes a legal invoice (including Swedish Mervärdesskattelagen
// 17 kap. 24 § requirements) rendered to PDF via RenderInvoice.
//
// VAT breakdown and document totals are always computed from Lines and Tax via
// tax.Calculate so rendered totals cannot contradict line items.
type Invoice struct {
	Locale             string // "sv-SE" (default), "en-US", "de-DE", ...
	Number             string // required: unique sequential invoice number
	OrderNumber        string
	CreditNoteFor      string    // original invoice number when issuing a credit note
	IssueDate          time.Time // required: invoice issue date
	DueDate            time.Time
	DeliveryDate       *time.Time
	Seller             Party       // Seller.Name and Seller.Address required; Seller.VATNumber required when VAT or reverse charge applies
	Buyer              Party       // Buyer.Name and Buyer.Address required; Buyer.VATNumber required when Tax.ReverseCharge is true
	Lines              []LineItem  // required: at least one line item
	Tax                tax.Options // Inclusive, PerOrder, ReverseCharge, Rounding
	VATExemptionReason string      // required when any line has 0% VAT without Tax.ReverseCharge (ML 17 kap. 24 §)
	Payment            PaymentInfo
	Notes              string
}

// Receipt describes a payment receipt rendered to PDF via RenderReceipt.
//
// VAT breakdown and document totals are always computed from Lines and Tax via
// tax.Calculate.
type Receipt struct {
	Locale             string // "sv-SE" (default), "en-US", "de-DE", ...
	Number             string // required: receipt number
	OrderNumber        string
	PaidAt             time.Time   // required: payment date/time
	PaymentMethod      string      // e.g. "Swish", "Klarna", "Visa **** 4242"
	Seller             Party       // Seller.Name required; Seller.VATNumber required when VAT or reverse charge applies
	Buyer              Party       // optional on retail receipts; Buyer.VATNumber required when Tax.ReverseCharge is true
	Lines              []LineItem  // required: at least one line item
	Tax                tax.Options // Inclusive, PerOrder, ReverseCharge, Rounding
	VATExemptionReason string      // optional VAT exemption notice printed below totals
	Notes              string
}

type labels struct {
	docTitle      string
	number        string
	creditNoteFor string
	orderNumber   string
	issueDate     string
	dueDate       string
	deliveryDate  string
	paidAt        string
	paymentMethod string
	seller        string
	buyer         string
	orgNumber     string
	vatNumber     string
	fskatt        string
	seat          string
	description   string
	qty           string
	unitPrice     string
	vatRate       string
	amount        string
	vatSummary    string
	net           string
	vat           string
	gross         string
	subtotal      string
	totalVAT      string
	totalToPay    string
	totalPaid     string
	reverseCharge string
	paymentInfo   string
	reference     string
	terms         string
	page          string
}

func docLabels(locale string, isReceipt, isCredit bool) labels {
	isSwedish := locale == "" || strings.HasPrefix(strings.ToLower(locale), "sv")
	if isSwedish {
		title := "FAKTURA"
		num := "Fakturanummer"
		totalLabel := "Att betala"
		if isReceipt {
			title = "KVITTO"
			num = "Kvittonummer"
		} else if isCredit {
			title = "KREDITFAKTURA"
			num = "Kreditfakturanummer"
			totalLabel = "Att återbetala"
		}
		return labels{
			docTitle:      title,
			number:        num,
			creditNoteFor: "Avser faktura",
			orderNumber:   "Ordernummer",
			issueDate:     "Fakturadatum",
			dueDate:       "Förfallodatum",
			deliveryDate:  "Leveransdatum",
			paidAt:        "Betaldatum",
			paymentMethod: "Betalsätt",
			seller:        "Säljare",
			buyer:         "Kund",
			orgNumber:     "Org.nr",
			vatNumber:     "Momsreg.nr",
			fskatt:        "Godkänd för F-skatt",
			seat:          "Säte",
			description:   "Beskrivning",
			qty:           "Antal",
			unitPrice:     "À-pris",
			vatRate:       "Moms",
			amount:        "Belopp",
			vatSummary:    "Momsspecifikation",
			net:           "Netto",
			vat:           "Moms",
			gross:         "Brutto",
			subtotal:      "Summa exkl. moms",
			totalVAT:      "Moms totalt",
			totalToPay:    totalLabel,
			totalPaid:     "Betalt belopp",
			reverseCharge: "Omvänd betalningsskyldighet / Reverse charge",
			paymentInfo:   "Betalningsuppgifter",
			reference:     "OCR / Referens",
			terms:         "Betalningsvillkor",
			page:          "Sida",
		}
	}
	title := "INVOICE"
	num := "Invoice number"
	totalLabel := "Total due"
	if isReceipt {
		title = "RECEIPT"
		num = "Receipt number"
	} else if isCredit {
		title = "CREDIT NOTE"
		num = "Credit note number"
		totalLabel = "Total credit"
	}
	return labels{
		docTitle:      title,
		number:        num,
		creditNoteFor: "Credits invoice",
		orderNumber:   "Order number",
		issueDate:     "Issue date",
		dueDate:       "Due date",
		deliveryDate:  "Delivery date",
		paidAt:        "Paid on",
		paymentMethod: "Payment method",
		seller:        "Seller",
		buyer:         "Bill to",
		orgNumber:     "Reg. no",
		vatNumber:     "VAT no",
		fskatt:        "Approved for Swedish F-tax",
		seat:          "Registered seat",
		description:   "Description",
		qty:           "Qty",
		unitPrice:     "Unit price",
		vatRate:       "VAT",
		amount:        "Amount",
		vatSummary:    "VAT breakdown",
		net:           "Net",
		vat:           "VAT",
		gross:         "Gross",
		subtotal:      "Subtotal (excl. VAT)",
		totalVAT:      "Total VAT",
		totalToPay:    totalLabel,
		totalPaid:     "Total paid",
		reverseCharge: "Reverse charge: customer accounts for VAT",
		paymentInfo:   "Payment details",
		reference:     "Reference",
		terms:         "Payment terms",
		page:          "Page",
	}
}

func hasNonEmptyLine(lines []string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return true
		}
	}
	return false
}

// RenderInvoice validates inv, computes VAT and totals via tax.Calculate, and
// renders a valid A4 PDF 1.4 document.
func RenderInvoice(inv Invoice) ([]byte, error) {
	if strings.TrimSpace(inv.Number) == "" {
		return nil, errors.New("pdf: Invoice.Number cannot be empty")
	}
	if inv.IssueDate.IsZero() {
		return nil, errors.New("pdf: Invoice.IssueDate is required")
	}
	if strings.TrimSpace(inv.Seller.Name) == "" {
		return nil, errors.New("pdf: Invoice.Seller.Name cannot be empty")
	}
	if !hasNonEmptyLine(inv.Seller.Address) {
		return nil, errors.New("pdf: Invoice.Seller.Address is required")
	}
	if strings.TrimSpace(inv.Buyer.Name) == "" {
		return nil, errors.New("pdf: Invoice.Buyer.Name cannot be empty")
	}
	if !hasNonEmptyLine(inv.Buyer.Address) {
		return nil, errors.New("pdf: Invoice.Buyer.Address is required")
	}
	if len(inv.Lines) == 0 {
		return nil, errors.New("pdf: Invoice must contain at least one line item")
	}
	doc := billingDoc{
		isReceipt:          false,
		locale:             inv.Locale,
		number:             inv.Number,
		orderNumber:        inv.OrderNumber,
		creditNoteFor:      inv.CreditNoteFor,
		issueDate:          inv.IssueDate,
		dueDate:            inv.DueDate,
		deliveryDate:       inv.DeliveryDate,
		seller:             inv.Seller,
		buyer:              inv.Buyer,
		lines:              inv.Lines,
		taxOpts:            inv.Tax,
		vatExemptionReason: inv.VATExemptionReason,
		payment:            inv.Payment,
		notes:              inv.Notes,
	}
	if err := prepareBillingDoc(&doc); err != nil {
		return nil, err
	}
	return renderBillingDoc(doc)
}

// RenderReceipt validates rec, computes VAT and totals via tax.Calculate, and
// renders a valid A4 PDF 1.4 document.
func RenderReceipt(rec Receipt) ([]byte, error) {
	if strings.TrimSpace(rec.Number) == "" {
		return nil, errors.New("pdf: Receipt.Number cannot be empty")
	}
	if rec.PaidAt.IsZero() {
		return nil, errors.New("pdf: Receipt.PaidAt is required")
	}
	if strings.TrimSpace(rec.Seller.Name) == "" {
		return nil, errors.New("pdf: Receipt.Seller.Name cannot be empty")
	}
	if len(rec.Lines) == 0 {
		return nil, errors.New("pdf: Receipt must contain at least one line item")
	}
	doc := billingDoc{
		isReceipt:          true,
		locale:             rec.Locale,
		number:             rec.Number,
		orderNumber:        rec.OrderNumber,
		paidAt:             rec.PaidAt,
		paymentMethod:      rec.PaymentMethod,
		seller:             rec.Seller,
		buyer:              rec.Buyer,
		lines:              rec.Lines,
		taxOpts:            rec.Tax,
		vatExemptionReason: rec.VATExemptionReason,
		notes:              rec.Notes,
	}
	if err := prepareBillingDoc(&doc); err != nil {
		return nil, err
	}
	return renderBillingDoc(doc)
}

type billingDoc struct {
	isReceipt          bool
	isCredit           bool
	locale             string
	number             string
	orderNumber        string
	creditNoteFor      string
	issueDate          time.Time
	dueDate            time.Time
	deliveryDate       *time.Time
	paidAt             time.Time
	paymentMethod      string
	currency           string
	seller             Party
	buyer              Party
	lines              []LineItem
	taxOpts            tax.Options
	breakdown          tax.Breakdown
	vatExemptionReason string
	payment            PaymentInfo
	notes              string
}

func prepareBillingDoc(b *billingDoc) error {
	if b.locale == "" {
		b.locale = "sv-SE"
	}

	taxLines := make([]tax.Line, len(b.lines))
	hasVAT := false
	hasZeroRate := false
	for i, l := range b.lines {
		if strings.TrimSpace(l.Description) == "" {
			return fmt.Errorf("pdf: line %d Description cannot be empty", i+1)
		}
		if l.Quantity == 0 {
			return fmt.Errorf("pdf: line %d Quantity cannot be zero", i+1)
		}
		if _, err := money.Parse("0", l.UnitPrice.Currency); err != nil {
			return fmt.Errorf("pdf: line %d invalid currency %q: %w", i+1, l.UnitPrice.Currency, err)
		}
		if l.VATRate > 0 {
			hasVAT = true
		} else if l.VATRate == 0 {
			hasZeroRate = true
		}
		taxLines[i] = tax.Line{
			Price:    l.UnitPrice,
			Quantity: l.Quantity,
			Rate:     l.VATRate,
		}
	}

	breakdown, err := tax.Calculate(taxLines, b.taxOpts)
	if err != nil {
		return fmt.Errorf("pdf: calculate VAT: %w", err)
	}

	if (hasVAT || breakdown.VAT.Amount != 0 || b.taxOpts.ReverseCharge) && strings.TrimSpace(b.seller.VATNumber) == "" {
		return errors.New("pdf: Seller.VATNumber is required when VAT or reverse charge applies")
	}
	if b.taxOpts.ReverseCharge && strings.TrimSpace(b.buyer.VATNumber) == "" {
		return errors.New("pdf: Buyer.VATNumber is required when ReverseCharge is enabled")
	}
	if !b.isReceipt && hasZeroRate && !b.taxOpts.ReverseCharge && strings.TrimSpace(b.vatExemptionReason) == "" {
		return errors.New("pdf: Invoice.VATExemptionReason is required for 0% VAT lines without ReverseCharge")
	}
	if !b.isReceipt {
		hasCreditRef := strings.TrimSpace(b.creditNoteFor) != ""
		if breakdown.Gross.Amount < 0 && !hasCreditRef {
			return errors.New("pdf: Invoice.CreditNoteFor is required for credit notes (negative total)")
		}
		if breakdown.Gross.Amount >= 0 && hasCreditRef {
			return errors.New("pdf: Invoice.CreditNoteFor is only allowed on credit notes (negative total)")
		}
	}

	b.breakdown = breakdown
	b.currency = b.lines[0].UnitPrice.Currency
	b.isCredit = !b.isReceipt && breakdown.Gross.Amount < 0

	return validateBillingDocText(b)
}

func validateBillingDocText(b *billingDoc) error {
	checks := []struct {
		field string
		val   string
	}{
		{"Number", b.number},
		{"OrderNumber", b.orderNumber},
		{"CreditNoteFor", b.creditNoteFor},
		{"PaymentMethod", b.paymentMethod},
		{"VATExemptionReason", b.vatExemptionReason},
		{"Notes", b.notes},
		{"Payment.Bankgiro", b.payment.Bankgiro},
		{"Payment.Plusgiro", b.payment.Plusgiro},
		{"Payment.IBAN", b.payment.IBAN},
		{"Payment.BIC", b.payment.BIC},
		{"Payment.Swish", b.payment.Swish},
		{"Payment.Reference", b.payment.Reference},
		{"Payment.Terms", b.payment.Terms},
	}
	for _, c := range checks {
		if err := validateWinAnsi(c.field, c.val); err != nil {
			return err
		}
	}
	for _, p := range []struct {
		prefix string
		party  Party
	}{
		{"Seller", b.seller},
		{"Buyer", b.buyer},
	} {
		if err := validateWinAnsi(p.prefix+".Name", p.party.Name); err != nil {
			return err
		}
		for i, addr := range p.party.Address {
			if err := validateWinAnsi(fmt.Sprintf("%s.Address[%d]", p.prefix, i), addr); err != nil {
				return err
			}
		}
		for _, f := range []struct{ k, v string }{
			{"OrgNumber", p.party.OrgNumber},
			{"VATNumber", p.party.VATNumber},
			{"Email", p.party.Email},
			{"Phone", p.party.Phone},
			{"Seat", p.party.Seat},
		} {
			if err := validateWinAnsi(p.prefix+"."+f.k, f.v); err != nil {
				return err
			}
		}
	}
	for i, l := range b.lines {
		if err := validateWinAnsi(fmt.Sprintf("Lines[%d].Description", i), l.Description); err != nil {
			return err
		}
		if err := validateWinAnsi(fmt.Sprintf("Lines[%d].Unit", i), l.Unit); err != nil {
			return err
		}
		if err := validateWinAnsi(fmt.Sprintf("Lines[%d].UnitPrice", i), l.UnitPrice.Format(b.locale)); err != nil {
			return err
		}
	}
	if err := validateWinAnsi("Total", b.breakdown.Gross.Format(b.locale)); err != nil {
		return err
	}
	return nil
}

func formatQuantity(qty int64, unit string) string {
	s := strconv.FormatInt(qty, 10)
	if u := strings.TrimSpace(unit); u != "" {
		return s + " " + u
	}
	return s
}

// formatNetUnitPrice formats the exact per-unit price excluding VAT for a line
// whose Net total was derived from VAT-inclusive pricing. When Net divides
// evenly by qty it delegates directly to money.Money.Format; otherwise it
// formats to 4 decimal places (half-up via math/big.Rat) while deriving exact
// minor-unit digits, thousands grouping, decimal separator, and currency symbol
// placement from money.Money so it never disagrees with money.Format for any
// currency or locale (such as DKK "kr." or unknown locales).
func formatNetUnitPrice(net money.Money, qty int64, locale string) string {
	if net.Amount%qty == 0 {
		return money.New(net.Amount/qty, net.Currency).Format(locale)
	}
	minorDigits := currencyMinorDigits(net.Currency)
	powMinor := int64(1)
	for i := 0; i < minorDigits; i++ {
		powMinor *= 10
	}

	den := new(big.Int).Mul(big.NewInt(powMinor), big.NewInt(qty))
	rat := new(big.Rat).SetFrac(big.NewInt(net.Amount), den)
	neg := rat.Sign() < 0
	if neg {
		rat.Abs(rat)
	}
	// Round half-up to 4 fractional digits: floor(rat * 10000 + 1/2).
	scale := big.NewInt(10000)
	scaled := new(big.Rat).Mul(rat, new(big.Rat).SetInt(scale))
	scaled.Add(scaled, big.NewRat(1, 2))
	rounded := new(big.Int).Quo(scaled.Num(), scaled.Denom())

	whole := new(big.Int)
	frac := new(big.Int)
	whole.QuoRem(rounded, scale, frac)

	// Delegate whole-part grouping, decimal separator, and currency symbol
	// placement to money.Format(locale). Because qty != 1 here, whole*powMinor
	// fits safely within int64.
	wholeMoney := money.New(whole.Int64()*powMinor, net.Currency)
	formatted := wholeMoney.Format(locale)
	frac4 := fmt.Sprintf("%04d", frac.Int64())

	var result string
	if minorDigits > 0 {
		// Replace the trailing minorDigits zeros of the numeric portion (right
		// before any currency suffix) with the 4-digit fraction.
		lastDigit := strings.LastIndexAny(formatted, "0123456789")
		if lastDigit >= minorDigits {
			result = formatted[:lastDigit-minorDigits+1] + frac4 + formatted[lastDigit+1:]
		} else {
			result = formatted
		}
	} else {
		// Zero-decimal currency (e.g. JPY, ISK): derive the locale's decimal
		// separator from money.Format of a 2-decimal currency and insert after
		// the last digit of formatted.
		decSep := localeDecimalSeparator(locale)
		lastDigit := strings.LastIndexAny(formatted, "0123456789")
		if lastDigit >= 0 {
			result = formatted[:lastDigit+1] + decSep + frac4 + formatted[lastDigit+1:]
		} else {
			result = formatted
		}
	}
	if neg {
		return "\u2212" + result
	}
	return result
}

// currencyMinorDigits extracts the exact minor-unit digit count from
// money.Money.String() ("0.00 DKK" -> 2, "0 JPY" -> 0, "0.000 KWD" -> 3).
func currencyMinorDigits(currency string) int {
	num, _, _ := strings.Cut(money.New(0, currency).String(), " ")
	_, frac, ok := strings.Cut(num, ".")
	if !ok {
		return 0
	}
	return len(frac)
}

func localeDecimalSeparator(locale string) string {
	sample := money.New(0, "EUR").Format(locale)
	lastDigit := strings.LastIndexAny(sample, "0123456789")
	if lastDigit >= 2 {
		sep := sample[lastDigit-2]
		if sep == ',' || sep == '.' {
			return string(sep)
		}
	}
	return "."
}

func formatAbsoluteMoney(m money.Money, locale string) string {
	s := m.Format(locale)
	s = strings.TrimPrefix(s, "\u2212")
	s = strings.TrimPrefix(s, "-")
	return s
}

// formatBasisPoints formats a VAT rate in basis points (2500 -> "25%",
// 550 -> "5,5%" in sv-SE/de-DE or "5.5%" in en-US).
func formatBasisPoints(bp int64, locale string) string {
	whole := bp / 100
	frac := bp % 100
	if frac == 0 {
		return fmt.Sprintf("%d%%", whole)
	}
	sep := ","
	base, _, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(locale, "_", "-")), "-")
	if base == "en" || base == "ja" {
		sep = "."
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%02d", frac), "0")
	return fmt.Sprintf("%d%s%s%%", whole, sep, fracStr)
}

func renderBillingDoc(b billingDoc) ([]byte, error) {
	lbl := docLabels(b.locale, b.isReceipt, b.isCredit)
	rightEdge := pageWidthPt - marginRight
	contentWidth := rightEdge - marginLeft

	// Compute wrapped legal footer up front. Legal fields (org.nr, VAT number,
	// seat, F-skatt) are never truncated: if the seller's address is very long,
	// the full address is placed in the paginated top header and the repeating
	// footer carries the seller's name and all legal identifiers.
	const (
		pageLabelW     = 68.0
		footerLineH    = 10.5
		maxFooterLines = 6
	)
	footerTextMaxW := contentWidth - pageLabelW - 8.0
	var footerAddrLines, footerLegalLines []string
	if l1 := buildSellerFooterLine1(b.seller); l1 != "" {
		footerAddrLines = wrapText(fontRegular, 8, footerTextMaxW, l1)
	}
	if l2 := buildSellerFooterLine2(b.seller, lbl); l2 != "" {
		footerLegalLines = wrapText(fontRegular, 8, footerTextMaxW, l2)
	}
	var footerLines []string
	sellerAddressInHeader := false
	if len(footerAddrLines)+len(footerLegalLines) <= maxFooterLines {
		footerLines = append(footerLines, footerAddrLines...)
		footerLines = append(footerLines, footerLegalLines...)
	} else {
		sellerAddressInHeader = true
		if b.seller.Name != "" {
			nameWrapped := wrapText(fontRegular, 8, footerTextMaxW, b.seller.Name)
			if len(nameWrapped) > 2 {
				nameWrapped = nameWrapped[:2]
			}
			footerLines = append(footerLines, nameWrapped...)
		}
		footerLines = append(footerLines, footerLegalLines...)
	}
	footerBandH := float64(max(1, len(footerLines)))*footerLineH + 14.0
	bodyBottomY := marginBottom + footerBandH + 8.0

	doc := newDocument(lbl.docTitle+" "+b.number, b.seller.Name)
	y := pageHeightPt - marginTop

	// Header: Title left, Seller name (and overflow address if moved out of
	// footer) wrapped & right-aligned with page-space checks.
	doc.drawText(fontBold, 22, marginLeft, y, lbl.docTitle)
	titleW := estimateTextWidth(fontBold, 22, lbl.docTitle)
	sellerMaxW := rightEdge - (marginLeft + titleW + 18.0)
	if sellerMaxW < 180 {
		sellerMaxW = 180
	}
	sellerLines := wrapText(fontBold, 13, sellerMaxW, b.seller.Name)
	leftHeaderY := y - 18
	if b.currency != "" {
		doc.drawTextColor(fontRegular, 9, marginLeft, leftHeaderY, 0.42, 0.46, 0.52, b.currency)
		leftHeaderY -= 12
	} else {
		leftHeaderY -= 6
	}
	sy := y + 4
	sellerStartPage := doc.pageIdx
	for _, sl := range sellerLines {
		if sy-15 < bodyBottomY {
			doc.addPage()
			sy = pageHeightPt - marginTop
		}
		doc.drawRightText(fontBold, 13, rightEdge, sy, sl)
		sy -= 15
	}
	if sellerAddressInHeader {
		for _, addrLine := range b.seller.Address {
			for _, al := range wrapText(fontRegular, 8.5, sellerMaxW, addrLine) {
				if sy-11 < bodyBottomY {
					doc.addPage()
					sy = pageHeightPt - marginTop
				}
				doc.drawRightTextColor(fontRegular, 8.5, rightEdge, sy, 0.42, 0.46, 0.52, al)
				sy -= 11
			}
		}
	}
	if doc.pageIdx == sellerStartPage {
		y = min(leftHeaderY, sy) - 6
	} else {
		y = sy - 6
	}
	if y-20 < bodyBottomY {
		doc.addPage()
		y = pageHeightPt - marginTop
	}
	doc.drawLine(marginLeft, y, rightEdge, y, 1.0, 0.82, 0.85, 0.89)
	y -= 20

	// Two-column metadata block: Buyer wrapped & paginated on left, metadata
	// wrapped & paginated on right so neither column can ever fall off the page.
	metaStartPage := doc.pageIdx
	metaStartY := y
	metaLabelX := 348.0
	buyerMaxW := metaLabelX - marginLeft - 16.0
	metaColW := rightEdge - metaLabelX

	leftPage := metaStartPage
	leftY := metaStartY
	ensureLeftSpace := func(step float64) {
		if leftY-step < bodyBottomY {
			leftPage++
			doc.setPage(leftPage)
			leftY = pageHeightPt - marginTop
		}
	}
	drawBuyerWrapped := func(f fontID, size, lineStep float64, text string) {
		for _, wl := range wrapText(f, size, buyerMaxW, text) {
			ensureLeftSpace(lineStep)
			doc.drawText(f, size, marginLeft, leftY, wl)
			leftY -= lineStep
		}
	}
	hasBuyerInfo := b.buyer.Name != "" || len(b.buyer.Address) > 0 || b.buyer.OrgNumber != "" || b.buyer.VATNumber != "" || b.buyer.Email != ""
	if hasBuyerInfo {
		ensureLeftSpace(14)
		doc.drawTextColor(fontBold, 8.5, marginLeft, leftY, 0.42, 0.46, 0.52, strings.ToUpper(lbl.buyer))
		leftY -= 14
		if b.buyer.Name != "" {
			drawBuyerWrapped(fontBold, 10.5, 13.5, b.buyer.Name)
		}
		for _, line := range b.buyer.Address {
			if strings.TrimSpace(line) != "" {
				drawBuyerWrapped(fontRegular, 9.5, 12.5, line)
			}
		}
		if b.buyer.OrgNumber != "" {
			drawBuyerWrapped(fontRegular, 9, 12.5, lbl.orgNumber+": "+b.buyer.OrgNumber)
		}
		if b.buyer.VATNumber != "" {
			drawBuyerWrapped(fontRegular, 9, 12.5, lbl.vatNumber+": "+b.buyer.VATNumber)
		}
		if b.buyer.Email != "" {
			drawBuyerWrapped(fontRegular, 9, 12.5, b.buyer.Email)
		}
		if b.buyer.Phone != "" {
			drawBuyerWrapped(fontRegular, 9, 12.5, b.buyer.Phone)
		}
	}

	rightPage := metaStartPage
	rightY := metaStartY
	doc.setPage(rightPage)
	ensureRightSpace := func(step float64) {
		if rightY-step < bodyBottomY {
			rightPage++
			doc.setPage(rightPage)
			rightY = pageHeightPt - marginTop
		}
	}
	drawMeta := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		kw := estimateTextWidth(fontRegular, 9, k)
		inlineMaxW := metaColW - kw - 8.0
		if inlineMaxW >= 40 && estimateTextWidth(fontBold, 9.5, v) <= inlineMaxW {
			ensureRightSpace(14)
			doc.drawTextColor(fontRegular, 9, metaLabelX, rightY, 0.42, 0.46, 0.52, k)
			doc.drawRightText(fontBold, 9.5, rightEdge, rightY, v)
			rightY -= 14
			return
		}
		ensureRightSpace(26)
		doc.drawTextColor(fontRegular, 9, metaLabelX, rightY, 0.42, 0.46, 0.52, k)
		rightY -= 12
		for _, vl := range wrapText(fontBold, 9.5, metaColW, v) {
			ensureRightSpace(12.5)
			doc.drawRightText(fontBold, 9.5, rightEdge, rightY, vl)
			rightY -= 12.5
		}
		rightY -= 2
	}
	drawMeta(lbl.number, b.number)
	drawMeta(lbl.creditNoteFor, b.creditNoteFor)
	drawMeta(lbl.orderNumber, b.orderNumber)
	if b.isReceipt {
		if !b.paidAt.IsZero() {
			drawMeta(lbl.paidAt, b.paidAt.Format("2006-01-02"))
		}
		drawMeta(lbl.paymentMethod, b.paymentMethod)
	} else {
		if !b.issueDate.IsZero() {
			drawMeta(lbl.issueDate, b.issueDate.Format("2006-01-02"))
		}
		if !b.isCredit && !b.dueDate.IsZero() {
			drawMeta(lbl.dueDate, b.dueDate.Format("2006-01-02"))
		}
		if b.deliveryDate != nil && !b.deliveryDate.IsZero() {
			drawMeta(lbl.deliveryDate, b.deliveryDate.Format("2006-01-02"))
		}
		drawMeta(lbl.reference, b.payment.Reference)
		drawMeta(lbl.terms, b.payment.Terms)
	}

	switch {
	case leftPage > rightPage:
		doc.setPage(leftPage)
		y = leftY - 18
	case rightPage > leftPage:
		doc.setPage(rightPage)
		y = rightY - 18
	default:
		doc.setPage(leftPage)
		y = min(leftY, rightY) - 18
	}

	// Table columns: Description | Qty | Unit price | VAT | Amount
	colDesc := marginLeft
	colQtyMinX := 240.0
	colQtyR := 296.0
	colUnitR := 390.0
	colVATR := 442.0
	colAmtR := rightEdge
	descMaxW := colQtyMinX - colDesc - 10.0
	qtyMaxW := colQtyR - colQtyMinX

	drawTableHeader := func() {
		doc.fillRect(marginLeft, y-5, contentWidth, 20, 0.94, 0.95, 0.97)
		doc.drawText(fontBold, 9, colDesc+4, y+2, lbl.description)
		doc.drawRightText(fontBold, 9, colQtyR, y+2, lbl.qty)
		doc.drawRightText(fontBold, 9, colUnitR, y+2, lbl.unitPrice)
		doc.drawRightText(fontBold, 9, colVATR, y+2, lbl.vatRate)
		doc.drawRightText(fontBold, 9, colAmtR-4, y+2, lbl.amount)
		y -= 22
	}

	ensureSpace := func(needed float64, withTableHeader bool) {
		if y-needed < bodyBottomY {
			doc.addPage()
			y = pageHeightPt - marginTop
			if withTableHeader {
				drawTableHeader()
			}
		}
	}

	ensureSpace(36, false)
	drawTableHeader()

	for idx, item := range b.lines {
		descLines := wrapText(fontRegular, 9.5, descMaxW, item.Description)
		if len(descLines) == 0 {
			descLines = []string{""}
		}
		qtyLines := wrapText(fontRegular, 9.0, qtyMaxW, formatQuantity(item.Quantity, item.Unit))
		if len(qtyLines) == 0 {
			qtyLines = []string{""}
		}
		rowLines := max(len(descLines), len(qtyLines))
		rowHeight := float64(rowLines)*13.0 + 7.0
		if rowHeight < pageHeightPt-marginTop-bodyBottomY-30 {
			ensureSpace(rowHeight, true)
		}

		lineRes := b.breakdown.Lines[idx]
		shownRate := item.VATRate
		if b.taxOpts.ReverseCharge {
			shownRate = 0
		}
		vatText := formatBasisPoints(shownRate, b.locale)

		// Invoices (and reverse-charge receipts) always show ex-VAT unit price
		// and ex-VAT line amount (ML 17 kap. 24 § p.9) so unit price x qty
		// never contradicts the rendered line amount.
		var unitPriceText, lineAmountText string
		if !b.isReceipt || b.taxOpts.ReverseCharge {
			if b.taxOpts.Inclusive {
				unitPriceText = formatNetUnitPrice(lineRes.Net, item.Quantity, b.locale)
			} else {
				unitPriceText = item.UnitPrice.Format(b.locale)
			}
			lineAmountText = lineRes.Net.Format(b.locale)
		} else if b.taxOpts.Inclusive {
			unitPriceText = item.UnitPrice.Format(b.locale)
			lineAmountText = lineRes.Gross.Format(b.locale)
		} else {
			unitPriceText = item.UnitPrice.Format(b.locale)
			lineAmountText = lineRes.Net.Format(b.locale)
		}

		for i := 0; i < rowLines; i++ {
			ensureSpace(14, true)
			if i < len(descLines) {
				doc.drawText(fontRegular, 9.5, colDesc+4, y, descLines[i])
			}
			if i < len(qtyLines) {
				doc.drawRightTextFit(fontRegular, 9.0, colQtyMinX, colQtyR, y, qtyLines[i])
			}
			if i == 0 {
				doc.drawRightTextFit(fontRegular, 9.5, colQtyR+6, colUnitR, y, unitPriceText)
				doc.drawRightTextFit(fontRegular, 9.5, colUnitR+6, colVATR, y, vatText)
				doc.drawRightTextFit(fontRegular, 9.5, colVATR+6, colAmtR-4, y, lineAmountText)
			}
			y -= 13
		}
		doc.drawLine(marginLeft, y+5, rightEdge, y+5, 0.5, 0.90, 0.92, 0.94)
		y -= 6
	}

	// Totals + VAT breakdown block derived strictly from tax.Calculate.
	vatRows := b.breakdown.Rates
	if b.taxOpts.ReverseCharge {
		vatRows = []tax.RateTotal{{Rate: 0, Amounts: b.breakdown.Amounts}}
	}
	neededSummary := 90.0 + float64(len(vatRows))*14.0
	if b.taxOpts.ReverseCharge {
		neededSummary += 18
	}
	ensureSpace(neededSummary, false)
	y -= 8

	summaryTopY := y
	// Left side: VAT breakdown table
	vatY := summaryTopY
	if len(vatRows) > 0 {
		doc.drawTextColor(fontBold, 8.5, marginLeft, vatY, 0.42, 0.46, 0.52, strings.ToUpper(lbl.vatSummary))
		vatY -= 14
		doc.drawText(fontBold, 8.5, marginLeft, vatY, lbl.vatRate)
		doc.drawRightText(fontBold, 8.5, 166, vatY, lbl.net)
		doc.drawRightText(fontBold, 8.5, 240, vatY, lbl.vat)
		doc.drawRightText(fontBold, 8.5, 316, vatY, lbl.gross)
		vatY -= 13
		for _, vl := range vatRows {
			doc.drawText(fontRegular, 8.5, marginLeft, vatY, formatBasisPoints(vl.Rate, b.locale))
			doc.drawRightTextFit(fontRegular, 8.5, marginLeft+38, 166, vatY, vl.Net.Format(b.locale))
			doc.drawRightTextFit(fontRegular, 8.5, 170, 240, vatY, vl.VAT.Format(b.locale))
			doc.drawRightTextFit(fontRegular, 8.5, 244, 316, vatY, vl.Gross.Format(b.locale))
			vatY -= 13
		}
	}

	// Right side: Subtotal, Total VAT, Grand Total
	totY := summaryTopY
	totLabelX := 342.0
	doc.drawText(fontRegular, 9.5, totLabelX, totY, lbl.subtotal)
	doc.drawRightTextFit(fontRegular, 9.5, totLabelX+86, rightEdge, totY, b.breakdown.Net.Format(b.locale))
	totY -= 15

	doc.drawText(fontRegular, 9.5, totLabelX, totY, lbl.totalVAT)
	doc.drawRightTextFit(fontRegular, 9.5, totLabelX+86, rightEdge, totY, b.breakdown.VAT.Format(b.locale))
	totY -= 15

	doc.drawLine(totLabelX, totY+6, rightEdge, totY+6, 1.0, 0.12, 0.14, 0.18)
	totY -= 8
	grandLabel := lbl.totalToPay
	if b.isReceipt {
		grandLabel = lbl.totalPaid
	}
	grandAmount := b.breakdown.Gross.Format(b.locale)
	if b.isCredit {
		grandAmount = formatAbsoluteMoney(b.breakdown.Gross, b.locale)
	}
	doc.drawText(fontBold, 11.5, totLabelX, totY, grandLabel)
	doc.drawRightTextFit(fontBold, 11.5, totLabelX+82, rightEdge, totY, grandAmount)
	totY -= 18

	y = min(vatY, totY) - 8

	if b.taxOpts.ReverseCharge {
		ensureSpace(18, false)
		for _, rl := range wrapText(fontBold, 9.5, contentWidth, lbl.reverseCharge) {
			ensureSpace(14, false)
			doc.drawText(fontBold, 9.5, marginLeft, y, rl)
			y -= 14
		}
		y -= 4
	}

	if reason := strings.TrimSpace(b.vatExemptionReason); reason != "" {
		ensureSpace(18, false)
		for _, rl := range wrapText(fontBold, 9.0, contentWidth, reason) {
			ensureSpace(14, false)
			doc.drawText(fontBold, 9.0, marginLeft, y, rl)
			y -= 13.5
		}
		y -= 4
	}

	if b.notes != "" {
		noteLines := wrapText(fontRegular, 9, contentWidth, b.notes)
		for _, nl := range noteLines {
			ensureSpace(14, false)
			if nl != "" {
				doc.drawText(fontRegular, 9, marginLeft, y, nl)
			}
			y -= 13
		}
		y -= 8
	}

	if !b.isReceipt && hasPaymentInfo(b.payment) {
		ensureSpace(42, false)
		doc.drawLine(marginLeft, y, rightEdge, y, 0.6, 0.85, 0.87, 0.90)
		y -= 14
		doc.drawTextColor(fontBold, 8.5, marginLeft, y, 0.42, 0.46, 0.52, strings.ToUpper(lbl.paymentInfo))
		y -= 13
		var parts []string
		if b.payment.Bankgiro != "" {
			parts = append(parts, "Bankgiro: "+b.payment.Bankgiro)
		}
		if b.payment.Plusgiro != "" {
			parts = append(parts, "Plusgiro: "+b.payment.Plusgiro)
		}
		if b.payment.Swish != "" {
			parts = append(parts, "Swish: "+b.payment.Swish)
		}
		if b.payment.IBAN != "" {
			parts = append(parts, "IBAN: "+b.payment.IBAN)
		}
		if b.payment.BIC != "" {
			parts = append(parts, "BIC: "+b.payment.BIC)
		}
		if len(parts) > 0 {
			for _, pl := range wrapText(fontRegular, 9, contentWidth, strings.Join(parts, "   ")) {
				ensureSpace(14, false)
				doc.drawText(fontRegular, 9, marginLeft, y, pl)
				y -= 13
			}
		}
	}

	// Draw wrapped legal seller footer and page numbers on every page.
	totalPages := len(doc.pages)
	footerTopY := marginBottom + footerBandH - 12.0
	for idx, pBuf := range doc.pages {
		doc.current = pBuf
		doc.drawLine(marginLeft, footerTopY+10, rightEdge, footerTopY+10, 0.5, 0.85, 0.87, 0.90)
		fy := footerTopY
		for _, fl := range footerLines {
			doc.drawTextColor(fontRegular, 8, marginLeft, fy, 0.42, 0.46, 0.52, fl)
			fy -= footerLineH
		}
		doc.drawRightTextColor(fontRegular, 8, rightEdge, footerTopY, 0.42, 0.46, 0.52,
			fmt.Sprintf("%s %d / %d", lbl.page, idx+1, totalPages))
	}

	return doc.bytes()
}

func hasPaymentInfo(p PaymentInfo) bool {
	return p.Bankgiro != "" || p.Plusgiro != "" || p.Swish != "" || p.IBAN != "" || p.BIC != ""
}

func buildSellerFooterLine1(s Party) string {
	var parts []string
	if s.Name != "" {
		parts = append(parts, s.Name)
	}
	for _, a := range s.Address {
		if strings.TrimSpace(a) != "" {
			parts = append(parts, strings.TrimSpace(a))
		}
	}
	if s.Email != "" {
		parts = append(parts, s.Email)
	}
	if s.Phone != "" {
		parts = append(parts, s.Phone)
	}
	return strings.Join(parts, ", ")
}

func buildSellerFooterLine2(s Party, lbl labels) string {
	var parts []string
	if s.OrgNumber != "" {
		parts = append(parts, lbl.orgNumber+": "+s.OrgNumber)
	}
	if s.VATNumber != "" {
		parts = append(parts, lbl.vatNumber+": "+s.VATNumber)
	}
	if s.Seat != "" {
		parts = append(parts, lbl.seat+": "+s.Seat)
	}
	if s.FSkatt {
		parts = append(parts, lbl.fskatt)
	}
	return strings.Join(parts, " | ")
}

package pdf

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/money"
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

// LineItem is a single line on an invoice or receipt.
type LineItem struct {
	Description string
	Quantity    string      // e.g. "2" or "1,5 h"
	UnitPrice   money.Money // formatted with document Locale when non-zero
	VATBasisPts int64       // e.g. 2500 for 25%, 1200 for 12%, 600 for 6%, 0 for 0%
	VATRate     string      // optional custom rate label; overrides VATBasisPts when set
	Total       money.Money // formatted with document Locale
}

// VATLine summarizes net, VAT and gross totals for one VAT rate.
type VATLine struct {
	BasisPts int64  // e.g. 2500 for 25%
	Rate     string // optional custom rate label; overrides BasisPts when set
	Net      money.Money
	VAT      money.Money
	Gross    money.Money
}

// Invoice describes a legal invoice (including Swedish Mervärdesskattelagen
// requirements) rendered to PDF via RenderInvoice.
type Invoice struct {
	Locale        string // "sv-SE" (default), "en-US", "de-DE", ...
	Number        string // unique sequential invoice number
	OrderNumber   string
	IssueDate     time.Time
	DueDate       time.Time
	DeliveryDate  *time.Time
	Currency      string // optional ISO 4217 code; inferred from money fields when empty
	Seller        Party
	Buyer         Party
	Lines         []LineItem
	VATBreakdown  []VATLine
	Subtotal      money.Money // net total excluding VAT (printed when Currency is set)
	VATTotal      money.Money // total VAT (printed when Currency is set)
	Total         money.Money // grand total to pay
	ReverseCharge bool        // EU B2B reverse charge ("Omvänd skattskyldighet")
	Payment       PaymentInfo
	Notes         string
}

// Receipt describes a payment receipt rendered to PDF via RenderReceipt.
type Receipt struct {
	Locale        string // "sv-SE" (default), "en-US", "de-DE", ...
	Number        string // receipt number
	OrderNumber   string
	PaidAt        time.Time
	PaymentMethod string // e.g. "Swish", "Klarna", "Visa **** 4242"
	Currency      string // optional ISO 4217 code; inferred from money fields when empty
	Seller        Party
	Buyer         Party
	Lines         []LineItem
	VATBreakdown  []VATLine
	Subtotal      money.Money
	VATTotal      money.Money
	Total         money.Money
	Notes         string
}

type labels struct {
	docTitle      string
	number        string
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

func docLabels(locale string, isReceipt bool) labels {
	isSwedish := locale == "" || strings.HasPrefix(strings.ToLower(locale), "sv")
	if isSwedish {
		title := "FAKTURA"
		num := "Fakturanummer"
		if isReceipt {
			title = "KVITTO"
			num = "Kvittonummer"
		}
		return labels{
			docTitle:      title,
			number:        num,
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
			totalToPay:    "Att betala",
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
	if isReceipt {
		title = "RECEIPT"
		num = "Receipt number"
	}
	return labels{
		docTitle:      title,
		number:        num,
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
		totalToPay:    "Total due",
		totalPaid:     "Total paid",
		reverseCharge: "Reverse charge: customer accounts for VAT",
		paymentInfo:   "Payment details",
		reference:     "Reference",
		terms:         "Payment terms",
		page:          "Page",
	}
}

// RenderInvoice renders inv into a valid A4 PDF 1.4 document.
func RenderInvoice(inv Invoice) ([]byte, error) {
	if strings.TrimSpace(inv.Number) == "" {
		return nil, errors.New("pdf: Invoice.Number cannot be empty")
	}
	if strings.TrimSpace(inv.Seller.Name) == "" {
		return nil, errors.New("pdf: Invoice.Seller.Name cannot be empty")
	}
	if len(inv.Lines) == 0 {
		return nil, errors.New("pdf: Invoice must contain at least one line item")
	}
	doc := billingDoc{
		isReceipt:     false,
		locale:        inv.Locale,
		number:        inv.Number,
		orderNumber:   inv.OrderNumber,
		issueDate:     inv.IssueDate,
		dueDate:       inv.DueDate,
		deliveryDate:  inv.DeliveryDate,
		currency:      inv.Currency,
		seller:        inv.Seller,
		buyer:         inv.Buyer,
		lines:         inv.Lines,
		vatBreakdown:  inv.VATBreakdown,
		subtotal:      inv.Subtotal,
		vatTotal:      inv.VATTotal,
		total:         inv.Total,
		reverseCharge: inv.ReverseCharge,
		payment:       inv.Payment,
		notes:         inv.Notes,
	}
	if err := validateBillingDoc(&doc); err != nil {
		return nil, err
	}
	return renderBillingDoc(doc)
}

// RenderReceipt renders rec into a valid A4 PDF 1.4 document.
func RenderReceipt(rec Receipt) ([]byte, error) {
	if strings.TrimSpace(rec.Number) == "" {
		return nil, errors.New("pdf: Receipt.Number cannot be empty")
	}
	if strings.TrimSpace(rec.Seller.Name) == "" {
		return nil, errors.New("pdf: Receipt.Seller.Name cannot be empty")
	}
	if len(rec.Lines) == 0 {
		return nil, errors.New("pdf: Receipt must contain at least one line item")
	}
	doc := billingDoc{
		isReceipt:     true,
		locale:        rec.Locale,
		number:        rec.Number,
		orderNumber:   rec.OrderNumber,
		paidAt:        rec.PaidAt,
		paymentMethod: rec.PaymentMethod,
		currency:      rec.Currency,
		seller:        rec.Seller,
		buyer:         rec.Buyer,
		lines:         rec.Lines,
		vatBreakdown:  rec.VATBreakdown,
		subtotal:      rec.Subtotal,
		vatTotal:      rec.VATTotal,
		total:         rec.Total,
		notes:         rec.Notes,
	}
	if err := validateBillingDoc(&doc); err != nil {
		return nil, err
	}
	return renderBillingDoc(doc)
}

type billingDoc struct {
	isReceipt     bool
	locale        string
	number        string
	orderNumber   string
	issueDate     time.Time
	dueDate       time.Time
	deliveryDate  *time.Time
	paidAt        time.Time
	paymentMethod string
	currency      string
	seller        Party
	buyer         Party
	lines         []LineItem
	vatBreakdown  []VATLine
	subtotal      money.Money
	vatTotal      money.Money
	total         money.Money
	reverseCharge bool
	payment       PaymentInfo
	notes         string
}

func validateBillingDoc(b *billingDoc) error {
	if b.locale == "" {
		b.locale = "sv-SE"
	}
	currency := strings.TrimSpace(b.currency)
	checkMoney := func(m money.Money) error {
		if m == (money.Money{}) {
			return nil
		}
		if m.Currency == "" {
			return fmt.Errorf("%w: amount %d has empty currency", money.ErrUnknownCurrency, m.Amount)
		}
		if currency == "" {
			currency = m.Currency
			return nil
		}
		if m.Currency != currency {
			return fmt.Errorf("%w: %s and %s", money.ErrCurrencyMismatch, currency, m.Currency)
		}
		return nil
	}

	for _, l := range b.lines {
		if l.VATBasisPts < 0 {
			return fmt.Errorf("pdf: negative VAT basis points %d", l.VATBasisPts)
		}
		if err := checkMoney(l.UnitPrice); err != nil {
			return err
		}
		if err := checkMoney(l.Total); err != nil {
			return err
		}
	}
	for _, v := range b.vatBreakdown {
		if v.BasisPts < 0 {
			return fmt.Errorf("pdf: negative VAT basis points %d", v.BasisPts)
		}
		if err := checkMoney(v.Net); err != nil {
			return err
		}
		if err := checkMoney(v.VAT); err != nil {
			return err
		}
		if err := checkMoney(v.Gross); err != nil {
			return err
		}
	}
	if err := checkMoney(b.subtotal); err != nil {
		return err
	}
	if err := checkMoney(b.vatTotal); err != nil {
		return err
	}
	if err := checkMoney(b.total); err != nil {
		return err
	}
	b.currency = currency
	return nil
}

func formatMoneyOpt(m money.Money, locale string) string {
	if m == (money.Money{}) {
		return ""
	}
	return m.Format(locale)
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
	lbl := docLabels(b.locale, b.isReceipt)
	rightEdge := pageWidthPt - marginRight
	contentWidth := rightEdge - marginLeft

	// Compute wrapped legal footer up front so every page reserves exact space
	// and body content never collides with the footer.
	const (
		pageLabelW  = 68.0
		footerLineH = 10.5
	)
	footerTextMaxW := contentWidth - pageLabelW - 8.0
	var footerLines []string
	if l1 := buildSellerFooterLine1(b.seller); l1 != "" {
		footerLines = append(footerLines, wrapText(fontRegular, 8, footerTextMaxW, l1)...)
	}
	if l2 := buildSellerFooterLine2(b.seller, lbl); l2 != "" {
		footerLines = append(footerLines, wrapText(fontRegular, 8, footerTextMaxW, l2)...)
	}
	footerBandH := float64(max(1, len(footerLines)))*footerLineH + 14.0
	bodyBottomY := marginBottom + footerBandH + 6.0

	doc := newDocument(lbl.docTitle+" "+b.number, b.seller.Name)
	y := pageHeightPt - marginTop

	// Header: Title left, Seller name wrapped & right-aligned.
	doc.drawText(fontBold, 22, marginLeft, y, lbl.docTitle)
	titleW := estimateTextWidth(fontBold, 22, lbl.docTitle)
	sellerMaxW := rightEdge - (marginLeft + titleW + 18.0)
	if sellerMaxW < 180 {
		sellerMaxW = 180
	}
	sellerLines := wrapText(fontBold, 13, sellerMaxW, b.seller.Name)
	sy := y + 4
	for _, sl := range sellerLines {
		doc.drawRightText(fontBold, 13, rightEdge, sy, sl)
		sy -= 15
	}
	leftHeaderY := y - 18
	if b.currency != "" {
		doc.drawTextColor(fontRegular, 9, marginLeft, leftHeaderY, 0.42, 0.46, 0.52, b.currency)
		leftHeaderY -= 12
	} else {
		leftHeaderY -= 6
	}
	y = min(leftHeaderY, sy) - 6
	doc.drawLine(marginLeft, y, rightEdge, y, 1.0, 0.82, 0.85, 0.89)
	y -= 20

	// Two-column metadata block: Buyer wrapped on left, metadata wrapped on right.
	metaStartY := y
	metaLabelX := 348.0
	buyerMaxW := metaLabelX - marginLeft - 16.0
	metaColW := rightEdge - metaLabelX

	leftY := metaStartY
	drawBuyerWrapped := func(f fontID, size, lineStep float64, text string) {
		for _, wl := range wrapText(f, size, buyerMaxW, text) {
			doc.drawText(f, size, marginLeft, leftY, wl)
			leftY -= lineStep
		}
	}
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

	rightY := metaStartY
	drawMeta := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		kw := estimateTextWidth(fontRegular, 9, k)
		inlineMaxW := metaColW - kw - 8.0
		if inlineMaxW >= 40 && estimateTextWidth(fontBold, 9.5, v) <= inlineMaxW {
			doc.drawTextColor(fontRegular, 9, metaLabelX, rightY, 0.42, 0.46, 0.52, k)
			doc.drawRightText(fontBold, 9.5, rightEdge, rightY, v)
			rightY -= 14
			return
		}
		doc.drawTextColor(fontRegular, 9, metaLabelX, rightY, 0.42, 0.46, 0.52, k)
		rightY -= 12
		for _, vl := range wrapText(fontBold, 9.5, metaColW, v) {
			doc.drawRightText(fontBold, 9.5, rightEdge, rightY, vl)
			rightY -= 12.5
		}
		rightY -= 2
	}
	drawMeta(lbl.number, b.number)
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
		if !b.dueDate.IsZero() {
			drawMeta(lbl.dueDate, b.dueDate.Format("2006-01-02"))
		}
		if b.deliveryDate != nil && !b.deliveryDate.IsZero() {
			drawMeta(lbl.deliveryDate, b.deliveryDate.Format("2006-01-02"))
		}
		drawMeta(lbl.reference, b.payment.Reference)
		drawMeta(lbl.terms, b.payment.Terms)
	}

	y = min(leftY, rightY) - 18

	// Table columns: Description | Qty | Unit price | VAT | Amount
	colDesc := marginLeft
	colQtyR := 296.0
	colUnitR := 390.0
	colVATR := 442.0
	colAmtR := rightEdge
	descMaxW := colQtyR - colDesc - 36.0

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

	for _, item := range b.lines {
		descLines := wrapText(fontRegular, 9.5, descMaxW, item.Description)
		if len(descLines) == 0 {
			descLines = []string{""}
		}
		rowHeight := float64(len(descLines))*13.0 + 7.0
		ensureSpace(rowHeight, true)

		vatText := item.VATRate
		if vatText == "" {
			vatText = formatBasisPoints(item.VATBasisPts, b.locale)
		}

		for i, dl := range descLines {
			ensureSpace(14, true)
			doc.drawText(fontRegular, 9.5, colDesc+4, y, dl)
			if i == 0 {
				doc.drawRightText(fontRegular, 9.5, colQtyR, y, item.Quantity)
				doc.drawRightText(fontRegular, 9.5, colUnitR, y, formatMoneyOpt(item.UnitPrice, b.locale))
				doc.drawRightText(fontRegular, 9.5, colVATR, y, vatText)
				doc.drawRightText(fontRegular, 9.5, colAmtR-4, y, formatMoneyOpt(item.Total, b.locale))
			}
			y -= 13
		}
		doc.drawLine(marginLeft, y+5, rightEdge, y+5, 0.5, 0.90, 0.92, 0.94)
		y -= 6
	}

	// Totals + VAT breakdown block
	neededSummary := 90.0 + float64(len(b.vatBreakdown))*14.0
	if b.reverseCharge {
		neededSummary += 18
	}
	ensureSpace(neededSummary, false)
	y -= 8

	summaryTopY := y
	// Left side: VAT breakdown table (if provided)
	vatY := summaryTopY
	if len(b.vatBreakdown) > 0 {
		doc.drawTextColor(fontBold, 8.5, marginLeft, vatY, 0.42, 0.46, 0.52, strings.ToUpper(lbl.vatSummary))
		vatY -= 14
		doc.drawText(fontBold, 8.5, marginLeft, vatY, lbl.vatRate)
		doc.drawRightText(fontBold, 8.5, 166, vatY, lbl.net)
		doc.drawRightText(fontBold, 8.5, 240, vatY, lbl.vat)
		doc.drawRightText(fontBold, 8.5, 316, vatY, lbl.gross)
		vatY -= 13
		for _, vl := range b.vatBreakdown {
			rateText := vl.Rate
			if rateText == "" {
				rateText = formatBasisPoints(vl.BasisPts, b.locale)
			}
			doc.drawText(fontRegular, 8.5, marginLeft, vatY, rateText)
			doc.drawRightText(fontRegular, 8.5, 166, vatY, formatMoneyOpt(vl.Net, b.locale))
			doc.drawRightText(fontRegular, 8.5, 240, vatY, formatMoneyOpt(vl.VAT, b.locale))
			doc.drawRightText(fontRegular, 8.5, 316, vatY, formatMoneyOpt(vl.Gross, b.locale))
			vatY -= 13
		}
	}

	// Right side: Subtotal, Total VAT, Grand Total
	totY := summaryTopY
	totLabelX := 342.0
	if s := formatMoneyOpt(b.subtotal, b.locale); s != "" {
		doc.drawText(fontRegular, 9.5, totLabelX, totY, lbl.subtotal)
		doc.drawRightText(fontRegular, 9.5, rightEdge, totY, s)
		totY -= 15
	}
	if s := formatMoneyOpt(b.vatTotal, b.locale); s != "" {
		doc.drawText(fontRegular, 9.5, totLabelX, totY, lbl.totalVAT)
		doc.drawRightText(fontRegular, 9.5, rightEdge, totY, s)
		totY -= 15
	}
	doc.drawLine(totLabelX, totY+6, rightEdge, totY+6, 1.0, 0.12, 0.14, 0.18)
	totY -= 8
	grandLabel := lbl.totalToPay
	if b.isReceipt {
		grandLabel = lbl.totalPaid
	}
	doc.drawText(fontBold, 11.5, totLabelX, totY, grandLabel)
	doc.drawRightText(fontBold, 11.5, rightEdge, totY, formatMoneyOpt(b.total, b.locale))
	totY -= 18

	y = min(vatY, totY) - 8

	if b.reverseCharge {
		ensureSpace(18, false)
		for _, rl := range wrapText(fontBold, 9.5, contentWidth, lbl.reverseCharge) {
			ensureSpace(14, false)
			doc.drawText(fontBold, 9.5, marginLeft, y, rl)
			y -= 14
		}
		y -= 4
	}

	if b.notes != "" {
		noteLines := wrapText(fontRegular, 9, contentWidth, b.notes)
		for _, nl := range noteLines {
			ensureSpace(14, false)
			doc.drawText(fontRegular, 9, marginLeft, y, nl)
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
		if b.payment.Reference != "" {
			parts = append(parts, lbl.reference+": "+b.payment.Reference)
		}
		for _, pl := range wrapText(fontRegular, 9, contentWidth, strings.Join(parts, "   ")) {
			ensureSpace(14, false)
			doc.drawText(fontRegular, 9, marginLeft, y, pl)
			y -= 13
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
	return p.Bankgiro != "" || p.Plusgiro != "" || p.Swish != "" || p.IBAN != "" || p.BIC != "" || p.Reference != ""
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

# PDF Invoices and Receipts

Package `pdf` generates A4 PDF 1.4 invoices and payment receipts directly from
Go data structures in pure Go, with zero cgo, zero headless browser, and zero
external dependencies.

It is an opt-in package: applications that do not import
`github.com/jimmitjoo/tjo/pdf` do not link it.

## Quick start

```go
raw, err := pdf.RenderInvoice(pdf.Invoice{
    Locale:      "sv-SE",
    Number:      "INV-2026-0042",
    OrderNumber: "ORD-1008",
    IssueDate:   time.Now().UTC(),
    DueDate:     time.Now().UTC().AddDate(0, 0, 30),
    Seller: pdf.Party{
        Name:      "Hylde Handel AB",
        Address:   []string{"Storgatan 12", "114 55 Stockholm", "Sverige"},
        OrgNumber: "559123-4567",
        VATNumber: "SE559123456701",
        Seat:      "Stockholm",
        FSkatt:    true,
    },
    Buyer: pdf.Party{
        Name:    "Åsa Österberg",
        Address: []string{"Körsbärsvägen 4", "411 03 Göteborg"},
    },
    Lines: []pdf.LineItem{
        {
            Description: "Kaffekvarn",
            Quantity:    "1",
            UnitPrice:   money.New(100000, "SEK"),
            VATBasisPts: 2500, // 25%
            Total:       money.New(100000, "SEK"),
        },
    },
    VATBreakdown: []pdf.VATLine{
        {
            BasisPts: 2500,
            Net:      money.New(100000, "SEK"),
            VAT:      money.New(25000, "SEK"),
            Gross:    money.New(125000, "SEK"),
        },
    },
    Subtotal: money.New(100000, "SEK"),
    VATTotal: money.New(25000, "SEK"),
    Total:    money.New(125000, "SEK"),
    Payment: pdf.PaymentInfo{
        Bankgiro:  "5123-4567",
        Reference: "202600428",
        Terms:     "30 dagar netto",
    },
})
```

Amounts are `money.Money` values formatted automatically according to `Locale`
(default `"sv-SE"`), and `RenderInvoice` / `RenderReceipt` refuse mixed
currencies with `money.ErrCurrencyMismatch`. Use
`pdf.RenderReceipt(pdf.Receipt{...})` for payment receipts (showing paid date,
payment method, and total paid).

## Storing and emailing PDFs

Store a rendered PDF through any `filesystems.FS` backend (`localfs`, S3,
MinIO, or `memfs` in tests):

```go
key, err := pdf.Store(ctx, disk, "invoices/2026", "INV-2026-0042.pdf", raw)
```

Attach a rendered PDF to a `tjo.MailMessage` (always `defer cleanup()` after
sending so the temporary file is removed):

```go
msg := &tjo.MailMessage{
    To:       order.Email,
    Subject:  "Faktura INV-2026-0042",
    Template: "invoice",
}
cleanup, err := pdf.Attach(msg, "INV-2026-0042.pdf", raw)
if err != nil {
    return err
}
defer cleanup()
return app.SendMail(ctx, *msg)
```

## Features and limits

- **Swedish legal fields**: supports seller org.nr, VAT registration number
  (`Momsreg.nr`), registered seat (`Säte`), `Godkänd för F-skatt`, buyer VAT
  number, sequential invoice number, issue/due/delivery dates, per-rate VAT
  breakdown (`25%`, `12%`, `6%`, `0%`), EU B2B reverse charge notice
  (`ReverseCharge: true`), and Bankgiro/Plusgiro/Swish/IBAN/BIC/OCR payment
  instructions.
- **Character encoding**: uses standard PDF Type1 Helvetica / Helvetica-Bold
  with `WinAnsiEncoding` (Windows-1252), supporting Swedish (`ÅÄÖåäö`),
  Nordic, Western European characters, and the Euro sign (`€`) with compact
  Flate-compressed streams (typically 2-5 KiB per invoice). Characters outside
  Windows-1252 (such as CJK or emoji) are replaced with `?`.
- **Automatic pagination**: invoices with many line items automatically flow
  across multiple A4 pages, repeating table headers and page numbers.

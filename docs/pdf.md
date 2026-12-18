# PDF Invoices and Receipts

Package `pdf` generates A4 PDF 1.4 invoices and payment receipts directly from
Go data structures in pure Go, with zero cgo, zero headless browser, and zero
external dependencies.

It is an opt-in package: applications that do not import
`github.com/jimmitjoo/tjo/pdf` do not link it.

## Quick start

Line totals, the per-rate VAT breakdown, and grand totals are always computed
from `Lines` and `Tax` using `tax.Calculate`, so a rendered invoice can never
display totals that contradict its line items.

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
            Quantity:    1,
            UnitPrice:   money.New(100000, "SEK"),
            VATRate:     2500, // 25%
        },
        {
            Description: "Hantverksrostade bönor 500g",
            Quantity:    2,
            Unit:        "st",
            UnitPrice:   money.New(10000, "SEK"),
            VATRate:     1200, // 12%
        },
    },
    // Set Tax: tax.Options{Inclusive: true} for VAT-inclusive B2C prices,
    // or Tax: tax.Options{ReverseCharge: true} for EU B2B reverse charge.
    Payment: pdf.PaymentInfo{
        Bankgiro:  "5123-4567",
        Reference: "202600428",
        Terms:     "30 dagar netto",
    },
})
```

Amounts are `money.Money` values formatted automatically according to `Locale`
(default `"sv-SE"`). Unknown or lowercase currency codes fail with
`money.ErrUnknownCurrency`, and mixed currencies fail with
`money.ErrCurrencyMismatch`. Use `pdf.RenderReceipt(pdf.Receipt{...})` for
payment receipts (showing paid date, payment method, and total paid).

### Required fields and application responsibilities

`RenderInvoice` enforces mandatory legal invoice fields (ML 17 kap. 24 §)
before rendering:

- `Number`, `IssueDate`, `Seller.Name`, `Seller.Address`, `Buyer.Name`,
  `Buyer.Address`, and at least one line item with non-empty `Description`,
  non-zero `Quantity`, and a valid ISO 4217 `UnitPrice.Currency`.
- `Seller.VATNumber` whenever any line carries VAT (`VATRate > 0`) or
  `Tax.ReverseCharge` is enabled.
- `Buyer.VATNumber` whenever `Tax.ReverseCharge` is enabled (renders the
  `"Omvänd betalningsskyldighet / Reverse charge"` notice).
- `VATExemptionReason` whenever any line has `0%` VAT without
  `Tax.ReverseCharge` (ML 17 kap. 24 § p.11).
- On invoices with `Tax.Inclusive: true`, each line's displayed unit price and
  line amount are converted to excluding VAT (ML 17 kap. 24 § p.9), using up to
  4 decimal places when the net total does not divide evenly by quantity.
- Invoices with a negative grand total or a non-empty `CreditNoteFor` render as
  `"KREDITFAKTURA"` / `"CREDIT NOTE"` and display `"Avser faktura"` /
  `"Credits invoice"` when `CreditNoteFor` is set.

`RenderReceipt` enforces `Number`, `PaidAt`, `Seller.Name`, valid `Lines`, and
the same VAT number rules (`Buyer.Name` and addresses are optional on retail
receipts).

**Application responsibilities:** generating unique sequential invoice numbers
(`Invoice.Number`) and populating the delivery/supply date
(`Invoice.DeliveryDate` when it differs from `IssueDate`) belong to the
application.

## Storing and emailing PDFs

Store a rendered PDF through any `filesystems.FS` backend (`localfs`, S3,
MinIO, or `memfs` in tests). `Store` refuses to overwrite an existing key
(returning `pdf.ErrAlreadyExists`) so archived legal invoices remain immutable.
`localfs.Disk` (`O_CREATE|O_EXCL`) and `memfs.FS` perform this atomically via
`PutExclusive` without walking the directory tree:

```go
key, err := pdf.Store(ctx, disk, "invoices/2026", "INV-2026-0042.pdf", raw)
```

Attach a rendered PDF to a `tjo.MailMessage`. Call `cleanup()` only **after**
the mail has actually been sent:

- For synchronous `app.SendMail`, `defer cleanup()` in the sending function is
  safe:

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

- For asynchronous queued mail (`Module.Queue`), do **not** `defer cleanup()`
  in the HTTP handler, or the temp file will be deleted before the background
  mail worker reads it. Instead, archive the PDF with `pdf.Store` and attach it
  inside the background worker, or render and attach inside the worker itself.

## Features and limits

- **Swedish legal fields**: supports seller org.nr, VAT registration number
  (`Momsreg.nr`), registered seat (`Säte`), `Godkänd för F-skatt`, buyer VAT
  number, sequential invoice number, credit notes (`CreditNoteFor`),
  issue/due/delivery dates, per-rate VAT breakdown computed via `tax.Calculate`,
  EU B2B reverse charge (`Tax: tax.Options{ReverseCharge: true}`), VAT
  exemption notice (`VATExemptionReason`), and
  Bankgiro/Plusgiro/Swish/IBAN/BIC/OCR payment instructions.
- **Character encoding**: uses standard PDF Type1 Helvetica / Helvetica-Bold
  with full `WinAnsiEncoding` (Windows-1252, including Swedish `ÅÄÖåäö`,
  Nordic/Western European characters, `€`, and all `0x80..0x9F` glyphs), exact
  Adobe AFM glyph metrics, and UTF-16BE (with BOM) PDF document metadata
  (`/Title`, `/Author`). Compact Flate-compressed streams (typically 2-5 KiB
  per invoice). Characters outside Windows-1252 (such as Polish `Ł`/`zł`, CJK,
  or emoji) return `pdf.ErrUnsupportedCharacter` rather than silently replacing
  legal text with `?`.
- **Automatic pagination and wrapping**: long seller/buyer names, addresses,
  quantity units, payment terms, multi-line notes (preserving explicit `\n`
  line breaks), and multi-page line tables wrap and flow cleanly across
  multiple A4 pages, repeating table headers, capped footers, and page numbers.

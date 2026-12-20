# Money

Package `money` holds an amount as integer minor units (öre, cent) with its
ISO 4217 currency. A float loses öre (`0.1 + 0.2` is not `0.3`), and a
total that adds kronor to euro is a bug no test of a single currency finds.
The package imports only the standard library.

```go
import "github.com/jimmitjoo/tjo/money"

price, err := money.Parse("199.50", "SEK") // 19950 öre; "199,50" works too
line, err := price.Mul(3)                  // a quantity
vat, err := line.Percent(2500, money.HalfUp) // 25 % in basis points
total, err := line.Add(vat)
total.Format("sv-SE")                      // "748,13 kr"
```

`money.New(19950, "SEK")` makes an amount from minor units you already have.

## What is an error

- **Two currencies.** `Add` and `Sub` return `money.ErrCurrencyMismatch`.
  Convert first, at a rate you can name.
- **Overflow.** A result past int64 minor units is `money.ErrOverflow`, not a
  wrapped (perhaps negative) total. A quantity from a request goes through
  `Mul`, so a huge one is an error and never a free order.
- **Precision.** `Parse("1.005", "SEK")` is an error: three decimals in a
  currency with two would have to be rounded, and that is the caller's
  decision. Yen have no decimals, Kuwaiti dinar three.
- **Ambiguous three-decimal inputs.** `Parse` accepts either `.` or `,` as the
  decimal point and does not take a locale, so for a currency with three or
  more minor-unit digits like `KWD`, an input whose only separator looks like
  thousands grouping (1 to 3 non-zero-leading digits followed by three digits,
  such as `"1,000"`, `"1.000"`, `"12,500"`, or `"1.255"`) is rejected with
  `money.ErrAmbiguous`. Unambiguous amounts (`"1000"`, `"1000.000"`, `"0.500"`,
  `"1000.5"`) still parse, or call `money.ParseLocale(s, code, locale)`, which
  reads a numeric amount (without a currency symbol or code) using only that
  locale's decimal separator and optional thousands grouping (`"1,000"` is
  1000 KWD in `en-US` and 1 KWD in `de-DE`).
- **Unknown currencies** are refused by `Parse`, `ParseLocale`, JSON and `Scan`.

The zero value `money.Money{}` takes the other operand's currency, so a sum
can start empty:

```go
var total money.Money
for _, l := range lines {
	if total, err = total.Add(l.Price); err != nil {
		return err
	}
}
```

## Rounding

`Percent(bp, mode)` takes basis points (2500 is 25 %, 1200 is 12 %) and one of
`HalfUp` (half away from zero, so a refund rounds like the sale), `HalfEven`
(banker's), `Down` (toward zero) and `Up` (away from zero). The arithmetic is
exact before the one rounding.

## Splitting an amount

`Allocate` splits by ratios without losing or inventing a minor unit. Each part
is rounded toward zero, and what is left goes one unit at a time to the parts
with the largest fractional remainder (ties in order, skipping zero ratios), so
every part stays within one minor unit of its exact share:

```go
parts, _ := money.New(1000, "SEK").Allocate(1, 1, 1) // 3,34 + 3,33 + 3,33
```

Spread a discount or shipping over order lines by their prices, so the
lines always sum to the order:

```go
ratios := make([]int64, len(lines))
for i, l := range lines {
	ratios[i] = l.Total.Amount
}
shares, err := discount.Allocate(ratios...)
```

## Formatting

`Format(locale)` writes the amount as readers of that language expect:

| | sv-SE | en-US | de-DE |
|---|---|---|---|
| SEK | 1 234,50 kr | SEK 1,234.50 | 1.234,50 SEK |
| EUR | 1 234,50 € | €1,234.50 | 1.234,50 € |
| USD | 1 234,50 USD | $1,234.50 | 1.234,50 USD |

A currency foreign to the language is written with its code, so "$" in
Stockholm is not read as kronor or Canadian dollars. Spaces are non-breaking,
so an amount never wraps, and a negative amount has a minus sign (−), not a
hyphen. An unknown language is written as English.

In a handler, take the locale from the request's i18n printer:

```go
price.Format(i18n.From(r.Context()).Tag().String())
```

`i18n.Printer.Money(code, float64)` remains for an amount that is already a
float. Use `money.Money` for anything that is added, discounted or stored.

## Storing

JSON is `{"amount":19950,"currency":"SEK"}`: minor units, so a JavaScript
client never parses "199.50" into a float.

For SQL, prefer two columns: an integer amount (`BIGINT`) and a currency code
(`CHAR(3)`). They can be summed, compared and indexed:

```go
var m money.Money
err := db.QueryRowContext(ctx, `SELECT price_amount, price_currency FROM products WHERE id = ?`, id).
	Scan(&m.Amount, &m.Currency)
```

`money.Money` also implements `sql.Scanner` and `driver.Valuer` for one text
column (`SEK:19950`), for a field that is only ever read back whole. The zero
value is stored as NULL and NULL reads back as the zero value. An unknown
currency is refused by `Value` and `MarshalJSON`, so nothing is written that
cannot be read.

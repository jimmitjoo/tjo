# Tax

Package `tax` computes VAT on `money.Money`. It does arithmetic, not law:
which rate applies to which product, when EU OSS or reverse charge applies,
and what a receipt must say are decisions for the application and its
accountant. **This is not tax advice.**

```go
import (
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tax"
)

b, err := tax.Calculate([]tax.Line{
	{Price: money.New(19900, "SEK"), Quantity: 2, Rate: 2500}, // a shirt, 25 %
	{Price: money.New(4990, "SEK"), Quantity: 1, Rate: 1200},  // food, 12 %
}, tax.Options{Inclusive: true})

b.Gross // 447,90 kr, what the customer pays
b.VAT   // 84,95 kr
b.Rates // one row per rate, highest first: the receipt's VAT table
```

Rates are basis points: 2500 is 25 %, 1200 is 12 %, 600 is 6 %.

## Rates are your data

No rates are built in. Rates change, categories are a matter of
interpretation (is it food or a meal?), and a framework that shipped them
would be wrong somewhere on the day it was released. Keep them where you can
change them, in config or a seeded table:

```go
rates := tax.Rates{
	{Country: "SE", Category: "standard", Rate: 2500},
	{Country: "SE", Category: "food", Rate: 1200},
	{Country: "SE", Category: "books", Rate: 600},
	{Country: "DE", Category: "standard", Rate: 1900},
}
rate, err := rates.Find(customerCountry, product.TaxCategory) // tax.ErrNoRate if missing
```

Under EU OSS, a consumer in another member state is charged that country's
rate: look up by the customer's country, not yours. A missing rate is an
error, not a zero, so an unconfigured country cannot quietly sell tax-free.

## With or without VAT

- `Inclusive: true`: prices include VAT, as consumers see them. The VAT is
  the part of the price it makes up: `price × rate / (1 + rate)`.
- `Inclusive: false` (the default): prices exclude VAT, as businesses see
  them, and VAT is added on top.

## Rounding

By default VAT is rounded per line (`money.HalfUp`; set `Options.Rounding`
for another mode). `PerOrder: true` rounds once per rate over the whole
order instead. The two can differ by an öre per line. Three 10-öre items at
25 % carry 9 öre of VAT rounded per line and 8 rounded per order. Choose the
one your accounting uses. With `PerOrder`, each line's VAT is a share, and
the shares sum to the order's VAT. They are shared by largest remainder: each
line gets its exact VAT rounded down, and the öre still missing go one each
to the lines that rounding took the most from. So every line is within an öre
of its own exact VAT and never on the other side of zero, and one article's
price excluding VAT differs by at most an öre between lines.

Whatever the options, `Net + VAT = Gross` on every line, every rate and the
order, and the lines add up to the totals. A receipt never disagrees with
itself.

## Reverse charge

`ReverseCharge: true` charges no VAT: the buyer (a business in another EU
country, for example) accounts for it. With `Inclusive` prices, the VAT the
price held is removed, so the business pays the price without it.
`Breakdown.ReverseCharge` is set, so the receipt can carry the wording the
law asks for ("Omvänd betalningsskyldighet" in Sweden). Checking the buyer's
VAT number (VIES) is the application's job.

## Errors

Lines in different currencies (`money.ErrCurrencyMismatch`), a total past
int64 minor units (`money.ErrOverflow`) and a rate outside 0 to 10000 basis
points (0 to 100 %) are errors.
Returns and discounts can be negative lines.

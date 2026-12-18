# Shop starter

`tjo new myshop -t shop -d postgres` generates a shop: a catalogue with
search and product images, a cart, and an admin panel for products, variants
and stock. It is built from the framework's own modules (`inventory`,
`search`, `images`, `tax`, `money`, `admin`) and is plain Go the application
owns.

Checkout, orders, payments (Stripe, Klarna) and receipts come next. Until
then the cart is where the shop ends: there is no `/checkout` route.

## Getting started

```bash
tjo new myshop -t shop -d sqlite
cd myshop
go build -o myshop .
./myshop migrate
./myshop seed        # six demo products with images and stock
./myshop             # http://localhost:4000
```

`seed` creates only what is missing, matched by slug and SKU, and sets stock
only for a variant it creates, so it is safe to run again.

## Layout

| Path | What |
|---|---|
| `shop/` | The domain: products, variants, prices with VAT, stock, search, the cart, the seed. Functions take their dependencies explicitly and are tested on SQLite through `tjotest`. |
| `handlers/storefront/` | The public pages, the cart and `/media`. |
| `handlers/backoffice/` | The admin panel at `/admin`. |
| `routes-shop.go` | Wires the three together. |
| `migrations/` | `products` and `product_variants`. |

## Prices, VAT and stock

- Prices are integers in the currency's minor unit (öre, cent), **including
  VAT**, in `product_variants.price_minor`. Totals are computed with
  `tax.Calculate` and `tax.Options{Inclusive: true}`.
- A product's `vat_category` (`standard`, `food`, `books`) picks its rate from
  `shop.DefaultRates()`, Sweden's rates. They are data the application owns.
- Stock is not a column. It lives in the `inventory` tables under the key
  `variant-<id>` (`shop.StockKey`), so the reservations checkout will make
  can never disagree with a count kept elsewhere. Set it on the admin
  panel's Stock page.

## The cart

The cart is a JSON object in the session, `{"<variant id>": quantity}`. It
holds no prices: every time it is shown, prices, VAT and stock are read from
the database, so a price posted with the form is never read and a price
change applies at once. It holds at most 20 lines, each 1 to 99, and those
bounds are checked whenever the session is read, since a cookie session
lives on the client. Variants no longer for sale drop out of the cart.

## Search

The storefront searches a `search.SQLDriver` index of published products
(SQLite FTS5, PostgreSQL tsvector, MySQL/MariaDB FULLTEXT). Every hit is
checked against the table again, so a product unpublished since it was
indexed is not shown. Edits in the admin panel are not indexed on save yet:
rebuild the index from the admin panel's Search index page (the seed command
rebuilds it too).

## Images

An image uploaded in the admin panel goes through the `images` pipeline: it
must decode as an image within the size and pixel limits, the original is
stored under `SHOP_MEDIA_DIR`, and a job generates the `thumb` and `large`
WebP variants. `/media` serves those generated variants and nothing else: not
the originals, no directory listings, nothing outside the media directory.

## The admin panel

`/admin` is for the users listed in `SHOP_ADMIN_USER_IDS`, read from the
session's `userID`, which `tjo make auth` sets (sign in at `/login`). Nobody
signed in gets 404; anybody else signed in gets 403. It fails closed: with
the variable empty, nobody gets in.

- Products and variants can be created and edited; nobody can delete them
  (unpublish a product or deactivate a variant instead).
- The panel has its own Content-Security-Policy, which allows its inline
  styles; the storefront keeps the strict production policy.

## Configuration

`tjo new` adds these to `.env`:

| Variable | Default | |
|---|---|---|
| `SHOP_ADMIN_USER_IDS` | empty | Comma-separated user ids. A malformed value stops the app. |
| `SHOP_CURRENCY` | `SEK` | ISO 4217 code of every price. |
| `SHOP_COUNTRY` | `SE` | Whose VAT rates apply. |
| `SHOP_LOCALE` | `sv-SE` | How amounts are written. |
| `SHOP_MEDIA_DIR` | `storage/media` | Uploaded images and their variants. Add it to `.gitignore`. |

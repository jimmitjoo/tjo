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
| `shop/` | The domain: products, variants, prices with VAT, stock, search, the cart, images, the seed. Functions take their dependencies explicitly and are tested on SQLite through `tjotest`, or on PostgreSQL, MySQL or MariaDB (see Tests). |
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
  Only Sweden's are there, so `SHOP_COUNTRY` must be `SE` until you add your
  country's rates to `DefaultRates`; any other country stops the app at
  start.
- Stock is not a column. It lives in the `inventory` tables under the key
  `variant-<id>` (`shop.StockKey`), so the reservations checkout will make
  can never disagree with a count kept elsewhere. Set it on the admin
  panel's Stock page, which shows both numbers: on hand (what you count on
  the shelf, `inventory.Store.OnHand`, the one you edit) and available (on
  hand minus what checkouts hold, the one customers see).

## The cart

The cart is a JSON object in the session, `{"<variant id>": quantity}`. It
holds no prices: every time it is shown, prices, VAT and stock are read from
the database, so a price posted with the form is never read and a price
change applies at once. It holds at most 20 lines, each 1 to 99. Adding past
99 adds what fits and says how many. The session is stored on the server
(`SESSION_TYPE=cookie` is an in-memory store; the cookie holds only the
session's id), but the bounds are checked whenever the cart is read, not
only when it is written. Variants no longer for sale drop out of the cart.

## Search

The storefront searches a `search.SQLDriver` index of published products
(SQLite FTS5, PostgreSQL tsvector, MySQL/MariaDB FULLTEXT). Every hit is
checked against the table again, so a product unpublished since it was
indexed is not shown. Edits in the admin panel are not indexed on save yet:
rebuild the index from the admin panel's Search index page (the seed command
rebuilds it too).

## Images

An image uploaded in the admin panel goes through `shop.UploadImage` and the
`images` pipeline: it must decode whole as an image within 20 MB and 25
million pixels, the image pipeline's own limit (a file that is cut short is refused with the reason, rather
than stored without variants), the original is stored under
`SHOP_MEDIA_DIR`, and a job generates the `thumb` and `large` WebP variants.
`/media` serves those generated variants and nothing else: not the
originals, no directory listings, nothing outside the media directory.

- `/media` is `Cache-Control: private`. Like every route it passes the
  session and CSRF middleware, so a response can carry a new visitor's
  session cookie, which a shared cache must not hand to the next visitor. To
  serve images from a CDN, point it at `SHOP_MEDIA_DIR/_v` through your web
  server, not at the application.
- An image's variants stay served when its product is unpublished, and the
  seed's image URLs are made from the slug
  (`/media/_v/products/<slug>/<slug>.png/large.webp`), so they can be
  guessed. Do not put anything in a product image that must stay secret
  until the product is published. Uploads in the admin panel get a random
  folder.

## The admin panel

`/admin` (or `/admin/`) is for the users listed in `SHOP_ADMIN_USER_IDS`, read from the
session's `userID`, which `tjo make auth` sets (sign in at `/login`). Nobody
signed in gets 404; anybody else signed in gets 403. It fails closed: with
the variable empty, nobody gets in.

- Products and variants can be created and edited; nobody can delete them
  (unpublish a product or deactivate a variant instead).
- The panel has its own Content-Security-Policy, which allows its inline
  styles; the storefront keeps the strict production policy.

## Configuration

`tjo new` adds these to `.env` and `.env.example`, and `/storage/media/` to
`.gitignore`:

| Variable | Default | |
|---|---|---|
| `SHOP_ADMIN_USER_IDS` | empty | Comma-separated user ids. A malformed value stops the app. |
| `SHOP_CURRENCY` | `SEK` | ISO 4217 code of every price. |
| `SHOP_COUNTRY` | `SE` | Whose VAT rates apply. Only `SE` has rates so far. |
| `SHOP_LOCALE` | `sv-SE` | How amounts are written. |
| `SHOP_MEDIA_DIR` | `storage/media` | Uploaded images and their variants. Outside `storage/media`, add it to `.gitignore` yourself. |

## Tests

`go test ./...` runs everything on SQLite. The `shop` package also runs on
the database the project was generated for:

```bash
SHOP_TEST_DATABASE_TYPE=postgres \
SHOP_TEST_DSN='postgres://user:pass@localhost:5432/db?sslmode=disable' go test ./shop/
SHOP_TEST_DATABASE_TYPE=mysql \
SHOP_TEST_DSN='user:pass@tcp(127.0.0.1:3306)/db?parseTime=true&loc=UTC' go test ./shop/
```

Each test works in a schema (PostgreSQL) or database (MySQL, MariaDB) with a
name of its own and drops only that, so a shared server is safe; the user
needs the right to create them. The router tests in the project's root
package use `tjotest`, which is SQLite only, so they skip on a project for
another database.

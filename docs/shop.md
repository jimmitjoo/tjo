# Shop starter

`tjo new myshop -t shop -d postgres` generates a shop: a catalogue with
search and product images, a cart, a checkout paid with Stripe, orders, and
an admin panel for products, variants, stock and orders. It is built from
the framework's own modules (`inventory`, `search`, `images`, `tax`,
`money`, `payments`, `webhook`, `statemachine`, `scheduler`, `admin`) and is
plain Go the application owns.

Klarna and receipts come next.

## Getting started

```bash
tjo new myshop -t shop -d sqlite
cd myshop
go build -o myshop .
./myshop migrate
./myshop seed        # six demo products with images and stock
DEBUG=true PAYMENTS_DRIVER=fake ./myshop   # http://localhost:4000
```

`PAYMENTS_DRIVER=fake` pays an order at the press of a button on the pay
page, so the whole checkout can be tried without a Stripe account. It moves
no money, and the app refuses to start with it unless `DEBUG=true`.

`seed` creates only what is missing, matched by slug and SKU, and sets stock
only for a variant it creates, so it is safe to run again.

## Layout

| Path | What |
|---|---|
| `shop/` | The domain: products, variants, prices with VAT, stock, search, the cart, images, the seed, orders and their payments. Functions take their dependencies explicitly and are tested on SQLite through `tjotest`, or on PostgreSQL, MySQL or MariaDB (see Tests). |
| `handlers/storefront/` | The public pages, the cart, checkout, orders and `/media`. |
| `handlers/backoffice/` | The admin panel at `/admin`. |
| `routes-shop.go` | Wires the three together, with the payment webhook and the expiry sweep. |
| `migrations/` | `products`, `product_variants`, `orders` and `order_lines`. |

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

## Checkout and orders

`/checkout` shows the cart as it will be ordered and asks for an email
address. Placing the order prices it again from the database (a total in the
form is never read), and in one transaction holds its stock for 30 minutes
(`shop.HoldFor`, an `inventory` reservation under `order:<id>`) and writes
the order with a snapshot of its lines, so a later price change does not
touch it. The form carries a key, so a double submit places one order.

An order has a random 128-bit id (`public_id`) in its URLs. Its pages and
actions answer only the session that placed it (the session remembers its
last 20 orders, and gets a new token when it places one); any other gets
404. The session is stored on the server: with `SESSION_TYPE=cookie`, an
in-memory store, a restart forgets it, and so does a browser other than
the one that placed the order (a bank's app opening a link after 3-D
Secure, say). The order page then answers 404, but the payment still
settles by webhook and the order is paid; use a database or Redis session
store in production. Receipts by email come with the next part.

| Status | Means | Moves to |
|---|---|---|
| `pending` | placed, stock held, not paid | `paid`, `cancelled`, `needs_review` |
| `paid` | paid, stock sold | `fulfilled`, `refunded` |
| `fulfilled` | sent | `refunded` |
| `cancelled` | not paid, stock back | `paid`, `needs_review` |
| `needs_review` | paid, but not as the order says | `refunded` |
| `refunded` | refunded in full | `needs_review` |

Every move is a compare and set on the status (`statemachine`), recorded in
`tjo_state_history`, so two events for one payment cannot both move an
order.

### Payments

`PAYMENTS_DRIVER` picks the driver: `stripe`, `fake` (needs `DEBUG=true`), or
empty, which closes checkout (503) and leaves the catalogue and cart as they
are. Payments go through the framework's `payments.Manager`; the order's
reference there is `order:<public_id>`.

- **One payment the customer can pay.** Placing the order claims payment
  attempt 1 on the order before the provider is asked, and the payment is
  created with the idempotency key `order:<public_id>:1`. A clear refusal
  (a 4xx other than 408, 409 and 429) cancels the order. When the answer is
  unclear (a timeout, a 5xx, a 409), the order has no payment attached and
  the pay page offers to try again, which sends the same key: the provider
  answers with the payment it made the first time, if it made one. That
  retry is made only while the order holds its stock (30 minutes); past
  that, trying again cancels the order, well inside the 24 hours Stripe
  keeps a key.
- **An order with no payment attached is cancelled without asking the
  provider.** Its client secret never reached the customer's browser, so a
  payment the provider made for it cannot be paid by anyone. The sweep
  cancels such an order once its hold has expired, even while the provider
  is down, and returns its stock. The provider may keep that unpaid payment
  (for Stripe, a PaymentIntent in `requires_payment_method`): it is never
  shown and never charged, but it is in the dashboard. A payment attached
  and the order cancelled are each a compare and set against the other, so
  a retry racing the sweep either attaches its payment to a pending order
  or finds the order cancelled, and then cancels that payment.
- **Webhooks** arrive at `/webhooks/<driver>` (for Stripe, `/webhooks/stripe`:
  point the endpoint there and set `STRIPE_WEBHOOK_SECRET`, and subscribe it
  to the events listed in [payments.md](payments.md): `payment_intent.*`
  (succeeded, amount_capturable_updated, requires_action, processing,
  payment_failed, canceled), `charge.refunded`, `charge.refund.updated`,
  `refund.created`, `refund.updated` and `refund.failed`. Without the
  refund events a refund Stripe answers as pending never settles, and the
  order shows "refund pending" until the next click on Refund). They are
  verified, stored and applied by a job, which retries an event for a
  payment that is not stored yet. A success delivered twice pays once; a
  cancel after a success changes nothing. Once the payment is stored, the
  order is moved by the Manager's event callback, which cannot fail the
  webhook: if moving the order fails (the database is down, say), it is
  logged at error level and the event is not delivered again. A pending
  order is synced by the sweep once its hold expires; a refund is applied
  again by the next click on Refund; a success for a cancelled order is left
  to the log line and the provider's dashboard.
- **A payment that does not match** the order's total or currency moves it
  to `needs_review` with the reason, and its stock goes back.
- **A success after the order was cancelled** (the customer paid at the
  last moment) is money taken: the order becomes paid if its stock can be
  held again, and `needs_review` if not.
- **Page views never ask the provider.** The order and pay pages show what
  the shop knows; webhooks keep it current, and the sweep catches those that
  never come.
- **Cancelling** (the customer on the order page, or the admin) an order
  with a payment asks the provider for the payment's state first, then to
  cancel it, and cancels the order only when the provider confirms. A
  payment the provider will not cancel (it is being processed), or a
  provider that does not answer, gives 409 and keeps the order and its
  stock. One that went through makes the order paid. The `payments`
  Manager sends one idempotency key for every cancel of a payment (#264),
  and Stripe answers a key with its first answer for 24 hours, so a cancel
  refused while the payment was processing is refused again for a day even
  if the payment failed meanwhile: the order stays pending and holds its
  stock until then, which is safe, and is cancelled by the sweep after.
- **The sweep** runs every minute (`app.Schedule`). For each pending order
  past its hold it does what cancelling does; when the provider will not
  cancel, or does not answer, the payment may be in flight and the hold is
  renewed for another 30 minutes. If the stock went to someone else
  meanwhile the order is kept anyway, and a success for it goes to review.
  Holds past their expiry that nothing renewed are released last. Every move
  is a compare and set, so it is safe on several instances.
- **The fake driver** keeps its payments in memory. After a restart it knows
  none of them: cancelling such an order cancels it (nothing can pay it any
  more), and its pay button fails. Place a new order.
- **The pay page** alone gets Stripe's Content-Security-Policy (`js.stripe.com`
  scripts and frames, `api.stripe.com`, inline styles for the Payment
  Element). Its script is `/public/js/shop-pay.js`, so `script-src` has no
  `unsafe-inline` even there. Stripe returns the customer to the order page,
  whose `return_url` is built from `APP_URL`: with the Stripe driver the app
  does not start unless `APP_URL` is an absolute URL with at most a path
  (no user, query or fragment), and https without `DEBUG=true`. With checkout closed after orders were placed, their pay
  page answers 503 and their order page still works.

### Admin

The panel's Order actions page lists the newest orders with what each
allows: mark a paid order sent, cancel a pending one (as above), refund a
paid, sent or reviewed one. A refund is for the whole amount. Its
idempotency key is the order's refund attempt
(`refund:order:<public_id>:<n>`), so a second click, a concurrent one, or a
retry after an unclear answer finds the refund under way instead of making
another. The order becomes `refunded` only when refunds that have
succeeded cover what was paid: while the provider still processes one
(Stripe can take days), the order keeps its status and the page says
"refund pending". When the provider refuses the refund, or fails it later
(a closed card, say), the order is still paid and can be refunded again;
a refund that fails after it had succeeded moves a `refunded` order to
`needs_review`, with the reason, and it can be refunded again from there:
the next click claims a new attempt, with a new key, by a compare and set,
so concurrent clicks still make one refund. Refunded stock is not put back:
set it on the Stock page if the goods come back. Orders are read only in the
panel's Orders list: they change only through these actions.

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
| `PAYMENTS_DRIVER` | empty | `stripe`, or `fake` with `DEBUG=true`. Empty closes checkout. Anything else stops the app. |
| `STRIPE_SECRET_KEY`, `STRIPE_PUBLISHABLE_KEY`, `STRIPE_WEBHOOK_SECRET` | empty | All three are needed with `PAYMENTS_DRIVER=stripe`, or the app stops. |
| `APP_URL` | from `tjo new` | With `PAYMENTS_DRIVER=stripe`: the shop's absolute address (a path is fine, no query, fragment or user), https unless `DEBUG=true`, or the app stops. Stripe sends customers back to it. |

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

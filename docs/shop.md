# Shop starter

`tjo new myshop -t shop -d postgres` generates a shop: a catalogue with
search and product images, a cart, a checkout paid with Stripe or Klarna,
orders, and
receipts mailed as PDFs, and an admin panel for products, variants, stock
and orders. It is built from the framework's own modules (`inventory`,
`search`, `images`, `tax`, `money`, `payments`, `webhook`, `statemachine`,
`scheduler`, `jobs`, `pdf`, `email`, `admin`) and is plain Go the
application owns.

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
no money, and the app refuses to start with it unless `DEBUG=true`. Its
receipt is written to `storage/mail` (see Receipts) rather than sent.

`seed` creates only what is missing, matched by slug and SKU, and sets stock
only for a variant it creates, so it is safe to run again.

## Layout

| Path | What |
|---|---|
| `shop/` | The domain: products, variants, prices with VAT, stock, search, the cart, images, the seed, orders, their payments and receipts. Functions take their dependencies explicitly and are tested on SQLite through `tjotest`, or on PostgreSQL, MySQL or MariaDB (see Tests). |
| `handlers/storefront/` | The public pages, the cart, checkout, orders and `/media`. |
| `handlers/backoffice/` | The admin panel at `/admin`. |
| `policies/` | Who among the staff may do what in the admin panel: one policy per resource and page. |
| `routes-shop.go` | Wires the three together, with the payment webhook, the expiry sweep and receipts. |
| `views/mail/` | The receipt mail, HTML and text, in the mail layout `tjo make auth` uses too. |
| `migrations/` | `products`, `product_variants`, `orders`, `order_lines` and `customers`. |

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
store in production. The receipt is mailed (see Receipts) and links back to
the order page.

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

### Customers

Every order is linked to a customer (`orders.customer_id`): one row of
`customers` per email address, with its ASCII letters lower-cased and unique,
so `Kim@Example.com` and `kim@example.com` are one customer. The order keeps
the address as it was typed. `PlaceOrder` finds or creates the customer in the
order's transaction:

1. It looks the customer up by the address with its ASCII letters
   lower-cased.
2. If there is none, it inserts one.
3. If that insert fails on the unique address, because a checkout with the
   same address committed meanwhile, it looks again and finds that row.

The insert runs under a savepoint, since a failed statement aborts the whole
transaction on PostgreSQL. Racing checkouts with one address make one
customer on all four databases.

**Only ASCII letters are folded, on all four databases.** Everything else in
an address is compared exactly: `É` and `é`, `ß` and `ss`, the Kelvin sign
(U+212A) and `K`, or `İ` and `I` make two customers. That is the same on every
database because nothing is left to it: `PlaceOrder` folds in Go, the
migration folds the old orders the same way (`TRANSLATE` on PostgreSQL, a
`REPLACE` per letter on MySQL and MariaDB, `LOWER` on SQLite, which is ASCII
only there), and `customers.email` compares bytes (on MySQL and MariaDB it is
`utf8mb4_bin`, not the accent- and case-blind collation of the shop's other
text). A database's own `LOWER` folds more on some databases than others, and
an old order would then belong to another customer than a new one with the
same address.

**A customer is not an identity.** Anybody can check out with any address, so
a customer row is a convenience for staff: what one address has ordered.
Never decide who may see or do something by `customer_id` (an account page
that shows "your orders" by it would show them to whoever typed the address).
A customer's account, if the shop gets one, is a login of its own.

The migration (`create_shop_zcustomers`) links the orders placed before it.
Its backfill can be run again: it adds and changes nothing the second time.

**Migrate a shop that takes orders with checkout stopped**, and start the new
binary after the migration:

- On MySQL and MariaDB, adding the foreign key to `orders` copies the table,
  which blocks writes to it for as long as that takes.
- On PostgreSQL the migration holds its lock on `orders` until it commits,
  through the backfill, so checkouts wait for it.
- A binary from before the migration does not set `customer_id`: an order it
  places meanwhile is linked to no customer. (Running the backfill's two
  statements again links it.)

The `z` in the name is its place in line. `tjo new` numbers a starter's
migrations in the order of their file names, and this one alters `orders`,
so it must come after `create_shop_orders`.

**An existing shop** generated before customers came gets none of this by
upgrading the framework. To adopt them:

1. Copy from a new shop: the migration, `shop/customers.go`, `Order.CustomerID`
   and the customer step in `PlaceOrder`, `policies/customers.go`, and the
   customers resource in `handlers/backoffice`.
2. Give the migration a version after your existing ones, then run
   `migrate`.

### Payments

`PAYMENTS_DRIVER` picks the driver: `stripe`, `klarna` (see Klarna below),
`fake` (needs `DEBUG=true`), or empty, which closes checkout (503) and leaves the catalogue and cart as they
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
  stock. One that went through makes the order paid. Each cancel is sent
  with a fresh idempotency key (#264), so once a processing payment fails
  the next sweep cancels the order and releases its stock.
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
- **The pay page** alone gets its provider's Content-Security-Policy, and
  only for an order paid with that provider. For Stripe: `js.stripe.com`
  scripts and frames, `api.stripe.com`, inline styles for the Payment
  Element. Its script is `/public/js/shop-pay.js`, so `script-src` has no
  `unsafe-inline` even there. Stripe returns the customer to the order page,
  whose `return_url` is built from `APP_URL`: with the Stripe driver the app
  does not start unless `APP_URL` is an absolute URL with at most a path
  (no user, query or fragment), and https without `DEBUG=true`. With checkout closed after orders were placed, their pay
  page answers 503 and their order page still works.

### Klarna

`PAYMENTS_DRIVER=klarna` pays with Klarna Payments. Klarna has no saved
cards or off-session payments, and the shop needs none.

- **The flow.** Placing the order opens a Klarna Payments session for it,
  with the order's lines and their VAT (from the order's own snapshot, as
  on the receipt). The pay page loads Klarna's widget, which has the
  customer choose and authorize a way to pay and hands the page an
  authorization token; the page posts it to `/orders/<id>/klarna` (a form
  post with the CSRF token), and the shop places the Klarna order with it
  and captures it.
- **The order is paid when its Klarna order is captured.** The shop places
  the Klarna order without auto capture and captures it itself, for the
  order's total, as soon as Klarna has authorized it: right after placing
  it, on Klarna's notification when a fraud review accepts it, on the
  customer's next click, or from the sweep. The capture's idempotency key
  is the payment and its amount, so all of these together make one capture.
  An authorization the shop never captures (it lost track of the order) is
  never charged, and runs out.
- **Fraud review.** Klarna may hold an order in review (fraud status
  `PENDING`). The order stays pending with its stock and the order page
  says the payment is being confirmed (the pay page says Klarna is
  reviewing it, and offers no widget); the sweep renews its hold and
  cancels nothing, and the customer cannot cancel it either. Klarna's
  notification brings the decision: accepted is captured and paid,
  rejected or stopped is cancelled at Klarna by the sweep and its stock
  returned. A notification that comes early (before Klarna decided) or
  twice changes nothing: the shop asks Klarna for the order's state before
  acting on one.
- **A stop after the capture.** Klarna may tell the shop not to ship an
  order it already accepted (`FRAUD_RISK_STOPPED`), and Klarna's terms
  hold the merchant to a stop given within 24 hours of the capture. The
  shop captures as soon as Klarna accepts, so a stop can come after it:
  the order, paid or marked sent, goes to `needs_review` ("Klarna stopped
  the order: do not ship it") and cannot be marked sent. The notification
  itself is the instruction: the payment is captured and done, and Klarna
  may not show the stop as the order's fraud status. Refund it from the
  panel once Klarna says so. A stop that comes before the capture (Klarna
  accepted the order, and the shop's capture failed or never ran) cancels
  the authorization at Klarna, never capturing it, and cancels the order
  with its stock back. Klarna sends the notification once, so if Klarna
  does not take the cancel, the notification fails and the webhook tries
  it again. Because the webhook answers as soon as a notification is stored,
  Klarna never sends it again: the job tries it `WebhookJobAttempts` (36)
  times, backing off to an hour, for about a day, so a stop outlasts an
  outage of Klarna's Order Management that long.
- **An authorization that expires** without a capture (Klarna's order
  `EXPIRED`, for instance while captures kept failing) cancels the order and
  returns its stock at the next sweep.
- **Unclear answers.** A session create whose answer is lost is sent again
  with the same key, as for Stripe. A placement whose answer is lost may
  have made a Klarna order: the pay page offers to try again, which sends
  the same token with the same body, and Klarna answers with the order it
  placed. Klarna does not document an idempotency key for placing an order
  (the driver sends one anyway): it is the token and an identical body
  that make the replay find the first order, and a different body is
  refused (409 `BAD_VALUE`). The body is the order's own lines, from its
  snapshot, so it is the same every time.
- **One token per order.** The first token is kept on the order
  (`payment_token`) with a compare and set, and never replaced while it
  may have placed an order. A second token (another tab, a double submit,
  another server) is turned away for a minute (`shop.KlarnaReplayAfter`)
  while the first may be under way ("already being placed"), and after
  that the kept token is sent again instead of it. So one order makes one
  Klarna order. A new token is taken only once the kept one is known to
  have placed nothing.
- **The kept token is sent again soon.** Klarna honours a token for an
  hour after it was authorized. The customer's next click sends it, and a
  minute after it was kept, Klarna's notification for an order the shop has
  not recorded sends it, and so does the sweep, long before the order's
  hold runs out. Within that minute the first send may still be under way,
  so neither sends it (a notification then fails, and the webhook tries it
  again).
- **A refusal is judged by the session.** A token Klarna refuses placed
  nothing if the session says so (`incomplete`): the customer is told no
  Klarna order was placed, and can authorize again. Only the token's own
  first send knows that at once: a later send of it refused within its
  first minute may have been refused while the first was still under way,
  which may yet place an order, so the token is kept and judged later.
  Any other session status (`complete`, or one that does not say) means an
  order may have been placed that the shop never heard of, and the kept
  token was the shop's only way to it: the order goes to `needs_review`
  with its stock back ("Klarna placed an order we could not confirm: check
  the Klarna portal for session <id>"), and is not tried again. So does a
  pending order whose session says so with no kept token at all, at the end
  of its hold, instead of holding its stock for good. That Klarna order is
  never captured, so the customer is not charged; cancel it in the portal,
  or let its authorization run out.
- **Cancelling** an order whose Klarna session has no order yet asks Klarna
  nothing (a session moves no money). A Klarna order is cancelled at Klarna
  only once Klarna has rejected it; one that is authorized is captured
  instead, and the order is paid. An authorization for an order that is no
  longer pending (cancelled, its stock gone back) is cancelled at Klarna,
  never captured.
- **Refunds** work as for Stripe (above and under Admin): the refund's key
  is the order's refund attempt, and a refund Klarna refuses can be tried
  again.
- **A capture that does not match** the order's total (made in Klarna's
  merchant portal, say) moves the order to `needs_review`, as with Stripe.

Klarna's notifications go to
`APP_URL/webhooks/klarna?token=<KLARNA_NOTIFICATION_TOKEN>`. The shop sends
that URL with every order it places (`merchant_urls.notification`), so there
is nothing to set up in Klarna's portal: set `APP_URL` (https without
`DEBUG=true`) and the token, at least 32 random characters
(`openssl rand -hex 16`). Klarna sends them for orders it held in review,
with the events `FRAUD_RISK_ACCEPTED`, `FRAUD_RISK_REJECTED` and
`FRAUD_RISK_STOPPED`. The token travels in the URL's query string, so keep
it out of anything that records URLs in full, such as a proxy's access log.
Tracing (`OTEL_ENABLED=true`) records no part of a query; before this
release it recorded the whole query as `http.query`, and the token reached
the trace collector with every notification (#273). If such spans were
exported, rotate `KLARNA_NOTIFICATION_TOKEN`. The notifications carry no
signature: the token admits them, and the shop acts on Klarna's order state,
fetched from Klarna, never on the notification's body.

The pay page's policy for Klarna, from Klarna's
[Content Security Policy guidance](https://docs.klarna.com/klarna-payments/integrate-with-klarna-payments/step-2-check-out/22-get-authorization/),
is set on the pay page alone and only for a Klarna order:

| Directive | Klarna's sources |
|---|---|
| `script-src` | `https://x.klarnacdn.net https://js.klarna.com` |
| `style-src` | `'unsafe-inline' https://x.klarnacdn.net https://js.klarna.com` |
| `img-src` | `data: https://x.klarnacdn.net https://*.klarnaevt.com` |
| `font-src` | `https://x.klarnacdn.net` |
| `frame-src` | `https://*.klarna.com https://x.klarnacdn.net` |
| `connect-src` | `https://*.klarna.com https://*.klarnaevt.com https://x.klarnacdn.net` |

The widget's script is `/public/js/shop-klarna.js`, with Klarna's SDK
(`https://x.klarnacdn.net/kp/lib/v1/api.js`), so `script-src` has no
`unsafe-inline`. `*.klarna.com` covers the playground's hosts too.

To try it, use playground credentials from Klarna's merchant portal with
`KLARNA_API_URL=https://api.playground.klarna.com`; the playground's test
customers are in Klarna's documentation. Credentials for North America or
Oceania need that region's API URL.

### Admin

An order's screen in the panel (`/admin/r/orders/<id>`) has the actions its
status allows, for the roles allowed them (see [The admin
panel](#the-admin-panel)): **Mark sent** for a paid order, **Cancel order** for a
pending one (as above), **Refund** for a paid, sent or reviewed one, and
**Send receipt** for a paid one whose receipt has not gone out. The orders
list marks the selected orders sent in bulk: the paid ones are sent, the rest
skipped, and the list says how many of each. Each action is asked again when
it is posted, against the order as it is then, and calls the shop's own
`FulfilOrder`, `CancelOrder`, `IssueRefund` or `ResendReceipt`, so an action
the shop refuses changes nothing. The panel says why in the shop's words
("The provider is still processing the payment, so the order is kept"),
never the provider's: any other error is "did not work", with the reason in
the server's log.

A refund is for the whole amount. Its idempotency key is the order's refund
attempt (`refund:order:<public_id>:<n>`), so a concurrent click, or a retry
after an unclear answer, finds the refund under way instead of making
another. The order becomes `refunded` only when refunds that have succeeded
cover what was paid: while the provider still processes one (Stripe can take
days), the order keeps its status and Refund is not offered. When the
provider refuses the refund, or fails it later (a closed card, say), the order
is still paid and can be refunded again; a refund that fails after it had
succeeded moves a `refunded` order to `needs_review`, with the reason, and it
can be refunded again from there: the next click claims a new attempt, with
a new key, by a compare and set, so concurrent clicks still make one refund.
Only the click that claimed an attempt asks the provider under its key: a
click that lost the claim to another asks nothing. A click that claimed an
attempt and stopped before asking (its request cancelled, a restart) leaves
an attempt with no refund under it, and the next click claims the one after.
`IssueRefund` is `RefundOrder` that also says whether this call made the
refund: of clicks at once one did, and the panel tells the others "A refund
for this order is already under way, or done." (422), so the history has one
`ok` for one refund. Refunded stock is not put back: set it on the Stock page if the goods come
back. Orders are otherwise read only in the panel: they change only through
these actions.

Under its title the order's screen says what its columns do not: a refund
pending at the provider ("Refund: pending at the provider."), and for a
paid, sent or refunded order in a shop with receipts on, where its receipt is
(`none`, `sending`, `sent` or `unknown`). Send receipt is offered for a
receipt that is `none` or `unknown` (see Receipts); for `unknown`, ask the
customer first, since it may have arrived.

Every action is audited on the order, as `run:fulfil`, `run:cancel`,
`run:refund` or `run:receipt` with whether it worked. The separate Order
actions page (`/admin/p/order-actions`) is gone: it answers 404.

### Receipts

Every order that becomes paid gets a receipt: a mail with the receipt as a
PDF (`pdf.RenderReceipt`), archived in `SHOP_RECEIPTS_DIR` (never
overwritten, and mode 0600 in a 0700 directory: a receipt names the
customer and what they bought) and attached to the mail (`pdf.Attach`).

- **One job per paid order.** The job (`shop:send-receipt`) is enqueued with
  `EnqueueTx` in the transaction that moves the order to paid, under the
  unique key `shop:receipt:<public_id>`: there is no paid order without
  its job and no job for a move that rolled back, and a success delivered
  twice enqueues one. Every way into paid sends one, a late success
  reviving a cancelled order included. An order that goes to
  `needs_review` gets none: it was not paid as ordered, and a review ends
  in a refund.
- **What it says.** The seller's name, organisation number and VAT number
  (`SHOP_SELLER_*`), the date paid, the order number, each line as it was
  bought (the order's snapshot, never the catalogue as it is now), and VAT
  per rate from `tax.Calculate` in the order's currency. Lines that do not
  come to the order's total are an error, not a receipt. It holds nothing
  but its own order. The PDF's fonts write Windows-1252 (the euro sign,
  curly quotes and dashes included); in a product name anything else
  becomes `?`. The seller's fields are checked at start (see Mail).
- **Retries.** The job is tried 15 times (`shop.ReceiptJobAttempts`), the
  queue backing off from 2 seconds to at most an hour between tries: about
  four hours, so a mail server that is down or refusing for a while does
  not lose the receipt. A job that uses its last try logs at error level.
  Then the expiry sweep, every minute, gives each order paid in the last 7
  days (`shop.ReceiptSweepFor`) whose receipt is neither sent nor claimed,
  and whose job has ended or is gone, a new job under the same unique key,
  and logs that at error level too. So a receipt is retried until it is
  sent, for a week, and every round that ends without it is in the log. A
  receipt that fails for good (lines that do not make the total, say) keeps
  logging until it is fixed and sent from the panel, or the week is over.
- **The sweep reads one index.** The payment writes the order's `paid_at`
  (Unix milliseconds) in the transaction that makes it paid, and the sweep
  reads the unsent orders paid in the last week through
  `idx_orders_receipt_paid` (`receipt_sent_at, paid_at`). Orders that were
  never paid are not read at all, however many there are (#274).
  - **In a shop generated before #274,** copy the
    `create_shop_zpaid_at` migration from a new project and run it. The
    orders paid before it keep `paid_at` 0, so the sweep does not retry
    their receipts. A receipt that had not gone out by then can still be
    sent from the panel.
- **At most once.** The send is claimed with a compare and set on
  `receipt_claim` and marked in `receipt_sent_at` once the mailer accepted
  it. A mailer that refuses gives the claim back (its own claim only, even
  when the job's time ran out), and the next try sends. A mail accepted but
  never marked sent (the database went away, the
  job's time ran out) keeps its claim: the retry cannot know whether the
  mail went out, so it sends nothing and logs at error level. The panel
  shows it as `sending` for 10 minutes and `unknown` after, when Send
  receipt mails it again: a second mail is the admin's decision, never a
  retry's, and the sweep leaves it alone too. Ask the customer first.
- **Download.** The order page links to `/orders/<id>/receipt`, which
  serves the archived PDF to the session that placed the order only (404
  otherwise), uncached.

### Mail

`tjo new -t shop` registers the email module in `bootstrap.go`
(`email.NewModule()`), as `tjo make auth` does, and receipts go out
through it, from `MAIL_FROM_ADDRESS`:

- **SMTP:** `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`,
  `SMTP_ENCRYPTION`.
- **An API** (`MAILER_API` is `mailgun`, `sendgrid` or `sparkpost`, lower
  case as the module spells them): `MAILER_KEY`, `MAILER_URL`.
  `MAILER_API=smtp` is SMTP as above. Any other value stops the app, with
  or without `DEBUG`: the module would send nothing with it.
- **Neither, with `DEBUG=true`:** nothing is sent. Each mail is written to
  a directory of its own under `SHOP_MAIL_DIR` (`message.txt`,
  `message.html` and the PDF), and logged.
- **Neither, without `DEBUG`:** the app does not start with checkout open.
  It fails closed rather than take payments whose receipts go nowhere; the
  same goes for a missing `MAIL_FROM_ADDRESS`, SMTP host or port, API key
  or URL, and a missing `SHOP_SELLER_NAME`, `SHOP_SELLER_ORG_NUMBER` or
  `SHOP_SELLER_VAT_NUMBER`. A seller field (the address too) with a
  character the PDF cannot write, outside Windows-1252 (a non-breaking
  hyphen pasted from a web page, say), stops the app and names the
  variable; with `DEBUG=true` the character is written as `?`. With
  checkout closed none of it is needed.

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

`/admin` (or `/admin/`) is for the shop's staff, read from the session's
`userID`, which `tjo make auth` sets (sign in at `/login`). Each user id is in
one of three lists, and its list is its role. Nobody signed in gets 404;
anybody else signed in who is in none of the lists gets 403. It fails closed:
with the lists empty, nobody gets in, and an id in two lists stops the app.

| Role | List | May |
|---|---|---|
| admin | `SHOP_ADMIN_USER_IDS` | Everything below, create and edit products and variants, publish and unpublish products (one or the selected ones), refund, rebuild the search index, export every list as CSV, and see the dashboard's revenue. |
| support | `SHOP_SUPPORT_USER_IDS` | Read products, variants and orders with the customer's email; read customers and write their notes; cancel orders and send receipts. |
| warehouse | `SHOP_WAREHOUSE_USER_IDS` | Read products, variants and orders without the customer's email, and no customers; mark orders sent (one or the selected ones), keep the stock, switch a variant on or off (`active`) and nothing else on it, and deactivate the selected variants. |

The actions are abilities on the policies, `run:<name>`, and each is refused
to every role not named for it:

| Resource | Action | Ability | Who |
|---|---|---|---|
| orders | Mark sent (also in bulk) | `run:fulfil` | admin, warehouse |
| orders | Cancel order | `run:cancel` | admin, support |
| orders | Refund | `run:refund` | admin |
| orders | Send receipt | `run:receipt` | admin, support |
| products | Publish, Unpublish (bulk) | `run:publish`, `run:unpublish` | admin |
| variants | Deactivate (bulk) | `run:deactivate` | admin, warehouse |

Each list has filters, and the admins an Export CSV button (`export`, the
admins' alone: a file of every order and its address is not something support
or the warehouse needs). What each role may filter by:

| List | Filters | admin, support | warehouse |
|---|---|---|---|
| orders | status, placed (a day or a range of days), total in minor units, customer, email | all of them | status, placed, total |
| products | published, VAT category | both | both |
| variants | SKU, name, product, price in minor units, active (one per list column) | all of them | all of them |
| customers | created (a day or a range) | created | none: no customers at all |

The warehouse's email and customer filters are not there, and a hand-made
`?f_email=` or `?f_customer_id=` is ignored: the same orders, the same count.
The days are UTC (`backoffice.Options.Location`). An export is the list's
filters and search, in key order, with amounts in minor units (`12500`, not
`125,00 kr`) and times in UTC; an order export has a `Customer label` column
with the customer's address beside its id, and none of the order's secrets.
It is refused past 10 000 rows (narrow the filters), and audited as `export`
(see [CSV export](admin.md#csv-export)).

The panel's front page has five cards (see [Dashboard
metrics](admin.md#dashboard-metrics)), each shown to whoever may list what it
counts and read the columns it is made of:

| Card | What it counts | Links to | admin | support | warehouse |
|---|---|---|---|---|---|
| Orders today | orders placed today, in any status | nothing | yes | yes | yes |
| Revenue, 30 days | the totals of the `paid` and `fulfilled` orders placed today and in the 29 days before, in the shop's currency, as money | nothing | yes | no | no |
| Awaiting fulfilment | `paid` orders | the orders, `?f_status=paid` | yes | yes | yes |
| Needs review | `needs_review` orders | the orders, `?f_status=needs_review` | yes | yes | yes |
| Customers | customers | the customers | yes | yes | no: no customers at all |

A card with a link counts exactly what its link lists. Orders today has
none: the orders list has no filter that means "today" on every day, and a
list of every order behind a card that says 7 would not be what it says.

Revenue leaves out `refunded` orders (a refund the shop makes is in full,
so leaving them out and subtracting them are the same), orders in review
(paid, but not as the order says: they count once someone has decided),
pending and cancelled orders (never paid), and orders in another currency
than `SHOP_CURRENCY`. **A partial refund is not seen:** one made in the
provider's dashboard (Stripe's or Klarna's) leaves the order `paid`, and
its whole total is counted. It is kept for a minute; the other cards are
counted on every visit.

Revenue is the admins' alone, like the exports: its card has the ability
`revenue` (`Action` in `dashboard()`, `backoffice.go`), which the orders
policy grants to admins only. Support and the warehouse can still read each
order's total on the list; the month's takings in one figure is the call
the policy makes. "Today" and the 30 days are days in the panel's time zone,
`backoffice.Options.Location` (UTC when nil, as `routes-shop.go` leaves
it), the days the orders list's date filter means, so
`?f_created_at=<today>` lists the orders the card counts, on the 23- and
25-hour days of a daylight saving change too. The figures are in
`shop/dashboard.go`.

Publishing or unpublishing the selected products rebuilds the search index
once for all of them. If the rebuild fails the products are still changed,
and the failure is logged: rebuild it from the Search index page.

The rules are plain Go in the `policies` package, one policy per resource,
which the panel asks through `admin.PolicyAuthorizer`. Change who may do what
there. A column a policy refuses is refused everywhere: it is not shown,
filtered, sorted or searched, and a form posting it is refused with 403 and
nothing written (see [the admin panel's field
permissions](admin.md#field-permissions)).

- Nobody can delete products, variants or customers (unpublish a product or
  deactivate a variant instead).
- **Customers** are made by checkout, never in the panel. A customer's
  address is read only for everyone, since it is what links its orders. Its
  notes are for support and the admins, and its screen lists its orders,
  newest first. An order's Customer shows the customer's address to whoever
  may read customers, and the customer's id to the warehouse.
- **A product lists its variants**, each a link to its screen. An admin adds
  one from there: the new variant's form starts with the product, and the save
  comes back to it.
- **Amounts are shown as money** in the shop's currency and locale (order
  totals and VAT, variant prices), through `admin.Field.Format`. The inputs
  still take minor units (`12500` for 125,00 kr), as they are stored. An
  order's lines are not a registered resource, so their unit prices and
  totals are shown in minor units.
- Orders are read only in the panel and change through their actions (see
  [Admin](#admin) under Payments), which each role is offered only where its
  policy allows them and the order's status does, and which are checked
  again when they are posted.
- An order's checkout key, the provider's payment id, the receipt's claim and
  Klarna's token are hidden from everyone (`admin:"hidden"` on `shop.Order`):
  each is a credential for the order or its payment.
- The panel has its own Content-Security-Policy, stricter than the
  storefront's and, like it, with no `'unsafe-inline'`: the panel serves its
  own stylesheet and script from `/admin/_static/`.

## Configuration

`tjo new` adds these to `.env` and `.env.example`, and `/storage/media/`,
`/storage/receipts/` and `/storage/mail/` to `.gitignore`:

| Variable | Default | |
|---|---|---|
| `SHOP_ADMIN_USER_IDS` | empty | Comma-separated user ids of the panel's admins. A malformed value stops the app. |
| `SHOP_SUPPORT_USER_IDS` | empty | Comma-separated user ids of the support staff. A malformed value, or an id also in another list, stops the app. |
| `SHOP_WAREHOUSE_USER_IDS` | empty | Comma-separated user ids of the warehouse staff. A malformed value, or an id also in another list, stops the app. |
| `SHOP_CURRENCY` | `SEK` | ISO 4217 code of every price. |
| `SHOP_COUNTRY` | `SE` | Whose VAT rates apply. Only `SE` has rates so far. |
| `SHOP_LOCALE` | `sv-SE` | How amounts are written. |
| `SHOP_MEDIA_DIR` | `storage/media` | Uploaded images and their variants. Outside `storage/media`, add it to `.gitignore` yourself. |
| `PAYMENTS_DRIVER` | empty | `stripe`, `klarna`, or `fake` with `DEBUG=true`. Empty closes checkout. Anything else stops the app. |
| `STRIPE_SECRET_KEY`, `STRIPE_PUBLISHABLE_KEY`, `STRIPE_WEBHOOK_SECRET` | empty | All three are needed with `PAYMENTS_DRIVER=stripe`, or the app stops. |
| `KLARNA_USERNAME`, `KLARNA_PASSWORD` | empty | Klarna's API credentials, needed with `PAYMENTS_DRIVER=klarna`, or the app stops. |
| `KLARNA_NOTIFICATION_TOKEN` | empty | Admits Klarna's notifications (see Klarna). At least 32 characters with `PAYMENTS_DRIVER=klarna`, or the app stops. |
| `KLARNA_API_URL` | empty | Klarna's API. Empty is the live European one; `https://api.playground.klarna.com` is the playground. |
| `SHOP_SELLER_NAME`, `SHOP_SELLER_ORG_NUMBER`, `SHOP_SELLER_VAT_NUMBER` | empty | The seller on receipts. With checkout open and no `DEBUG`, all three are needed, in Windows-1252, or the app stops; with `DEBUG=true` a missing one is a placeholder. |
| `SHOP_SELLER_ADDRESS` | empty | The seller's address on receipts, lines separated by `;`. |
| `SHOP_RECEIPTS_DIR` | `storage/receipts` | The receipts' PDFs: an archive to back up. |
| `SHOP_MAIL_DIR` | `storage/mail` | Where development mail is written (see Mail). |
| `SMTP_*`, `MAILER_*`, `MAIL_FROM_ADDRESS`, `MAIL_FROM_NAME` | from `tjo new` | How receipts are sent (see Mail). With checkout open and no `DEBUG`, mail must be set or the app stops. |
| `APP_URL` | from `tjo new` | With `PAYMENTS_DRIVER=stripe` or `klarna`: the shop's absolute address (a path is fine, no query, fragment or user), https unless `DEBUG=true`, or the app stops. Stripe sends customers back to it, Klarna its notifications. |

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
needs the right to create them. On MySQL and MariaDB a test's database is
emptied when the test ends and handed to the next one, because making one
costs seconds of DDL on a server that syncs to disk; the run drops them when
it ends. A test that drops or renames a table has its database dropped
instead, and the next test gets a new one. The router tests in the project's
root package use `tjotest`, which is SQLite only, so they skip on a project for
another database.

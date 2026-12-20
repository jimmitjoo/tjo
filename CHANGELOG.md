# Changelog

All notable changes to this project are documented here.

This project follows [Semantic Versioning](https://semver.org/). While the
major version is 0, breaking changes may land in a minor release.

## [Unreleased]

## [0.23.1] - 2026-12-20

A patch release on the v0.23 line with fixes only. `Where` and `OrWhere` take
`IN`, `NOT IN` and `BETWEEN` values as bound parameters. Money no longer
misreads grouped amounts in three-decimal currencies. On MySQL and MariaDB,
job values and names are stored whole and SQL cache keys compare as bytes.
`tjo help` lists every `make` and `migrate` subcommand, and `jsonstrict`
folds object member names the way `encoding/json` does. Two calls that
were wrong now return an error: a `Where` that passed `IN` or `BETWEEN`
values as text, and a `money.Parse` of an ambiguous grouped amount such as
`"1,000"` in a three-decimal currency. The entries below say what to do
instead.

### Fixed

- **CLI: `tjo help` now lists every `make` and `migrate` subcommand (#328)**:
  `doMake` and `showHelp` now share a single `makeCommands` table covering all
  18 `make` subcommands (adding the 11 previously omitted ones: `key`,
  `factory`, `event`, `listener`, `locale`, `api-controller`, `controller`,
  `middleware`, `test`, `docker`, and `deploy`), and `tjo help` also documents
  `migrate up [n|all]`, `migrate down [n]`, and `migrate down all`.
- **Money: `Parse` no longer misreads grouped amounts in three-decimal
  currencies (#342)**: for a currency with three or more minor-unit digits
  (such as `KWD`), `money.Parse` previously turned both `,` and `.` into a
  decimal point, silently reading `"1,000"` or `"1.000"` as 1.000 KWD instead
  of 1,000 KWD. `Parse` now rejects inputs that look like a grouped thousand
  (1 to 3 non-zero-leading digits before the single separator followed by 3
  digits, such as `"1,000"`, `"1.000"`, `"12,500"`, or `"1.255"`) with
  `money.ErrAmbiguous`; note that `Parse` now returns an error for those
  genuinely ambiguous inputs it previously accepted, while unambiguous amounts
  like `"0.500"` and `"1000.000"` continue to parse. Added `money.ParseLocale`
  to parse locale-formatted numeric amounts using only that locale's decimal
  and grouping separators.
- **Jobs: on MySQL and MariaDB, large values and long names are stored whole, never cut off (#352)**: the payload and result columns were `TEXT`, which holds 65,535 bytes, and the name columns hold 191 characters.
  - A larger job payload, step result or batch callback job was refused in strict `sql_mode`. Where it is not strict, it was cut off, and every replay then failed to decode it. A step whose checkpoint was refused ran again on every retry.
  - `Notify` used `INSERT IGNORE`, which turns "data too long" into a warning even in strict mode. It returned nil for an event it had cut off, and a cut-off event name was never seen by the workflow waiting on the whole name.

  New tables now declare `tjo_jobs.payload`, `tjo_workflow_steps.result`, `tjo_workflow_events.payload` and `tjo_job_batches.then_job`, `catch_job` and `finally_job` as `LONGTEXT`. `Notify` uses `ON DUPLICATE KEY UPDATE`. On MySQL, a step or event name longer than 191 bytes is stored as its SHA-256, as unique keys already are.

  A unique key, step name or event name that itself starts with `sha256:` is now hashed as well, on every dialect for unique keys. Before, it could be taken for the long key whose hash it spells.

  **Upgrading:**
  - Existing MySQL tables are not converted at start. The warning from #351 now covers both changes and reads `jobs: this table has column types from an older version ...`, with one `ALTER TABLE ... MODIFY` per table for the keys and the values together. It blocks writes while the table is copied, so run it at a quiet moment.
  - On MySQL, `Workflows.Steps` lists a name longer than 191 bytes as its hash.
  - During a rolling deploy, a still-active job pushed by the previous version with a unique key that starts with `sha256:` is not deduplicated against the same key pushed by this version.
- **SQL cache: on MySQL and MariaDB, keys that differ only in case or accents
  are no longer one key, and keys over 191 characters work (#354)**:
  `tjo_cache.cache_key`, `tjo_cache_locks.lock_key` and `owner` were
  `VARCHAR(191)` in the server's default collation, which ignores case and
  accents. `Set("user:alice")` overwrote `"user:Alice"`, and
  `Get("user:alice")` after only `Set("user:Alice")` returned `(nil, nil)`.
  `Lock("report")` failed while `"Report"` was held, so two
  `scheduler.OnOneInstance` tasks named `Report` and `report` shared a slot
  lock and only one of them ran each tick. A key over 191 characters failed
  `Set` and `Lock` with error 1406, so an `OnOneInstance` task with a long
  name never ran. New tables declare the key columns `CHARACTER SET utf8mb4
  COLLATE utf8mb4_bin`, as in `jobs`, `auth`, `payments` and `inventory`. On
  MySQL, a key longer than the column, or one that begins with `sha256:`, is
  stored under `Prefix + "sha256:"` and its SHA-256 in hex, and
  `EmptyByMatch` matches such a row by the key it was set for. `Get` and
  `Has` take a row that holds no value under the key for a miss.
  **Upgrading:**
  - Existing tables are not converted at start. Until they are, `Migrate`
    logs a warning on every start, `cache: the key columns of this table
    ignore case and accents ...`, with the `table` and the `ddl` to run:

    ```sql
    ALTER TABLE tjo_cache MODIFY cache_key VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL
    ALTER TABLE tjo_cache_locks MODIFY lock_key VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL, MODIFY owner VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL
    ```

  - Run each statement once, at a quiet moment. Changing a collation
    rebuilds the table with `ALGORITHM=COPY`, which blocks writes to it until
    the copy is done, and `tjo_cache` can be large. Until then the cache
    starts and works, as a role that may not change the schema too.
  - Before the statements are run, `Get` and `Has` of a key that differs from
    a stored one only in case or accents are a miss, never the other key's
    value. Locks on such keys are still one lock: scheduler tasks whose names
    differ only in case (`Report` and `report`) and use `OnOneInstance` or
    `WithoutOverlapping` still share a lock, and only one of them runs each
    tick, until `tjo_cache_locks` is converted. Long keys work without the
    statements.
  - `utf8mb4_bin` still ignores trailing spaces. On MySQL 8, whose default
    collation does not, two stored keys that differ only in trailing spaces
    (`"k"` and `"k "`) cannot both be kept. The statement then fails with the
    duplicate and changes nothing, so remove one of the two rows first (#444).
  - A key that begins with `sha256:` and was stored before this release is
    now looked up under its hash: its old row is a miss and stays until it
    expires or the cache is flushed.
  - A `Prefix` longer than 120 characters leaves no room for the hash, so a
    long key under it is still refused with error 1406, never truncated.
- **Case-insensitive duplicate JSON key check**: `internal/jsonstrict`
  (`api.ReadJSON`, `api.JSONRequest`, `api.Handle`, and `validate.Bind` /
  `validate.Decode`) now rejects duplicate JSON object member names under
  Unicode simple case folding (matching `encoding/json` field resolution,
  including ASCII and special folds such as `U+212A` and `U+017F`), not only
  exact-string duplicates. Because the check runs before decoding without
  knowing the destination type, free `map[string]any` objects containing keys
  that differ only in case (such as `{"a":1,"A":2}`) now return HTTP 400 as
  well.
- **`Where` and `OrWhere` take `IN`, `NOT IN` and `BETWEEN` values as bound parameters**: the value is a list, a slice or an array (two values for `BETWEEN`), and each element is a parameter, as with `WhereIn` and `WhereBetween`. `NOT IN` and a lower-case operator such as `"in"` now render correctly, and an empty list matches no rows (`IN`) or every row (`NOT IN`). Any other value with these operators is an error before any SQL runs.

  **Upgrading:** a call that passed the right-hand side as text, `Where("id", "IN", "(1, 2)")` or `Where("age", "BETWEEN", "18 AND 65")`, now returns an error. Pass the values instead: `Where("id", "IN", []int{1, 2})` or `WhereIn`, and `Where("age", "BETWEEN", []int{18, 65})` or `WhereBetween`.

## [0.23.0] - 2026-12-19

The shop starter and an admin panel built for it: relations, row and bulk
actions, filters, CSV export and dashboard metrics, with field permissions
that hold through every one of them. Then a prerelease review of the whole
framework, run by several agents against main, and the fixes it led to:
SSRF guards for outbound webhooks and notifications, CORS and rate limits
that cannot be talked around, X-Forwarded-For read only behind a trusted
proxy, case-sensitive keys on MySQL and MariaDB, foreign keys enforced on
SQLite, locks that hold under load, and starter and `make auth` migrations
that roll back. Every server-backed test now runs in a database of its own
on SQLite, PostgreSQL, MySQL and MariaDB.

### Upgrading from v0.22.x

1. `go get github.com/jimmitjoo/tjo@v0.23.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.23.0`.
2. **Deliberate breaking changes** (allowed before v1.0, each described in
   full below):
   - `api.CORS` with `"*"` answers `*` without credentials (#348). An API
     that relies on cookies across origins lists those origins.
   - A limiter built with `api.APIKeyFunc` is mounted after the middleware
     that checks the key, and that middleware calls
     `api.WithVerifiedAPIKey` (#347). Until it does, every request is
     limited per address.
   - The notify webhook channel refuses internal addresses and redirects
     (#356). An application that posts to its own network passes
     `notify.WithAllowPrivateURLs()` to `notify.New`, as do tests with
     `httptest` servers.
   - The MinIO driver's `Delete` no longer bypasses governance retention
     (#357).
   - The admin's bulk form posts to `POST {mount}/bulk/{resource}`, and a
     bulk action is authorized with `admin.RunAction(Name)` (#172). Grant
     each bulk action to whoever ran it before.
   - A mail without a sender is an error (#272): set `MAIL_FROM_ADDRESS`.
   - Admin models: embedded structs are columns now. Put `admin:"hidden"`
     or `db:"-"` on an embedded field that must stay off the panel.
3. **Run `Migrate` as usual at start.** On MySQL and MariaDB it now:
   - creates the reset, identity and passkey stores' missing indexes (#317);
   - converts `tjo_identities` to case-sensitive columns, keeping its rows
     (#353). On MySQL 8, if two identities of one provider have subjects
     that differ only in trailing spaces, the conversion stops with error
     1062 and changes nothing (#444). Find the pairs with
     `SELECT MIN(provider) AS provider, CONCAT('[', GROUP_CONCAT(subject ORDER BY subject SEPARATOR '] ['), ']') AS subjects, GROUP_CONCAT(account_id ORDER BY subject) AS accounts FROM tjo_identities GROUP BY provider COLLATE utf8mb4_bin, subject COLLATE utf8mb4_bin HAVING COUNT(*) > 1;`
     (use your table name if you set `WithTable`), delete one row of each
     pair with `DELETE FROM tjo_identities WHERE provider = ? AND BINARY subject = ?`,
     and run `Migrate` again. Real OIDC subjects contain no spaces;
   - adds `tjo_jobs.wake_requested` (#349);
   - logs, for each existing jobs table whose keys ignore case and accents,
     the `ALTER TABLE` that converts it, without running it (#351). Run each
     one once, at a quiet moment: it rebuilds the table and blocks writes
     until it is done.
   A role that may not alter the schema gets the statements to run once,
   as before.
4. **SQLite** enforces foreign keys on the application's connections now
   (#339). Run `PRAGMA foreign_key_check;` on an existing database first:
   orphan rows written while they were off are listed there, and a delete
   that a `RESTRICT` key used to let through now fails.
5. **Generated apps keep their own code.** To take the fixes into an app
   made with an earlier `tjo`:
   - starter migrations (blog, saas, shop): rename each `.down.sql` to the
     numeric prefix of its `.up.sql` (#257);
   - `tjo make auth`: replace the auth migration's `.down.sql` with
     `cmd/tjo/templates/migrations/auth_tables.<dialect>.down.sql` (#344),
     and take the per-pool stores from the handler and middleware
     templates if your tests start the app more than once in one process
     (#262);
   - `tjo make middleware cors`: regenerate it, or change `Max-Age` to
     `strconv.Itoa(config.MaxAge)` (#327).

### Known limitations

- SMTP: a `MAIL_FROM_NAME` that is not ASCII is encoded per RFC 2047 (#287)
  but has not been checked against every provider's SMTP relay.

### Added

- **Shop starter, part one (#177)**: `tjo new myshop -t shop` generates a
  shop with a catalogue of products and variants, search over published
  products, product images re-encoded to WebP variants by the image pipeline
  and served from `/media` (variants only), a session cart that prices,
  taxes and checks stock from the database every time it is shown, and an
  admin panel at `/admin` for products, variants, stock and the search
  index. Prices are minor units including VAT; stock lives only in the
  `inventory` tables under `variant-<id>`. The panel admits only the users in
  `SHOP_ADMIN_USER_IDS`, refuses deletes, and gets its own CSP, stricter
  than the storefront's and with no `'unsafe-inline'` either. `./myshop seed` creates
  a demo catalogue and can be run again. The generated `shop` package's
  tests run on SQLite, and on PostgreSQL, MySQL or MariaDB with
  `SHOP_TEST_DSN`. The CI scaffold job builds, tests and smoke-tests the
  starter.
- **Shop starter, part two (#177)**: checkout, orders and payments. An
  order is priced by the server and holds its stock for 30 minutes in the
  same transaction; its pages answer only the session that placed it. It is
  paid with Stripe (`PAYMENTS_DRIVER=stripe`, which needs an absolute,
  https `APP_URL` with at most a path) or, with `DEBUG=true` only, a fake driver. A payment is
  created under a stable idempotency key claimed on the order first, so an
  unclear answer from the provider is retried as the same request, and only
  while the order holds its stock; an order whose payment was never
  attached, and so never shown, is cancelled when its hold expires without
  asking the provider; that cancel is judged by its status change, which
  locks the order before its payment is checked, so it holds on MySQL and
  MariaDB, where an UPDATE writing the values a row already has reports no
  row. Webhooks at `/webhooks/<driver>` move orders through
  a compare-and-set state machine: a success delivered twice pays once, a
  payment that does not match the order goes to `needs_review`, and a
  success after a cancel revives the order or sends it to review.
  Cancelling waits for the provider to confirm (409 otherwise, and the
  stock stays held); a sweep every minute syncs expired orders, cancels
  them or renews the hold of a payment in flight, and releases expired
  holds. Page views never call the provider. The pay page alone gets
  Stripe's CSP, with its script in a file. The admin panel marks orders
  sent and refunds them: an order is refunded when its refund has
  succeeded, not while the provider still processes it, a refused or failed
  refund can be tried again under a new attempt, concurrent clicks make
  one refund, and a refund that fails after it had succeeded sends the
  order from `refunded` to `needs_review`. The docs list the Stripe
  webhook events to subscribe to. The generated tests include a fault-injecting Stripe fake.
  CI's smoke test pays an order with the fake driver.
- **Shop starter, part three (#177): receipts and mail.** Every order that
  becomes paid gets a receipt mailed with its PDF (`pdf.RenderReceipt`,
  archived once and never overwritten, and attached with `pdf.Attach`) by a job
  enqueued with `EnqueueTx` in the transaction that pays it, under a unique
  key. The receipt is the order's own snapshot with VAT per rate, the
  seller's name, organisation and VAT numbers (`SHOP_SELLER_*`, checked to
  be writable in the PDF at start), the date and the order number. It is
  sent at most once: the send is claimed by a compare and set and marked
  after the mailer accepted it, a refused send is retried (15 tries over
  about four hours, then the minute sweep enqueues it again for a week,
  logging each round that ends unsent at error level), and one accepted
  but never marked is not sent again by the job but shown as unknown in the
  admin panel, which can send it by hand. Archived PDFs are 0600.
  The order page links to the PDF for the session that placed the order.
  `tjo new -t shop` registers the email module in `bootstrap.go`; with
  `DEBUG=true` and no SMTP or mail API, mail is written to `storage/mail`,
  and without `DEBUG` an open checkout does not start without mail and the
  seller. CI's smoke test checks the receipt is mailed once and
  downloadable only by its session.
- **Shop starter, part four (#177): Klarna.** `PAYMENTS_DRIVER=klarna` pays
  with Klarna Payments: a session with the order's lines and VAT, the Klarna
  widget on the pay page (`/public/js/shop-klarna.js`, under Klarna's
  Content-Security-Policy on that page only), and the shop placing the
  Klarna order with the widget's token and capturing it itself. The order is
  paid when its Klarna order is captured; an order in Klarna's fraud review
  keeps its stock until Klarna's notification decides, and an authorization
  that expires uncaptured cancels the order. One token per order is kept
  with a compare and set, so one order makes one Klarna order; a lost
  placement answer is resolved with that token, sent again by the
  customer's click, a notification or the next sweep, and one Klarna
  refuses while its session shows an order goes to review instead of
  wedging, as does a pending order whose session shows an order and that
  keeps no token. A stop after the capture (`FRAUD_RISK_STOPPED`) sends the
  order to review so it is not shipped, a stop before it cancels the
  authorization at Klarna and the order, and an authorization for an order no
  longer pending, or not the order's payment, is cancelled, never
  captured. Notifications arrive at `/webhooks/klarna` with
  `KLARNA_NOTIFICATION_TOKEN`. Tested against a Klarna fake with fault
  injection on all four databases.
- **`inventory.Store.OnHand`**: the count on hand, reserved stock included,
  so a stock form can show the number `SetStock` sets. Pre-filling such a form
  with `Available` and saving it unchanged dropped what checkouts held.
- **`env.inject.txt` and `gitignore.inject.txt` for starter templates**: a
  starter can add the variables it reads to the generated `.env` and
  `.env.example`, and paths to `.gitignore`. A variable already set (also as
  `export KEY=`) or a path already listed is left as it is, and none is
  written twice.
- **Automatic off-session subscription renewal (`#236`)**:
  - `payments` adds `CreateCustomerRequest`, the optional `CustomerDriver`,
    `PendingIntentFinder`, and `DriverUnwrapper` interfaces,
    `Manager.CreateCustomer`, `CreateIntentRequest.SetupFutureUsage`
    (`off_session` / `on_session`), `CreateIntentRequest.OffSession`,
    `ConfirmRequest.OffSession`, `Intent.MethodID` extraction from Stripe
    PaymentIntents/webhooks, and `Manager.ListOrphanPendingRefunds`.
  - Off-session `CreateIntent` pre-reserves a local `pending:<id>` row with
    `confirm_attempted=1` and echoes `metadata[tjo_idempotency_key]` before
    calling Stripe so an ambiguous 5xx/timeout/429/409 still leaves a local row
    that either a `payment_intent.succeeded` webhook (even onto a locally
    canceled `pending:<id>` placeholder) or read-only `Manager.Reconcile` (via
    `GET /v1/payment_intents` by customer and `metadata[tjo_idempotency_key]`
    with a 5-minute settle window and `created` cutoff, never issuing a new
    charge) resolves cleanly. Klarna and Swish fail closed with
    `ErrUnsupported` on `OffSession: true`.
  - The SaaS starter (`tjo new -t saas`) creates a real Stripe Customer
    (`cus_...`) per team with a per-database random idempotency key (and
    CAS-recreates stale customers on `resource_missing`), passes
    `setup_future_usage=off_session` on checkout, saves the confirmed payment
    method, and runs idempotent off-session renewals in `ExpireOverdue`
    (refunding superseded renewals if a concurrent cancel or plan switch wins
    and retrying orphan pending refunds on subsequent sweeps). Existing SaaS
    apps upgrading from v0.22.0 should port `handlers/billing/billing.go` from
    the updated starter; teams without a stored `cus_` ID begin automatic
    renewal after their next checkout.
- **`database.QueryBuilder.WhereContainsAny` (#172)**: `WhereContainsAny(columns,
  needle)` keeps the rows where any of the columns contains the needle, in any
  letter case: one group, `(LOWER(a) LIKE LOWER(?) ESCAPE '!' OR ...)`, ANDed
  with the rest of the query, with the needle's `%`, `_` and `!` matching
  themselves. No columns match no rows. Tested on SQLite, PostgreSQL, MySQL
  and MariaDB; SQLite's `LOWER` folds ASCII only, and MySQL's and MariaDB's
  default collations ignore accents as well as case.
- **`database.QueryBuilder.InsertGetKey` (#172)**: `InsertGetKey(ctx, key,
  data)` is `InsertGetID` for an integer key with another name (`RETURNING
  <key>` on PostgreSQL, `LastInsertId` elsewhere). `InsertGetID` is
  `InsertGetKey(ctx, "id", data)`. `InsertReturning(ctx, column, dest,
  data)` reads any column of the row as written with `RETURNING`
  (PostgreSQL, SQLite 3.35+, MariaDB 10.5+), for a key a default or a
  trigger gave it, which `LastInsertId` does not report.
- **A `Field` hook in `tjo make policy` (#172)**: the generated policy's `Can`
  asks `Field(ctx, actor, ability, field, subject)` first when the question is
  about one column (`authz.FieldFrom(ctx)`), and `Field` allows every column
  until the application says otherwise. Its comment states the admin panel's
  contract: lists ask without a record, and the panel passes `*Model`, so a
  policy taking the model takes a pointer to it.
- **Shop starter staff roles (#172)**: the admin panel's staff come from
  `SHOP_ADMIN_USER_IDS`, `SHOP_SUPPORT_USER_IDS` and `SHOP_WAREHOUSE_USER_IDS`
  (an id in two lists stops the app), and a generated `policies` package says
  what each role may do, through `admin.PolicyAuthorizer`: every role reads;
  only an admin edits products and variants and refunds; support cancels
  orders and sends receipts; the warehouse marks orders sent, keeps the stock
  and switches a variant's `active` and nothing else on it, and does not see
  customers' email anywhere. Deletes stay refused for everyone.
  `backoffice.Authorizer` is replaced by `backoffice.Actor` and
  `backoffice.Gate`. Existing shops keep their own `handlers/backoffice`; to
  adopt the roles, copy `policies/`, `shop.Config.Role` and the backoffice
  changes from a new shop.
- **Admin relations (#172)**: `BelongsTo` gains `Resource` (the registered
  resource the related rows are, when it is not the table's) and `Limit` (the
  dropdown's cap, `DefaultOptionsLimit` = 500 when zero); past the limit the
  form offers a key input with the current row's label beside it. `HasMany`
  gains `Resource`, `OrderBy` and `Desc` (the rows are ordered before `Limit`
  cuts them, by default the related key, descending), and `Add`: an "Add
  `<singular>`" button, for whoever may create the related resource and write
  its foreign key, opening its create form with the key filled in. A block
  over a registered resource is shown only to whoever may read its foreign
  key, and each of its rows links to its screen. A create or edit form takes
  `?return=<resource>/<id>` (at most 512 bytes) and goes back there after the
  save or the delete; the panel builds that URL from a registered resource
  and an escaped id, so it cannot leave the panel. A create form starts from
  the columns in its URL that the person may write. A relation naming a
  resource the panel does not have, an `OrderBy` that resource lacks or that
  is named like a credential, a `ForeignKey` it does not show, or `Add`
  without a resource is an error from `Panel.Err` and `Handler`.
- **Shop starter customers (#172)**: a `customers` table, one row per email
  address with its ASCII letters lower-cased (and everything else exact, on
  all four databases), and `orders.customer_id`. The migration
  (`create_shop_zcustomers`, named to run after the orders) links the orders
  placed before it, and its backfill can be run again. Its down file drops
  the column and the table (tested on all four databases by running the
  files), but `tjo migrate down` runs it only once up and down share a
  version, as #260 numbers them: today `tjo new` gives each file a version of
  its own, so a starter's migrations do not roll back (tracked in #257).
  Migrate a shop that takes orders with checkout stopped (docs/shop.md says
  why). A customer is a convenience for staff, not an identity.
  `PlaceOrder` finds or creates the customer in the order's transaction (a
  lost insert race finds the winner's row, under a savepoint), so racing
  checkouts with one address make one customer. In the panel:
  - customers are for admin and support, with notes they write, the address
    read only for everyone, and no access for the warehouse;
  - an order's customer is labelled with the address for whoever may read
    customers, and shows the id to the warehouse;
  - a customer lists its orders, newest first;
  - a product lists its variants, with Add for the admins;
  - order totals, VAT and variant prices are shown as money (an order's
    lines, an unregistered table, still show minor units).

  Existing shops copy the migration, `shop/customers.go`, the `PlaceOrder`
  step, `policies/customers.go` and the backoffice changes from a new shop
  (see docs/shop.md).
- **`admin.Field.Format` (#172)**: `func(any) string` renders a stored value
  for reading in list cells, read-only form fields and has-many cells (money
  in minor units, say), never in an input, and is not called for NULL. Set it
  with `FieldOverrides`, which copies it.
- **Admin row actions (#172)**: `Resource.RowActions` are done to one
  record from its screen (`POST {mount}/r/{resource}/{id}/run/{name}`), and
  with `Bulk` to the rows selected on the list. Each is `admin.RowAction{Name,
  Label, Confirm, Question, Danger, Bulk, When, Run}`. The permission is
  `admin.RunAction(name)` (`"run:<name>"`), asked about the record:
  `DefaultPermissions` maps none, and `RoleAuthorizer` refuses an unmapped
  action and logs it once (an `AuthorizerFunc` grants what it does not
  refuse: see the breaking change below). `When` is asked to draw the button and again on the
  POST (false is 422, and `Run` is not called). A bulk authorizes every
  selected id before anything runs, skips the rows `When` refuses, and
  reports `?ran=<name>&ok=N&failed=N&skipped=N` as integers. Only an
  `admin.Problem(text)` error's text is shown (422 on the record's screen);
  any other error is "did not work" and logged, and no error text goes into a
  URL or the audit trail, which records one `run:<name>` entry per record with
  `{"result": "ok"|"failed"}`. A `ReadOnly` resource runs its actions and
  still never deletes. Names are 1 to 28 (`MaxActionName`) of `a-z`, `0-9` and
  `_`, so the audit action fits MySQL's `VARCHAR(32)`; a bad, duplicate or
  `delete` name, or no `Run`, is an error from `Panel.Err`. The confirmations
  are `data-confirm` attributes, so the screens stay clean under the
  production CSP. `Resource.Status` is a line of read-only text under the
  record's title, for what its columns do not say.
- **Shop starter order actions in the panel (#172)**: an order's screen offers
  Mark sent, Cancel order, Refund and Send receipt where its status allows
  them, to the roles the policies allow them (warehouse: mark sent; support:
  cancel and send receipts; admin: all four), and the orders list marks the
  selected orders sent (the paid ones; the rest are skipped). The products
  list publishes and unpublishes the selected products (admins), rebuilding
  the search index once for all of them (`shop.SetPublished`), and the
  variants list deactivates the selected variants (admins and the warehouse,
  `shop.DeactivateVariants`). What the shop refuses is said in its words,
  never the provider's. The order's screen says a refund pending at the
  provider and, with receipts on, where the receipt is (`none`, `sending`,
  `sent`, `unknown`). `shop.IssueRefund` is `RefundOrder` saying whether this
  call made the refund (also after a click that claimed an attempt and
  stopped before asking for it): only the click that claimed an attempt asks
  the provider under its key, so of clicks at once one is told it is done
  and the others that it is under way, and the history has one `ok` for one
  refund.
  `shop.RecentOrders`, which only the old page used, is removed. **The Order
  actions page (`/admin/p/order-actions`) is removed**, with its policy
  (`policies.OrderActions`): existing shops that copy the new backoffice drop
  it too, and keep their bookmarks on the orders list.
- **Admin filters (#172)**: `Resource.Filters` lists a list's filters,
  `admin.Filter{Field, Kind, Label, Choices}`, of five kinds: contains
  (`?f_email=ada`, in any letter case), choice
  (`?f_status=paid&f_status=fulfilled`, bound as an `IN` list, at most
  `MaxFilterValues` (50) values, a choice the filter does not offer dropped),
  relation (`?f_customer_id=7`), bool (`?f_published=1` or `0`, bound as a Go
  `bool`) and range of numbers and times (`?f_total.from=100&f_total.to=500`,
  both included; `?f_total=100` is both). Nil derives one filter per list
  column. A date's `to` is the whole of that day in the new `Config.Location`
  (UTC by default): it is bound as `<` the next midnight there. Times are
  bound in UTC, on SQLite as `2006-01-02 15:04:05` text, which compares right
  against what `CURRENT_TIMESTAMP` and the Go driver (and so the panel's own
  form) write. The end of `9999-12-31`, and a `from` of `0001-01-01` east of
  UTC, are no bound rather than year 10000 or year 0. A value a filter cannot
  read is dropped and the list says which filter (`admin.filter_ignored`),
  never the value; so is a contains filter or a search past
  `MaxTextFilterLength` (200) characters. A filter on a column the person may
  not read, or a relation into a resource they may not list, is neither drawn
  nor applied, with the same rows, count and page as a filter on no column: no
  oracle. The list draws a form per kind (checkboxes, a dropdown, yes and no,
  two inputs for a range), shows the filters applied with a link to remove
  each and one to clear them, and its pager, headings, form and export keep
  the search, the sort and the filters, said canonically. Registering a filter
  that cannot work is an error from `Panel.Err`. Tested on SQLite, PostgreSQL,
  MySQL and MariaDB.
- **Admin CSV export (#172)**: `POST /export/<resource>?<the list's
  query>` downloads every row the list's filters and search keep, from an
  Export CSV button shown to whoever may export. It needs `ActionList` and
  the new `ActionExport`, which `DefaultPermissions` does not map (so
  `RoleAuthorizer` refuses it until it is), is a POST behind the
  application's CSRF middleware and the panel's cross-origin protection, and
  is audited as `export` with `{"query", "rows", "columns"}`. The columns
  are `Resource.ExportColumns` (every shown column when empty) that the
  person may read, the rows those they may `ActionView`, and a belongs-to
  gets a label column only where its labels may be read. Values are raw:
  RFC 3339 UTC times, `true`/`false`, NULL empty, numbers as digits, and
  `Field.Format` unused, so money is in minor units. Text and headings that
  start with `=`, `+`, `-`, `@`, a tab or a carriage return get a `'` first
  (`=1+1@example.com` is a valid address). UTF-8 with a BOM, translated
  headings, `attachment; filename="<resource>-<yyyymmdd>.csv"`, `no-store`
  and `nosniff`. More rows than `Resource.ExportLimit` (default 10 000, at
  most 100 000) is a 422 with the count, never a file cut short. It reads 500
  rows at a time by key, up to the largest key when it began (rows a busy
  table gets meanwhile are not in it), so the file is in key order (rowid
  order for a time key on SQLite, whose driver binds a time back as other
  text than the row holds; a view or a table `WITHOUT ROWID` keyed by a time
  there is a 500 page), stops when the browser goes away, and breaks the
  connection off if the database fails or anything panics after the file
  began, or a page does not get past the last one. The largest key and the
  first page are read before the file begins, so a failure there is a 500
  page, not a failed download. A
  panel runs two at once (a third is 429), and a download paused past
  `ExportWriteTimeout` (2 minutes) a page is ended, freeing its slot. The 422
  and the 429 are panel pages with a link back to the list. Row-level
  `ActionView` hides rows and is not a boundary for counts: the list's total
  and the 422's count include rows the person may not view (see docs/admin.md,
  Field permissions).
- **Shop starter filters and exports (#172)**: orders filter by status,
  the day they were placed, total in minor units, customer and email;
  products by published and VAT category; variants by their list's columns;
  customers by the day they were created. The warehouse's order filters are
  status, day and total: the email and the customer are not its to read, and
  a hand-made filter on either is ignored. Only the admins export (orders,
  products, variants, customers), in minor units, an order's customer with
  its address beside it; support and the warehouse get no button and a 403.
- **Admin dashboard metrics (#172)**: `Panel.AddMetric(admin.Metric{...})`
  puts cards on the dashboard, each a figure its `Value` returns formatted.
  A card is shown to whoever may take its `Action` (default `ActionList`) on
  its `Resource` (required) and read each column in `Fields`, asked on every
  request; anybody else gets nothing of it, and its `Value` is not called.
  Each card runs in its own goroutine under its own `Timeout` (default 2s,
  `DefaultMetricTimeout`); the page waits for the slowest and returns when
  the request goes away. An error, a panic or no answer shows "Unavailable"
  (`admin.metric_unavailable`) and is logged with `slog.Error`, never on the
  page. Requests at once share one call, `CacheFor` keeps a success by name
  (failures are not kept), and a `Value` that ignores its context is not
  called again until it returns. A `Value` gets a context of its own with
  no request values (no `authz` actor): the value is shared, the permission
  check is not, so a per-person figure belongs on a custom page. `Link` is
  `r/<resource>` with filters and a sort, or `p/<page>`, rebuilt under the
  mount, shown only to whoever may follow it; `Err` refuses any other link,
  a search, direction or page in it, and filters or values the list would
  not honour. Labels translate under
  `admin.metric.<name>`. The `.metrics` grid is in the panel's stylesheet.
- **Shop starter dashboard (#172)**: the panel's front page shows orders
  placed today, revenue over today and the 29 days before (the `paid` and
  `fulfilled` orders in the shop's currency, as money; refunded, in review,
  pending and cancelled orders are left out, and a partial refund made at
  the provider is not seen; kept for a minute), orders awaiting fulfilment
  and in review (each linking to the orders list filtered by that status),
  and customers. Revenue is the admins' alone (the policy ability
  `revenue`); every role sees the order counts, and the warehouse, which has
  no customers, gets no customers card. The days are
  `backoffice.Options.Location` (UTC when nil), the days the orders' date
  filter means, daylight saving days included. Tested on SQLite,
  PostgreSQL, MySQL and MariaDB.
- **Generated apps are tested in a real browser (#250)**: a `browser` CI job
  generates an app from every starter, adds `tjo make auth`, starts it with
  `DEBUG=false` so the production CSP applies, and drives it in headless
  Chromium through registration, activation by mail, login, logout and a
  password reset by mail, plus the saas dashboard, a blog post published by
  its author, and the shop's catalogue, cart and admin panel. It fails on any
  CSP violation, console error, or 4xx/5xx for a page, an asset or a link on
  those pages. Playwright runs through `npx` in CI only; neither the
  framework nor generated apps gain a dependency. Run it locally with
  `scripts/browser-e2e/run.sh <template>`.
- **`security.ResolveReturnURL` and per-route CSP helpers (#335)**: added
  `security.ResolveReturnURL` to validate and resolve same-origin relative
  return paths against an origin URL (rejecting schemes, hosts, `//`,
  backslashes, control characters, opaque URLs, and `%2f`/`%5c` path bypasses)
  and `security.ExtendCSP`, `security.ApplyCSPExtension`, and
  `security.MergeCSP` to append directive sources onto the configured
  `Content-Security-Policy` instead of replacing it. The SaaS billing checkout
  and return URL validation and the shop Stripe, Klarna, and backoffice routes
  now use these helpers so changes to the application's base CSP reach every
  route.
- **Changelog fragments (#406)**: a PR no longer edits `CHANGELOG.md`. It
  writes its entry to `changes/<heading>/<issue>.md`, and `make changelog`
  folds the fragments into `## [Unreleased]` at release, last under their
  heading and in file-name order, and deletes them. Every PR used to add to
  the end of the same heading, so each merge put the next PR in conflict and
  kept its CI from starting. A fragment that cannot be placed stops the run
  before anything is written, `go test ./scripts/changelog/` checks the
  repository's fragments in CI, and `make release` refuses to tag while any
  are left. See `changes/README.md`.

### Changed

- **Breaking: the admin's bulk form posts to `POST {mount}/bulk/{resource}`
  (#172)**, not `/r/{resource}/bulk`, where `bulk` is also a record's key: a
  record keyed `bulk` could not be saved from its form. The panel's own form
  moves with it; a script that posts bulk actions by hand changes its URL.
  A form still posted to the old URL (`ids` or `action` and none of the
  resource's fields) is a 400, not an update of the record keyed `bulk`.
  The export is `POST {mount}/export/{resource}` for the same reason.
- **Admin list filters are the resource's filters (#172)**: `?f_<column>=`
  used to filter by any column the person could read, by equality for
  numbers, booleans, times and selects. It now takes the filters in
  `Resource.Filters`, which default to the list's columns, so a filter on a
  column the list does not show needs a `Filters` entry. `?f_<number>=10` is
  still that number (a range from 10 to 10), `?f_<time>=<day>` is now the
  whole of that day rather than its midnight, and on SQLite a time is bound
  as UTC text rather than as the text typed. The filter form draws an input
  per kind instead of a text box per column.
- **Breaking: `admin.BulkAction` is checked with `RunAction(Name)`, not
  `ActionUpdate` (#172)**: whoever could edit a record could run every bulk
  action on it. Under `RoleAuthorizer`, and a policy that returns false for
  an ability it does not know, a bulk action is now refused, with 403, and
  not offered, until it is granted, and `RoleAuthorizer` logs the unmapped
  action once. **An `AuthorizerFunc` that refuses some actions and allows the
  rest now grants every bulk action** to whoever it lets in (step 2). It is
  audited as `run:<name>` with `{"result": ...}` instead
  of `update` with `{"bulk_action": ...}`, its error's text is logged and no
  longer shown (every selected row counts as failed), and the list is told
  `?ran=<name>&ok=N&failed=N&skipped=N`. To upgrade:
  1. grant each bulk action to whoever ran it before: with `RoleAuthorizer`,
     `permissions[admin.RunAction("publish")] = auth.PermWrite` (what
     `ActionUpdate` maps to in `DefaultPermissions`); with a policy, allow
     `"run:publish"` where it allowed `"update"`; with an `AuthorizerFunc`,
     answer `admin.RunAction("publish")`;
  2. in an `AuthorizerFunc` that allows what it does not refuse, refuse the
     actions it does not grant before its final `return nil`:
     `if strings.HasPrefix(string(q.Action), "run:") && q.Action !=
     admin.RunAction("publish") { return admin.ErrForbidden }`;
  3. rename a bulk action whose name is not 1 to 28 of `a-z`, `0-9` and `_`
     (`Panel.Err` names it), and one called like a row action of the same
     resource;
  4. nothing for the confirmation: a `Confirm` bulk action now asks the
     catalogue's `admin.bulk_action_confirm` (`{label} the selected
     records?`, the same English as before) or its new `Question`, so a
     translated panel asks in its language (#277).

  The list's checkboxes and bulk bar now follow what may be done to each
  row (delete, or a bulk action this person may run on it), not whether the
  person may create a record.
- **Admin: a POST carrying a column the person may not write is refused
  (#172)**: 403, and nothing is written, on create and on update. It used to
  be dropped and the rest of the form saved. Not writable is the authorizer,
  a `readonly` field, the primary key, a hidden column or a `ReadOnly`
  resource; the panel's own forms never post one. A client that posts extra
  columns must stop. The form is read from the request body only, not the
  URL's query string. A select value outside its `choices`, and a belongs-to
  key naming no row the person may see, are now 422 instead of written.
- **`authz.PolicyFor` refuses a `Resource` whose `Record` is not its type
  (#172)**: it used to call the policy with the zero value of the type.
  `Resource` without a `Record` is still passed the zero value; register the
  policy for `*T` to be given `nil` there. `authz.Resource` gains `Row`, and
  a policy for `map[string]any` is given it when the `Record` is a struct, so
  an admin policy written for the map the panel used to pass keeps working
  (without this, its list answered 200 and every record 403). A policy for
  `*T` given a `T` is given a pointer to a copy.
- **`admin.PolicyAuthorizer` passes the typed record (#172)**:
  `authz.Resource.Record` is now a pointer to a value of the resource's
  `Model`, filled from the row by `db` tag (`admin.Query.Model`), and the row
  as a map moved to `Resource.Row`. A policy for `authz.Resource` that read
  `Record.(map[string]any)` reads `Row` instead. A row that cannot fill the
  model (a column missing, a value that does not fit) is passed as the map,
  which a typed policy refuses, and is logged once per resource with the
  column and the types, never the value. The panel passes `*Model`: register
  admin policies for the pointer, since a policy for the value type is given
  the zero value on a list and a record-dependent column rule then allows
  the column on every row. Structs the model embeds without a `db` tag are
  read as their fields, as Go promotes them, in the panel's columns and in
  the typed record (an embedded struct's fields used to be no columns at
  all, or its name one). Every field a column maps to is filled, the
  shadowed and the ambiguous ones too, and `hidden`, `readonly` and
  `nosearch` on the embedded field's tag reach all of its fields. An
  embedded `sql.Scanner`, or an embedded struct with a `db` tag, is one
  column.
- **Admin: has-many blocks and belongs-to labels follow the related resource
  (#172)**: when a registered resource matches the related table, its
  `ActionList`, its per-row `ActionView` and its column permissions decide
  what the block and the labels show; without `ActionList` there is no block,
  and a belongs-to is a plain key input. The has-many lookup now finds a
  resource by its table, not only by a name equal to the table.
- **Admin: search and text filters are case-insensitive contains (#172)**,
  with `%` and `_` taken as text, on every database.
- **Admin has-many blocks are ordered and headed (#172)**: a block over a
  registered resource lists the newest rows (its key, descending) unless
  `OrderBy` says otherwise, where it used to take whichever rows the
  database found first; for a table that is not a registered resource set
  `OrderBy`, as there is no default. Its headings are the related resource's
  field labels, translated like the list's, instead of the column names. A
  read-only belongs-to on a form shows the related row's label, when it may
  be read, instead of the key.
- **Tests: core dependency guard now uses an allowlist and package budget (#332)**: inverted `TestCoreLinksNoOptInModule` in `deps_test.go` to an explicit allowlist of the 18 repository packages the core may link (making every existing and future opt-in package forbidden by default), added post-v0.18 vendor SDK prefixes (`anthropics`, `openai`, `gorilla/websocket`, `bluemonday`, `go-webauthn`, `go-oidc`), and added total (`365`) and non-stdlib (`135`) package budgets so core dependency growth requires a deliberate diff.
- **Brand: replaced brush-stroke logo and Q favicon with the new `tjo` SVG wordmark and `tj` favicon set (#447)**: replaced `public/images/tjo-logo.webp` with `public/images/tjo-logo.svg` across the skeleton and all seven auth views, added `public/ico/favicon.svg` and `public/ico/favicon.ico`, replaced the PNG icon sizes, removed unused `public/ico/favicon.png`, linked `favicon.svg` in `views/layouts/base.html`, and updated `readme.md` with light/dark SVGs under `docs/assets/`. Existing applications keep their own copies; nothing breaks.
- **AGENTS.md: how we write code**: the principles implementers and
  reviewers hold a change to, after Linus Torvalds: data structures first,
  remove the special case, break the API deliberately before v1.0 and never
  by accident, fix the cause in the shared function, small single-purpose
  patches, short flat functions, boring over clever, and evidence for every
  claim.
- **Contributing: 24 hours to address review**: requested changes on a pull
  request have to be addressed within 24 hours. After that a maintainer
  finishes the PR, on the author's branch or from their commits in a new PR,
  so the author keeps credit for the work. See "Inactive Pull Requests" in
  `CONTRIBUTING.md`.

- **A mail without a sender is an error (#272)**: a message with no `From`,
  sent by a module with no `MAIL_FROM_ADDRESS`, used to go out over SMTP with
  the null sender (`MAIL FROM:<>`), and to the API drivers with an empty
  sender. `Send` now returns an error naming `MAIL_FROM_ADDRESS` and sends
  nothing. So does a `From` that is not one mailbox (a list or a group), and
  one whose local part is not plain ASCII (`åsa@`, or a quoted `"a b"@`),
  which went out as raw UTF-8 or cut at the space in `MAIL FROM`. Set
  `MAIL_FROM_ADDRESS`, or give every message a `From`. With SparkPost, set
  `MAIL_FROM_NAME` too: its driver refuses a sender without a name.

### Fixed

- **The blog starter serves its posts, and only authors write them
  (#308)**: `blogRoutes` was never called, because the blog starter had no
  `routes.go` of its own, so every blog page was a 404 in a new app. Wired up
  by hand, it let anyone create, edit and delete posts. The starter now has a
  `routes.go` that mounts the blog; reading stays public, and writing is for
  the users in `BLOG_AUTHOR_USER_IDS` (added to `.env`, empty meaning nobody,
  like the shop's `SHOP_ADMIN_USER_IDS`). A visitor who is not signed in is
  sent to `/login`, a signed-in reader gets 403, and the post pages show the
  writing controls to authors only. Existing blog apps copy `routes.go`,
  `routes-blog.go`, `handlers/authors.go`, `handlers/posts.go` and
  `views/posts/{index,show}.html` from a new app and set the variable.
- **A SendGrid refusal is an error, not a sent mail (#318)**: sendgrid-go
  returns a 4xx or 5xx as a response without an error, and the email module
  threw the response away, so a revoked API key, a rejected message, rate
  limiting and a SendGrid outage were all reported as sent: nothing was
  logged and a queued mail was not retried. A mail API answering outside 2xx
  is now an `*email.APIError` with the status, the start of the provider's
  answer and its `Retry-After`; `Retryable()` is true for 429 and 5xx. The
  API key is never in the error. Mailgun and SparkPost already returned an
  error and behave as before.
- **`SetClock(app.Clock)` no longer panics in production, and a panic in an
  inventory transaction rolls it back (#316)**: `docs/inventory.md` wires the
  store with `store.SetClock(app.Clock)`, and an application's `Clock` is nil
  outside tjotest. `inventory.Store` and `statemachine.Machine` stored the nil
  and panicked at the first reservation, sweep or transition, so the
  documented wiring passed every test and failed in production. Nil now means
  `time.Now` in both. The inventory store's transactions also roll back when
  the work panics: before, the HTTP recoverer caught the panic and the
  connection and its row locks stayed held, for a background sweep until the
  process ended.
- **The saas starter can create a team (#307)**: the dashboard linked to
  `/teams/new`, which no route served, so a new saas app had no way to create
  a team and every team, settings and billing page was out of reach. A
  signed-in user now creates one at `/teams/new`, owns it, and lands on it.
  The slug comes from the name (`data.TeamSlug`: lower-case ASCII letters,
  digits and dashes), numbered when it is taken. Existing apps copy
  `handlers/dashboard`, `data/team.go`, `routes-saas.go` and
  `views/dashboard/new-team.html` from a new app.
- **Stripe: refunds past the first page were missed (#258)**: `FetchIntent`
  read only the refunds Stripe expands on the charge, the ten newest, and
  ignored `has_more`. Reconcile never recorded an older refund, so a refund
  of ours whose response was lost and whose idempotency key had expired
  could be released and its retry refused, and a total-only
  `charge.refunded` resolved through that list counted an older dashboard
  refund only in part. When the expanded list has more, `FetchIntent` now
  reads them all from `GET /v1/refunds?payment_intent=...` in pages of 100.
  A walk that repeats a refund, gets an empty page that claims more, or runs
  past 50 pages is an error, so Reconcile and the refund retry fail instead
  of taking a short list as complete.
- **Turning 2FA on or off no longer ends on a 404 (#254)**: the 2FA handlers
  and pages that `tjo make auth` writes sent people to `/user/settings`,
  which no generated app has, after 2FA was turned off, when it was already
  on or off, and from every Cancel and "I have saved them" link. `make auth`
  now also writes `/user/security` (`UserSecurity`, `views/user-security.html`,
  translated with `security.*` keys), a page that says whether 2FA is on and
  links to turning it on or off, and every one of those redirects and links
  goes there, with its message shown. It also writes `handlers/totp_test.go`,
  which turns 2FA on and off through the router and follows each redirect
  and link to a page that answers. Running `make auth` again does not
  upgrade an app that already has it: it stops at the first file it finds
  there. Such an app copies `UserSecurity` from
  `cmd/tjo/templates/handlers/totp-handlers.go.txt` into
  `handlers/totp-handlers.go` and `cmd/tjo/templates/views/user-security.html`
  to `views/user-security.html`, adds
  `a.App.HTTP.Router.Get("/user/security", a.Handlers.UserSecurity)` to
  `routes.go`, and changes `/user/settings` to `/user/security` in
  `handlers/totp-handlers.go` (three redirects) and in `views/2fa-setup.html`,
  `views/2fa-disable.html` and `views/2fa-recovery-codes.html` (one link
  each). The `security.*` strings ship with the framework. Or it routes
  `/user/settings` to a page of its own.
- **`logging.RecoveryMiddleware` broke off nothing (#172)**: it recovered a
  handler's `panic(http.ErrAbortHandler)` and wrote a 500 into a body that
  had begun, so an admin export the database failed in the middle of ended
  cleanly through every app's router, and the browser kept the first rows as
  the whole file. It now passes `http.ErrAbortHandler` on without logging it
  as a panic, as chi's `Recoverer` does, and a panic after the response has
  begun (a status, a byte, a flush or a hijack) is logged with its stack and
  breaks the connection off instead of writing a 500 into it.
  `api.ErrorHandler` passes `http.ErrAbortHandler` on too.
- **`g.routes()` no longer installs chi's `middleware.Recoverer` (#172)**: it
  sat inside `logging.RecoveryMiddleware`, caught every panic first, wrote a
  500 and returned, so a late panic in a download or an event stream still
  ended cleanly on HTTP/1.1 and HTTP/2. `logging.RecoveryMiddleware` is now
  the only recoverer, installed with or without a logger (the default one
  then). A panic is logged as JSON with its `stack` field, where chi's
  printed a coloured stack to stderr in development; nothing else changes.
  An app that mounts its own routes on `g.HTTP.Router` and wants chi's
  output adds `middleware.Recoverer` there itself.
- **Admin: a form refused with 422 went out without its headers (#172)**: the
  status was written before the panel's `X-Frame-Options`, `Referrer-Policy`
  and `Content-Type`, which were then dropped. A list query the database
  refuses (an integer past an `INT` on PostgreSQL) is a plain 500, no
  longer the driver's error on the page.
- **Admin: a record is its key as the database holds it (#172)**: a
  database finds a row under other spellings of its key (`02`, ` 2`, `+2`,
  and `2abc` on MySQL), and the panel used the URL's spelling after finding
  it, so an update, a delete or an action through `/r/articles/02` was
  audited under `02`, missing from the record's history, and a bulk that
  posted one record under four spellings ran it four times. Everything after
  the lookup now uses the record's own key. A key the database cannot read as
  one (`abc` for an integer key on PostgreSQL: invalid input or out of range)
  is 404 instead of a 500 with the database's error text, and any other
  database error a plain 500, logged.
- **Admin: a form Go cannot read is refused (#172)**: more fields than Go
  parses, or a body over the server's limit, was saved on create and update
  as a form with fields missing (422 for a required one), and the bulk form
  and a page's POST showed Go's error text in a 500. All four now answer 400,
  or 413 for a body over the limit, and log why.
- **SMTP mail is sent from `MAIL_FROM_ADDRESS` and `MAIL_FROM_NAME` (#272)**:
  the email module filled a message's empty `From` and `FromName` from the
  defaults only on the API drivers (mailgun, sparkpost, sendgrid). Over SMTP,
  a message without a `From` went out with the null envelope sender
  (`MAIL FROM:<>`) and no `From` header, which servers refuse or file as
  spam, and `FromName` never reached the `From` header at all. Every
  transport now fills both, each only when the message leaves it empty, and
  SMTP sends `From: "Name" <address>`, quoted where the name needs it and
  RFC 2047 encoded when it is not ASCII (`Åsa Öberg`). A `From` or
  `MAIL_FROM_ADDRESS` in name-addr form (`Shop <shop@example.com>`) keeps
  working, and a list or a line break in it is refused as before (see
  Changed). mailgun is sent the name with the address, from either place,
  as it was given the whole name-addr `MAIL_FROM_ADDRESS` before; it never
  had `MAIL_FROM_NAME`. An internationalised domain in the `From` is sent as
  its A-label; before, `Shop <shop@exämple.se>` became a `From` header that
  did not parse. A send that failed after connecting to the SMTP server (no
  recipient, for one) left the connection open; the message is now built
  and checked before connecting, and the connection is closed on every path.
- **Idempotency: a retry no longer repeats a side effect after the lock
  renewer gives up (#247)**: when the store was unreachable for 15 to 25s at
  the default 30s lock TTL, the renewer gave up and cancelled the handler's
  context, but a handler that had already committed (a payment charged)
  could still return 201. `api.Idempotency` then stored nothing and released
  the lock, so a retry with the same key took it, found nothing and ran the
  handler again. Now the renewer keeps renewing while the handler runs on, so
  a retry meanwhile gets 409. When the handler returns, the middleware holds
  the lock again (renewing it, or taking the key if it is free) before it
  stores anything, stores only an explicit 2xx the handler wrote, never over
  a response already stored, and nothing at all if another request holds the
  key. If nothing is stored, the lock is kept for a full TTL, so retries get
  409 until it expires. A handler whose client disconnected and that wrote
  nothing, or a non-2xx, no longer leaves an empty 200 or a 4xx replayed for
  24h; if it wrote nothing, its lock is kept for a full TTL in the same way,
  since it may have committed. Each renewal attempt gets half of the time left (at least 50ms), so
  one hung call leaves room for a retry, and `WithIdempotencyLockTTL` raises
  values under 1s to 1s: 2ns gave a renewal interval of 0, and the lock was
  never renewed.
- **Admin lists labelled only the first 500 related rows (#172)**: a
  belongs-to column read the related table's first 500 rows, ordered by the
  label, and showed a bare key for a row past them. A list now reads the
  labels of the keys on its page, with one `WHERE key IN (...)` per column.
- **Admin search overrode the filters (#172)**: the search box was appended
  as `filter AND a LIKE ? OR b LIKE ?`, so every row matching a later search
  column came back whatever the filters said (prerelease E5). It is one group
  ANDed with them now. It was also case-sensitive on PostgreSQL only (E20).
- **Admin audit on PostgreSQL recorded creates with an empty record id
  (#172)**: the id came from `sql.Result.LastInsertId`, which pgx does not
  implement, so `Audit.For` never found a created record's entry (E7). The
  key now comes back with `RETURNING` on PostgreSQL and SQLite, as written
  and whatever it is named. SQLite also recorded the rowid for a key that is
  not an `INTEGER PRIMARY KEY` (a default), and MySQL and MariaDB recorded 0
  for a key without `AUTO_INCREMENT`; there the key is now unknown and
  recorded empty, never as a value the row does not have.
- **Admin list on PostgreSQL answered 500 to odd query values (#172)**: a NUL
  byte or invalid UTF-8 in `?q=` or `?f_<column>=`, or a filter value its
  column cannot be compared with (`?f_views=abc`, `?f_rating=1_0`,
  `?f_published=maybe`), is now dropped like a filter on an unknown column,
  on every database. Number, boolean and time filters are bound as numbers,
  booleans and times (as text on SQLite, for times), not as the text typed.
- **The admin package's tests run on MySQL and MariaDB (#172)** as well as
  SQLite and PostgreSQL, with `TJO_TEST_MYSQL_DSN` and `TJO_TEST_MARIADB_DSN`.
- **Admin panel and ops dashboard under the production CSP (#253)**: with
  `DEBUG=false` the framework sends `script-src 'self'; style-src 'self'`,
  which refused the panel's inline `<style>`, so it rendered unstyled, and
  its inline handlers, so select-all was dead and bulk delete, record delete
  and the ops dashboard's discard ran without their confirmation. The
  panel now serves its own stylesheet and script at
  `{mount}/_static/panel.css` and `panel.js`, behind its authorizer (404 for
  an anonymous visitor), with `nosniff` and a content hash in the linked
  URL. Confirmations are `data-confirm` attributes on the form or the
  submit button, which also stops a bulk action's label being interpolated
  into a JavaScript string; inline styles are classes. Custom pages can use
  both. The profiler index links the panel's stylesheet instead of a
  `<style>` block, and `/p/pprof` without its trailing slash now redirects
  to the profiler under the panel's mount rather than to the stripped path
  outside it. The shop starter's backoffice CSP drops `'unsafe-inline'`. Existing shop apps can remove it from
  `handlers/backoffice/backoffice.go` once they upgrade.
- **Payments: a Klarna session that is not `incomplete` is never "nothing
  placed"**: `KlarnaDriver.FetchIntentState` read any session status other
  than `complete` or `incomplete` (none, `expired`, one Klarna does not
  document) as an open session, so `Manager.Reconcile` reported a payment
  whose order may have been placed as still requiring action, and a caller
  could take a second authorization for it. Only `incomplete` proves no
  order was placed; any other status now returns `ErrInvalidState`, as
  `complete` does and as `CancelIntent` already did.
- **Payments: `Manager.Cancel` retries with a fresh idempotency key (`#264`)**:
  `Manager.Cancel` previously sent the fixed key `"cancel:"+intent.ID`, so a
  refusal cached by Stripe for 24h (such as `payment_intent_unexpected_state`
  while an intent is `processing`) was replayed on every retry even after the
  intent became cancelable. Each `Manager.Cancel` call now sends a fresh
  per-invocation key (`"cancel:"+intent.ID+":"+newID("cn")`, still reused across
  HTTP transport retries inside that call) and reconciles read-only on error so
  an intent already canceled by a lost earlier response succeeds idempotently.
- **Shop: an order's status no longer contradicts its refunds after two
  payment events race (#297)**: every payment event judges the order's
  refunds and then moves the order, and a judgement could be older than the
  order it moved. A call that judged while the refund was still pending at
  the provider, or not yet asked for, read "not refunded in full" as "a
  refund that had succeeded failed afterwards", and when another call had
  made the order refunded in between, it moved the order to `needs_review`
  with "12500 of 12500 SEK is refunded". Two admins, a double click on
  Refund, or a webhook arriving during a refund could do it, with Stripe and
  with Klarna. The other way round, a judgement that saw a refund succeed
  could move the order after that refund had failed: an order still paid
  became refunded with its only refund failed, which nothing picked up
  again, and an order the failure had sent to review went back to refunded.
  The order now goes to review only on a judgement made after it was read
  as refunded, and every move to refunded is followed by such a judgement,
  so a refund that has failed sends the order to review whichever event
  comes last. A refund that succeeded and failed afterwards still sends the
  order to review, and an earlier refund that failed does not, once the
  refunds that succeeded cover the payment.
- **Admin audit trail at concurrent starts, again**: when several instances
  started at once, a `CREATE INDEX` on MySQL could lose a deadlock (1213) to
  another instance's DDL before that index was visible, and `Audit.Migrate`
  gave up after one look-again, so the instance failed to start. It now
  looks and tries again a few times, with short waits, when a look or a
  create fails for a passing reason.
- **Admin audit trail on MySQL, and at concurrent starts**: `Audit.Migrate`
  ran `CREATE INDEX IF NOT EXISTS`, which MySQL does not have, so it failed on
  MySQL every time (after creating the table) and an application that
  migrates the trail at start could not start there. It also failed when
  several instances migrated at once, on PostgreSQL, MySQL and MariaDB. It now
  looks for the table and the index first, creates what is missing, and looks
  again when a create loses the race.
- **CSRF on `multipart/form-data` forms (#241)**: the CSRF middleware now reads
  the `csrf_token` field from multipart bodies. Before, every multipart form
  POST (any file upload form, and admin panel forms with a file field) was
  refused with 403 unless the token was sent in the `X-CSRF-Token` header.
  Temporary files spilled while parsing are removed when the request ends,
  and a chunked form body over the size cap now gets 413 rather than a CSRF
  403.
  A handler that streams the body itself with `r.MultipartReader` must still
  send the token in `X-CSRF-Token`.
- **Admin panel writes behind tjo's CSRF middleware (#242)**: the panel's
  forms carried no CSRF token. Mounted on an app's router, every admin
  create, update, delete and bulk action was refused with 403, and so were the
  ops dashboard's retry and discard buttons. Set the new
  `admin.Config.CSRFToken` to `func(r *http.Request) string { return
  tjo.CSRFToken(app.HTTP.Session, r) }` and every POST form carries it as a
  hidden `csrf_token` field. Custom pages render it with
  `admin.CSRFField(ctx)`.
- **Payments: release orphan refund reservation on permanent 4xx retry (`#230`)**:
  when a refund retry on a non-tracked driver (such as Stripe) runs pre-retry
  `Reconcile` without adopting the orphan pending row and the retry POST then
  returns a permanent 4xx (such as `charge_already_refunded`), `Manager.Refund`
  now releases the orphan reservation (CAS-guarded on
  `provider_refund_id IS NULL`) and triggers a best-effort post-release
  `Reconcile` so total-only providers keep `refunded_amount` accurate. Swish
  (`trackedRefundDriver`) retains its own settle-window and proof-of-absence
  path.
- **Payments: total-only `charge.refunded` after failed refunds (`#231`)**:
  when a total-only `charge.refunded` webhook arrives for an intent with a
  prior failed or canceled provider refund, or when a refund transitions to
  failed or canceled after an earlier total-only refund snapshot,
  `payments.Manager.ApplyWebhook` now queries `FetchIntent` to obtain the
  provider's per-refund list so out-of-band (dashboard) refunds are recorded
  accurately without resurrecting stale failed refunds. Transient
  `FetchIntent` failures return an error for webhook retry; permanent errors
  (such as 403/404 on restricted Stripe keys without PaymentIntent read
  access) log a warning and fall back to the local total path instead of
  dropping the webhook.
- **Auth and starter views under production CSP (`#246`)**: `tjo make auth`
  views (`login.html`, `register.html`, `forgot.html`, `reset-password.html`)
  now use native `<button type="submit">` controls with HTML5 validation
  attributes (`required`, `type="email"`, `minlength="8"`) and no inline
  `<script>`, `onclick`, `onkeydown`, or `javascript:` links, so authentication
  forms submit cleanly under the framework's production `script-src 'self'`
  CSP. The 2FA views (`2fa-challenge.html`, `2fa-setup.html`,
  `2fa-disable.html`) use HTML `autofocus` instead of inline `<script>`, and
  all seven auth views now reference `/public/images/tjo-logo.webp` (matching
  the skeleton asset instead of the missing `.png`). Blog delete and SaaS
  cancel forms replace inline `onclick="return confirm(...)"` with
  `data-confirm` handled by the external `/public/js/confirm.js` script.
  `PostResetPassword` also verifies `verify_password` server-side and redirects
  back to `/reset-password?token=...` with `auth.reset_password_mismatch` when
  the two fields differ, keeping the reset token valid. Existing apps keep
  their generated files: either run `tjo make auth` in a scratch directory and
  copy the updated `views/*.html` over, or manually replace
  `<a href="javascript:void(0)" onclick="val()">` with `<button type="submit">`,
  remove `novalidate`, `onkeydown`, `onclick`, and inline `<script>` blocks,
  add `autofocus` on the 2FA code input, switch `tjo-logo.png` to
  `tjo-logo.webp`, add the `verify_password` mismatch check to
  `handlers/auth-handlers.go` (otherwise removing the old inline JS leaves
  password confirmation unchecked), and add `public/js/confirm.js` plus
  `data-confirm` on blog/SaaS destructive forms.
- **Starter migration rollback (#257)**: generated up and down files now
  share one version per migration, in starter order. For existing projects
  with mismatched filenames, rename each `.down.sql` file to use the same
  numeric prefix as its matching `.up.sql` file. If a rollback has already
  been attempted, back up and verify the recorded migration version and
  actual schema before running migrations again.
- **`tjo make auth`: a second app in one process no longer gets a closed
  database (#262)**: the generated reset-token, identity and remember-me
  stores were each kept in one package-level `sync.Once`, so a second app
  started in the same process (`go test -count=2`, or two apps in one
  test binary) reused the first app's closed `*sql.DB` and failed with
  `sql: database is closed`. They are now kept per pool.
- **Scheduler: a lock answered late was extended too late (#292)**: the
  extender of a `WithoutOverlapping` or `OnOneInstance` lock counted the TTL
  from when `Lock` returned and waited a third of it from there before its
  first `Extend`, while the store counted it from when `Lock` was sent. With
  one slow answer from the database the first `Extend` came after the lock
  had expired, another instance took it and ran the task beside the first
  run, and the safety margin that cancels a task before its lock runs out
  was counted from the wrong moment. The extender now counts from when
  `Lock` was called.
- **Jobs: a claim answered late was extended too late (#292)**: the same in
  a worker's lease on an `SQLQueue` job. The claim's `locked_at` is stamped
  when the claim is made, and the worker counted from when the job reached
  it. It now counts from the claim, so a slow answer leaves it less of the
  lease rather than a first `Extend` after the lease is gone.
- **The reset, identity and passkey stores could not migrate on MySQL
  (#317)**: their `Migrate` made the index with `CREATE [UNIQUE] INDEX IF NOT
  EXISTS`, which MariaDB accepts and MySQL 8.0 and 8.4 do not, so on MySQL
  every `Migrate` returned Error 1064 after the table had been created. Password
  reset and remember-me, OAuth/OIDC sign-in and passkeys could not be set up
  there, and the identity store's unique `(account_id, provider)` index, which
  stops two accounts at one provider sharing an application account, was never
  made. The three stores now look the table and the index up and create what is
  missing with a plain `CREATE`, as admin's audit trail does (#256, #268), and a
  start that loses a race to another instance finds the winner's index and
  carries on (a concurrent start on PostgreSQL could also fail on `CREATE
  TABLE IF NOT EXISTS`). On MySQL, run `Migrate` again after upgrading to get
  the missing indexes; if two identities of one provider already share an
  account there, the unique index cannot be created and `Migrate` says so.
  The package's store tests now run on SQLite, PostgreSQL, MySQL and MariaDB.
- **MCP: `tjo_module_info` and generator tool replies now match the current API and files written (#319)**: fixed `tjo_module_info` for `websocket` (three-argument `BroadcastToRoom(..., nil)`), `email` (`app.SendMail` with `views/mail/` instead of `app.Background.Mail.Send` with missing `email/*.tmpl`), and registration file (`bootstrap.go` instead of `main.go`), and added `badgercache`, `s3filesystem` and `miniofilesystem` to the module list. `tjo_create_mail`, `tjo_setup_docker` and `tjo_setup_auth` now derive their file and route lists directly from the generators and embedded route templates so their replies match every file and route created on disk.
- **MCP and CLI migrations, route listing, and config introspection (#320)**:
  `tjo_run_migrations`, `tjo_rollback`, and `tjo migrate up/down <n>` now honor
  positive step counts through `core.MigrateSteps` and return an error on
  unparsable or non-positive counts instead of silently running all or rolling
  back one. `tjo_routes_list` now parses every `routes*.go` file (excluding
  `*_test.go`), understands `Method`/`MethodFunc` and `Mount`, carries
  `Route`/`Group` prefixes into local route helpers, and prints each route's
  actual source file. `tjo_config_describe` now recognises all environment
  variables read by `config.Load`, the opt-in modules, and the starter
  templates instead of flagging working configuration as unknown.
- **Docs: `docs/webhooks.md` now matches `PruneDeliveries` retention (#321)**: updated both passages in `docs/webhooks.md` to match the implementation and godoc (`delivered` and `failed` rows older than `olderThan` are pruned, `held` rows older than `max(olderThan, 30 days)` are abandoned, `pending` rows are never pruned, and there is no `disabled` delivery status), and expanded `TestOutboundSSRFValidationFilteringDispatchTxAndPrune` to assert every delivery status explicitly.
- **Docs: broken code examples in modules, extending, admin and configuration fixed and compile-checked (#324)**: fixed non-compiling or non-working examples across `docs/modules.md` (`email/welcome.*.tmpl` now define `"body"` and note `views/mail/` + `app.SendMail`, `websocket.WithBufferSizes`, WebSocket JS `type` / `join_room` / `room_message` / `leave_room`, `tracedDB.Query`), `docs/extending.md` (`app := &tjo.Tjo{}` + `app.New(rootPath)`), `docs/admin.md` (`mux.Mount("/admin", ...)`, two-value `app.Data.Files.Get("minio")`, and guarding `tracing.Provider` after `app.New`), and removed Badger as a session backend from `docs/configuration.md`, `docs/framework-comparison.md`, `llms.txt`, `AGENTS.md` and `skills/tjo/reference/packages.md`. Added `docs/examples_test.go` to compile-check the extracted fenced Go blocks and assert the template, protocol, mount and session-backend contracts in CI.
- **CORS middleware from `tjo make middleware cors` fixes `Access-Control-Max-Age`, `Vary: Origin`, preflight handling, and formatting (#327)**: the template wrote `Access-Control-Max-Age` with `string(rune(int))` (sending 86400 as U+15180 instead of `"86400"`), omitted `Vary: Origin` when matching an explicit origin list, short-circuited every `OPTIONS` request with 204 (including non-preflight `OPTIONS` and disallowed origins), and failed `gofmt`. It now formats `MaxAge` with `strconv.Itoa`, adds `Vary: Origin` whenever the response depends on `Origin`, short-circuits only allowed preflights carrying `Origin` and `Access-Control-Request-Method`, and is `gofmt`-clean.
- **`make release-check` passed on failing tests, and `make release` committed
  stray files (#331)**: the test step ended in `|| echo "test FAILED"`, so it
  printed the verdict, hid the output and exited 0; it now runs `go vet` and
  `go test -short -race` as plain commands (`make release-test`) and stops on
  the first failure with its output in view. `make release` checked only
  unstaged changes and then ran `git add -A`, so a staged change or an
  untracked file went into the release commit and the tag. It now refuses
  any tree `git status` does not call clean, commits only
  `cmd/tjo/templates/go.mod.txt`, and refuses to tag a version that
  `CHANGELOG.md` (`## [X.Y.Z]`), `llms.txt` (`Version: vX.Y.Z.`) and
  `llms-full.txt` (`Version vX.Y.Z.`) do not name. `make lint-workflows`
  runs the same actionlint (1.7.12) as CI. `scripts/release` tests all of it
  against a throwaway clone.
- **Webhooks: a redelivery of a failed inbound event runs it again (#337)**:
  once an event's processing job had failed for good, every redelivery from
  the provider was answered `200 duplicate` and the handler never ran again,
  so the event was lost unless someone pressed Retry in ops. A redelivery of a
  `failed` event now sets it back to `pending`, enqueues a new job and answers
  `202`. Processing jobs carry the unique key `webhook-inbound:<id>`, so a
  redelivery and an ops Retry never run one event twice at once; a redelivery
  that finds another run of its event in flight answers `503` with
  `Retry-After` and leaves the event `failed`. **Upgrading:** jobs enqueued
  before this release have no unique key, so for those events an ops Retry
  plus a redelivery can still start two runs, once.
- **Webhooks: a late failure no longer marks a processed event failed
  (#337)**: a worker that had lost its lease and finished after another
  worker had processed the event wrote its failure over the `processed` row.
  With redeliveries of failed events now run again, that would have run a
  handled event a second time.
- **`COOKIE_PERSIST` is read as documented (#338)**: config read
  `COOKIE_PERSISTS`, while the generated `.env`, `.env.example` and the docs
  wrote `COOKIE_PERSIST`, so `COOKIE_PERSIST=false` left the session cookie
  persistent. The documented spelling is read first, `COOKIE_PERSISTS` keeps
  working as a fallback for existing `.env` files with a one-time warning to
  rename it, and `tjo_config_describe` lists the key.
- **Database: SQLite connections now enforce `PRAGMA foreign_keys = ON`
  (#339)**: `OpenDB` now appends `_pragma=foreign_keys(1)` to SQLite DSNs
  unless the DSN already configures `foreign_keys`, so `REFERENCES` and
  `ON DELETE CASCADE` constraints run on the application's pool instead of
  being silently ignored. Migration connections (`Migrate` and `tjo migrate`)
  intentionally leave `foreign_keys` off so standard SQLite table rebuilds
  (`DROP TABLE` + `ALTER TABLE ... RENAME`) do not trigger `ON DELETE CASCADE`
  on child tables. **Upgrading:** an existing SQLite database may already hold
  orphan rows written while `foreign_keys` was off, and deletes against a
  `RESTRICT` foreign key that used to succeed will now fail; run
  `PRAGMA foreign_key_check;` on existing SQLite databases to list any
  violations before upgrading.
- **Database: SQLite `Migrate` now waits for busy write locks and serializes
  concurrent runs (#340)**: `migrateURL` (and `tjo migrate` on SQLite) now
  append `_pragma=busy_timeout(5000)` so migrations wait when the running
  application briefly holds SQLite's write lock instead of failing immediately
  with `SQLITE_BUSY`. `Tjo.Migrate` also takes an exclusive advisory lock file
  (`<db>.migrate.lock` via `flock` on Unix) around SQLite migrations so
  concurrent instances or deploy steps apply each migration once without
  leaving `schema_migrations` dirty.
- **Tax: `PerOrder` shares the order's VAT by largest remainder (#341)**: the
  difference between the lines' rounded VAT and the VAT rounded once per rate
  went whole onto the largest line. With many small lines that could be
  several öre, enough to give a positive line negative VAT (40 lines of
  0,50 kr excl. VAT at 25 %: the first line got -0,07 kr) or the same article
  two unit prices on one invoice. Every line is now within an öre of its own
  exact VAT and on its side of zero. Order and rate totals are unchanged;
  line VATs under `PerOrder` can differ from earlier versions.
- **TLS: plain-HTTP redirects with automatic certificates now send 308
  (#343)**: `autocertConfig` previously passed `nil` to `manager.HTTPHandler`,
  which used autocert's built-in 302 (for GET/HEAD) and 400 (for POST and
  other methods) fallback instead of tjo's documented 308 Permanent Redirect.
  `manager.HTTPHandler` now wraps tjo's 308 redirect handler so ACME HTTP-01
  challenges continue to work while non-challenge requests preserve their HTTP
  method and body across the redirect. The redirect handler also rejects an
  empty `Host` header with 400 and preserves brackets on IPv6 host literals
  after stripping a port.
- **CLI: `tjo make auth` now emits a per-dialect down migration (#344)**:
  `make auth` previously wrote a single PostgreSQL-only down migration
  (`DROP TABLE IF EXISTS users CASCADE; ...`) for every database, causing
  `tjo migrate down` and `tjo migrate reset` to fail on SQLite (syntax error
  on `CASCADE`) and on MySQL/MariaDB (foreign-key error dropping `users`
  before `tokens`) and leaving `schema_migrations` dirty. `make auth` now
  copies `auth_tables.{postgres,mysql,sqlite}.down.sql` via
  `migrationDialect`, dropping child tables before `users` and omitting
  `CASCADE` outside PostgreSQL.
- **A workflow event that arrived during the run waited out the whole
  `WaitPoll` (#349)**: when `Notify` landed after `WaitForEvent` had looked
  and before the worker parked the job (the usual moment for a payment
  provider's webhook), its wake matched no row, because the job was still
  `running`, and `Park` then scheduled the job `WaitPoll` away, 24 hours by
  default, with the event already stored. `Notify` now also marks a running
  job (`tjo_jobs.wake_requested`), and `Park` makes a marked job due at once.
  **Upgrading:** `Migrate` adds the `wake_requested` column to `tjo_jobs`. A
  role that may not alter the schema gets the `ALTER TABLE` to run once, as
  for earlier columns.
- **A failing job could crash the process while scheduling its retry
  (#350)**: the retry backoff passed a tenth of its delay to
  `math/rand.Int63n`, which panics on zero or less, and the delay was zero
  or negative for a `RetryConfig` without `MaxDelay` or `BaseDelay`, a
  payload `"retry_delay": "0s"`, or the 31st attempt of a job allowed that
  many (`5s * 2^30` overflowed). The panic came after the handler, past its
  `recover`, so it took the process down, and the next instance to claim the
  row crashed the same way. The backoff is now computed in integers and
  saturates at the cap. A `MaxDelay` of zero or less means the default cap
  (one hour). The worker also recovers a panic anywhere in processing a job,
  such as in an event listener, and records it as that job's failure.
- **Jobs: on MySQL and MariaDB, keys that differ only in case or accents are no longer the same key (#351)**: `tjo_jobs`, `tjo_job_batches`, `tjo_workflow_steps` and `tjo_workflow_events` declared their key columns `VARCHAR(191)` in the server's default collation, which ignores case and accents. A second `WithUniqueKey("cus_aBc")` was deduplicated against `"cus_AbC"`, a worker for queue `emails` ran jobs pushed to `Emails`, and `Step` or `Notify` for `charge-Ab1` got back the checkpoint of `charge-aB1`, so its function never ran. New tables now declare these columns `CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`, as in `auth`, `payments` and `inventory`. **Upgrading:**
  - Existing tables are not converted at start. Until they are, `Migrate` logs a warning on every start, `jobs: the key columns of this table ignore case and accents ...`, with the `table` and the `ddl` to run. That is one `ALTER TABLE ... MODIFY` per table.
  - Run each statement once, at a quiet moment. Changing a collation rebuilds the table with `ALGORITHM=COPY`, which blocks writes to it until the copy is done. `tjo_jobs` keeps completed and failed jobs, and `tjo_workflow_steps` keeps every checkpoint, so on a large table that can take minutes, more than the 30 seconds `Migrate` has at start.
  - Until then the queue works as before, with the old comparison. A role that may not change the schema still starts.
  - `utf8mb4_bin` still ignores trailing spaces. On MySQL 8, whose default collation does not, two existing keys that differ only in trailing spaces (`"s"` and `"s "`) cannot both be kept. The statement then fails with the duplicate and changes nothing, so remove one of the two rows first (#444).
- **SMS: Vonage now reports non-2xx responses, empty message lists, and failed
  later segments (#355)**: `Vonage.Send` previously ignored the HTTP status
  code and checked only `messages[0]`, reporting partial failures on
  multi-part SMS messages and non-2xx proxy/API errors without a `messages`
  array as sent. It now returns an error for any non-2xx response (surfacing
  `error-text`, `title`, or the response body), for a 2xx response with zero
  messages, and for every part whose status is not `"0"`, naming the failed
  part.
- **SQL cache locks: contention no longer fails with a deadlock (#417)**:
  `SQLCache.Lock` took a lock with `INSERT IGNORE` and then an `UPDATE`, and
  on MySQL and MariaDB a holder releasing while others locked the same key
  made InnoDB fail one of them with `Error 1213` (deadlock). The idempotency
  middleware answered that caller 503 instead of a replay or a 409, and the
  scheduler and jobs logged a failure instead of skipping. Lock now writes
  one upsert per dialect, decides by reading back its own random token
  rather than by row counts (so `clientFoundRows` no longer matters), and
  retries a deadlock, lock wait timeout, serialization failure or busy
  SQLite up to 3 times with a short jittered backoff. Any other error still
  returns at once. If it gives up after a write that may have applied, it
  deletes its own row instead of leaving the key locked until the TTL.
- **Jobs: a unique-key push on MySQL or MariaDB with `clientFoundRows=true`
  reports `Deduplicated` correctly (#439)**: the push decided from the row
  count of `ON DUPLICATE KEY UPDATE id = id`, which counts a duplicate it found
  as affected under that setting. A push the unique key turned away came back
  `Deduplicated=false`, and a duplicate job id went unreported. It now reads
  back its own row by id. PostgreSQL and SQLite are unchanged.
- **SQL cache locks: a `Lock` whose answer comes after its TTL is no longer
  reported held (#448)**: since #417, `SQLCache.Lock` read its row back and
  also asked that it had not expired by the time of the read-back. A lock
  with a short TTL on a slow database then found its own row expired and
  returned `ErrLockNotAcquired`, as if someone else held the key, and left
  its row in the table. The lock is now ours exactly when the row holds our
  token; its TTL runs from the write, as before #417.

### Security

- **Admin field permissions leaked through filters, sort, search, has-many
  blocks, belongs-to labels and the history (#172)**: a column the authorizer
  refused was dropped from the list and the form, but stayed a column filter
  (`?f_<column>=`), a sort key (`?sort=`) and a search column (`?q=`), so
  narrowing the list read it out a character at a time; the edit screen's
  has-many block printed the related table's refused columns and rows, the
  history printed the before and after values of refused fields, and
  belongs-to labels were read with no check. The panel now asks once per
  request which columns may be read and written and uses that answer on every
  surface; list surfaces ask with a nil `Record`. Found in the prerelease
  hunt (item 1.2), with repros that failed on SQLite, PostgreSQL, MySQL and
  MariaDB.
- **`admin.PolicyAuthorizer` judged an empty record (#172)**: it passed the
  row as a map, which `authz.PolicyFor` could not convert, so the policy was
  called with the zero value of its type and every negative rule failed open:
  "an editor may delete an article unless it is published" let the editor
  delete the published one through the panel. The policy is now given the
  record as its type, and a record of another type is refused.
- **Admin: embedded structs are columns now, so check embedded models
  (#172)**: a struct a model embeds without a `db` tag used to give the panel
  no columns (an unexported one) or one named after it (an exported one), and
  the typed record a policy was given had its fields zero. Its fields are now
  columns, shown to anyone the authorizer lets read the resource, so an
  existing model can gain columns on upgrade. Before upgrading, check models
  that embed structs: put `admin:"hidden"` on the embedded field to keep its
  fields off every screen (they still fill the typed record), or `db:"-"` to
  keep them out of the panel entirely.
- **Shop starter showed order secrets in the admin panel (#172)**: the order
  screen rendered `checkout_key`, `payment_intent_id`, `receipt_claim` and
  `payment_token`, and `checkout_key` was searchable. They are
  `admin:"hidden"` on `shop.Order`. In an existing shop, add the tag to
  those four fields.
- **SaaS starter dashboard team routes (`#235`)**: `TeamDashboard` (`GET /team/{team}`) and `Settings` (`GET /team/{team}/settings`) in generated SaaS apps now require an authenticated session (`userID`) before slug lookup and enforce `Models.Teams.IsMember` (non-members get the same `404` as a missing team, see below), and `UpdateSettings` (`POST /team/{team}/settings`) enforces owner/admin role plus CSRF. Unauthenticated HTML redirects in both dashboard and billing handlers now target `/login` (matching `tjo make auth`) instead of `/auth/login` (which collided with `/auth/{provider}`). Existing apps generated from `v0.22.0` or earlier keep their own `handlers/dashboard/dashboard.go` and `handlers/billing/billing.go` (unmodified apps returned 500 on team dashboard/settings because `views/dashboard/team.html` and `settings.html` were absent, but adding those views exposes team data without a session). Patch existing SaaS apps by adding session `userID` and `Models.Teams.IsMember(ctx, team.ID, userID)` checks to `TeamDashboard` and `Settings`, adding `Models.Teams.CanManageBilling(ctx, team, userID)` to any settings mutation handler, and updating `/auth/login` redirects to `/login`.
- **SaaS starter billing told which teams exist, and `owner_id` alone let
  billing changes through (#240)**: in an app generated by v0.22.0, a
  signed-in user who was not on a team got 403 from its billing pages, but
  404 (JSON) or a redirect to `/dashboard` (HTML) for a slug no team had, so
  team slugs could be enumerated. The billing and dashboard team routes now
  answer a non-member and a missing team with the same 404 (a fixed page in
  the layout for HTML), and look up the team and the membership in one
  query, so the two take nearly the same time (one index probe apart). `CanManageBilling` let the
  `owner_id` holder through with no `team_members` row, or with the
  `member` role, so they could subscribe, confirm and cancel; the role on
  the membership row now decides alone, and `owner_id` grants nothing. A
  member without the owner or admin role gets 403 on the routes that change
  things. Creating a team writes the team and the owner's membership in one
  transaction, so a failure leaves neither behind. Existing SaaS apps keep
  their own handlers: in `handlers/billing/billing.go`, answer a non-member
  with the same 404 as a missing team, and in `data/team.go` drop the
  `team.OwnerID == userID` shortcut from `CanManageBilling`.
- **Tracing exported the query string of every request (#273)**: with
  `OTEL_ENABLED=true`, the request span carried the raw query as `http.query`,
  although `http.url` had it stripped on purpose. Every secret passed in a URL
  went to the trace collector: Klarna's notification token
  (`/webhooks/klarna?token=...`) with every notification, the token in a
  password reset link, OAuth `code` and `state`, and the signature on a
  download link. `http.url` also kept any userinfo in an absolute-form request
  target (`http://user:password@host/`). Spans now carry no part of the query,
  not even its keys (a bare key such as `/confirm?<token>` is a value too), and
  no userinfo. If traces from an earlier version were exported to a third
  party or are readable by people who should not hold these secrets, rotate
  `KLARNA_NOTIFICATION_TOKEN` and any other long-lived secret your application
  accepts in a URL, and delete the stored spans where the backend allows it.
  Password reset tokens are short-lived and single-use; any still unused in
  that window should be treated as exposed.
- **API starter routes, JWT authentication and CORS (`#309`)**:
  `tjo new -t api` previously shipped without a `routes.go` (so `/api/v1/*`
  answered 404), accepted any non-empty email/password in `AuthHandler.Login`
  and minted a token with hardcoded `user_id: 1`, fell back to the public key
  `"your-secret-key-change-in-production"` when `JWT_SECRET` was unset without
  pinning the JWT signing algorithm, had a context-type mismatch that broke
  `POST /api/v1/auth/refresh`, and reflected arbitrary `Origin` headers without
  `Vary: Origin`. The API starter now ships a `routes.go` that mounts
  `/api/v1/*` (keeping the markers `tjo make auth` needs) and wires
  `AuthHandler` to `auth.Authenticate` against the `users` table (`SQLAccountStore`),
  refusing wrong credentials, unknown emails, inactive accounts and accounts
  with 2FA enabled (and answering 503 with a `tjo make auth` hint until the
  `users` table exists). `JWT_SECRET` is required to be at least 32 bytes (with
  empty `JWT_SECRET=` and `CORS_ALLOWED_ORIGINS=` added to `.env`): without it
  the app still boots and `/api/v1/*` fails closed with 503 while logging why,
  and `middleware.JWTAuth` pins HS256 with a required expiry. `middleware.CORS`
  reads `CORS_ALLOWED_ORIGINS`, sends literal `*` for a wildcard without
  reflecting `Origin` or allowing credentials, and sets `Vary: Origin`.
  Existing API apps generated before v0.23.0 keep their own `routes-api.go`,
  `handlers/api/v1/auth.go` and `middleware/jwt.go`: copy those files and
  `routes.go` from a fresh API starter, set `JWT_SECRET` (at least 32 bytes)
  and `CORS_ALLOWED_ORIGINS` in `.env`, and run `tjo make auth` if you have not
  yet created the `users` table.
- **`auth.ScopeTo`'s tenant filter did not survive an `OrWhere` (#315)**: it
  added the filter as one more `Where`, and the builder joins its conditions
  flat, so `ScopeTo(...).Where("status", "=", "draft").OrWhere("status", "=",
  "unpaid")`, the chain `docs/query-builder.md` showed, was
  `organization_id = ? AND status = ? OR status = ?`: every organization's
  unpaid rows came back, and the same chain on `Update` or `Delete` changed or
  deleted them. The builder has a new `Require(column, operator, value)`, a
  condition rendered first and ANDed outside the rest of the WHERE in
  parentheses (`organization_id = ? AND (status = ? OR status = ?)`), for
  every statement with a WHERE: `Get`, `All`, `One`, `Count`, `Exists`,
  `Chunk`, `ChunkByID`, `Update`, `Delete`, `SoftDelete` and `Restore`.
  `ScopeTo` uses it, and now takes a builder with a `Require` method
  (`*database.QueryBuilder` has one, so calls compile unchanged). A query
  without `Require` renders exactly as before. `Chunk` and `ChunkByID` copy
  the whole builder for each page, so they also keep its dialect now (they
  used to emit `?` on PostgreSQL). Any query scoped with `ScopeTo` and an
  `OrWhere` after it read or wrote other tenants' rows before this release;
  review such queries' effects. Automatic tenant scoping (#171) builds on
  `Require`. Tested on SQLite, PostgreSQL, MySQL and MariaDB.
- **Behind a reverse proxy, a client could reset its own rate limit or
  throttle someone else (#345)**: `security.IPThrottler` (127.0.0.1 and `::1`
  are trusted by default, a proxy on the same host) and `api.GetClientIP`
  (behind `TrustedProxyIPKeyFunc`) took the leftmost `X-Forwarded-For` entry,
  the one the client writes itself; nginx, Caddy and most load balancers
  append the real peer on the right. `GetClientIP` also took any `X-Real-IP`
  string first. So varying the header gave one client a fresh bucket per
  request, and claiming a victim's address collected penalties under it.
  Both, and the security package's own resolver, now share
  `internal/clientip`: headers are read only from a trusted peer,
  `X-Forwarded-For` is walked from the right past the trusted proxies, the
  first other address is the client, `X-Forwarded-For` comes before
  `X-Real-IP`, and a value that is not an IP is never a key. An IPv6 proxy
  (`[::1]:port`) is now recognised as a trusted `::1` in the api package. The
  fix for GHSA-hm83-wmj9-52fm (v0.8.0) covered a client talking to the app
  directly, but not one behind a trusted proxy.
- **A custom `api.RateLimiter` limits requests (#346)**: `api.New` mounted
  the rate limit middleware with the limiter it had at that moment, so a
  limiter assigned to `API.RateLimiter` afterwards, as `docs/extending.md`
  showed, was never asked. With `RateLimitPerMin` 0 the API then ran with no
  limit at all, and with it set the process-local `TokenBucket` kept running
  instead of the shared limiter. The middleware now reads `API.RateLimiter`
  on every request, nil meaning no limit, and `APIConfig.RateLimiter` gives
  the limiter to `New` directly, the form the docs now show.
- **`api.APIKeyFunc` no longer gives every invented API key its own rate
  limit bucket (#347)**: it keyed on the raw `X-API-Key` header before
  anything had checked it, so one client sending a new made-up key per
  request was never limited, and every invented key stayed in the limiter's
  map for ten intervals. It now keys on the id that the authentication
  middleware records with the new `api.WithVerifiedAPIKey`, hashed to a fixed
  length, and on the client address for every other request. **Upgrading:**
  a limiter built with `APIKeyFunc` must now be mounted after the middleware
  that checks the key, and that middleware must call `WithVerifiedAPIKey`.
  Until it does, every request is limited per address.
- **`api.CORS` with `"*"` no longer lets any site read credentialed answers
  (#348)**: a `"*"` in `APIConfig.AllowedOrigins` was answered with the
  request's own origin and `Access-Control-Allow-Credentials: true`, which
  is the combination browsers refuse for a literal `*`. It is now answered
  with `Access-Control-Allow-Origin: *` and no credentials. An origin listed
  exactly still gets itself back with credentials, and every answer that
  depends on the origin now sends `Vary: Origin`, so a shared cache cannot
  give one origin's answer to another. **Upgrading:** an API that relied on
  cookies across origins with `"*"` must list those origins.
- **On MySQL and MariaDB, a social sign-in could resolve to another person's
  account (#353)**: `auth.SQLIdentityStore` created `provider`, `subject` and
  `account_id` with the server's case-insensitive collation, while an OIDC
  subject is case sensitive (Microsoft's pairwise subjects are base64url).
  Two subjects that differed only in case were one row: the second person's
  sign-in found the first person's account, and linking one deleted the
  other's identity. The columns are now `utf8mb4_bin`, and `Migrate`
  converts an existing table in one `ALTER TABLE`, keeping its rows.
  PostgreSQL and SQLite were not affected.
- **The notify webhook channel no longer reaches internal addresses (#356)**:
  it posted with a plain `http.Client`, so a webhook URL naming `127.0.0.1`,
  a private range or `169.254.169.254` was accepted, and a 307 or 308 from a
  public endpoint re-sent the POST, body included, to wherever it pointed.
  When the URL comes from a user, that is SSRF. The channel now uses the
  same guard as `webhook.Outbound`, moved to `internal/safehttp` so the two
  cannot drift: the dialled address must be public, redirects are not
  followed (a 3xx is a failure), and `HTTP_PROXY` is ignored. An application
  that posts notification webhooks to its own network passes
  `notify.WithAllowPrivateURLs()` to `notify.New`, as its tests with
  `httptest` servers must.
- **The MinIO driver's `Delete` no longer bypasses Object Lock retention
  (#357)**: it asked for `GovernanceBypass` on every object, so with a key
  that may bypass governance mode (admin keys can) an ordinary `Delete`
  removed objects their owner had locked, such as records that must be
  kept. The S3 driver never did this. **Upgrading:** deleting an object
  under governance retention now fails with the server's error, as it does
  with S3. Remove or shorten the retention first, on purpose, if the object
  really must go.

## [0.22.0] - 2026-12-18

Commerce: VAT, stock reservation with order states, payments with Stripe,
Klarna and Swish drivers, PDF invoices and receipts, and the saas starter's
billing built on top of them. Every money path was reviewed for double
charges and double refunds on retries, timeouts and out-of-order webhooks,
and is tested on SQLite, PostgreSQL, MySQL and MariaDB.

### Upgrading from v0.21.x

1. `go get github.com/jimmitjoo/tjo@v0.22.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.22.0`.
2. Nothing else is required: every addition is a new opt-in package
   (`tax`, `inventory`, `statemachine`, `payments`, `pdf`). `filesystems.FS`
   is unchanged; `PutExclusive` is an optional extra that `localfs`, `memfs`,
   S3 and MinIO now implement.
3. **Adopting payments, inventory or order states?** Call
   `payments.Manager.Migrate`, `inventory.Store.Migrate` and
   `statemachine.MigrateHistory` once at startup to create their tables. For
   Stripe, subscribe your webhook endpoint to the events listed in
   docs/payments.md; card refunds arrive as `refund.*` only on endpoints at
   API version 2024-10-28 or later, otherwise as `charge.refund.updated`.
4. **Apps generated from the saas starter** keep their own billing code. A
   new saas app needs `STRIPE_SECRET_KEY`, `STRIPE_PUBLISHABLE_KEY`,
   `STRIPE_WEBHOOK_SECRET` and `APP_URL` in `.env`; billing answers 503 until
   they are set. Renewal is not automatic yet (#236).
5. **Mail through mailgun, sparkpost or sendgrid** now actually sends
   attachments (#224). Check that messages you send there carry only the
   attachments you intend.

### Added

- **Klarna and Swish payment drivers (`#168`)**: adds `payments.KlarnaDriver`
  (Klarna Payments v1 sessions, `Confirm` with `authorization_token` inheriting
  intent amount/currency/country/locale and sending `auto_capture` for
  automatic capture, exact line-total validation with `type: "discount"` for
  negative lines, local cancel before confirm, Order Management v1 capture,
  cancel, refund, `fraud_status`-aware `FetchIntent` reconciliation, and
  Order-Management-verified `FRAUD_RISK_*` notifications via
  `merchant_urls.notification`) and `payments.SwishDriver` (Swish Commerce v2
  create with v1 read/cancel paths and lowercase `"cancelled"`, mTLS via
  `WithSwishCertPEM`/`WithSwishTLSConfig`, `payeePaymentReference` validation,
  ambiguous `RP09`/`RF09` recovery via v1 `GET`, `PayerPhone`,
  `ProviderReference` bank reference tracking, API-verified callbacks over
  mTLS GET, asynchronous refund rollback), plus a shared driver conformance
  test suite covering `fake`, `stripe`, `klarna`, and `swish` across SQLite,
  PostgreSQL, MySQL, and MariaDB. See [docs/payments.md](docs/payments.md).
- **SaaS starter billing (`#167`)**: wired the `saas` starter template
  (`tjo new -t saas`) to `payments.StripeDriver`, `webhook.Inbound`,
  `statemachine`, and `app.Background.Jobs`. `billing.NewHandlers` fails closed
  with `ErrNotConfigured` when `STRIPE_SECRET_KEY` or `STRIPE_WEBHOOK_SECRET`
  is missing (never falling back to `FakeDriver`), while `saasRoutes` mounts
  fail-closed `503` billing handlers with a warning log so `./app migrate` and
  fresh checkouts boot cleanly before Stripe keys are added (documented in
  `.env`). Enforces owner/admin roles on billing mutations, exempts only
  `/webhooks/stripe` from token CSRF, stages upgrades in
  `pending_plan_id`/`pending_intent_id` (refusing to drop in-flight processing
  payments with `409 Conflict`), heals missed activations via
  `SyncPendingActivations`, mounts Stripe.js Payment Element with 3-D Secure
  redirect handling, fails closed on expired periods (`IsActiveAt`/`IsProAt`)
  and full refunds, and expires overdue periods to `past_due` via
  `ExpireOverdue` (canceling revokes access immediately without an automatic
  refund; off-session renewal is tracked separately). Replaced legacy
  `001_`/`002_` SQL files with SQLite, PostgreSQL, and MySQL migrations.
- **Payments and Stripe driver (`#167`)**: opt-in `payments` package with
  provider-neutral intents, server-side confirmation (`Confirm`),
  reconciliation (`Reconcile` via `Driver.FetchIntent`), manual/automatic
  capture, cancel, full and partial refunds (atomically reserved in SQL,
  keeping pending reservations across ambiguous timeouts for safe same-key
  retries, with totals derived from `tjo_payment_refunds`), saved payment
  methods, strictly ordered status transitions, SQL state across SQLite,
  PostgreSQL, MySQL and MariaDB, and verified/deduplicated inbound webhook
  processing via `webhook.Inbound`. Ships `payments.StripeDriver` (zero
  third-party SDKs, built on `httpclient`, pinned `Stripe-Version`, ISK/UGX
  minor-unit conversion, account-scoped idempotency keys) and
  `payments.FakeDriver`. See [docs/payments.md](docs/payments.md).
- **PDF invoices and receipts (`#170`)**: opt-in `pdf` package rendering A4
  PDF 1.4 invoices (`pdf.RenderInvoice`) and payment receipts
  (`pdf.RenderReceipt`) in pure Go with zero cgo, zero headless browser, and
  zero third-party dependencies. Computes line totals, per-rate VAT tables,
  and grand totals through `tax.Calculate` on `money.Money`, validates
  mandatory legal invoice fields (ML 17 kap. 24 §: addresses, `IssueDate`,
  `Seller.VATNumber`, `Buyer.VATNumber` for reverse charge,
  `VATExemptionReason` for 0% lines, credit notes via `CreditNoteFor`, strict
  ISO 4217 currency and Windows-1252 validation via `ErrUnsupportedCharacter`),
  supports Swedish legal invoice fields (org.nr, `Momsreg.nr`, `Säte`,
  `Godkänd för F-skatt`, `Omvänd betalningsskyldighet`,
  Bankgiro/Plusgiro/Swish/IBAN/BIC/OCR, full wrapping and multi-page
  pagination), plus atomic immutable `pdf.Store` (`ErrAlreadyExists`, using
  `PutExclusive` on `localfs.Disk`, `memfs.FS`, S3 and MinIO) and `pdf.Attach` for
  `tjo.MailMessage`. See [docs/pdf.md](docs/pdf.md).
- **VAT (`#166`)**: package `tax` computes VAT on `money.Money` for prices
  with or without VAT, rounded per line or once per order, with reverse
  charge and a breakdown per rate for receipts. Rates are the application's
  data (`tax.Rates.Find(country, category)`), not built in.
  `money.Money.Ratio(num, den, rounding)` divides exactly. See docs/tax.md.
- **Stock reservation and order states (`#169`)**: package `inventory`
  reserves stock with one conditional update per item (all or nothing,
  idempotent per reference, SKU-ordered so carts never deadlock), commits on
  payment, releases on cancellation and expires by a scheduled sweep. The
  reservation row, not the clock, decides between them. Package
  `statemachine` moves a row through allowed states in the caller's
  transaction with a compare-and-set update, guards, hooks for
  `events.DispatchTx`, and a `tjo_state_history` table. 50 concurrent
  checkouts for 10 items sell exactly 10 on PostgreSQL, MySQL, MariaDB and
  SQLite. See docs/inventory.md.

### Fixed

- **Mail API drivers dropped attachments (`#224`)**: with mailgun, sparkpost
  or sendgrid, attachments were added to a copy of the message and never
  sent, with no error. SMTP was not affected.

## [0.21.0] - 2026-12-18

Files, search and realtime: images resized and converted to WebP as queued
jobs, full-text search on the database you already run (or Meilisearch),
broadcasts that reach clients on every app server, and local disk storage
with temporary links (released in v0.20.0). Money arrived early from v0.22.

### Upgrading from v0.20.x

1. `go get github.com/jimmitjoo/tjo@v0.21.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.21.0`.
2. Nothing else is required: every addition is a new opt-in package
   (`images`, `search`, `pubsub`, `money`) or field (`sse.Broker.Relay`,
   `websocket.WithRelay`).
3. **Several app servers behind a load balancer?** Set a relay so SSE and
   WebSocket broadcasts reach clients on the other instances; see
   docs/realtime.md. Without one, a broadcast reaches only the clients of the
   instance that sent it, as before.

### Added

- **Money (`#165`)**: package `money` holds amounts as int64 minor units with
  an ISO 4217 currency. Arithmetic refuses mixed currencies and overflow,
  `Percent` rounds with a chosen mode, `Allocate` splits without losing a
  minor unit, and `Format("sv-SE")` writes `1 234,50 kr`. JSON, `sql.Scanner`
  and `driver.Valuer` included; only the standard library is imported. See
  docs/money.md.
- **Realtime across instances (`#164`)**: package `pubsub` (memory,
  Postgres LISTEN/NOTIFY, Redis) and a `Relay` on `sse.Broker` and
  `websocket.Config`, so a broadcast on one app server reaches clients on the
  others, each once. See docs/realtime.md.
- **Full-text search (`#163`)**: opt-in `search` package with a unified
  `search.Driver` interface, a SQL driver (`search.NewSQL`: PostgreSQL
  `tsvector` + GIN, SQLite FTS5, MySQL/MariaDB `FULLTEXT`, plus shared filters
  and facets), a zero-SDK Meilisearch driver (`search.NewMeilisearch`), queued
  event-driven indexing helpers (`search.IndexOnEvent`, `search.DeleteOnEvent`,
  `search.Reindex`) integrated with `events.Dispatcher` and `jobs.Manager`,
  searchable posts in the `blog` starter template (`GET /posts?q=...`), and
  Meilisearch CI coverage. See [docs/search.md](docs/search.md).
- **Image pipeline (`#162`)**: opt-in `images` package that validates uploads
  (byte and pixel decompression-bomb guards), applies JPEG EXIF orientation,
  stores originals through `filesystems.FS`, produces resized, center-cropped,
  JPEG/PNG/WebP variants as queued jobs via `jobs.JobManager` (pure-Go
  Catmull-Rom resampling with `float32` intermediates, compressed RFC 9649
  VP8L WebP with auto-detected `cwebp` when installed, zero new dependencies),
  and provides `images.Srcset`, `Result.Srcset`, and `images.TemplateFuncs`
  (`imgURL`, `imgSrcset`) for `render.Render.Funcs`. See
  [docs/images.md](docs/images.md).

### Fixed

- **Idempotency lock renewed too late under load**: the renewer timed the
  lock's lifetime from when the handler started, not from when the lock was
  taken, and waited a full period before its first renewal. A slow store read
  in between let the lock expire while the handler ran, which cancelled the
  handler and could let a duplicate through. Renewal now counts from the lock
  request.

## [0.20.0] - 2026-12-18

Integrations and testing: an HTTP client that retries safely, inbound and
outbound webhooks with signatures and replay protection, Idempotency-Key for
APIs, and tests that can fake time, run in parallel, build rows with
factories and assert on jobs, events, mail and files. Local disk storage
with temporary links arrived early from v0.21.

### Upgrading from v0.19.x

1. `go get github.com/jimmitjoo/tjo@v0.20.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.20.0`.
2. **S3 keys (`#161`).** `S3.Put(fileName, folder)` now stores
   `folder/<base name>`; before, the key was the local path of the upload.
   Objects already stored keep their keys, so code that looks files up by the
   old key needs to know both until they are moved.
3. **`auth.Authenticate` (`#160`).** With `ErrNotActivated` it now also
   returns the account. Code that treated a non-nil account as success must
   check the error first (the generated handler does).
4. **Optional.** Run `tjo make auth` in a new project to get the generated
   authentication tests, or copy `handlers/auth_test.go` from one. Mount
   webhook receivers with `app.ExemptCSRF(path)`.

### Added

- **Local disk, temporary links and an in-memory filesystem (`#161`, `#160`)**:
  `filesystems/localfs` stores files under a directory through `os.Root`, so
  no key leaves it, and serves signed temporary URLs from its own handler
  (403 once expired, by the application's clock). S3 and MinIO gain
  presigned `TemporaryURL`s, and all three implement
  `filesystems.TemporaryURLs`. `filesystems/memfs` is a test filesystem whose
  contents can be read back. See docs/filesystems.md.
- **The application's clock (`#207`)**: `tjo.Tjo.Clock`, set before `New`,
  is the time source request contexts carry (package `clock`:
  `clock.Now(ctx)`), and the SQL cache and job queue read it. Reset tokens
  are judged by it. tjotest gives each application a clock the test moves
  with `app.Travel(d)` and `app.Freeze(t)`, so expiry is tested through the
  router without waiting. See docs/testing.md.
- **Generated authentication tests (`#160`)**: `tjo make auth` writes
  `handlers/auth_test.go`, which registers, fails a registration and logs in
  through the router with the project's migrations and the mail fake. They
  run on SQLite projects and skip otherwise. They found the crash above.
- **Outbound webhooks (`#158`)**: `webhook.Outbound` manages subscriber
  endpoints (case-sensitive `subscriber_id` across all SQL engines) and queues
  signed deliveries through `jobs.Manager` (or atomically in a database
  transaction via `DispatchTx`) with multi-hour scheduled retries
  (`WithRetryDelays`), fresh per-attempt `webhook.Sign` timestamps
  (`X-Tjo-Signature`), grace-period dual-signed secret rotation
  (`RotateSecret` via `webhook.SignMulti`), time-based auto-disabling
  (`WithDisableAfter`, default 24h) that holds deliveries while disabled and
  replays the backlog on `EnableEndpoint` (plus manual `Redeliver`), SSRF
  defenses (HTTPS on port 443 by default, blocking private/loopback/link-local/
  CGNAT/reserved/NAT64 IPs at registration and DNS dial time, clearing
  `HTTP_PROXY`/`HTTPS_PROXY`, no redirects), delivery log pruning
  (`PruneDeliveries`), and an optional **Webhook deliveries** panel in
  `ops.Config.Webhooks` that omits payloads, query tokens, and signing secrets.
  See [docs/webhooks.md](docs/webhooks.md).
- **Idempotency-Key middleware (`#159`)**: `api.Idempotency` and
  `api.NewIdempotency` replay stored `2xx` and deterministic `4xx` (`400`,
  `404`, `422`) responses (excluding `Set-Cookie`, with
  `Idempotency-Replayed: true`) per authenticated `(caller, Idempotency-Key)`
  (via `authz.ActorFrom` or `api.WithIdempotencySession(app.HTTP.Session)` /
  `api.SessionCaller`, failing closed with `400` when caller is empty so cookie
  users never share a scope and replays cannot bypass auth), reject mismatched
  payloads or paths with `422 Unprocessable Entity`, serialize concurrent
  duplicates with `cache.Locker` (waiting or returning `409 Conflict`), prevent
  double execution on oversized responses or failed saves, and fail closed with
  `503` when the store or lock backend is missing or unreachable. See
  [docs/idempotency.md](docs/idempotency.md).
- **Test factories and more to assert on (`#160`)**: `tjotest.NewFactory`
  builds valid rows with `Make`, inserts them with `Create` and `CreateMany`
  (setting the id), and `tjo make factory` writes one per model.
  `app.Jobs()` shows what was enqueued and `app.Dispatched()` /
  `tjotest.DispatchedOf[E]` what was dispatched, without running workers.
  `events.Dispatcher.Observe` is the hook behind the latter. See
  docs/testing.md.
- **Parallel application tests (`#208`)**: `tjo.Tjo.Env`, set before `New`,
  is where configuration is read instead of `.env` and the process
  environment, through the new `config.LoadFrom(lookup)`. tjotest passes its
  settings that way, so tests using `tjotest.New` can call `t.Parallel()`;
  each application still has its own database. Malformed configuration
  values are now collected per load rather than in a package variable.
- **Inbound webhooks (`#157`)**: package `webhook` verifies signed webhooks
  (`HMACVerifier` signing `<id>.<unix>.<raw_body>` with timestamp replay
  protection and key rotation, `StripeVerifier`, `GitHubVerifier` deduplicating
  on `sha256(body)`, and custom `VerifierFunc`), adds exact-path
  `app.ExemptCSRF(paths...)` so inbound webhook receivers bypass token CSRF
  while sibling routes keep full CSRF protection, atomically stores binary
  payloads and deduplicates deliveries in `tjo_inbound_webhooks` alongside
  `JobManager.EnqueueTx`, answers 2xx quickly (`202` for new, `200` for
  duplicates), rejects invalid signatures and stale timestamps with `400` and
  a warning log, supports slim-row retention via `Inbound.Prune` (preserving
  dedup keys), and retries failed processing through the job queue (visible
  and retryable in ops). See [docs/webhooks.md](docs/webhooks.md).
- **HTTP client (`#156`)**: `httpclient.New()` returns an `*http.Client`
  with a 30 s timeout, retries with backoff and jitter for network errors and
  429/502/503/504 on idempotent requests or ones with an `Idempotency-Key`
  (never a plain POST), `Retry-After` honoured, and a debug log with
  credentials redacted. `httpclient.NewFake()` records requests and answers
  only the ones it was set up for. See docs/http-client.md.

### Changed

- **S3 keys follow the folder (`#161`)**: `S3.Put(fileName, folder)` stores
  `folder/<base name>`, as MinIO and the local disk do. It used the local path
  of the upload as the key and ignored the folder; objects stored that way
  keep their old keys.

### Fixed

- **Logging in to an account that is not activated crashed (`#160`)**:
  `auth.Authenticate` returned no account with `ErrNotActivated`, and the
  generated login handler read the account's ID to resend the activation
  link, so the right password on an inactive account was a nil-pointer panic
  (a 500) instead of the "not activated" message and a new link. The account
  now comes back with the error, which is returned only after the password
  verified.

## [0.19.0] - 2026-12-18

Background work at scale: scheduled tasks that run once across instances,
jobs that are unique, batched or enqueued inside a transaction, events with
listeners that only act after commit, notifications over several channels,
and mail templates compiled into the binary.

### Upgrading from v0.18.x

1. `go get github.com/jimmitjoo/tjo@v0.19.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.19.0`. Nothing has to
   change: the new tables and columns (`tjo_job_batches`, the unique key on
   `tjo_jobs`, the scheduler's state) are created at start.
2. **Rolling deploy:** drain workers from before v0.19.0 before dispatching job
   batches, because they do not update batch counters (#152).
3. **Optional:** move mail templates from `email/` to `views/mail/` so they are
   embedded in the binary (docs/mail.md), and mount the previews in
   `routes.go` with `a.App.HTTP.Router.Mount("/_mail", a.App.MailPreviews())`.
   Move cron jobs that must run on one instance from `Background.ScheduleCron`
   (local time, every instance) to `app.Schedule` (UTC, `OnOneInstance`), see
   docs/scheduling.md.

### Added

- **Events and listeners (`#153`)**: package `events` and `app.Events`.
  `Listen` runs a typed listener in the request, `ListenQueued` as a job;
  `Dispatch` runs every listener and joins their errors (a panic is an
  error), and `DispatchTx` enqueues queued listeners in the caller's
  transaction so they run only after it commits. `tjo make event` and
  `tjo make listener` generate both sides. See docs/events.md.
- **Notifications (`#154`)**: package `notify` sends one notification over
  mail (through `app.SendMail`), SMS, the database (`tjo_notifications`, with
  `Unread` and `MarkRead`) and a webhook. `Send` delivers now; `Queue` makes
  one job per channel so a failing channel is retried alone. Text is rendered
  in the recipient's locale. See docs/notifications.md.
- **Unique jobs, job batches and transactional enqueue (`#152`)**:
  - `JobManager.EnqueueTx(ctx, tx, job)` inserts into `tjo_jobs` inside the
    caller's SQL transaction (outbox pattern, no separate table), failing
    closed with `ErrTxNotSupported` on non-transactional queues.
  - `job.WithUniqueKey(key)` enforces at most one active (`pending` or
    `running`) job per `(queue, unique_key)` via a partial unique index on
    PostgreSQL and SQLite (and a unique index cleared on terminal status and
    during sweep on MySQL/MariaDB), using `ON CONFLICT DO NOTHING` /
    `ON DUPLICATE KEY UPDATE id = id` so duplicate enqueues never abort a
    caller's transaction. Keys longer than 191 bytes are SHA-256 hashed so
    they never truncate on MySQL, and `Retry` restores the original unique key.
  - `jobs.Batches` (wired onto `app.Background.Batches`) tracks groups of jobs
    in `tjo_job_batches` with single-transaction atomic progress updates and
    `Then`, `Catch` and `Finally` callbacks (both in-process functions and
    durable callback jobs via `ThenJob`, `CatchJob`, `FinallyJob` pushed in
    the same transaction as the claim), transactional `DispatchTx(ctx, tx)`,
    and a new batches progress panel in `ops.Config.Batches`.
  - **Rolling deploy note:** drain older (pre-v0.19) workers before
    dispatching job batches, because older workers do not update
    `tjo_job_batches` counters when they settle jobs.
- **Distributed scheduler (`#151`)**: new `scheduler` package wired onto
  `app.Schedule` with `OnOneInstance()` (tick-slot fencing via `cache.Locker`,
  failing closed with `ErrNoLocker` when no locker is configured),
  `WithoutOverlapping()` (in-process and auto-extended distributed lock
  released on completion or panic), `Dispatch(...)` to enqueue scheduled tasks
  onto the job queue instead of running inline, and `OnMissedRun`
  (`MissedSkip` / `MissedRunOnce`) using process start time as the boundary.
  `app.Background.CronStatus()` and the ops dashboard now show each task's
  `Schedule`, `LastRun`, `NextRun`, `Duration`, `Runs`, `Failures` and
  `LastError` (merged across instances when a shared cache store is
  configured). See [docs/scheduling.md](docs/scheduling.md).
- **Mail templates in the views (`#155`)**: `app.SendMail(ctx, msg)` renders
  `views/mail/<Template>.html` (with `views/mail/layout.html`) and the optional
  `.txt`, escapes the HTML part, and sends through the configured mailer.
  `app.RenderMail` renders without sending, `MailMessage` gains `HTML` and
  `Text`, and the email module sends rendered bodies as they are. In debug,
  `app.MailPreviews()` (mounted at `/_mail` by the skeleton) lists and renders
  the samples registered with `app.MailPreview`. `tjo make mail` and
  `tjo make auth` write their templates to `views/mail/`, so mail is compiled
  into the binary with the pages. See docs/mail.md.

## [0.18.1] - 2026-12-18

Upgrade with `go get github.com/jimmitjoo/tjo@v0.18.1`. Applications that
use the email module should take it.

### Security

- **HTML mail escapes its data**: the email module rendered the HTML part of a
  mail with `text/template`, so data in it was not escaped. A user who signed
  up with a name containing markup had it rendered as markup in the welcome
  mail sent to them, and any template that showed user input (an order note,
  a message) passed it through to recipients the same way. The HTML part is
  now rendered with `html/template`. Templates that print trusted HTML on
  purpose must pass it as `template.HTML`.
## [0.18.0] - 2026-12-18

Requests and permissions, the first release on the road to v1.0: declarative
validation with errors that reach the form or the API client, typed API
handlers whose OpenAPI description comes from their own types, authorization
policies shared by handlers, templates, API and admin, and cache locks that
work on Redis or on the database alone.

### Upgrading from v0.17.x

1. **Framework and CLI together.** `go get github.com/jimmitjoo/tjo@v0.18.0`
   and `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.18.0`. The v0.18.0 CLI
   generates code that uses `app.Validate` and `RedirectWithErrors`, and
   refuses to generate into a project on an older framework.
2. **Cache calls take a context (`#150`).** Pass `r.Context()` (or the job's
   `ctx`) as the first argument to `Has`, `Get`, `Set`, `Forget`,
   `EmptyByMatch`, `Flush`, `GetTyped` and `MustGet`, and check misses with
   `errors.Is(err, cache.ErrNotFound)`.
3. **Registration that shows its errors (`#147`).** A register handler
   generated before v0.18.0 drops its validation errors. Take
   `PostUserRegister` and `register.html` from a project generated with
   v0.18.0, or follow docs/validation.md. Nothing else has to change; the old
   `app.Validator(...)` keeps working.
4. **Optional.** Move handlers to `validate.Bind` and `api.Handle`, and
   authorization checks to the `authz` package (docs/validation.md,
   docs/openapi.md, docs/authorization.md).

### Breaking Changes

- **`cache.Cache` methods now take `context.Context` (`#150`)**: `Has`, `Get`,
  `Set`, `Forget`, `EmptyByMatch`, `Flush`, `GetTyped`, `MustGet` and
  `TypedCache[T]` now accept `ctx context.Context` as their first argument,
  and cache misses return `cache.ErrNotFound`. Upgrade existing call sites by
  passing `r.Context()` (or `ctx`) as the first argument.

### Added

- **Typed handlers (`#149`)**: `api.Handle(v, op, func(ctx, In) (Out, error))`
  binds `In` from the body and from fields tagged `path`, `query` and
  `header` (which override the body), validates it, answers 422 or 400, and
  writes `Out` in the envelope; `api.Problem(status, code, message)` answers a
  chosen error and any other error is a logged 500. The OpenAPI description
  comes from the same types, with validation rules as schema constraints. The
  api starter's resource routes use it. `validate.Decode`,
  `validate.DecodeValues` and `Validator.Check` expose the pieces.
- **Declarative validation (`#147`)**: package `validate` checks structs
  against rules on a `validate` tag (`required`, `required_if`,
  `required_with`, `accepted`, `email`, `url`, `date`, `min`, `max`, `in`,
  `same`, `unique`, `exists`, plus custom rules with `WithRule`). Errors are
  keyed by the name the client sent and translated through `i18n`. `min` and
  `max` count characters, not bytes. `unique` takes `table.column:IDField` so
  an update does not collide with its own row; it is a pre-check for a
  friendly message, so keep the column's UNIQUE constraint. A database that
  cannot answer is returned as an error, never as "already taken".
- **Bind and validate a request (`#147`)**: `validate.Bind[T](app.Validate, r)`
  decodes JSON, forms or multipart forms (files into `*multipart.FileHeader`)
  and validates. A value that does not convert (an age of "abc") is a field
  error, not a 400; a field sent empty leaves a pointer nil. `api.Invalid`
  answers 422 with each field's message in the existing error envelope
  (`api.ValidationErrors` still answers 400). `app.RedirectWithErrors` sends a
  form back with 303, and the next render has `.Errors` and `.Old` on
  `TemplateData`; passwords, the CSRF token, files and values over 1 KB are
  never flashed back. Form strings are bound as sent (not trimmed), like JSON;
  `required` trims only to decide whether a field is blank.
- **Authorization policies and gates (`#148`)**: new standalone,
  stdlib-only package `authz` with fail-closed named gates (`Gate.Define`),
  typed per-model policies (`authz.PolicyFor[T]`), `Before` hooks,
  guest-capable rules, panic-on-misregistration checks, request middleware
  (`Gate.Attach`, `Gate.Require` returning 401/403 JSON, optional `LoginURL`
  redirect, or a custom `OnDeny` handler while logging denials via `log/slog`),
  `auth` organization/role/scope actor resolution (`auth.ActorForOrganization`,
  `auth.ActorMiddleware`), admin panel integration (`admin.PolicyAuthorizer`),
  the `{{ if can "ability" .Data.Subject }}` template helper in `render`,
  `tjo make policy <Name>` code and test generation, and
  [docs/authorization.md](docs/authorization.md).
- **Cache atomic locks, `Remember` and SQL driver (`#150`)**:
  - `cache.Locker` (`Lock(ctx, key, ttl) (*Lock, error)`) with unique owner
    token fencing (`Lock.Release`, `Lock.Extend`, `ErrLockNotAcquired`,
    `ErrLockNotHeld`), implemented atomically on `RedisCache` (SET PX NX +
    Lua compare-and-delete/extend) and `SQLCache` (`tjo_cache_locks` on
    SQLite, PostgreSQL, MySQL and MariaDB).
  - `cache.Remember[T](ctx, c, key, ttl, loader)` (and `TypedCache[T].Remember`)
    with single-flight deduplication so concurrent callers on a cold key run
    `loader` once, isolating individual caller cancellation and never caching
    errors.
  - `cache.SQLCache` (`CACHE=database`) storing entries in `tjo_cache` and
    locks in `tjo_cache_locks` on SQLite, PostgreSQL, MySQL and MariaDB, with
    a background expiry sweep stopped synchronously in `Tjo.Shutdown`.

### Fixed

- **Job lease extension under SQLite load (`#190`)**: idle polls and sweeps on
  SQLite now check with indexed reads before issuing `UPDATE`, so empty polls
  do not contend on SQLite's single write lock with a running worker's
  `Extend`. `Worker.keepLease` now gives `Extend` the remaining safe window up
  to `lease - min(lease/6, 5s)` instead of cutting it off at `lease/3` (which
  triggered immediate handler cancellation on a single slow write with no
  retry), retries transient errors promptly before the safety margin, and
  records `confirmed` conservatively at the start of each extension.
- **A failed registration came back without saying why (`#147`)**: the
  generated register handler stored its errors under a session key nothing
  read, and wrote database errors into the response body. It now binds a
  validated form (including `unique=users.email`), sends errors and what was
  typed back to the page, and shows a generic message if creating the user
  fails. The blog starter's new and edit forms validate the same way, with a
  unique slug that ignores the post being edited. See docs/validation.md.

## [0.17.1] - 2026-12-18

### Fixed

- **Generated readme**: the readme `tjo new` writes showed its logo from the
  archived `tjo-bare` repository and told developers to put five framework
  modules in `go.work`, which have been one module since v0.15.0. It now uses
  the logo in the project's own `public/images` and `go work init . ../tjo`.

## [0.17.0] - 2026-12-18

Views are standard `html/template`, and Jet is gone. Around that: every log
line is structured, the SQL job queue claims from an index instead of sorting
its backlog, and the 2023 compatibility shims are removed.

### Upgrading from v0.16.0

In this order. Each step names the section below with the details.

1. **Framework and CLI together.**
   `go get github.com/jimmitjoo/tjo@v0.17.0` and
   `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.17.0`. A v0.16.0 CLI
   generates the old five-argument `Render.Page` call, and a v0.17.0 CLI
   refuses to generate into a project still on an older framework.
2. **Views (`#111`).** Convert every `.jet` view to `.html` and every
   `Render.Page(w, r, view, vars, data)` to `Render.Page(w, r, view, data)`,
   following [docs/migrating-from-jet.md](docs/migrating-from-jet.md). A `.jet`
   file left behind fails with an error that names it. Output is escaped unless
   it is a `template.HTML`, so content that used `| raw` now shows its markup.
3. **Removed shims (`#109`).** `NoSurf` becomes `CSRF`, `BuildDSN()` becomes
   `Config.Database.DSN(RootPath)`, the `Tjo` helper methods become the `core`
   functions, and every `filesystems.FS` call takes a context first; `Delete`
   returns an error.
4. **Job queue index (`#123`).** Nothing to do on a small table. On a large
   `tjo_jobs`, create `tjo_jobs_claim_order` before deploying, and drop
   `tjo_jobs_claim` once every instance runs v0.17.0 (see Changed).
5. **Logging (`#135`).** If the application set the standard `log` package's
   output itself, configure `LoggingService.Logger` instead.

### Breaking Changes

- **`html/template` replaces Jet (`#111`)**: removed
  `github.com/CloudyKit/jet/v6` (and its indirect `fastprinter` dependency)
  from `go.mod`, along with `HTTPService.JetViews`, `Render.JetViews`,
  `Render.JetPage`, `Render.GoPage`, and the legacy untyped `TemplateData` maps
  (`IntMap`, `StringMap`, `FloatMap`).
  - `Render.Page(w, r, view, data any) error` replaces the five-argument `Page`
    signature and accepts typed Go structs directly (exposed under `.Data`
    alongside request-derived `CSRFToken`, `Flash`, `Error`, `IsAuthenticated`,
    `Lang`, and `Dir`).
  - Templates are read from `fs.FS` (`.html` views with automatic
    `layouts/*.html` and `partials/*.html` loading), cached in memory when
    `DEBUG=false`, and reloaded on every request when `DEBUG=true`.
  - Per-request i18n helpers `{{ t "key" }}` and `{{ n "key" .Count }}` work in
    cached templates via safe per-request cloning.
  - All embedded skeleton, auth, blog, and saas views were converted from
    `.jet` to `.html`, and `tjo make locale` now extracts `{{ t "..." }}` and
    `{{ n "..." }}` from `.html` views.
  - Jet's `| raw` filter is gone; the blog starter's `posts/show.html` now
    escapes post content where `posts/show.jet` previously printed it raw. Use
    `template.HTML` in Go only for trusted, sanitized HTML.
  - Existing projects must rename and convert `.jet` views to `.html` and
    update `Render.Page` calls; any leftover `.jet` file produces an explicit
    error naming the view and file. See
    [docs/migrating-from-jet.md](docs/migrating-from-jet.md) for the syntax
    table and before/after examples.
- **Single context-aware `filesystems.FS` interface (`#109`)**: `ContextFS`
  and the context-less `FS` shims (`PutContext`, `GetContext`, `ListContext`,
  `DeleteContext` and the old bool-returning `Delete`) have been removed.
  `filesystems.FS` is now the single interface whose `Put`, `Get`, `List` and
  `Delete` methods all take `context.Context` as their first argument, and
  `Delete` returns `error` and removes only the requested keys. `admin.FileStore`
  now forwards the request context to `FS.Put`.
- **Removed deprecated 2023 compatibility shims (`#109`)**: removed
  `(*Tjo).NoSurf` (use `(*Tjo).CSRF`), `(*Tjo).BuildDSN` (use
  `app.Config.Database.DSN(app.RootPath)`), and the duplicate value-receiver
  helpers `Tjo.RandomString`, `Tjo.CreateDirIfNotExists` and
  `Tjo.CreateFileIfNotExists` (use `core.RandomString`,
  `core.CreateDirIfNotExists` / `os.MkdirAll`, and
  `core.CreateFileIfNotExists`). `Encryption` remains in package `tjo` in
  `encryption.go`.

### Changed

- **SQL job queue claims in index order without sorting (`#123`)**: `SQLQueue`
  now stores all waiting jobs (including retries scheduled by `Fail`) at a
  single claimable status (`pending`), paired with a descending claim index
  `tjo_jobs_claim_order (queue, status, priority DESC, created_at ASC)`.
  Claims no longer sort the waiting backlog on SQLite, PostgreSQL or MySQL,
  eliminating InnoDB's filesort row locks under concurrent workers. `Migrate`
  creates the new index and folds legacy `retrying` and `scheduled` rows into
  `pending` on a best-effort basis; `sweep` and the empty-claim fallback fold
  rows written by older binaries during a rolling deploy while preserving
  `CountByStatus` and `Recent` reporting for `JobStatusRetrying`.
  - **Upgrading large tables**: on a large `tjo_jobs` table, build the index
    ahead of deploying (`CREATE INDEX CONCURRENTLY tjo_jobs_claim_order ON
    tjo_jobs (queue, status, priority DESC, created_at ASC)` on PostgreSQL) so
    startup finds it already there and does not block inserts during `Migrate`.
  - **Cleaning up the old index**: `tjo_jobs_claim` is left in place in this
    release so older instances starting during a rolling deploy do not rebuild
    it. Drop it by hand (`DROP INDEX tjo_jobs_claim`, or `DROP INDEX
    tjo_jobs_claim ON tjo_jobs` on MySQL) once every instance runs v0.17.0.

### Fixed

- **Every log line is structured (`#135`)**: the app makes its `Logger` the
  `log/slog` default, so packages that never see `LoggingService` (jobs,
  websocket, security, migrations, minio) log through it with their level, and
  so does anything still calling the standard `log` package, third-party
  libraries and `log.Printf` in application code included. Job worker failures
  are now `ERROR` and `WARN` entries with `worker` and `job` fields instead of
  plain lines. Debug mode no longer mounts chi's `middleware.Logger`: the
  metrics middleware already logs every request with its request ID. Code that
  configured the standard `log` package's output itself should configure
  `LoggingService.Logger` instead, since `slog.SetDefault` takes it over.
  `logging.Logger.Handler()` returns the `slog.Handler` for anyone who wants
  their own `*slog.Logger` writing to the same place.
- **`tjo make auth` database prompt leaves `DATABASE_NAME` empty (`#136`)**:
  selecting a database at the interactive prompt now populates `DATABASE_NAME`
  from `go.mod`'s module name (or directory name) when empty, matching
  `tjo new -d`, and reloads `.env` into the CLI config so the subsequent auth
  migration runs against the configured database rather than an empty path.
- **Stoppable MySQL and PostgreSQL session cleanup goroutines (`#124`)**:
  database-backed session stores (`mysql`, `mariadb`, `postgres`) now disable
  scs's internal unstoppable cleanup goroutine and run a context-cancelled
  sweep stopped synchronously by `session.Stop` during `Tjo.Shutdown` before
  closing the database pool.

## [0.16.0] - 2026-12-18

One logging pipeline for the application layer. The core, the HTTP server's
own errors and all generated code log through `LoggingService.Logger`. Packages
that have no access to it (jobs, websocket, render, security, database seeding)
and the debug request logger still write plain lines through the standard
`log` package; that is #135.

### Upgrading from v0.15.0

`go get github.com/jimmitjoo/tjo@v0.16.0`. Nothing else is required: the
`Logging.Info` and `Logging.Error` fields still exist and existing handlers
compile. Their output is now structured log lines at `INFO` and `ERROR`, so
anything that parses the old plain lines needs to follow. New code should call
`Logging.Logger` directly.

### Changed

- **Single structured logging pipeline (`#110`)**: removed `startLoggers()` and
  all dual-logger fallback branches in `tjo.go`, removed the noisy
  `"SessionLoad called"` log line in `middleware.go`, replaced global
  `log.Println` in `migrations.go`, and routed `http.Server.ErrorLog` through
  `LoggingService.Logger` via `(*logging.Logger).StdLogger` and
  `(*LoggingService).ErrorLog()`.
- **Deprecated `LoggingService.Info` and `LoggingService.Error` (`#110`)**:
  kept as `*log.Logger` adapters that forward directly to
  `LoggingService.Logger` at `INFO` and `ERROR` levels so handlers generated
  before v0.16.0 keep compiling while emitting structured logs. All embedded
  skeleton and code-generation templates now call `Logging.Logger` directly.

## [0.15.0] - 2026-12-17

A release about the core rather than features. The core no longer links what
an application did not ask for (656 packages down to 312), runs from its binary
alone, mounts its own security layer, has one data access path that takes a
context, and keeps jobs in the database when there is one. The repository is
one Go module, and the project skeleton ships inside the CLI.

### Upgrading from v0.14.0

In this order. Each step names the section below with the details.

1. **One module.** Before anything else:

   ```bash
   go get github.com/jimmitjoo/tjo@v0.15.0 \
     github.com/jimmitjoo/tjo/email@none github.com/jimmitjoo/tjo/otel@none \
     github.com/jimmitjoo/tjo/sms@none github.com/jimmitjoo/tjo/websocket@none \
     github.com/jimmitjoo/tjo/llm@none
   ```

   Without it, step 2 fails with `ambiguous import`. Go 1.26 is the floor; the
   go command fetches it if yours is older.
2. **Register the services you use** as modules in `bootstrap.go`:
   `email.NewModule()`, `sms.NewModule()`, `otel.NewModule()`,
   `s3filesystem.NewModule()`, `miniofilesystem.NewModule()`,
   `badgercache.NewModule()`. `New` stops with an error that names the missing
   import when `.env` selects a service no module provides. See *the core
   imports no opt-in module*.
3. **Delete `security.SecureMiddleware`** from `routes.go`, with
   `securityConfig()`. The framework mounts the headers, CORS and a body cap
   itself. See *the framework mounts the security headers*.
4. **Set `KEY`** wherever `DEBUG` is false. An empty one stops `New`.
5. **Pass a context to every query.** `Get`, `Insert`, `Update`, `Transaction`
   and the rest take `ctx` first; the compiler lists every call. Models
   generated by v0.14.0 keep working on upper/db. Before `tjo make model` or
   `tjo make auth` in an existing project, add the skeleton's `data/db.go`. See
   *one way to query*.
6. **With a database, jobs live in `tjo_jobs`.** Workers start in `Start`
   (`ListenAndServe` calls it), payload numbers come back as `float64`, and
   handlers should be idempotent and honour their context. See *with a
   database, the job queue is the database*.
7. **Signed links sent before the upgrade stop working**, once: activation
   and password-reset links use a new format. See *`urlsigner` moves to stdlib
   HMAC*.
8. **Renamed helpers:** `Tjo.ReadJson`, `WriteJson` and `WriteXML` become
   `api.ReadJSON`, `api.JSON` and `api.XML`; `Validation.SanitizeHTML` and
   `SanitizeRichText` become `sanitize.HTML` and `sanitize.RichText`.
9. **SQLite with a relative `DATABASE_NAME`:** `New` no longer creates
   `data/`, `migrations/`, `logs/` or `tmp/`. `tjo deploy` and the generated
   Dockerfile provide `data/`; a database an earlier release created inside
   its own release directory has to be copied to `shared/data` by hand. See
   *`New` creates nothing*.
10. **Reinstall the CLI** (`go install github.com/jimmitjoo/tjo/cmd/tjo@v0.15.0`).
    It refuses to generate code into a project that requires an older
    framework than it does, so upgrade the project first.

### Breaking: one module

`email`, `llm`, `otel`, `sms` and `websocket` are packages of
`github.com/jimmitjoo/tjo` now, not separate Go modules. Run this once when
upgrading, before anything else:

```bash
go get github.com/jimmitjoo/tjo@v0.15.0 \
  github.com/jimmitjoo/tjo/email@none github.com/jimmitjoo/tjo/otel@none \
  github.com/jimmitjoo/tjo/sms@none github.com/jimmitjoo/tjo/websocket@none \
  github.com/jimmitjoo/tjo/llm@none
```

Without it, the first file that imports one of those packages (which the
module registration below asks you to do for mail, SMS and tracing) fails with
`ambiguous import: found package github.com/jimmitjoo/tjo/email in multiple
modules`, because the old module is still in your `go.mod` and the framework
now contains the same package. `go mod tidy` alone does not remove it. Checked
against a project generated by the v0.14.0 CLI: it builds as it is, fails with
that error once it imports `email`, and builds, vets and tidies cleanly after
the line above.

Nothing else changes for an application. An application that does not import
`email` still does not link its mail vendors: the go command links packages,
not modules.

Why: six modules tagged in lockstep cost a workspace in which `go test ./...`
silently skipped five of them, a release that tagged only the root and left
half of itself unpublished, and, once the modules depended on the framework, a
release order in which the framework had to be tagged before the modules could
be. One module has none of that.

### Breaking: the core imports no opt-in module (#97)

The readme said "import only what you need", and the core imported every
opt-in module itself. The core package linked 656 packages and a freshly
generated default application 661, among them the AWS SDK, MinIO, three mail
vendors, Badger and the OpenTelemetry SDK, whether the application used them
or not. The core now links 312 and the generated default application 317.
`TestCoreLinksNoOptInModule` fails if a package under `github.com/aws/`,
`github.com/minio/`, `github.com/dgraph-io/`, `go.opentelemetry.io/`, a mail
vendor, or one of the opt-in modules comes back.

The core declares what it needs (`tjo.Mailer`, `tjo.SMSSender`, `tjo.Tracer`,
`cache.Cache`, `filesystems.FS`) and a module passed to `New` provides it.
`Module.Initialize` takes `*tjo.Tjo` instead of `any`.

**Upgrading:** for each service the application uses, add the import and pass
the module to `New` in `bootstrap.go`. A generated `bootstrap.go` lists these
lines in a comment.

| Service | Import | Pass to `app.New` | Provides | Without it |
|---|---|---|---|---|
| Mail | `github.com/jimmitjoo/tjo/email` | `email.NewModule()` | `app.Background.Mail` | `SMTP_HOST` or `MAILER_API` set: `New` fails. Otherwise sending returns `tjo.ErrNoMailer` |
| SMS | `github.com/jimmitjoo/tjo/sms` | `sms.NewModule()` | `app.Background.SMS` | `SMS_PROVIDER` set: `New` fails. Otherwise sending returns `tjo.ErrNoSMSSender` |
| Tracing | `github.com/jimmitjoo/tjo/otel` | `otel.NewModule()` | `app.Logging.Tracer` | `OTEL_ENABLED=true`: `New` fails |
| S3 | `github.com/jimmitjoo/tjo/filesystems/s3filesystem` | `s3filesystem.NewModule()` | `app.Data.Files` `"s3"` | `S3_BUCKET` set: `New` fails |
| MinIO | `github.com/jimmitjoo/tjo/filesystems/miniofilesystem` | `miniofilesystem.NewModule()` | `app.Data.Files` `"minio"` | `MINIO_SECRET` set: a warning at startup |
| Badger cache | `github.com/jimmitjoo/tjo/cache/badgercache` | `badgercache.NewModule()` | `app.Data.Cache` | `CACHE=badger`: `New` fails, also beside `SESSION_TYPE=redis` |

For example:

```go
app.New(path, email.NewModule(), badgercache.NewModule())
```

- MinIO is a warning rather than an error because every `.env` that `tjo new`
  generated until now carries live `MINIO_*` values for the container in
  `docker-compose.yml`, used or not. New projects get those lines commented
  out, and `MINIO_USESSL` in the generated `.env` is corrected to
  `MINIO_USE_SSL`, the name the configuration reads.
- `app.Background.Mail` is a `tjo.Mailer`: code that wrote to
  `app.Background.Mail.Jobs` and read `Results` calls
  `app.Background.Mail.Send(ctx, msg)`. `email.Message` is an alias of
  `tjo.MailMessage`, and `email.Module.Send` takes a context first.
- `app.Logging.OTel` is gone; keep a reference to the module and use
  `module.Provider`. The module builds a tracer only when tracing is enabled,
  so a service name without `OTEL_ENABLED=true` needs no collector, and it
  reads settings that are only in `.env`. Both `OTEL_ENABLE_METRICS` and the
  module's old `OTEL_METRICS_ENABLED` enable metrics.
- `cache.BadgerCache` moved to `badgercache.Cache`. Its `Set` returns the
  error of a failed write; it returned nil.
- `tjo make auth` passes `email.NewModule()` to `app.New` in `bootstrap.go`,
  because the handlers it writes send mail.
- The Redis cache stays in the core, because the Redis session store needs the
  same client.

### Breaking: the framework mounts the security headers, and refuses an empty `KEY` (#93)

Two controls existed only if the application remembered them (#93).

**Security headers and CORS.** They were one line in the skeleton's
`routes.go`. An application that did not start from the skeleton, or lost the
line in a refactor, served without CSP, frame protection or `nosniff`, and
nothing failed. `tjo.New` now mounts the headers on every router, outside the
session and CSRF middleware, from `security.ProductionSecurityConfig()` or, with
`DEBUG=true`, `security.DevelopmentSecurityConfig()`. CORS is added when
`CORS_ALLOWED_ORIGINS` names an origin; with none, preflights still reach
`api.CORS` or the application's own CORS middleware. Adjust the policy through
`app.HTTP.Security` after `New`; turn it off with
`app.HTTP.DisableSecurityMiddleware()`, never by omission. `PATCH` is now among
the default CORS methods.

Request bodies are capped at `app.HTTP.Security.MaxRequestBytes`, 32 MiB by
default (it was 10 MB in `SecureMiddleware`, which at the root refused the admin
panel's uploads). The default leaves out `SecureMiddleware`'s 30 second handler
timeout: `http.TimeoutHandler` can neither flush nor hijack, so on the root
router it breaks every SSE stream and WebSocket upgrade. Applications built from
the skeleton had both problems. Tighten the cap and add a timeout per route
where they fit.

The root CORS layer answers only for the origins in
`app.HTTP.Security.AllowedOrigins` and lets every other request through, so an
API group can allow more origins than the application as a whole.
`CrossOriginProtection` trusts that same list. It used to read
`CORS_ALLOWED_ORIGINS` for itself, and an origin added in code could preflight
but not send. `tjo make auth` finds the `routes()` method by parsing the file
and no longer depends on a comment being where the skeleton put it.

**Upgrading:** delete this line from `routes.go`, and the `securityConfig()`
method with it:

```go
a.App.HTTP.Router.Use(security.SecureMiddleware(a.securityConfig()))
```

Left in place it runs a second time behind the framework's layer and logs a
warning once. The headers still come out as the application set them, but CORS
preflights are answered by the outer layer, so customised CORS methods or
headers belong in `app.HTTP.Security`. `tjo make auth` accepts both layouts.

**An empty `KEY` is an error outside debug mode.** The length check ran only
when a key was set, and `urlsigner` signed activation and password-reset links
with an empty secret, so anyone could forge them. An application with an empty
`KEY` and `DEBUG=false` now stops in `tjo.New` with a message naming the
variable (`Config.RequireEncryptionKey`). The CLI loads the same configuration
and does not refuse, so `tjo make key` and `tjo migrate` work in a project that
has no key yet. `tjo new` has always generated one.

### Breaking: `New` creates nothing, and views and migrations can come from the binary (#95)

A tjo application could not run from its binary alone (#95). `New` created nine
folders and an empty `.env` in its root, then required that `.env` even when
systemd or a container had already set every variable, and read views and
migrations from disk. `tjo deploy` had to copy them beside the binary, and a
read-only root filesystem was out of the question.

- `Tjo.Views` and `Tjo.Migrations` are `fs.FS` fields. Set before `New`, Jet,
  Go templates and `MigrateUp`/`MigrateDownAll`/`Steps`/`MigrateForce` read from
  them; left nil, they read `RootPath/views` and `RootPath/migrations` as
  before. Migrations run through golang-migrate's `iofs` source.
- `New` no longer creates directories or `.env`. A missing `.env` is not an
  error.
- `tjo deploy` stops copying `views` or `migrations` when a `//go:embed`
  directive in the project names the directory.
- `Tjo.Migrate()` applies the pending migrations from `Tjo.Migrations` to the
  configured database, so the binary can migrate itself on a server that has
  no `migrations/` beside it: `./myapp migrate`, once `main` handles the
  argument. `MigrateUp` could not be that call. It wants a golang-migrate URL
  the application cannot build, and it returns an error when there is nothing
  to do and when the directory holds no migration yet. `tjo migrate` still
  reads from disk and stays the development command. `tjo deploy` does not run
  the step; see [docs/configuration.md](docs/configuration.md#migrating-on-the-server).
- The skeleton embeds both.

**Upgrading:** an application that relied on `New` creating `migrations/`,
`email/`, `tmp/` or `logs/` has to create them, or keep them in the repository.
The `tjo make` commands now create the folders they write into; `tjo make mail`
did not, and failed in a project that had never booted.

With SQLite and a relative `DATABASE_NAME`, the database lives in
`RootPath/data`, which `New` used to create. A deploy into a fresh release
directory therefore started on a new, empty database each time without saying
so. `New` now stops with an error naming the missing directory, and the two
deploy paths provide it:

- `tjo deploy` keeps one `shared/data` beside `releases/` and links it into
  every release as `data`, so the database outlives the release that created
  it. The first deploy with this version starts from an empty `shared/data`:
  a database that an earlier release created in its own `data/` is still in
  that release directory and has to be copied over by hand.
- The generated `Dockerfile` creates `/root/data`, and `docker-compose.yml`
  mounts the named volume `app_data` there.

An absolute `DATABASE_NAME` is used as it is and needs neither.

### Breaking: one way to query, and it takes a context (#94)

The readme taught the query builder, `tjo make model` generated upper/db, and
`database.Model` was a third, map-based API. No request deadline or
cancellation reached any of them. There is now one path: build with
`QueryBuilder`, read with `database.All` / `database.One`, and pass the
request's context to every call.

- **Every executing method takes `ctx context.Context` first:** `Get`, `Count`,
  `Exists`, `Insert`, `Update`, `Delete`, `SoftDelete`, `Restore`,
  `ForceDelete`, `Raw`, `RawExec`, `Chunk`, `ChunkByID` and `Transaction`
  (which now uses `BeginTx`). Add `ctx` (`r.Context()` in a handler) at each
  call; the compiler finds them all.
- **The `DB` interface** is now `QueryContext`, `QueryRowContext` and
  `ExecContext`. `Prepare` and the unused `TxBeginner` are gone. `*sql.DB` and
  `*sql.Tx` satisfy it as before.
- **`QueryBuilder.First` is removed.** It returned a `*sql.Row` and discarded
  the builder's validation error, so a rejected identifier ran whatever SQL
  was left. Use `database.One[T](ctx, qb)`, which returns `sql.ErrNoRows` when
  there is no row.
- **`database.Model` is removed** (`NewModel`, `Find`, `All`, `Create`,
  `Update`, `Delete`, `Query`). It had no callers in the framework. Its
  automatic `deleted_at IS NULL` filter is now written where you read:
  `.WhereNull("deleted_at")`, or a scope.
- **Generated code no longer uses upper/db**, and `go.mod.txt` no longer
  requires it. Each model is a row struct plus a `<Name>Model` that holds the
  application's `data.DB`; every method takes `ctx` first (see
  `docs/query-builder.md#models-in-an-application`). The project skeleton
  replaces its package-global upper/db session with `data.DB`,
  built by `data.NewDB(pool, databaseType)` and passed to `data.New`, so
  `bootstrap.go` no longer has a setup step that has to be fatal.
- **Existing projects:** code already generated keeps working on upper/db;
  nothing rewrites it. Before running `tjo make model` or `tjo make auth`
  from this CLI in a project created by v0.14.0 or earlier, copy the new
  skeleton's `data/db.go` (keep the old session alongside it while old models
  still use it), change `data.New` to take a `data.DB`, and in
  `bootstrap.go` call `data.New(data.NewDB(app.Data.DB.Pool,
  app.Config.Database.Type))`. Otherwise the generated code references a
  `DB` the project does not have and does not compile.

#### Added with it

- `database.All[T]` and `database.One[T]` scan rows into structs by `db` tag,
  into pointers to structs, or into single-column values. Unknown columns are
  ignored, so a migration that adds one does not break the binary deployed
  before it; NULL becomes the zero value. Standard library reflection, no new
  dependency.
- `database.Values(v)` turns a tagged struct into the column map `Insert` and
  `Update` take, leaving out `omitempty` fields that hold their zero value.
- `QueryBuilder.InsertGetID(ctx, data)` returns the new row's id, with
  `RETURNING id` on PostgreSQL, whose drivers do not implement
  `LastInsertId`.
- A builder created with a nil `*sql.DB` fails its queries with
  `database.ErrNoConnection` instead of panicking. It still builds SQL.

#### Fixed along the way

- **`Table` on a builder that already has a table starts a new statement.** The
  builder kept its conditions, so the second `tx.Table(...).Where(...)` inside
  `Transaction` matched nothing and returned no error. The transfer example in
  the query builder documentation debited one account and credited none.
- `All` refuses a result where one column name appears twice for the same
  field (a JOIN without aliases let the last one win), and a struct with no
  `db` tag at all. A model that embeds `*Base` scans. `Values(nil)` no longer
  panics, and `Insert` and `Update` refuse a statement with no columns.
- `tjo make model` and `tjo make migration` work in a project that has not run
  yet, on SQLite and MariaDB as well: there was no SQLite migration template,
  the MySQL one held PostgreSQL syntax, and the template was looked up by
  driver name.
- The MySQL and SQLite auth migrations call the tokens column `first_name`, as
  the PostgreSQL one and the `Token` model do. Inserting a token failed on
  both.
- A `tjo` that pins a newer framework than the project requires refuses to
  generate Go code there, and says which of the two to upgrade. It used to
  write code that did not build and exit 0.

#### Verification

A test runs every executing method with a cancelled context and requires
`context.Canceled` with the table untouched, and another cancels a `Count`
over a view that would run for minutes. Pointing `Count` back at
`context.Background()` makes the first fail and the second hang. The generated
user, token and post models were run against PostgreSQL 17 (create, activate,
lookup with token, TOTP, password hash, update, token insert and validation,
post CRUD). On SQLite only the user model ran clean: see Known gaps. All four
starters were scaffolded, extended with `make auth`, `model`, `controller`,
`handler` and `api-controller`, and built, vetted and tested. MySQL was not
run.

#### Known gaps, not fixed in this release

All predate this change; upper/db hit the same ones.

- The blog starter's generic posts migration uses `id SERIAL PRIMARY KEY`,
  which on SQLite is not an alias for the rowid: `id` stays NULL.
- `SoftDelete` binds the string `"NOW()"` as a parameter rather than a
  timestamp. `Chunk` and `ChunkByID` drop the dialect (and so emit `?` on
  PostgreSQL), and `ChunkByID` never advances past the first chunk.

### Breaking: with a database, the job queue is the database (#98)

`tjo.New` wired the in-memory `JobManager` whatever was configured, while
`jobs.SQLQueue`, the queue with transactional enqueue, settling and parking
that the readme describes, was wired by nothing (#98). Queued jobs died with
the process, and a durable workflow was lost at its first `Sleep`.

- With a database configured, `New` creates `tjo_jobs` and the workflow
  tables, and every queue name is an `SQLQueue`. `app.Background.Queue` is the
  default queue (for `PushTx` and the ops dashboard) and
  `app.Background.Workflows` the checkpoint store. `MemoryQueue` remains for
  applications without a database.
- `JobManager.RegisterWorkflow` registers a handler as a workflow. `Enqueue`
  refuses one onto a queue that cannot park, with `jobs.ErrCannotPark`, instead
  of losing it at its first `Sleep`.
- `ManagerConfig.NewQueue` chooses the queue behind a name.
- **Workers start with `Start`**, which `ListenAndServe` calls, not in
  `NewJobManager`. On a durable queue a worker started in the constructor
  claimed last run's jobs before the application had registered their
  handlers, and failed them.
- A queue that settles keeps failed jobs at status `failed`, so it gets no
  `dead_letter` queue.
- Each worker polls the table once a second while idle, so an application with
  a database issues `JOB_WORKERS` small claim queries per second from
  `ListenAndServe` on, handlers registered or not. Lower `JOB_WORKERS` if that
  matters.
- `JOB_ENABLE_PERSISTENCE` and `JobManager.SetPersistence` are deprecated and
  ignored by `New`. They copied in-memory jobs to a table and never read them
  back; with a database the table is now the queue.
- **`Settler.Complete` and `Parker.Park` take the job, not its ID**, and return
  `jobs.ErrLeaseLost` when the caller no longer holds it. An ID cannot say
  which claim is asking, so a call by ID could not be fenced. Code that calls
  `queue.Complete(ctx, job.ID)` stops compiling: pass the job `TryPop` or `Pop`
  returned.
- `jobs.Leaser` is new: `Lease`, `Extend` and `Release`. `Worker` uses it to
  keep a claim while a handler runs and to give a job back at shutdown.
  `JobManager.Shutdown(ctx)` and `WorkerPool.Shutdown(ctx)` are new, and
  `Tjo.Shutdown` passes its context on.

#### Upgrade notes for an application that gets the SQL queue by this change

- **Nothing runs until `Start`.** `ListenAndServe` calls it. An application
  that serves some other way, or a command-line program that only enqueues,
  has to call `app.Background.Jobs.Start()` itself, after registering its
  handlers, or jobs wait in the table.
- **Payload numbers come back as `float64`.** The payload is stored as JSON, so
  an `int` put in is a `float64` taken out: `job.Payload["n"].(int)` panics and
  `jobs.GetPayload[int]` returns an error, where the in-memory queue handed
  back the value it was given. `job.GetPayloadInt` accepts both. An integer
  above 2^53 (a snowflake ID, `UnixNano`) does not survive at all: it is
  rounded. Put those in the payload as strings.
- **Delivery is at least once, and a handler has to honour its context.** A
  claim lasts `LockTimeout` (five minutes) and the worker extends it every
  third of that while the handler runs. If it cannot, because the database was
  unreachable for most of five minutes or the process was frozen, the
  handler's context is cancelled with `jobs.ErrLeaseLost` as its cause and
  another worker runs the job. Nothing the first handler reports afterwards is
  written, but what it did elsewhere before it noticed is done. Make handlers
  idempotent, and stop when `ctx` is done.
- **A job abandoned on its last attempt is `failed`, not run again.** When a
  worker dies mid-job the attempt it was on counts. A job with attempts left
  goes back to the queue after `LockTimeout`; one with none, which is every
  job enqueued with `MaxAttempts = 1` whose worker crashed, becomes `failed`
  with `last_error` saying it was abandoned, and waits for `Retry` in the ops
  dashboard. A clean shutdown is different: it gives jobs in flight the
  remaining shutdown time, then returns what is still running to the queue
  without counting the attempt.
- **Completed rows are kept.** Nothing prunes `tjo_jobs`, or the checkpoints in
  `tjo_workflow_steps` and `tjo_workflow_events`. Polling does not read
  settled rows, so the cost is disk and the ops dashboard's counts, not
  throughput. Delete them on your own schedule, for example
  `DELETE FROM tjo_jobs WHERE status = 'completed' AND updated_at < ?`.
- **A backlog is claimed slowly on MySQL.** Each claim sorts the waiting rows
  of its queue, and on MySQL the locking read holds every row it sorted, so
  other workers find nothing to claim and wait a second. Eight workers drained
  2000 no-op jobs in 0.8 s on SQLite, 1.2 s on Postgres 16 and 15 s on MySQL
  8.4. Each job still ran exactly once. Fixing it needs a schema change (one
  claimable status and an index in claim order) and is not in this release.
- **Instances sharing a queue need clocks that agree** to well within
  `LockTimeout`: a claim is timed by the instance that writes it.
- **A role without schema rights can run the application** once the tables
  exist: no DDL is sent when `tjo_jobs`, its index `tjo_jobs_claim` and the
  two workflow tables are there. If the role may not create them, the error
  from `New` carries the statement to run as one that may.
- A MySQL `tjo_jobs` created before this release has `DATETIME` columns, which
  keep whole seconds. It works, with jobs enqueued in the same second claimed
  in no particular order. New tables use `DATETIME(6)`.

### Breaking: `urlsigner` moves to stdlib HMAC (#108)

`urlsigner` no longer wraps `github.com/bwmarrin/go-alone` (unmaintained since
2019) and is now implemented directly with stdlib `crypto/hmac` and
`crypto/sha256`.

- **Outstanding signed links are invalidated once on upgrade.** The token
  format changed from `go-alone`'s `.timestamp.signature` to `?hash=<ts>.<mac>`
  (URL-safe base64, unpadded), so activation and password-reset links issued
  before upgrading to v0.15.0 will be rejected (generated activation links
  normally live for 24 hours).
- **`Signer.Verify(token, maxAge)`** is the new single check that verifies the
  MAC in constant time before enforcing expiry, returning `ErrInvalidToken` or
  `ErrExpiredToken`. Existing `VerifyToken` and `Expired` methods keep their
  signatures so existing callers compile unchanged.
- **`Expired` now verifies the MAC before trusting the timestamp**, and
  verification fails closed (`ErrInvalidToken`) when `Signer.Secret` is empty.
- `github.com/bwmarrin/go-alone` is removed from `go.mod` and `go.sum`.
- A signature has one spelling. The MAC is decoded strictly; the last base64
  character carries two bits that are not part of it, and four spellings of
  each signature verified.

### Breaking: JSON helpers move to `api`, HTML sanitization to `sanitize` (#112)

- **`Tjo.ReadJson`, `Tjo.WriteJson`, `Tjo.WriteXML` and
  `tjo.ErrDuplicateJSONKey` are removed** from the root package. Use
  `api.ReadJSON` (same 1 MiB cap, duplicate-key check and single-object
  enforcement, returning `api.ErrDuplicateJSONKey`) and `api.JSON`,
  `api.RawJSON`, `api.XML` or `api.Unauthorized` instead. Generated `auth-token`
  middleware now calls `api.Unauthorized`.
- **`Validation.SanitizeHTML` and `Validation.SanitizeRichText` move to the
  opt-in `sanitize` package** (`sanitize.HTML` and `sanitize.RichText`). The
  root package no longer imports `github.com/microcosm-cc/bluemonday` or its
  HTML/CSS parser dependencies.
- **`tjo.NewValidation(ctx)` and `Validation.RequiredValue(field, value)`**
  allow validating fields decoded from JSON structs without `*Tjo` or
  `url.Values`.

### Added: `tjotest`, an application inside a test (#96)

The framework's rule is to test through the router, and applications had no
way to (#96). The generated handler test opened with `t.Skip` until someone
wrote a `setupTestApp`, `tjo make handler` generated no test at all, and the
tests that did run called handlers directly, with no session or CSRF on the
path. The root cause was #95: `New` needed a directory and a `.env`.

`tjotest.New(t)` returns a started application on a temporary SQLite file, the
in-memory session store and capturing mail and SMS fakes, shut down by
`t.Cleanup`. `Get`, `Post` (with the session's CSRF token) and `Do` go through
the real router and keep cookies between requests. `tjo make handler` and
`tjo make controller` generate tests that use it and are not skipped; the API
controller's drift test still calls handlers directly, which is its purpose.

The framework's middleware is on the request path, and the application's views
are, read from `views/` beside the module's `go.mod`. The application's own
`routes.go` is not, from a test in package `handlers`; the readme shows how a
test in package `main` puts it there. `render.Render.OnError` is new: it is
told about every view that failed to render, and `tjotest` uses it to fail the
test where a generated handler would have answered 200 with an empty body.

### Changed

- **The project skeleton is now embedded in the `tjo` CLI.** `tjo new` extracts
  the skeleton directly from the binary instead of cloning
  `github.com/jimmitjoo/tjo-bare` over the network, so scaffolding works offline
  and always matches the CLI's framework version. `github.com/go-git/go-git/v5`
  and fifteen transitive indirect dependencies have been removed from the root
  `go.mod`. Generated projects no longer include `tjo-bare`'s internal
  `.github/workflows/build.yml` drift-check workflow; its smoke test and CSS
  sync check now run in this repository's `scaffold` CI job.

- **The Go floor is 1.26** (was 1.25), in the framework and in the `go.mod` that `tjo new`
  writes. Go 1.25 left upstream support when 1.27
  was released, and `golang.org/x/net`, `golang.org/x/crypto` and OpenTelemetry
  now declare `go 1.26.0` in every release that carries their security fixes.
  Twelve advisories with a call path from the root module could not be fixed
  under the old floor. Upgrading the framework raises the `go` line of the
  application's own `go.mod` to 1.26, and the go command fetches that toolchain
  when the installed one is older. With `GOTOOLCHAIN=local` it stops instead
  and says which version it needs.
- The framework's own tests no longer need cgo: `mattn/go-sqlite3` is gone
  from `go.mod`, and `CGO_ENABLED=0 go test ./...` passes (#106).

### Security

- The pinned toolchain is go1.26.12, and `golang.org/x/net`, `x/crypto`,
  `x/text`, OpenTelemetry, gRPC, `klauspost/compress`, `go-jose` and `go-git`
  are at versions with no advisory that govulncheck can reach from the
  framework. Before this, a scan found 34 in the root module.

### Fixed

- **A `tjo` installed with `go install` did not know its own version.** Only the
  release build injected one, so `go install github.com/jimmitjoo/tjo/cmd/tjo@v0.14.0`
  produced a binary that printed `dev` for `tjo version` and had `tjo new` clone
  the skeleton's default branch instead of the matching tag. The CLI now falls
  back to the module version the go command records in the binary. A build from
  a checkout that is not exactly on a release tag is still `dev`. Binaries
  already installed are unchanged: reinstall to get the fix.
- `SQLQueue.Pop` claimed under one fixed name, and the SQLite claim reads its
  row back by that name. With several workers one job ran twice and another
  stayed claimed until its lock went stale: 17 distinct jobs out of 40 in the
  new test against the old code.
- SQLite connections from `OpenDB` had no busy timeout, so two simultaneous
  writes failed at once with `SQLITE_BUSY`. A worker that could not record a
  completed job left it claimed, to run again. `OpenDB` now sets
  `busy_timeout(5000)` unless the DSN sets one.
- `SQLQueue.Migrate` failed on MySQL, which has no `CREATE INDEX IF NOT
  EXISTS`, after creating the table. So every MySQL `tjo_jobs` made by it
  lacks the claim index. `Migrate` now adds the index to a table that exists
  without it.
- **With a database, `EnqueueIn` and `EnqueueAt` enqueued jobs that never
  ran.** `WithScheduledAt` marks a job `scheduled` and `SQLQueue` claimed only
  `pending` and `retrying`. A delayed job is now stored as `pending` with a
  `scheduled_at`; rows already stored as `scheduled` are claimed too.
- On SQLite a delayed, retried or parked job came due by the text of its time
  zone: stored in local time, compared against UTC. Every time the queue
  writes is now UTC. Rows written before this in another zone come due off by
  that zone's offset, once.
- **A job that ran longer than `LockTimeout` ran several times at once**, on
  every idle worker's next poll. `Worker` now extends the claim while the
  handler runs.
- **A worker that had lost its claim could still write the job's outcome.** A
  late `Fail` turned a completed row back into `retrying`. Every write a
  worker makes to a job it holds is now fenced on a token made for that
  claim, and changes nothing once the claim is gone.
- A settle the database refused over a lock (`SQLITE_BUSY`, a lock wait
  timeout, MySQL's deadlock victim) was not tried again, the row stayed
  claimed and the finished job ran again. It is now retried, which the fence
  makes safe.
- **A handler that panicked took the process down**, web server included, and
  the restarted process ran the same job into the same panic. A panic is now
  a failed attempt with the panic text in `last_error`.
- **Shutting down failed every job that was running**, by cancelling its
  handler and recording the cancellation as a failure. With `MaxAttempts = 1`
  that was the end of the job.
- A claim cut short by its caller's context (a worker being stopped is one)
  could stay claimed in the database with nobody holding it, an attempt
  spent, until `LockTimeout`. A claim now runs to its end once started, and
  `Pop` returns a job claimed as its context ended.
- A job abandoned on its last attempt was run again, at attempt 2 of 1, after
  every crash.
- **`New` failed at boot** when several instances started together on a new
  Postgres (`pg_type` collision, 30 times out of 30 with four instances), and
  on every start as a database role without schema rights. Both migrations
  now look before they create.
- On SQLite every poll read every row of the queue, completed ones included:
  57 ms a poll at 200,000 completed rows, now 0.1 ms.
- MySQL kept job and checkpoint times to the whole second.
- `Shutdown` wrote `Background.Mail.Jobs` while the mail listener read it, a
  data race.
- **`Shutdown` left goroutines running in an application that had not
  served**, and returned "job manager is not running" for it. Stopping a job
  manager with nothing running is now a no-op. The in-memory session store's
  sweep could not be stopped either: scs offers a `StopCleanup` that the race
  detector reports on every call, so `SESSION_TYPE=cookie` now uses a store of
  the framework's own, and `scs.New()` runs once per process. Session managers
  built by `session.InitSession` share a context key as a result: do not pass
  one request through two of them. The MySQL and PostgreSQL session stores
  have the same unstoppable sweep and are unchanged (#124).
- **`Delete` on S3 emptied the bucket (#109).** `s3filesystem.S3.Delete(items)`
  ignored `items` and deleted every object in the bucket, and `DeleteContext`
  did the same when given an empty list. The MinIO implementation of the same
  interface has always removed only the named keys, so code that worked there,
  or a list that happened to be empty, cost the whole bucket on S3. Both now
  delete exactly what they are given, and nothing for an empty list. There is no
  call left that empties a bucket; list it and pass the keys if that is what you
  want.
- **A view that failed to render answered 200** with an empty body, or with
  the half of the page written before the failure. Both renderers now render
  into a buffer and write only on success, and generated handlers answer 500
  (#122).
- A handler that rotates the CSRF token (the generated login does) sent the
  old one in `X-CSRF-Token` on its own response, so an AJAX client's next
  request got 403. The header is now written with the response, after the
  handler has run (#121).
- The generated `Dockerfile`, `air.toml` and deploy `Makefile` built
  `./cmd/web`, which no project has. They build `.` (#120).

## [0.14.0] - 2026-08-14

### Added — social login

Sign in with Google, GitHub, Microsoft Entra or any OpenID Connect provider
that publishes a discovery document. `tjo make auth` writes the handlers, the
routes and the buttons; a provider appears when its credentials are in `.env`
and not otherwise, so a project that has configured none shows a plain password
form rather than buttons that lead nowhere. See
[docs/social-login.md](docs/social-login.md).

**The decision worth reviewing is `auth.Resolve`, not the token exchange.** The
convenient behaviour — somebody signs in with Google, an account already uses
that address, so sign them into it — is an account takeover with a consent
screen: register an account at an identity provider using the victim's address,
sign in, be handed theirs. Trusting only the providers that verify addresses
does not fix it; it makes the flow exactly as safe as every provider it is ever
configured with, including the corporate OIDC issuer somebody adds in two
years.

So `Resolve` never merges on an email, regardless of `email_verified`. An
identity is attached to an existing account by exactly one route: somebody who
is already signed in, and has therefore proved the account is theirs, completes
a ceremony. Everything else is `NeedsLogin` or `NoAccount`. The identity key is
`(provider, subject)` and never the email, because an email changes and a
subject does not — keying on it means somebody who changes their address at the
provider signs into a stranger's account.

Also refuses to move an identity between accounts, and to unlink the last way
into an account. Support cannot undo the second one, because there is nothing
left to verify the owner with.

**State, PKCE and a nonce on every ceremony, none of them configurable**, since
a switch that turned one off would only ever be turned off by mistake. The
ceremony state is single-use in the generated handler: it holds the PKCE
verifier and the nonce, and leaving it in the session lets the same
authorization code be presented twice.

**`coreos/go-oidc` rather than hand-written JWKS verification.** This project
prefers the standard library and has removed four dependencies for it; this is
where that rule stops applying. Verifying an ID token means key selection,
algorithm restriction, rotation, and issuer, audience, expiry and nonce checks
— every one a place to be subtly wrong, and subtly wrong means accepting a
forged identity. Two of this project's four published advisories were in
hand-written authentication code. It costs one module the graph did not already
have.

Tested against a local test issuer serving real discovery, a real JWKS and
really signed RS256 tokens — including wrong ones: signed by a stranger's key,
minted for another client, expired, and carrying another ceremony's nonce. No
test calls a third-party API.

### Added — OpenAPI 3.1

An API described in Go beside the route it registers, and a document generated
from the routes that were actually registered. `tjo new -t api` and
`tjo make api-controller` produce it, with the tests that keep it honest. See
[docs/openapi.md](docs/openapi.md).

    r.Method("POST", "/invoices", api.Describe(api.Op{
        Summary:  "Create an invoice",
        Request:  NewInvoice{},
        Response: api.Envelope[Invoice]{},
        Status:   http.StatusCreated,
    }, h.CreateInvoice))

**No build step and no annotation comments.** swaggo is the popular Go answer
and it is a second language embedded in comments that nothing type-checks: a
renamed struct leaves the comment naming the old one, and it shows up when a
client developer reads the spec. A Go declaration is checked by the compiler,
renamed by a refactoring tool, and cannot reference a type that does not exist.

**The description sits on the handler, not in a middleware.** A middleware runs
per request, so it never learns the method and pattern it was registered under,
and every closure returned by one function shares a code pointer — so matching
them against `chi.Walk` afterwards cannot work. A named handler type can be
recovered by a type assertion, which is what makes the whole thing a hundred
lines instead of a parser.

**A declaration can still be false, so `api.CheckResponse` checks it.** Give it
what a handler actually wrote and it fails when the two have parted company —
a missing required field, an undeclared one, a wrong type, a wrong status. This
is also why `Op.Response` declares what is on the wire rather than the payload
inside it: `api.JSON` always wraps, so the usual declaration is
`api.Envelope[T]`, and the generator does not wrap for you.

**Not served by anything.** An API description is a map of the attack surface,
so `api.OpenAPIHandler` exists and nothing mounts it — the rule the ops
dashboard already follows. No Swagger UI is bundled, and no client generator:
that is what the document is for.

Schemas follow the JSON encoding rather than the Go struct — tags, `omitempty`,
promoted embedded fields, `time.Time` as `date-time`, `[]byte` as base64,
`any` as the empty schema, named types as components so a self-referential type
terminates in a `$ref`. Nullable is a type array, because 3.1 is JSON Schema
2020-12 and `nullable` was a 3.0 keyword.

### Added — HTTPS from the binary

`Server.TLS` serves HTTPS itself, with a certificate you have or one from Let's
Encrypt. Nil by default, and nothing happens when it is nil: most production
deployments terminate TLS upstream, and that is the right architecture for what
the generated docker-compose and nginx configuration describe. See
[docs/tls.md](docs/tls.md).

```go
app.Server.TLS = &tjo.TLSConfig{
    Hosts:    []string{"example.com"},
    CacheDir: "/var/lib/myapp/certs",
}
```

This is for one binary on one VM, which is what Go is good at and what
`tjo deploy` aims at. It also settles the HTTP/2 question the `sse` package
documents: browsers cap concurrent HTTP/1.1 connections at six, an SSE response
never completes, so six open streams deadlock everything else — and Go
negotiates HTTP/2 over TLS automatically, so a binary serving its own TLS needs
neither h2c nor a proxy.

**`Hosts` is required, not optional.** `autocert`'s default host policy permits
every hostname, so a manager without one attempts issuance for anything anybody
points at the server — a way for a stranger to burn a rate limit that belongs to
you, and Let's Encrypt counts per registered domain per week. A request for an
unlisted name is refused before an ACME order starts.

**`CacheDir` is required too**, and created `0700`. `autocert`'s zero-value
cache keeps nothing, so every restart re-issues — which works perfectly in
testing, where nobody restarts fifty times a week.

TLS-ALPN-01 and HTTP-01 are both configured, so a server with only 443 open
still gets certificates. The plain-HTTP listener answers the challenge path and
redirects everything else with a **308** — a 301 turns a POST into a GET and
drops its body. The challenge path is never redirected: that would make the
certificate a prerequisite for obtaining the certificate.

### Added — the profiler, behind the admin authorizer

`ops.Config{Profiler: true}` mounts a profiler as an admin page and links the
dashboard to it. An authorized operator runs
`go tool pprof http://host/_admin/p/pprof/heap`; everybody else gets a 404, not
a 403, which would confirm to somebody guessing that the path is a profiler.

Until now the answer to "the process is using four gigabytes" was to rebuild
with `net/http/pprof` imported and deploy that, which is the worst possible
moment to be changing the binary.

**Nothing is registered on `http.DefaultServeMux`.** That package's `init`
publishes `/debug/pprof/` there unconditionally, as a side effect of the import,
so anything else in the binary that serves the default mux — a library's metrics
endpoint, a health server somebody wired up in six lines — starts serving heap
dumps. A heap dump is whatever was in memory: session identifiers, tokens,
request bodies, decrypted secrets. A framework must not add an exfiltration
endpoint to a program as a side effect of being imported, so the handlers here
are written over `runtime/pprof` and `runtime/trace`, and a test asserts the
default mux is untouched.

**Its own permission.** `admin.ActionProfile`, deliberately absent from
`admin.DefaultPermissions` — reading the process's memory is a different
question from reading a table, and `RoleAuthorizer` refuses actions its map does
not mention, so granting it is written down rather than inherited.

`?seconds=` is capped at two minutes: unbounded, it holds a profiling session
open for as long as the caller likes and no second profile can start meanwhile.
No continuous profiling, no stored history, no flame graphs — `go tool pprof`
reads the endpoint, and that is the interface.

An admin page with a `Handler` may now serve a subtree (`/p/{page}/{rest...}`),
authorized by the page's own action. A page with a `Body` may not: a request
below a one-screen page is a request for something that does not exist.

### Added — a comparison table that can be contradicted

`docs/framework-comparison.md` was wrong in both directions for an unknown
number of releases: it claimed `SSE: No` from before the `sse` package existed,
`CSRF: Plugin` for two frameworks that ship it in core, and `MCP: 12 tools`
while the same file said 16 elsewhere. Every one was found by hand, once,
because somebody happened to look.

**Thirty rows that describe this repository are now asserted against it.** A row
saying No about something that exists fails the build, and so does a row saying
Yes about something that does not; the MCP row's number is checked against the
count of tools. The file lists which rows those are, and that list is checked
against the test — a listed row with no check fails, and so does a check the
file does not mention.

**`make comparison-check`** reads the star counts and last-push dates from the
GitHub API, reports which have drifted from what is written down, and names any
framework not pushed in a year. Not in CI: a job that depends on the GitHub API
is a job that goes red when GitHub does. It is in the release checklist instead,
and the landscape table is refreshed as of 2026-08-14.

Rows that cannot be asserted are marked as such, in three kinds: other
frameworks' rows, read from their repository trees on a stated date; the asset
pipeline, which is true of the skeleton repository and invisible from here; and
the editorial ones, because a generated comparison table is one nobody stands
behind.

### Fixed

- **HSTS was sent over plain HTTP.** RFC 6797 §7.2 forbids that, and the reason
  is practical: a site that sends HSTS before TLS works pins every visitor's
  browser to HTTPS for a year, cached client-side, and no server-side change
  undoes it. Enabling HSTS and enabling TLS are separate acts, and the first
  must not be able to break a site while the second is being arranged. It is
  now sent only over TLS, or behind a proxy that sets `X-Forwarded-Proto:
  https` — which is the common deployment and would otherwise lose HSTS
  entirely.
- **`tjo make api-controller` generated a file that did not compile**, and had
  for several releases. It referenced `api.Controller`, `api.NewController`,
  `api.NewValidationError`, `c.WriteJSON`, `c.ErrorJSON`, `c.ValidateStruct`
  and an `api.Response.Message` field — none of which the `api` package has
  ever had. The scaffold CI job runs `make controller` and `make handler` and
  had never run `make api-controller`; it does now. The template is rewritten
  against the package that exists, and described with `api.Op` in place of the
  swaggo comment blocks it carried, which nothing read.
- `auth.Microsoft` accepted three tenant forms that can never verify. Entra
  reports the tenant **id** as the issuer however the tenant is addressed, so
  only the GUID matches the URL it was configured with: a domain resolves to
  the GUID, and `common` and `organizations` resolve to the literal
  `{tenantid}` placeholder, since their real issuer depends on who signs in.
  The empty default was `"common"`. All three are now refused at start-up, with
  a message naming where to find a domain's GUID, and `"consumers"` is
  substituted for the tenant id it stands for so the friendly name works.
  Refusing rather than working around, because the workaround — disabling the
  issuer check — accepts tokens from every Entra tenant that exists.
- The GitHub provider requested the `user:email` scope and never spent it,
  while most GitHub users keep their profile address private. Every one of them
  produced an identity with no email, which made the generated sign-up create
  an account nobody could mail and then violate `users.email`'s unique
  constraint on the second such person. `GET /user/emails` is now read when the
  profile carries none, taking the primary address and only when GitHub has
  verified it — that one is the provider's own assertion, unlike the
  self-declared public field. The generated handler refuses to create an
  account from an identity with no address at all, rather than letting a
  constraint violation surface as "sign-in failed".

## [0.13.0] - 2026-08-06

The release that makes the framework usable outside English.

### Added — `i18n`

The framework's own strings are translatable, and so is anything an application
writes. English is the first language of about 5% of the world; until this
release every path a user saw produced English that could not be changed
without forking the templates.

**The decision that outlives the code is the catalogue format**, because it is
what translators are handed and what nobody migrates twice. JSON, one file per
locale, keyed by message key, with plural messages as an object keyed by CLDR
category.

**Plurals are the part that is easy to get wrong and expensive to fix later.**
`if count == 1` is right in English and wrong in most of the world: CLDR defines
six categories and languages use different subsets. A catalogue storing
`{singular, plural}` would have been broken for Polish before it shipped. The
test covers one form (Japanese), two (English), four (Polish) and six (Arabic)
against the same key, including the counts where Polish switches between `few`
and `many`.

**Negotiation matches rather than compares.** `sv-FI` selects `sv`, `pt-BR`
reaches `pt` before English. Query parameter beats cookie beats
`Accept-Language`, because a browser configured once in a hotel in 2019 is not a
preference. Responses carry `Content-Language` and `Vary: Accept-Language` —
without the second a shared cache serves one visitor's language to everyone.

**Placeholders are `{name}` substitution and deliberately not `text/template`.**
A catalogue is edited by translators, often through a web tool, and a format
that can execute is a format in which a translation can do something other than
translate.

**Right to left is a layout, not a translation.** The locale carries its
direction, the admin panel and the generated skeleton set `dir` from it, and
both use logical CSS properties. The admin panel has a test that fails if a
physical `border-left` comes back.

### Changed — every framework-produced string is a key

- **Validation**: thirteen messages an application could not change without
  forking `validator.go`. `ValidatorFor(ctx, data)` attaches the request's
  language.
- **The admin panel**: 22 strings, and `humanise()` — an English word-splitter
  that runs at reflection time where there is no request. It is now a fallback
  behind `admin.field.<table>.<column>`.
- **The ops dashboard**: 51 strings, including the prose that makes an empty
  panel honest, which is exactly the text that most needs translating.
- **The generated authentication flows**: fifteen flash and error messages, plus
  the login view's labels.
- **`tjo make auth`** registers the language middleware and its import.

### Added — `tjo make locale <tag>`

Writes a catalogue stub containing the keys the project actually uses, found by
walking its Go and Jet files. It merges rather than overwrites: a generator that
clobbered a translator's work would be used exactly once. Keys are left empty
rather than pre-filled with English, so a translator can see what is untranslated.

### Fixed

Three defects found by converting, all of the silent kind:

- **`localised.N` took an `int` and a row count is an `int64`.**
  `html/template` does not convert between them, so the admin list failed to
  render with "wrong type for value" — at runtime, inside the template.
- **`{{.T}}` inside a `{{with}}` block** binds the dot to the block's value, so
  the ops health panel called `T` on a string. The whole render errored, every
  note vanished, and nothing failed loudly.
- **`i18n.Message` had an unexported `plural` field**, so a message constructed
  outside the package rendered as empty. Plural-ness is inferred from the fields
  now. A struct whose zero value is subtly wrong from outside its own package is
  a struct that will be constructed wrongly.

### Verification

All six modules build, vet and pass with `-race`. Deterministic evals 5/5.
Verified over HTTP against a scaffolded application with a real database, which
is the only thing that proves it — a page that renders perfectly in one language
compiles just as well as one that renders in three:

```
en: Sign in          <html lang="en" dir="ltr">
sv: Logga in         <html lang="sv" dir="ltr">
ar: تسجيل الدخول      <html lang="ar" dir="rtl">
```

Two tests grep the generated handlers and the login view for the English that
used to be there. A flash message written as a literal compiles perfectly and is
invisible until somebody reads the application in a language it was not written
in.

### Only English is shipped

Deliberately. A framework that shipped a stale Turkish translation would be
worse than one that shipped none, because the stale one silently wins over the
source language. Translations of the framework's own 120 keys are welcome as
contributions.

## [0.12.0] - 2026-08-05

The AI layer, kept deliberately thin, and the harness for the experiment that
would tell us whether any of the agent work matters.

### Added — `llm`

A provider-agnostic layer over `openai/openai-go` and
`anthropics/anthropic-sdk-go`: chat with streaming, tool calling, structured
output, and embeddings. **Thin is the whole specification.**

Swapping providers is one line. Keeping that true means absorbing the places
the two APIs disagree rather than surfacing them — the system prompt is a
message on one and a top-level field on the other, `max_tokens` is optional on
one and required on the other, a tool result is its own role on one and a user
message on the other, and structured output is `response_format` on one and a
forced tool call on the other, with the tool's input lifted back into
`Response.Text` so the caller sees JSON either way.

Every test runs against both providers, because a test that passes on one and is
not run against the other is how they drift.

**Its own module**, like `sms` and `email`. The 2025 Go Developer Survey found
22% of Go developers building AI features; the other 78% should not carry two
vendor SDKs to get a router.

**Token accounting and nothing more.** Counts are emitted as `gen_ai.*` span
attributes on the span the call already produces. Cost *control* stays out
because the pattern has not converged — a framework that shipped a budget
enforcer in 2026 would be shipping somebody's guess. Prompts and completions are
deliberately not recorded: they are the user's data, and a tracing backend is
not where anyone expects to find them.

### Added — vector search in the query builder

pgvector on PostgreSQL and sqlite-vec on SQLite, as `Nearest` and
`NearestWithin`. This is the one part of the AI stack that has settled: the
embedding sits next to the row it describes.

The reason to keep it in the primary database is that the tenancy filter and the
similarity ordering compose into one statement. A separate vector store cannot
answer "the ten nearest documents belonging to this organization" without either
duplicating the tenancy model or over-fetching and filtering afterwards.

Index management stays out: `USING hnsw ... WITH (m = 16, ef_construction = 64)`
depends on the data, the recall target and the memory budget.

### Added — the greenfield experiment harness

`go run ./evals -greenfield -agent '...'` runs five phrasings that name no
language and no framework, three times each, from an empty directory, and
records what the agent reached for.

Nobody has published this. "LLMs Love Python" measured greenfield choice on the
2024-25 model generation; "What Claude Code Actually Chooses" is
methodologically excellent and every one of its four test repositories already
contained a framework.

**The number is not in this release.** It needs an agent and an API budget. It
is also worth saying in advance that Tjo will almost certainly not appear in the
results, and that publishing an experiment whose finding is "our framework is
invisible" is the point of running it.

### Changed

- `ORDER BY` in the query builder can carry parameters, which vector search
  needs. They are appended after `WHERE`'s and `HAVING`'s, matching the order
  the placeholders appear in the text.
- The module list grew for the first time since the workspace was created, so
  the six places that hardcode it all changed: `go.work`, the Makefile's test
  loop and `SUBMODULES`, both CI matrices, the scaffold job, and AGENTS.md.

### Decided

- **No sync engine or CRDT layer** (#79), closed as a decision. The hedge it
  proposed — SSE broadcast on change — shipped in v0.11.0. Revisit only with a
  concrete application that a sync engine solves and SSE does not.

### Known gaps, now written down

Three investigations were opened rather than guessed at:

- **The framework is English-only** (#83). There is no i18n layer, and
  framework-produced strings — validation messages, generated auth flows, the
  admin panel, the ops dashboard — are hardcoded English. The comparison table
  has said `i18n: No` all along; it is now the honest headline of the "cons"
  section rather than a row nobody reads.
- **No social login** (#85). Passwords, 2FA, passkeys, organizations and roles
  are covered; "sign in with Google" is not. The issue is mostly about the
  account-linking rules, because the token exchange is a day and linking on an
  unverified email is an account takeover.
- **gRPC: not gRPC, possibly Connect** (#84). Raw gRPC needs a build step this
  project has spent three releases not having, and browsers cannot call it. A
  Connect handler is an `http.Handler`, which makes it a different question.

### Verification

All six modules build, vet and pass with `-race`. `govulncheck` reports zero
reachable vulnerabilities across every module. No test in `llm` calls a live
API: every one runs against `httptest`, including both Examples.

## [0.11.0] - 2026-08-05

The release where the framework grew the two screens people pick a framework
for, and where authentication stopped being generated.

### Added — `admin`

Model-driven CRUD. Register a struct and a table and you have a list with
search, filters, sorting and pagination, and a form with an input per column
chosen from the field's Go type. Labels, which columns are searchable, which
are dates, which are foreign keys: all reflected off the model.

Django's admin is still the canonical reason people pick Django, and Go has had
nothing maintained — the largest project in the space had not been pushed to in
fourteen months. Filament's ~24% attach rate against Laravel is the evidence
that this is not a niche.

It refuses to serve until told who may use it. A panel with no authorizer
answers 404 to everything, because the failure mode of a permissive default is
a CRUD interface to the whole database published by someone who meant to
configure it later. Authorization is per record and per field, and it is
enforced where the work happens rather than where the button is drawn.

Columns whose names say they hold credentials — `password`, `token_hash`,
`totp_secret` — are hidden by default. An admin panel renders whatever is in
the table, so the first person to register a users model would otherwise
publish every password hash to whoever can reach it.

Relations, bulk actions, file uploads through the `filesystems` package, an
audit trail, and a slot for custom pages. Server-rendered with `html/template`
and inline CSS: no npm, no bundler, no CDN, and the only JavaScript is the
select-all checkbox.

### Added — `ops`

A self-hosted dashboard: errors grouped and counted, slow requests, slow
queries, queue depth, failed jobs with a retry and a discard, cron last-run,
and database health. No ingestion, no retention, nothing with a bill attached.

It is a page in the admin panel, so it inherits the panel's authorizer and its
rule that an unauthenticated visitor gets 404. A dashboard listing slow queries
and error messages is a description of the application's internals; served to
whoever finds the URL it is reconnaissance rather than operations.

Empty panels say **why** they are empty. "No slow queries" and "the database is
not instrumented" look identical and mean opposite things.

### Added — durable steps on the job queue

`Step` runs a function once and checkpoints its result. A replay — after a
crash, a retry, or a park — returns the stored result instead of running it
again, so a workflow that fails at step three re-runs step three and nothing
before it. `Sleep` survives a process restart; `WaitForEvent` parks on a human
approval for as long as it takes, because it is a row rather than a goroutine.

Two tables next to `tjo_jobs`. No Temporal cluster, no second service.

### Added — passkey ceremonies

The record format landed in v0.10.0 because it had a deadline attached; this is
registration and authentication over `go-webauthn`, challenge storage the
caller controls, multiple credentials per account, and revocation. Nothing
returns a go-webauthn type, so replacing the backend — with `crypto/passkey` if
golang/go#80663 lands for Go 1.28 — is a change to one file and no change at
all to the stored rows.

Tested by running the ceremonies against a virtual authenticator, not by
mocking them.

### Added — SSE broadcast

`sse.Broker` pushes a rendered fragment to every subscriber of a topic. A
subscriber that falls behind is dropped rather than waited for: one
backgrounded tab must not stop every other client from receiving.

### Changed — `tjo make auth` generates wiring, not security logic

No template decides anything about security any more. Twelve decisions moved
into the `auth` package: whether a password matches, at what cost it is hashed,
whether an inactive account is reported before or after the password is
checked, how a remember token is generated, stored, validated and expired, how
a session is promoted from a cookie, how a TOTP secret is made, whether a code
has been used before, and how a bearer token is minted, hashed and parsed.

`auth` gained TOTP (forty lines of standard library, with RFC 6238's own test
vectors), recovery codes, and remember-me. Neither needed a new store: both are
single-use, expiring, user-bound secrets consumed atomically, which is what
`ResetStore` was written to get right.

### Fixed

- **Remember-me stored the cookie's value in the database verbatim**, with no
  expiry, in a cookie that lasted a year. Reading that table was a working
  long-lived login for every user who had ticked the box — the same defect as
  the plaintext API tokens v0.7.0 fixed, arrived at independently in a second
  place. Tokens are now hashed, expiring and single-use, and rotate on every
  use.
- **The remember-me middleware promoted an anonymous session without renewing
  it**, and did not rotate the CSRF token. That is session fixation, on the one
  login path nobody was watching.
- **A TOTP code could be used as many times as it was presented** within its
  window. RFC 6238 §5.2 requires otherwise; a code seen over a shoulder or left
  in a log stayed good for up to ninety seconds.
- **`tjo make auth` had not been adding its routes for several releases.** The
  injection matched a marker the routes template stopped containing, so the
  command wrote the handlers, wrote nothing to `routes.go`, and reported
  success. Unreachable handlers compile, so neither the scaffold job nor the
  evals noticed. It now fails loudly instead.
- **Jobs on an `SQLQueue` ran forever.** A worker popped a job, ran it, and
  returned; nothing wrote the outcome back, so the row stayed claimed, the lock
  went stale, and the next worker ran the same job again — every five minutes,
  with nothing failing and nothing logged. `MemoryQueue` hid it, because Pop
  removes the job.
- **The activation branch of login ran before the password was verified**, so
  submitting a known address with any password produced a different response
  from an unknown one, and mailed an activation link to whichever address was
  asked for.
- **`SQLQueue.Oldest` returned nothing**, because `MIN(created_at)` loses
  SQLite's type affinity where a plain column reference keeps it. The scan
  failed, the error was swallowed, and the ops panel showed a dash while jobs
  sat in the queue.

### Added — the agent-facing surface

`llms.txt`, `llms-full.txt`, an Agent Skills bundle, a Claude Code plugin
marketplace, and an MCP tool serving the documentation of the installed
version. All of it leads with what models get *wrong* about this framework
rather than with a feature tour.

The eval suite gained a `-skills` flag so the A/B is one flag apart. **The
number has not been recorded**, because it needs an agent, an API budget and a
model to name, and a number published without those is worse than none.

### Verification

Every module built, vetted and tested. The `admin`, `ops` and `jobs` packages
are tested against SQLite and PostgreSQL. The generated authentication flows
were exercised over HTTP against a scaffolded application with a real database
— `go build` proves none of it, as v0.10.0's reset view demonstrated by
compiling cleanly while posting a field its handler did not read.

## [0.10.0] - 2026-08-05

Authentication, as a package you can import without importing the framework.

The reason to build this is architectural rather than featural. Val Town's
account of leaving Clerk gives three reasons and all of them are structural: a
5 req/s account-wide read limit, a vendor that wants to own the users table so
apps that join on users end up with two of them, and session refresh that calls
the vendor's servers — so **the vendor's outage takes the whole site down, not
just login**. Auth that runs in your process against your database has none of
those failure modes, and that is something a Go framework can say without
qualification.

### Added — `auth`

Storage stays yours throughout. The package provides verbs and declares
interfaces; it never owns a table. That is what makes it adoptable without
adopting Tjo.

- **Passwords** — bcrypt with cost upgrade on login, a rune-counted length
  policy following NIST SP 800-63B rather than composition rules, and a
  timing-equalised failure path.
- **Login** — `Authenticate` does the lookup and the comparison
  unconditionally, in that order.
- **Password reset** — single-use, database-persisted tokens bound to a user,
  separated by purpose, with `SQLResetStore` for PostgreSQL, MySQL and SQLite.
- **Organizations** — memberships, roles, permissions, invitations, and tenant
  scoping.
- **Passkey records** — stored in Valsorda's opaque interoperable format.
- **API tokens** — landed in v0.9.0, unchanged.

### The passkey format is a bet with a date on it

Filippo Valsorda opened [golang/go#80663, `proposal: crypto/passkey`](https://github.com/golang/go/issues/80663)
on 2026-07-31, targeting **Go 1.28**, alongside a proposal for an opaque record
format shaped like a PHC password hash:

```
$webauthn$v=1$transports=hybrid+internal$<base64 authdata>
```

Records are stored that way here. The application keeps a string and never
parses it, so the library behind it is replaceable without migrating
credentials — including replaceable by `crypto/passkey` if the proposal lands.

Ceremonies are not implemented yet. The format is the part with a deadline; the
flows can follow without the stored rows moving, which is the whole point.

Passkeys are an option, never the only route. The 2026 discourse is genuinely
negative — one thread ran to 781 comments in July — and account recovery is the
unsolved part. A framework that made passkeys the only way in would inherit that
problem on its users' behalf.

### Fixed

- **The scaffolded forgot-password endpoint was a user-enumeration oracle.**
  `PostForgot` looked the user up and then used `user.Email` regardless, and
  `ByEmail` returns `ErrUserNotFound` — so an unknown address produced a 500 and
  a known one a 303. Anyone could ask the form whether a given person had an
  account. Both now return the same response; verified against a running
  application.
- The scaffolded reset flow is rewired onto `auth.ResetPassword`. Generated
  handlers no longer decide whether a token is valid, how a password is
  compared, or when tokens are invalidated.

### On tenancy

Multi-tenancy is implemented as organizations inside auth rather than as a
tenancy layer, because the three questions it actually asks — which organization
is this request acting as, is this person a member, what may they do — are
session questions. `stancl/tenancy` and `django-tenants` are complicated because
they solve database-per-tenant routing; most applications need a WHERE clause.

`ScopeTo` returns an error rather than an unscoped builder when no organization
is active, because forgetting a tenant filter does not produce an error — it
produces a query that returns every tenant's rows, looks correct in development
where there is one tenant, and leaks in production.

Deliberately absent: database-per-tenant, schema-per-tenant, domain routing.

### A note on the tests, because it changed one

The first version of the reset store's concurrency test launched 16 goroutines
with no coordination, and **passed against a deliberately broken
SELECT-then-UPDATE implementation on both engines** — goroutine startup is
staggered enough that the window is never contended.

Rewritten with a start barrier and thirty rounds, it fails on round 1 against
the naive version with two successful redemptions: two people resetting the same
account's password. It only discriminates on PostgreSQL, and the comment says
so — on SQLite the pool is one write connection and the writer is serialised, so
the naive version is genuinely safe there.

That is the fifth guard this project has found that could not observe the bug it
was written for.

### Not in this release

Passkey ceremonies, OAuth social login, magic links, email OTP. Login, 2FA and
remember-me are still generated rather than delegated (#72).

## [0.9.0] - 2026-08-04

Where v0.8.0 was about being correct, this one is about being shippable: a
deploy story, signed releases, and the batteries that make a database the only
service you have to run.

Four dependencies were removed rather than upgraded.

### Breaking changes

**1. SQLite is now pure Go, and the driver name changed**

`mattn/go-sqlite3` is replaced by `modernc.org/sqlite`. Configuration accepts
both `sqlite` and `sqlite3` as before, and `OpenDB` normalises them — but code
calling `sql.Open("sqlite3", …)` directly must now use `"sqlite"`.

Migrations moved with it, so the golang-migrate URL scheme is `sqlite://`
rather than `sqlite3://`.

This costs measured performance. On darwin/arm64 with one write connection
under WAL:

| | mattn | modernc | |
|---|---|---|---|
| insert | 6699 ns/op | 8273 ns/op | 1.2× slower |
| select | 32388 ns/op | 100475 ns/op | 3.1× slower |

It is bought deliberately. cgo makes `GOOS=linux CGO_ENABLED=0 go build`
impossible, and that cross-compile is what `tjo deploy` does and what collapses
the release matrix from five native runners to one. For a request doing a
handful of point lookups the difference is tens of microseconds against template
rendering and network; past that point the answer is PostgreSQL.

**2. `nosurf` is gone; CSRF tokens live in the session**

`NoSurf` still exists as an alias, so mounting it keeps working. But there is no
longer a `csrf_token` cookie — the token is in the session, which is what
removes the need for masking. `{{.CSRFToken}}` and the `csrf_token` form field
are unchanged, so templates need no edits.

If you renew the session yourself, rotate the token too:

```go
tjo.RotateCSRFToken(app.HTTP.Session, r)
```

Scaffolded auth does this at all three renewal points. Without it the token
minted for the anonymous session survives into the authenticated one.

**3. `WriteTimeout` is no longer set**

It is an absolute deadline from the start of the request rather than an idle
timeout, so it cut every stream at ten minutes regardless of activity. Streams
bound individual writes with `Stream.SetWriteDeadline`; `ReadTimeout` and
`IdleTimeout` still cover the slow-client cases it was reaching for.

**4. Duplicate JSON object names are rejected**

`ReadJson` and `api.JSONRequest` now return an error for
`{"role":"user","role":"admin"}` rather than silently taking the last one. See
below.

### Added

- **`tjo deploy`** — build a static binary, copy it over SSH, restart a systemd
  unit. No Docker, no registry, no orchestrator, nothing on the host but the app
  and optionally Caddy. Keeps five releases, health-checks after restarting and
  rolls back if that fails.
- **Socket activation and readiness notification.** The app adopts a listening
  socket from systemd rather than opening its own, so restarts drop no
  connections, and reports readiness so `systemctl restart` blocks until the new
  binary is actually serving.
- **`sse`** — Server-Sent Events. The transport every major LLM API streams
  over, that htmx 4 moves into core, and that Datastar uses natively. No client
  library is picked; the wire format is what all three consume.
- **HTTP/2, including cleartext**, which SSE requires to be usable at all.
- **`jobs.SQLQueue`** — a job queue in the database you already have, with
  `PushTx` to enqueue inside the caller's transaction. Postgres and MySQL use
  `FOR UPDATE SKIP LOCKED`; SQLite claims with a single serialised `UPDATE`.
- **`filesystems.ContextFS`** — cancellation, deadlines and trace propagation
  for S3 and MinIO. `DeleteContext` returns an error and honours its arguments,
  which `Delete` never did.
- **Signed releases** — SLSA build provenance, a keyless cosign signature and a
  CycloneDX 1.6 SBOM per artifact. Verify with
  `gh attestation verify <file> --repo jimmitjoo/tjo`.
- **Reproducible builds.** Two builds of the same tag produce identical bytes.
- **`auth`** — API token generation and verification as real tested code rather
  than only as template output.
- **`AGENTS.md`**, the cross-tool convention now stewarded by the Linux
  Foundation. `CLAUDE.md` points at it.
- **MCP introspection** — `tjo_routes_list`, `tjo_schema_describe` and
  `tjo_config_describe` answer questions about *your* application. Routes are
  parsed statically, so they work while the project does not compile.
- **`evals/`** — measures whether a coding agent produces a working Tjo app,
  with the compiler as the grader.
- **A CRA position** in `SECURITY.md`, and an OpenSSF Scorecard badge.

### Removed

`mattn/go-sqlite3`, `justinas/nosurf`, `asaskevich/govalidator` and
`twilio/twilio-go`. The last two were replaced by four small functions and by
the HTTP call that was already in the file.

### Fixed

- **The release workflow's tag trigger had never fired.** Every release in this
  repository's history was built by manual dispatch, because GitHub does not
  create workflow runs when more than three tags are pushed at once and a
  release pushes five. The first v0.7.0 and v0.8.0 builds were both silently
  skipped. The trigger is deleted and `make release-push` dispatches explicitly;
  a trigger that cannot fire is worse than none, because it reads as coverage.
- **Twilio shipped through its SDK while its tested HTTP path ran only in
  tests.** The same split hid `vonage-go-sdk`'s dependency on `golang-jwt/jwt`
  v3 from every test in that package until `govulncheck` found it. API errors
  now surface Twilio's code and message instead of a raw body dump.
- **Two tests reached live third-party APIs** and asserted only that something
  failed — equally true with no network. They were skipped under `-short`, which
  is what CI runs, so the branch users execute had no coverage at all.
- The `#21` badger aliasing guard, which stopped guarding anything under v4 and
  was rewritten in v0.8.0, is unaffected here — but the equivalent problem
  appeared again in `filesystems`: `Delete` ignoring its arguments was carried
  forward deliberately and is corrected in `DeleteContext`.

### On duplicate JSON keys

The issue behind this was written on the premise that Go 1.27 would make
`encoding/json/v2` the default and that its strictness would arrive with it.
Measuring first showed that is wrong: v1's semantics are deliberately preserved
behind the v1 API.

```
encoding/json     {"role":"user","role":"admin"}  ->  err=<nil>  role="admin"
encoding/json/v2  {"role":"user","role":"admin"}  ->  duplicate object member name
```

So the permissive behaviour is not arriving and not going away. It is a
smuggling primitive whenever anything else in the request path — a proxy, a WAF,
an audit log — parses the same body and resolves the conflict differently, so
the framework now rejects it. CI gains a `jsonv2` leg as a canary rather than a
migration check.

### Not in this release

**Extracting authentication as a standalone module (#52).** The token primitives
landed; users, sessions, 2FA and password reset did not. That is ~1,100 lines
still in templates plus store interfaces that do not exist yet, and the issue's
own definition of done requires a security review before tagging — on the
grounds that an auth library with a session-fixation bug is worse than no auth
library. It gets its own cycle.

## [0.8.0] - 2026-08-04

A dependency and security release. It closes 71 known vulnerabilities that had a
call path from this repository's own code, and one that nothing had reported yet.

If you are running 0.7.0 or earlier, upgrade. Three of the findings had **no
patched version available upstream** — they required replacing the dependency,
not bumping it — and one was a live bypass of a fix 0.7.0 had already published.

### The defect behind the release

`govulncheck` did not run in CI. It still does not exist in most Go projects'
pipelines, so this is not unusual, but it is the whole story here: v0.7.0
shipped with 71 reachable vulnerabilities and a green build. The findings were
the symptom. The missing gate was the defect.

It runs now, across all five modules, on every change and weekly on a schedule so
advisories that land against unchanged code are still caught. `make
release-check` — already the last step before tagging — refuses to pass if
anything is reachable. Run it yourself with `make vuln`.

### Security

- **The rate limiter and the IP blacklist were bypassable by anyone**
  (no advisory issued yet; see below). Both routers mounted chi's
  `middleware.RealIP`, which overwrites `r.RemoteAddr` from `X-Forwarded-For`
  with no check that the peer is entitled to set it.

  This defeated GHSA-hm83-wmj9-52fm, which 0.7.0 published as fixed.
  `IPThrottler.getRealIP` consults proxy headers only for trusted peers — but
  the "peer" it inspected was already the forged header, so it concluded the
  address was untrusted and returned it as the client IP. `api.IPKeyFunc` calls
  `GetClientIP(r, nil)`, whose own comment reads *"If no trusted proxies
  defined, only use RemoteAddr for security"*; that stopped being true two lines
  above it.

  Measured at a limit of 2 requests per minute: **10 of 10 requests from a
  single peer were allowed** while varying only `X-Forwarded-For`. Users who
  upgraded to 0.7.0 believing this fixed were still exposed.

- **The CSRF origin check never executed** (GO-2025-3683 / CVE-2025-46721).
  `nosurf` v1.1.1 compared `r.URL.Scheme`, which is empty on a server-side
  request — a server-side `http.Request` carries the request-target, not an
  absolute URL — so the comparison never matched.

  0.7.0 fixed the framework so that `NoSurf` is actually installed on the router
  (GHSA-9m5v-pvgv-cv8j). This is the other half: the middleware that now runs was
  delegating its origin check to a library where the check was a no-op.

- **An unpatchable SQL injection in the PostgreSQL driver** (GO-2026-5004),
  reachable through `QueryBuilder.ChunkByID`. `jackc/pgx/v4`'s advisory records
  `Fixed in: N/A`; the fix exists only in v5. `jackc/pgproto3/v2` carries
  GO-2026-4518 on the same terms.

- **CVSS 8.7 in `golang-jwt/jwt` v3** (GO-2025-3553), with no fix in the v3 line,
  arriving through `vonage-go-sdk` — whose latest release still pins it.

- 15 findings in the `go-git` chain, every one reachable through
  `git.PlainClone` in `tjo new` — the first command a new user runs.

- Three 2026 advisories in chi's `middleware.RealIP`, four in the MCP SDK, and 30
  in the standard library.

### Added

- `http.CrossOriginProtection` in front of the token CSRF layer. The two cover
  different halves: tokens only protect a form somebody remembered to
  instrument, while the origin gate protects every state-changing request
  regardless. Conversely the origin gate deliberately allows requests carrying
  neither `Sec-Fetch-Site` nor `Origin`, since those are same-origin or not from
  a browser — which is what keeps curl and server-to-server clients working, and
  why it does not replace tokens. Trusted origins come from
  `CORS_ALLOWED_ORIGINS`.
- `SECURITY.md`, with a reporting channel, response times one person can
  sustain, a supported-version policy, and two deliberate positions: generated
  code is in scope, and reports without a reproducer are closed.
- `make vuln`, and PostgreSQL integration tests that run when
  `TJO_TEST_POSTGRES_DSN` is set.

### Changed

- **Go 1.25 is now the minimum.** `go.mod` declares `go 1.25.0` with
  `toolchain go1.26.5`. Go 1.24 leaves support the moment 1.27 ships, which is
  imminent, and both `pgx/v5` and `net/http.CrossOriginProtection` require 1.25.
  The scaffold template and the generated Dockerfiles moved with it — the latter
  pinned `golang:1.21-alpine`, which cannot build a `go 1.25` module at all.
- `jackc/pgx` v4 → v5, `dgraph-io/badger` v3 → v4, `aws/aws-sdk-go` v1 →
  `aws-sdk-go-v2`, `go-git` v5.11.0 → v5.19.1, chi → v5.3.1, MCP SDK v1.1.0 →
  v1.7.0, `nosurf` → v1.2.0, plus `x/crypto`, `x/net`, `x/text`, `grpc` and
  `otel`.
- Vonage SMS now posts directly to the API instead of using the SDK. That code
  was already in the file — it was reached only when a client was injected,
  which happened only in tests. The shipped path and the covered path were
  different code. It also surfaces Vonage's `error-text`, which the SDK branch
  discarded.

### Removed

`aws/aws-sdk-go` (v1, EOL 2025-07-31), `dgraph-io/badger/v3` (no release since
December 2022), `vonage/vonage-go-sdk`, `golang-jwt/jwt` v3, `jackc/pgconn`,
`jackc/pgproto3/v2`, `jackc/pgtype`, `jackc/pgio`, `jackc/chunkreader/v2`.

### Fixed tests that were not testing anything

Three guards passed against code they were written to reject:

- `TestBadgerCache_EmptyByMatch` kept passing under badger v4 with the
  `KeyCopy` fix from #21 removed. Three short keys is too few iterations to force
  badger to reuse its key buffer. The replacement interleaves 200 keys with
  varying-length suffixes and fails with entries surviving deletion, because the
  delete list pointed at whatever the buffer held last.
- `TestS3_ErrorHandling` constructed `awserr` values and asserted they had a
  code and a message — a property of the SDK, not of any code in this package.
  It would have passed against an empty implementation. Its replacement pins
  `UsePathStyle`, the one v1-to-v2 difference that fails silently: v1 inferred
  path-style addressing from a custom endpoint and v2 infers nothing, so without
  it every request to MinIO or another S3-compatible server goes to a
  virtual-host URL that resolves nowhere.
- `TestVonage_ProductionPath` and its Twilio counterpart make live API calls and
  assert only that something failed — which is also what happens with no
  network. Both skip under `-short`, which is what CI runs.

Every fix in this release has a regression test that was run against the unfixed
code and observed to fail.

### Verified

- All five modules report zero reachable vulnerabilities.
- pgx v5 against PostgreSQL 16: driver registration and `$1` placeholder
  rewriting.
- s3filesystem against MinIO: `Put`, `List`, `Get` and `Delete` end to end.
- All four starter templates scaffold, build and vet, then still do so after
  `make auth`, `make controller` and `make handler`.

## [0.7.0] - 2026-08-04

A correctness and security release. Every fix below has a regression test that
was verified to fail without it.

Three security issues are addressed. If you are running 0.6.1 or earlier,
upgrading is strongly recommended — see **Security** below.

Continuous integration now runs `go build`, `go vet` and `go test -race` across
all five modules in the workspace. Previously nothing ran the tests for `email`,
`otel`, `sms` or `websocket` at all: they are separate modules, so
`go test ./...` from the repository root never reached them. Several of the bugs
below lived in exactly that blind spot.

### Security

- **Session and CSRF middleware were never installed** (GHSA-9m5v-pvgv-cv8j,
  critical). `New()` built the HTTP router before assigning the session
  manager, and `routes()` installs `SessionLoad` and `NoSurf` only when a
  session manager is already present. The condition was therefore never true:
  no application built with this framework had CSRF protection or session
  loading on its router. Measured on a stock application, the router set zero
  cookies before the fix and issues a `csrf_token` after it. The CSRF fixes
  further down this list were corrections to code that was never reached.

- **Renderer had no output escaping** (GHSA-2w6x-c7q3-qcgr, critical).
  `render.GoPage` used `text/template` instead of `html/template`, so every
  interpolated value in a `.page.tmpl` was written to the response verbatim.
  Any application configured with `RENDERER=go` had no XSS protection at all.
  The Jet renderer was unaffected.

- **Password reset performed no authorisation check** (GHSA-44g2-5v2v-xh66,
  critical). The scaffolded `PostResetPassword` verified nothing: it decrypted
  an email address out of a form field and reset that user's password. The
  ciphertext was produced by an unauthenticated AES-CFB helper and was therefore
  malleable, allowing an attacker to bit-flip their own reset token into another
  address. The flow now re-verifies the signed link and reads the address out of
  it. Note that the generated code did not compile before this release, which
  limited real-world exposure.

- **Scaffolded login did not rotate the session ID.** `tjo make auth`
  generated a login handler that wrote `userID` into the existing session
  without renewing the token — on both the plain path and after 2FA
  verification. Logout renewed it; login did not. An attacker able to fix a
  session ID on the victim's browser beforehand therefore still held a valid,
  now-authenticated session. Both paths renew before establishing the session,
  and a test asserts it for each.

- **Rate limiter was trivially bypassed** (GHSA-hm83-wmj9-52fm, high).
  `IPThrottler.getRealIP` trusted `X-Forwarded-For` without checking that the
  peer was a proxy, so rotating a forged header minted a fresh bucket per
  request. The same path let an attacker drive suspicious-behaviour detection to
  blacklist arbitrary third-party addresses. Proxy headers are now consulted
  only when the peer is a configured trusted proxy.

Additional hardening:

- API tokens are stored and looked up as SHA-256 hashes rather than plaintext,
  and the plaintext is no longer persisted or serialisable.
- Activation links now expire.
- `Encryption` uses AES-GCM, so tampering fails instead of yielding altered
  plaintext.
- IPv6 clients no longer bypass `IPBlacklistMiddleware`.
- `CORSMiddleware` sets `Vary: Origin`.
- `getClientIPWithTrustedProxies` read the **leftmost** `X-Forwarded-For`
  entry, which is the value the client sent and a proxy forwards untouched.
  One client produced 50 distinct identities across 50 requests by varying the
  header. It had no callers, but GHSA-hm83-wmj9-52fm and a code comment both
  named it as the correct implementation to copy; both are corrected. It now
  walks the chain from the right and rejects hops that are not IP addresses.
- `SecurityMonitor.IsIPBlocked` deleted from two maps while holding only a
  read lock. The expiry path takes the write lock and re-checks.
- The input blocklist gained a pattern for a quote followed by a comment
  marker. `admin'--` is the most common SQL probe there is and every existing
  SQL pattern missed it.
- `ValidateSession` no longer skips its age check when `auth_time` is absent.
  See breaking change 10.

### Breaking changes

**1. Session initialisation returns an error**

`InitSession` and `InitSecureSession` previously fell through to an in-memory
store for any session type they did not recognise, silently.

```go
// before
manager := sess.InitSession()

// after
manager, err := sess.InitSession()
if err != nil {
    return err
}
```

`SESSION_TYPE=database` now resolves to a real store via the new `DBType`
field. `SESSION_TYPE=badger` is rejected — no badger session store exists.

**2. `Module.Initialize` takes `any`**

The interface asked for `Initialize(*Tjo)` while every shipped module
implemented `Initialize(interface{})`, so no module satisfied it and
`app.New(email.NewModule())` did not compile. Modules are separate Go modules
and can never name `*Tjo`, so the parameter is now `any`.

```go
func (m *Module) Initialize(app any) error
```

If you wrote a module against the old signature, widen the parameter. To reach
the framework, declare the narrow interface you need and assert against it.

**3. `Encryption` changed format**

AES-CFB → AES-GCM. Values encrypted by 0.6.1 or earlier **cannot be decrypted**
by 0.7.0. If you have persisted ciphertexts, decrypt them with the old version
before upgrading. The only in-repo consumer was the password reset flow, which
no longer uses this helper.

**4. `tokens` table lost its plaintext column**

Bearer tokens are now looked up by `token_hash`. Existing applications need a
migration:

```sql
-- backfill hashes for tokens you want to keep, then:
ALTER TABLE tokens DROP COLUMN token;
```

There is no way to derive the hash for tokens you only have in plaintext form
in the database — but that is the point. Simplest path is to expire existing
tokens and have clients request new ones.

**5. Enqueued jobs no longer update in place**

The queue now stores a copy, because handing the same `*Job` to both the caller
and a worker meant `job.Status` raced with `Job.MarkRunning`.

```go
job := jobs.NewJob("email", "default", payload)
manager.Enqueue(job)
_ = job.Status // no longer reflects progress; it stays as you submitted it
```

Read status back through the manager instead.

**6. Malformed environment values now fail startup**

`envInt`, `envBool` and `envFloat` used to discard the parse error and return
the default, so `PORT=80O0` silently bound 4000. Invalid values are now
reported by `Validate`. Defaults still apply to *unset* variables.

**7. Email module reads `MAILER_*`**

It read `MAIL_API`, `MAIL_API_KEY` and `MAIL_API_URL`, which nothing else used.
It now reads `MAILER_API`, `MAILER_KEY` and `MAILER_URL` — the names the
scaffolded `.env` ships and the framework's own config reads.

**8. A registered module owns its subsystem**

`New()` built an SMS provider and a mailer unconditionally, so registering the
email module gave you two mail pipelines. If you register `email.NewModule()`,
`app.Background.Mail` is no longer populated by the core; use the module's.

**9. `config.CORSConfig` removed**

`Config.CORS` was dead: nothing read it, so setting `CORS_ALLOWED_ORIGINS` and
expecting `config` to act on it configured nothing. CORS is owned by the
`security` package, which reads the same variable through
`security.LoadFromEnv()` and applies it in `CORSMiddleware`. The duplicate
struct is gone; the environment variable is unchanged.

**10. `AuthSessionHandler` uses the framework's session keys**

It wrote the user under `user_id` while everything else in the framework —
`render.defaultData`, the scaffolded auth middleware, the TOTP handlers, the
remember-me middleware — reads `userID`. The two mechanisms could not see each
other's sessions, so an application using `LoginUser` appeared logged out to
every template and middleware in the same application.

It now writes `userID`. The keys are exported as `session.KeyUserID`,
`KeyAuthTime`, `KeyCreatedAt` and `KeyFingerprint` so they cannot drift apart
again. Any session established by the previous release is not recognised by
this one; users log in again.

**11. `ValidateSession` rejects sessions it cannot age**

`AuthSessionHandler.ValidateSession` skipped its `MaxLifetime` check entirely
when `auth_time` was missing, so a session carrying `user_id` but no
`auth_time` — which is what an application gets if it writes `user_id` itself
instead of calling `LoginUser` — was never aged out regardless of
configuration. An age check that cannot determine the age now fails closed.

If you set session keys yourself, either go through `LoginUser` or set
`auth_time` alongside `user_id`. Note also that this handler stores the user
under `user_id` while the scaffolded auth handlers use `userID`; the two have
never interoperated, which is now documented on the type.

**12. `routes()` refuses to build an unprotected router**

It used to skip `SessionLoad` and `NoSurf` when the session manager was
missing and return a router anyway. That silent path is what made
GHSA-9m5v-pvgv-cv8j possible. It now returns an error, and `New()` propagates
it, so a misconfiguration fails startup instead of quietly producing an
application with no CSRF protection.

Only relevant if you call the unexported `routes()` yourself, which you cannot
from outside the package — listed because it changes what a broken
configuration does: it stops rather than starts.

**13. PostgreSQL requires `WithDialect`**

Not a signature change, but required to make PostgreSQL work at all:

```go
qb := database.NewQueryBuilder(db).WithDialect(database.DialectDollar)
model := database.NewModel("users").WithDialect(database.DialectFor(cfg.Database.Type))
```

MySQL and SQLite are unaffected; `DialectQuestion` remains the default.

### Fixed

- Query builder emitted `?` placeholders unconditionally, so every query failed
  on PostgreSQL despite it being an advertised feature. (#1)
- WebSocket hub deadlocked itself whenever a client that had joined a room
  disconnected — `unregisterClient` held the hub lock and called a method that
  took it again. The hub wedged permanently. (#7)
- WebSocket hub shutdown closed channels whose producers are application code,
  so `BroadcastToAll` and `Client.Send` panicked during graceful shutdown. (#8)
- `New()` set up structured logging before the database connected, so health
  checks were never registered: `/health` reported healthy unconditionally and a
  liveness probe could never fail. Log lines also carried an empty service
  name. (#9)
- `SESSION_TYPE=database` silently produced in-memory sessions that vanished on
  restart and broke behind a second replica. `COOKIE_LIFETIME` was parsed and
  then discarded, so every app got 30-minute sessions. (#10)
- The cron scheduler was never started, so badger never reclaimed value-log
  space and every user cron silently no-opped while returning an entry ID. (#11)
- Closing the mail `Jobs` channel — which is how `Module.Shutdown` stops the
  listener — spun it at full tilt instead of stopping it, at over three million
  iterations per second. (#12)
- Worker pool reused IDs, so scaling down and up orphaned running workers that
  no longer had a handle to stop them. `StopAll` did not wait, so workers
  outlived shutdown and the database closed underneath them. A `Stop`/`Start`
  cycle produced a manager that reported running but scheduled nothing. (#13)
- Scaffolded `Auth` and `AuthToken` middleware never called `next.ServeHTTP`, so
  every route behind them returned an empty response. `CheckRemember` panicked
  on any malformed cookie — an unauthenticated denial of service on every
  route. (#14)
- Both renderers panicked on unexpected data instead of returning an error, and
  `GoPage` never populated `.CSRFToken`. (#15)
- Dead `CORS_ALLOWED_ORIGINS` config field that nothing read; CORS is owned by
  the `security` package. (#16)
- `go vet` failures: a mutex copied by value in the jobs package. (#3)
- Data races in the jobs package and in `logging`, where `writeEntry` took a
  read lock while writing to a shared writer, interleaving log lines. (#4, #24)
- Job dispatch latency: the queue slept a flat 100 ms between scans instead of
  waking on push. Event listeners were dispatched as one goroutine each, so a
  single listener ran concurrently with itself. (#4)
- `EmptyByMatch` aliased badger's iterator key buffer and could delete the wrong
  keys. (#21)
- `IPThrottler` leaked a goroutine and a ticker per instance, spawned an
  uncancellable goroutine per blacklisting, and grew its IP map without
  bound. (#20)
- Input validation computed sanitised values and discarded them. (#22)

### Added

- `tjo new` clones the skeleton tag matching the CLI's own version, so a
  released binary produces the same project every time it runs. It followed the
  default branch before, which is how the skeleton and the CLI's templates
  drifted apart. A build from a checkout has no version to match and follows
  the default branch, saying so. Releasing now requires a matching tag in
  jimmitjoo/tjo-bare; `make release` prints the command. (#30)
- Prebuilt CLI binaries for macOS, Linux and Windows on version tags (#32).
- CI covering all five modules (#2).
- `database.Dialect`, `DialectFor`, and `WithDialect` on both `QueryBuilder` and
  `Model`.
- `security.CleanedInput` for retrieving sanitised request values.
- `IPThrottler.Stop`.
- Tests that parse the scaffolding templates and check that wrapping middleware
  calls `next` — templates are embedded data and are not otherwise compiled by
  anything.
- `config` package tests, which did not exist.

### Testing

Coverage went from 59% to 62% overall, aimed at code where being wrong is
expensive rather than at the number: `security` 59% → 78%, `session` 40% → 86%.
Four defects surfaced from writing those tests — the forwarded-header handling,
the monitor's read-lock delete, the missing SQL comment pattern and the session
age fail-open — all listed above.

`S3.Get` also ignored its `destination` argument entirely, dropping every
download into the process's working directory while the minio implementation of
the same interface honoured it. The existing test passed a destination and
never checked where files landed.

### Removed

- `config.CORSConfig` — dead duplication of settings the `security` package
  owns. See breaking change 9.
- A 16 MB compiled binary that had been committed to the repository (#5).

[0.7.0]: https://github.com/jimmitjoo/tjo/compare/v0.6.1...v0.7.0

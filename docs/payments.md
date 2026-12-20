# Payments

Package `payments` provides a provider-neutral payment workflow (payment
intents, manual or automatic capture, cancel, full and partial refunds, saved
payment methods, and verified inbound webhooks) stored in your application's
SQL database.

It is an opt-in package: applications that do not import
`github.com/jimmitjoo/tjo/payments` do not link it.

## Quick start

```go
mgr, err := payments.NewManager(db, jobs.DialectPostgres,
    payments.WithOnEvent(func(ctx context.Context, ev payments.Event) {
        if ev.Intent != nil && ev.Intent.Status == payments.StatusSucceeded {
            // Fulfill order or activate subscription using ev.Intent.Reference.
        }
    }),
)
if err := mgr.Migrate(ctx); err != nil {
    return err
}

stripeDriver, err := payments.NewStripeDriver(
    os.Getenv("STRIPE_SECRET_KEY"),
    payments.WithStripeWebhookSecrets(os.Getenv("STRIPE_WEBHOOK_SECRET")),
)
if err != nil {
    return err
}
if err := mgr.RegisterDriver(stripeDriver); err != nil {
    return err
}
```

### Mount the verified webhook endpoint

Webhooks run through `webhook.Inbound`, which verifies provider signatures,
deduplicates deliveries in SQL, and processes state transitions inside
`jobs.JobManager`:

```go
wh, err := mgr.WebhookHandler("stripe", inbound)
if err != nil {
    return err
}
r.Post("/webhooks/stripe", wh.ServeHTTP)
```

Mount `/webhooks/stripe` outside CSRF middleware (it is authenticated by the
provider's HMAC signature, not a browser session cookie). Subscribe your Stripe
webhook endpoint to `payment_intent.succeeded`,
`payment_intent.amount_capturable_updated`, `payment_intent.requires_action`,
`payment_intent.processing`, `payment_intent.payment_failed`,
`payment_intent.canceled`, `charge.refunded`, `charge.refund.updated`,
`refund.created`, `refund.updated`, and `refund.failed`. Webhook payload
shapes follow your Stripe webhook endpoint's configured API version (not the
`Stripe-Version` header sent on outbound API requests): `refund.*` events are
emitted for card refunds only on endpoints configured at `2024-10-28` or later,
while earlier endpoints emit `charge.refunded` and `charge.refund.updated`. By
default, a webhook referencing an intent not found locally returns
`payments.ErrNotFound` so `webhook.Inbound` retries if the webhook arrived
before `CreateIntent` committed. If multiple unrelated apps share one Stripe
account, pass `payments.WithIgnoreUnknownIntents(true)` to `NewManager`.

### Create an intent, capture, cancel, and refund

```go
intent, err := mgr.CreateIntent(ctx, "stripe", payments.CreateIntentRequest{
    Amount:         money.New(19950, "SEK"),
    CustomerID:     customer.StripeID,
    Reference:      order.ID,
    Description:    "Order " + order.Number,
    IdempotencyKey: "order-" + order.ID,
})
// Return intent.ClientSecret to your frontend payment sheet.
```

For manual capture (`CaptureMode: payments.CaptureManual`), wait until the
intent reaches `payments.StatusAuthorized`, then call `Capture`:

```go
captured, err := mgr.Capture(ctx, intent.ID, nil) // nil captures the full amount
```

Issue full or partial refunds after capture (`payments.StatusSucceeded`):

```go
part := money.New(5000, "SEK")
refund, err := mgr.Refund(ctx, intent.ID, payments.RefundRequest{
    Amount:         &part, // nil refunds the entire remaining captured amount
    Reason:         "requested_by_customer",
    IdempotencyKey: "refund-" + order.ID + "-1",
})
```

`Refund` atomically reserves the refund amount in SQL before calling the
provider, so concurrent partial refunds can never exceed `CapturedAmount`
(`payments.ErrRefundExceedsCaptured`). If the provider definitively rejects
the initial refund attempt (`PermanentError`, such as HTTP 4xx excluding
408/409/429), the reservation is released automatically. On an ambiguous error
(timeout, network error, HTTP 409 `idempotency_key_in_use`, or 5xx), the refund
stays `pending` with its reservation held and the pending `*Refund` (with its
`IdempotencyKey`) is returned alongside the error; retrying `Refund` with the
same `IdempotencyKey` reconciles with the provider first and then safely
retries with the exact same account-scoped `Idempotency-Key`.

### Confirming and reconciling intents

Use `mgr.Confirm(ctx, intent.ID, payments.ConfirmRequest{...})` to confirm a
payment server-side (or place an order with a Klarna authorization token), and
`mgr.Reconcile(ctx, intent.ID)` to fetch authoritative state from the provider
via `Driver.FetchIntent` when a webhook was missed or delayed.

## Customers, saved payment methods, and off-session renewals

Drivers that implement the optional `payments.CustomerDriver` interface (such
as `StripeDriver` and `FakeDriver`) support creating customer records via
`Manager.CreateCustomer`:

```go
cusID, err := mgr.CreateCustomer(ctx, "stripe", payments.CreateCustomerRequest{
    Email:          user.Email,
    Name:           team.Name,
    Reference:      fmt.Sprintf("team:%d", team.ID),
    IdempotencyKey: persistedTeamNonce,
})
```

To save a payment method during on-session checkout and reuse it later for
off-session renewals:

1. Pass `CustomerID: cusID` and
   `SetupFutureUsage: payments.SetupFutureUsageOffSession` to `CreateIntent`.
2. When the intent succeeds, read `intent.MethodID` (populated from Stripe's
   `payment_method` field in both API responses and webhooks) and call
   `mgr.SaveMethod`.
3. For scheduled renewals, call `CreateIntent` with `CustomerID`, `MethodID`,
   and `OffSession: true` (or `Confirm` with `OffSession: true`). `Manager`
   pre-reserves the local intent row before calling the provider and attaches
   `metadata[tjo_idempotency_key]` so an ambiguous 5xx/timeout/429/409 still
   leaves a durable local row that the settlement webhook or a strictly
   read-only `mgr.Reconcile` (`PendingIntentFinder`, implemented by
   `StripeDriver` via `GET /v1/payment_intents?customer=...` stopping once
   entries predate the reservation minus clock skew, never replaying `POST`)
   can adopt or mark `failed` once confirmed absent after a 5-minute settle
   window. Past that 5-minute window, `mgr.Cancel` runs a read-only `Reconcile`
   check and cancels any still-unresolved off-session `pending:<id>`
   placeholder locally so callers are never wedged. Driver decorators can
   implement `DriverUnwrapper` (`Unwrap() Driver`) to expose `CustomerDriver`,
   `PendingIntentFinder`, and other optional capabilities; late
   `payment_intent.succeeded` webhooks still adopt locally canceled
   `pending:<id>` rows so callers can refund or apply them. Klarna and Swish
   fail closed with `payments.ErrUnsupported` when `OffSession` is set.
4. Use `mgr.ListOrphanPendingRefunds(ctx, keyPrefix, limit)` in a periodic sweep
   to retry any refund whose initial attempt hit an ambiguous error.
5. Use `mgr.ListUnsettledIntents(ctx, from, to, after, limit)` in a periodic
   sweep to find intents still `pending` or `requires_action` that were created
   in `[from, to)`, and run `mgr.Reconcile` on them: it reads from the provider
   and never charges, and when it finds one settled it emits `intent.updated`
   as the webhook would. This is the backstop for an intent no other record
   points at whose webhook was lost. Results come oldest first, ties broken by
   ID; pass the last one's `CreatedAt` and `ID` as `after`
   (`payments.IntentCursor`) to read on. Act on the emitted event, not on the
   listing: an intent that is already `succeeded` locally may have been applied
   and superseded since. The saas starter's billing sweep does this for
   renewals that staging rolled back, after 15 minutes and for 7 days, at most
   50 reconciles a sweep (#266).

```go
pm, err := mgr.SaveMethod(ctx, "stripe", payments.SaveMethodRequest{
    CustomerID:       customer.StripeID,
    ProviderMethodID: paymentMethodIDFromClient,
})
methods, err := mgr.ListMethods(ctx, customer.StripeID)
err = mgr.DeleteMethod(ctx, pm.ID)
```

## Testing

Use `payments.NewFakeDriver()` in unit and integration tests. Each
`FakeDriver` generates a unique random signing secret; **never register
`FakeDriver` in production** (fail closed at startup if live credentials are
missing). `FakeDriver.NewWebhookRequest` builds signed HTTP requests you can
post directly through your `chi` router into `mgr.WebhookHandler`.

To run the live Stripe test-mode smoke test, set a Stripe test key
(`sk_test_...`):

```bash
TJO_TEST_STRIPE_KEY=sk_test_... go test -v -race -run TestStripeLiveTestMode ./payments/...
```

## Database tables

`Manager.Migrate(ctx)` creates three tables (`tjo_payment_intents`,
`tjo_payment_refunds`, `tjo_payment_methods`) and their indexes across SQLite,
PostgreSQL, MySQL 8.4, and MariaDB 11. It inspects the database catalogue first
so a rows-only production role boots cleanly once tables exist.

## Providers

| Provider | Intents | Confirm | FetchIntent | Manual capture | Cancel | Partial refund | Saved methods | Currencies | Webhooks |
|---|---|---|---|---|---|---|---|---|---|
| `stripe` | Yes | Yes | Yes | Yes | Yes | Yes (sync) | Yes | Multi-currency | `Stripe-Signature` (`webhook.StripeVerifier`) |
| `klarna` | Yes (session) | Yes (auth token -> order) | Yes | Yes | Yes | Yes (sync) | No (`ErrUnsupported`) | Multi-currency | Order Management GET + optional `WithKlarnaNotificationToken`, or a custom verifier (unsigned notifications) |
| `swish` | Yes (payment request) | No (`ErrUnsupported`) | Yes | No (`ErrUnsupported`) | Yes | Yes (async callback) | No (`ErrUnsupported`) | `SEK` only | Callback token / custom verifier + mTLS GET verification |
| `fake` | Yes | Yes | Yes | Yes | Yes | Yes (sync) | Yes | Multi-currency | `X-Tjo-Signature` (`webhook.HMACVerifier`) |

### Klarna Payments

```go
klarna, err := payments.NewKlarnaDriver(
    os.Getenv("KLARNA_USERNAME"),
    os.Getenv("KLARNA_PASSWORD"),
    payments.WithKlarnaCountryAndLocale("SE", "sv-SE"),
    payments.WithKlarnaNotificationURL("https://shop.example/webhooks/klarna?token="+url.QueryEscape(notifToken)),
    payments.WithKlarnaNotificationToken(notifToken),
)
```

1. Call `CreateIntent` (passing `Lines` with `TaxRateBP`, `TaxAmount`, and
   `DiscountAmount`, summing to `Amount`) to open a Klarna Payments session and
   pass `intent.ClientSecret` (`client_token`) to Klarna's frontend widget.
   Negative line items are emitted with `type: "discount"`.
2. Once the buyer authorizes, call `mgr.Confirm(ctx, intent.ID,
   payments.ConfirmRequest{AuthorizationToken: token})` (inheriting the intent's
   amount, currency, country, locale, and capture mode). For
   `CaptureAutomatic`, Klarna receives `auto_capture: true` and settles
   immediately when fraud review accepts; for `CaptureManual`, the intent moves
   to `StatusAuthorized`. Pending-order fraud notifications
   (`FRAUD_RISK_ACCEPTED`, `FRAUD_RISK_REJECTED`, `FRAUD_RISK_STOPPED`) are
   always verified against Klarna Order Management before updating state.
   Canceling an unconfirmed session cancels locally without calling Order
   Management.

### Swish Commerce

```go
swish, err := payments.NewSwishDriver(payments.SwishConfig{
    PayeeAlias:  os.Getenv("SWISH_PAYEE_ALIAS"),
    CallbackURL: "https://shop.example/webhooks/swish?token=" + url.QueryEscape(cbToken),
},
    payments.WithSwishCertPEM(certPEM, keyPEM, caPEM),
    payments.WithSwishCallbackToken(cbToken),
)
```

`CreateIntent` opens a Swish v2 payment request (`PUT /api/v2/paymentrequests/{id}`)
in `SEK` (validating `Reference` against Swish's `[a-zA-Z0-9-]{1,35}` rule and
omitting it when empty) and returns `PaymentRequestToken` as
`intent.ClientSecret`. Reads and cancellations use Swish's documented v1 paths
(`GET`/`PATCH /api/v1/paymentrequests/{id}` with lowercase `"cancelled"`, and
`GET /api/v1/refunds/{id}`). `RP09` and `RF09` (reused `instructionUUID` after
a lost 504 response) are treated as ambiguous and reconciled via v1 `GET` so
payment requests are not orphaned and refunds are never paid out twice. By
default, `ParseWebhook` verifies every unsigned Swish callback directly against
Swish's mTLS v1 GET API before trusting it, stores Swish's bank
`paymentReference` on `Intent.ProviderReference`, and maps refund callbacks back
cleanly.

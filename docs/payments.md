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

## Saved payment methods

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

| Provider | Intents | Manual capture | Cancel | Partial refund | Saved methods | Webhooks |
|---|---|---|---|---|---|---|
| `stripe` | Yes | Yes | Yes | Yes | Yes | `Stripe-Signature` (`webhook.StripeVerifier`) |
| `fake` | Yes | Yes | Yes | Yes | Yes | `X-Tjo-Signature` (`webhook.HMACVerifier`) |

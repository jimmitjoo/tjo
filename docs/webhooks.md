# Webhooks

Package `webhook` verifies inbound webhooks, stores raw deliveries with
deduplication on `(provider, provider_event_id)` and processes them as
background jobs so your HTTP handler responds 2xx immediately.

## Inbound webhooks

Exempt each inbound webhook receiver path from token CSRF via `app.ExemptCSRF`
when mounting it on `app.HTTP.Router`. Exempting exact paths keeps sibling
session-authenticated pages (such as a webhook management UI) protected by
CSRF while `CrossOriginProtection` continues to block cross-origin browser form
posts.

```go
in, err := webhook.NewInbound(app.Data.DB.Pool, dialect, app.Background.Jobs)
if err != nil {
    return err
}
if err := in.Migrate(ctx); err != nil {
    return err
}

stripeHandler, err := in.Handler(
    "stripe",
    webhook.StripeVerifier(os.Getenv("STRIPE_WEBHOOK_SECRET")),
    func(ctx context.Context, ev *webhook.InboundEvent) error {
        // Runs inside a background job worker; return an error to retry.
        return handleStripeEvent(ctx, ev.EventType, ev.Payload)
    },
)
if err != nil {
    return err
}

app.ExemptCSRF("/webhooks/stripe")
app.HTTP.Router.Post("/webhooks/stripe", stripeHandler.ServeHTTP)
```

### How it works

1. **Verify:** the handler reads the raw body (capped at `MaxBodyBytes`,
   default 1 MiB) and calls the provider's `Verifier`. Bad signatures, missing
   event IDs and timestamps outside the replay tolerance (default 5 minutes)
   are logged server-side and rejected with a generic `400 Bad Request`. Empty
   signing secrets are rejected at handler registration time so a missing
   environment variable fails fast at boot.
2. **Store, deduplicate and enqueue atomically:** inside one SQL transaction,
   the handler inserts the raw binary payload into `tjo_inbound_webhooks`
   (unique on `(provider, provider_event_id)` with binary case-sensitive
   collation on MySQL/MariaDB) and calls `JobManager.EnqueueTx`.
   - New events commit both the stored row and the processing job and respond
     `202 Accepted`.
   - Replayed deliveries hit the unique index, roll back without enqueuing a
     second job, and respond `200 OK` so the provider stops retrying.
3. **Process and retry:** workers run your `HandlerFunc` asynchronously.
   Returning an error (or panicking) records `last_error` and triggers the job
   queue's exponential backoff. Permanently failed webhook jobs appear in the
   ops dashboard (`ops.Config.Queues`), where operators can inspect the error
   and click Retry.

### Signing format and provider adapters

Tjo's canonical HMAC-SHA256 format (Standard Webhooks style, shared with
outbound webhooks in `#158`) signs `<id>.<unix_seconds>.<raw_body>`:

- Headers: `X-Tjo-Webhook-Id: <id>`, `X-Tjo-Event: <type>`, and
  `X-Tjo-Signature: t=<unix_seconds>,v1=<hex_hmac_sha256>`.
- `webhook.Sign(id, payload, secret, now)`, `webhook.SignMulti(...)` and
  `webhook.VerifySignature(id, payload, header, tolerance, now, secrets...)`
  implement both sides. Because `<id>` is part of the HMAC input, altering
  `X-Tjo-Webhook-Id` on a captured delivery invalidates the signature.

Built-in verifiers:

- `webhook.HMACVerifier(secrets...)`: Tjo's canonical `<id>.<unix>.<body>`
  scheme with 5-minute timestamp tolerance and multi-secret rotation.
- `webhook.StripeVerifier(secrets...)`: verifies Stripe's `Stripe-Signature`
  (`t=...,v1=...` over `<unix>.<body>`) with 5-minute replay tolerance and
  reads `"id"` and `"type"` strictly from the signed JSON body.
- `webhook.GitHubVerifier(secrets...)`: verifies `X-Hub-Signature-256`
  (`sha256=<hex>`). Because GitHub's wire format has no signed timestamp and
  `X-GitHub-Delivery` is unsigned, this verifier deduplicates on
  `"sha256:" + sha256(body)` so a captured delivery cannot be replayed by
  swapping headers (`X-GitHub-Delivery` remains in stored `Headers`).
- `webhook.VerifierFunc`: wrap any custom provider signature scheme in a plain
  function.

### Retention and pruning

Schedule `Inbound.Prune` to strip `payload`, `headers` and `last_error` from
old `processed` rows while keeping the slim `(provider, provider_event_id)`
deduplication row intact (so timestamp-less providers such as GitHub stay
permanently protected against replays) and leaving `pending` and `failed` rows
untouched:

```go
_ = app.Schedule.Add("prune-inbound-webhooks", "0 3 * * *", func(ctx context.Context) error {
    _, err := in.Prune(ctx, 30*24*time.Hour)
    return err
}, scheduler.OnOneInstance())
```

### Security notes

- Sensitive headers (`Authorization`, `Proxy-Authorization`, `Cookie`) are
  stripped before headers are stored in `tjo_inbound_webhooks`.
- Raw payloads are stored as binary (`BYTEA` / `LONGBLOB` / `BLOB`) so NUL
  bytes or non-UTF-8 payloads never fail to store.
- `Inbound.Migrate` inspects the database catalogue before issuing DDL, so
  applications running under a rows-only Postgres role start cleanly once the
  table exists.
- Provider event IDs longer than 191 bytes are SHA-256 hashed before indexing
  so MySQL/MariaDB never truncate and collide distinct IDs.

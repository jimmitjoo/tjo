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
   - Replayed deliveries of an event that is processed, or still pending,
     hit the unique index, roll back without enqueuing a second job, and
     respond `200 OK` so the provider stops retrying.
   - A replayed delivery of an event that has **failed** for good runs it
     again: see step 3.
3. **Process and retry:** workers run your `HandlerFunc` asynchronously.
   Returning an error (or panicking) records `last_error` and triggers the job
   queue's exponential backoff. Permanently failed webhook jobs appear in the
   ops dashboard (`ops.Config.Queues`), where operators can inspect the error
   and click Retry.
   - **A redelivery of a failed event re-arms it.** Providers keep
     redelivering an event until it is acknowledged, so when one arrives for
     a `failed` event, the handler sets it back to `pending`, enqueues a new
     processing job and responds `202 Accepted`. Your `HandlerFunc` runs
     again without anyone pressing Retry.
   - **One live job per event.** Every processing job carries the unique key
     `webhook-inbound:<id>`, so a redelivery and an ops Retry cannot run one
     event twice at the same time.
   - **`503` with `Retry-After` means another run is in flight.** A
     redelivery that finds a live job for its event (an ops Retry of the old
     job, or the job that has just failed for good and is still being settled)
     leaves the event `failed`, enqueues nothing and responds
     `503 Service Unavailable` with `Retry-After`. The provider tries again
     later, and by then the live job has ended: `200` if it succeeded, `202`
     if it failed and the event is re-armed.
   - **Retry after a redelivery is refused.** Once a redelivery has re-armed
     the event, pressing Retry on the old failed job in ops shows an error:
     the unique index refuses it while the new job holds the key. The event
     is queued already, so there is nothing to do.
   - **Upgrading:** processing jobs enqueued before this change have no
     unique key. For those events only, an ops Retry plus a redelivery can
     still start two runs, once. Handlers must be safe to run more than once
     anyway: delivery is at least once.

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

## Outbound webhooks

`webhook.Outbound` delivers signed events to subscriber endpoints via the job
queue, retries transient failures with exponential backoff, automatically
disables endpoints after repeated failures, and records a delivery log
(response status code and body excerpt) visible in the ops dashboard.

```go
out, err := webhook.NewOutbound(app.Data.DB.Pool, dialect, app.Background.Jobs)
if err != nil {
    return err
}
if err := out.Migrate(ctx); err != nil {
    return err
}

secret, _ := webhook.GenerateSecret()
_, err = out.CreateEndpoint(ctx, webhook.EndpointInput{
    SubscriberID: tenantID,
    URL:          "https://hooks.partner.example/tjo",
    Secret:       secret,
    Events:       []string{"order.paid", "order.shipped"},
})

// Dispatch inside the same transaction as your domain write:
_, err = out.DispatchTx(ctx, tx, tenantID, "order.paid", map[string]any{"order_id": id})
```

### Delivery signing, retries and recovery

- Every delivery signs `<delivery_id>.<unix_seconds>.<raw_body>` using
  `webhook.Sign` and sends `X-Tjo-Webhook-Id`, `X-Tjo-Event` and
  `X-Tjo-Signature`, so any receiver using `webhook.HMACVerifier(secret)`
  verifies it out of the box.
- Each retry signs with a fresh timestamp while preserving the same
  `X-Tjo-Webhook-Id`, so retries pass the receiver's 5-minute replay tolerance
  and still deduplicate cleanly if an earlier attempt timed out after
  processing.
- `RotateSecret(ctx, id, newSecret, grace)` retains the previous signing secret
  for `grace` and dual-signs deliveries with `webhook.SignMulti` during the
  window so in-flight retries verify under either key.
- Failed deliveries are scheduled across hours by default (`1m`, `5m`, `15m`,
  `1h`, `3h`, `6h`, `12h`, configurable via `WithRetryDelays`). An endpoint is
  disabled only after failing continuously without a `2xx` response for
  `WithDisableAfter` (default `24h`), never by a brief blip or worker shutdown.
- Events dispatched to a disabled endpoint (and the delivery that triggered
  auto-disable) are recorded as `held`. `PruneDeliveries(ctx, olderThan)` keeps
  `held` deliveries for at least `max(olderThan, 30 days)` before abandoning
  them so permanently disabled endpoints do not grow the table without bound.
  Calling `EnableEndpoint` re-enables the endpoint and atomically requeues any
  remaining held backlog in chronological order. Use `Redeliver(ctx, deliveryID)`
  to replay an individual failed delivery.

### Ops visibility and SSRF defenses

- Wire `ops.Config{Webhooks: out}` to display the **Webhook deliveries** card
  in the ops dashboard (event, redacted endpoint URL without query strings,
  status, HTTP status, attempts, response/error excerpt, timestamp; signing
  secrets and raw payloads are never loaded or rendered).
- By default, outbound endpoints require `https://` on port `443` (customize
  with `WithAllowedPorts`), reject URL userinfo, block loopback, private,
  link-local, CGNAT, `0.0.0.0/8`, `240.0.0.0/4`, and NAT64 (`64:ff9b::/96`)
  addresses at both registration and DNS dial time, clear `Proxy` so
  `HTTP_PROXY`/`HTTPS_PROXY` cannot bypass the IP check, and never follow HTTP
  redirects. Use `WithAllowInsecureHTTP()` / `WithAllowPrivateURLs()` only in
  local development or tests, and `WithOutboundHTTPClient` with
  `httpclient.NewFake()` in unit tests (custom non-`*http.Transport`
  `RoundTripper`s bypass the dial-time IP check and are intended for tests).
- Schedule `out.PruneDeliveries(ctx, 30*24*time.Hour)` to remove `delivered`
  and `failed` rows older than `olderThan` and `held` rows older than
  `max(olderThan, 30 days)`. `pending` deliveries are never pruned. Choose
  `olderThan` long enough for your team to investigate `failed` deliveries
  before they are pruned.

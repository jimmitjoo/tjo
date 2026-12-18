# Idempotency-Key Middleware

Payment captures, order creation and other non-idempotent POST endpoints are
safe to retry when the client sends an `Idempotency-Key` header. If a client
retries after a network timeout, the middleware replays the original response
instead of running the handler a second time.

## Wiring

Mount `api.Idempotency` (or `api.NewIdempotency` to fail fast at boot) **after**
your authentication middleware so replays never bypass authorization and every
key is scoped to an authenticated caller:

```go
mw, err := api.NewIdempotency(
    app.Data.Cache,
    api.WithIdempotencySession(app.HTTP.Session),
    api.WithIdempotencyTTL(24*time.Hour),
)
if err != nil {
    return err
}

r.Group(func(r chi.Router) {
    r.Use(requireAuth) // session login (userID) or authz.Actor
    r.Use(mw)
    r.Post("/api/orders", createOrder)
})
```

You can also mount `api.Idempotency(app.Data.Cache, ...)` directly inside
`r.Use(...)`. If the cache store is nil or does not provide a `cache.Locker`,
it fails closed with `503 Service Unavailable` rather than silently letting
duplicate POSTs through.

## Behavior

| Situation | Response |
|---|---|
| First POST with `Idempotency-Key` | Handler runs once; `2xx` and deterministic `4xx` (`400`, `404`, `422`) responses are stored (status, cacheable headers excluding `Set-Cookie`, body) |
| Repeat with same key, caller, path and body | Stored response replayed with `Idempotency-Replayed: true`; handler does not run |
| Repeat with same key and caller, different body or path/query | `422 Unprocessable Entity` (`IDEMPOTENCY_KEY_MISMATCH`) |
| Concurrent request with same key while first is running | Waits up to `ConcurrentWait` (default 5s) and replays once finished, or returns `409 Conflict` with `Retry-After: 1` |
| Handler returns `401`, `403`, `408`, `409`, `429`, `5xx`, or panics | Not cached; lock released so the client can safely retry with the same key |
| Response exceeds `MaxResponseBody` (default 1 MiB) | Streamed in full to the first caller; a small non-replayable sentinel is stored so repeats get `409 Conflict` instead of re-executing the handler |
| Cache write fails after handler finishes | Lock is retained until `LockTTL` expires so immediate retries get `409 Conflict` instead of running twice |
| First client disconnects right as handler finishes | Response is still persisted using a detached save context so the retry replays it |
| Missing caller identity (unauthenticated or mounted before auth) | Fails closed with `400 Bad Request` (`IDEMPOTENCY_CALLER_REQUIRED`); keys never share an anonymous scope |
| Missing `Idempotency-Key` | Passes through by default; returns `400 Bad Request` when `WithIdempotencyRequireKey()` is enabled |
| Empty, duplicate, control-char or > 255-byte `Idempotency-Key` | `400 Bad Request` (`INVALID_IDEMPOTENCY_KEY`) |
| Request body larger than `MaxRequestBody` (default 1 MiB) | `413 Request Entity Too Large` |
| Cache store or lock backend unreachable | Fails closed with `503 Service Unavailable` |

## Caller scoping and middleware order

Keys are scoped per `(caller, Idempotency-Key)` so two users choosing the same
key never collide, leak responses or poison each other's keys:

- By default, the middleware reads the authenticated actor from
  `authz.ActorFrom(r.Context())` (using `OrganizationID` and `ID`). Because it
  keys on the user ID rather than a raw bearer token, refreshing a JWT before
  retrying preserves the same scope.
- Pass `api.WithIdempotencyCaller(fn)` if your application stores caller
  identity in a session or custom context value (for example
  `app.HTTP.Session.GetString(r.Context(), "userID")`).
- Always mount `api.Idempotency` **after** authentication middleware. If the
  caller identity is empty, the middleware refuses the request with
  `400 Bad Request` rather than falling back to a shared scope.

## Lock expiry caveat

While a handler runs, the middleware automatically extends the distributed lock
before `LockTTL` expires. If the lock store becomes unreachable for nearly
`LockTTL` minus the safety margin, the handler's context is cancelled with
`cache.ErrLockNotHeld` and the stale handler will not write to the cache. Once
the lock expires on the store, another instance can accept a retry of that key,
so downstream side effects should still be guarded (for example with database
unique constraints) when strong exactly-once guarantees are required across
store partitions.

## Options

- `WithIdempotencyTTL(d)`: how long stored responses are kept (default `24h`).
- `WithIdempotencyLockTTL(d)`: distributed lock TTL while a handler runs;
  automatically extended before expiry (default `30s`).
- `WithIdempotencyConcurrentWait(d)`: how long a concurrent duplicate waits
  before returning `409 Conflict`; pass `0` for immediate `409` (default `5s`).
- `WithIdempotencyMethods(methods...)`: HTTP methods intercepted (default `POST`).
- `WithIdempotencyCaller(fn)`: caller-scoping function.
- `WithIdempotencyLocker(l)`: explicit `cache.Locker` if the cache backend does
  not implement `cache.Locker` directly.
- `WithIdempotencyRequireKey()`: require `Idempotency-Key` on covered methods.
- `WithIdempotencyMaxRequestBody(n)`: max request body bytes buffered for
  fingerprinting (default 1 MiB).
- `WithIdempotencyMaxResponseBody(n)`: max response body bytes buffered for
  caching (default 1 MiB; larger responses stream in full to the caller and
  skip caching).

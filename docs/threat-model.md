# Threat model

This is the threat model for applications built with tjo, on the road to
v1.0, where they take payments and hold personal data (#181). It names what
an attacker wants and where they can reach it. For each surface it gives the
defence and the test that holds it. Reporting a vulnerability is covered in
[SECURITY.md](../.github/SECURITY.md), which also says what is in scope.
Generated code is in scope.

## What is worth attacking

- **Accounts and sessions:** password hashes, session and remember-me
  cookies, TOTP secrets, recovery codes, passkeys, OAuth links.
- **Money:** payment intents, refunds, saved payment methods, and the
  webhooks that settle them.
- **Personal data:** customer records, addresses, order history, and what
  ends up in logs.
- **Authority:** admin panel access, organisation roles, signed URLs that
  grant downloads or actions.
- **The host:** outbound requests that the server makes for the attacker
  (SSRF), files written from uploads, and resources a request can exhaust.

## Who attacks

- **An anonymous client** on the internet, who controls every byte of a
  request: headers, body, multipart parts, query, cookies.
- **A signed-in user** reaching for another user's or organisation's data,
  or for a role they do not hold.
- **A webhook sender** who is not the provider: forged, replayed or
  reordered deliveries.
- **A component in the path** that reads a request differently from the
  application: a proxy, a WAF, a load balancer.

Out of scope, as in SECURITY.md: an attacker who already controls the host,
the `.env` file or the database.

## Trust boundaries and their defences

| Surface | Defence | Held by |
| --- | --- | --- |
| Client IP behind proxies | `X-Forwarded-For` and similar headers are read only from a trusted proxy. The rightmost untrusted hop wins, and the walk stops at the first entry that is not an address. | `internal/clientip`; `FuzzResolve` checks every input against a plain reference model. |
| Rate limits and throttling | Per address and per key. `api.CacheLimiter` and `security.ThrottleConfig.Counter` count on a backend every instance shares. An outage answers 503 unless fail-open is chosen. | `api`, `security` tests; #400. |
| Sessions and CSRF | Cookie, Redis and SQL session stores. CSRF tokens on state-changing requests. | Package and router tests. |
| Authentication | Password hashing, single-use tokens, TOTP, recovery codes, passkeys, OAuth/OIDC. Generated auth code is held to the same bar. | `auth` tests, starter tests. |
| Authorisation | Policy helpers and roles. The admin panel refuses to serve without an authorizer. | `authz`, `admin` tests. |
| Inbound webhooks | HMAC-SHA256 over id, timestamp and body, compared in constant time. A timestamp tolerance in both directions. Several secrets during rotation. Deduplication by event ID. Stripe and GitHub formats. | `webhook` tests; `FuzzVerifySignature` and `FuzzVerifiers` check that no made-up header verifies, that a real signature verifies, and that a changed body, id, secret or time does not. |
| Signed URLs | HMAC-SHA256 with an embedded timestamp and a maximum age. No secret means nothing verifies. | `FuzzSigner`: a token verifies only with its own secret, and changing any byte breaks it. |
| Request bodies | JSON is decoded strictly: one value, no duplicate keys, bounded size. Forms and multipart go through `validate`: values that do not convert are errors, a `form:"-"` field is never set from a request, and text cannot fill a file field. The layer `tjo.New` mounts caps bodies at `SecurityConfig.MaxRequestBytes`. | `api`, `validate` tests; `FuzzDecodeValues`, `FuzzDecodeBody`. |
| Uploads and images | The `images` pipeline validates uploads, reads EXIF without trusting its offsets, and serves media safely. | `images` tests; `FuzzReadEXIFOrientation`. |
| Outbound requests | Outbound webhooks and the notify webhook channel dial through `internal/safehttp`. It checks every address a host resolves to at dial time and refuses loopback, private, link-local and other non-public ones. It ignores proxies from the environment and follows no redirects. | `webhook`, `notify` SSRF tests. |
| SQL | The query builder and every store bind values. Identifiers come from the application's own constants. | Package tests on SQLite, PostgreSQL, MySQL and MariaDB. |
| Output | `html/template` escaping, CSP helpers and security headers. | `render`, `security` tests. |
| Logs and audit trails | `logging` redacts secrets, card numbers and personnummer by default. `activity` stores change sets redacted. | `redact`, `logging`, `activity` tests (#173). |
| Dependencies | `govulncheck` in CI on every pull request and weekly. The core's dependency budget is held by `deps_test.go`. | CI `vuln` job; `deps_test.go`. |

## Fuzzing

Native Go fuzz targets cover the parsers and verifiers an anonymous client
reaches first. CI runs each target for 30 seconds on every pull request and
push, and for 5 minutes on the weekly schedule. When a target fails, CI
uploads the input that found it. `go test -run 'FuzzX/<file>' ./pkg` replays
it.

```sh
go test -run '^$' -fuzz '^FuzzSigner$' -fuzztime 1m ./urlsigner
```

A target asserts what the code means, not only that it does not panic. The
targets were checked by mutating the code under them: a weakened HMAC
comparison, a one-sided timestamp window, a verifier over part of the body,
a skipped trust check, a proxy walk that skips bad hops, a wrong integer
width, and a `form:"-"` field that binds. Each of these fails its target.
`scripts/release/ci_fuzz_test.go` fails when a `Fuzz` function is missing
from CI.

New parsers and verifiers get a fuzz target. Findings are fixed and
regression-tested, or tracked as issues. Security findings follow
SECURITY.md and are not filed in public.

## Known limits

- **Redaction is a safety net.** A secret logged under a harmless key, as
  part of a struct, is logged as it is. Name sensitive fields so the key
  says what they are.
- **Fail-open is a choice.** A shared rate limit or throttle configured to
  fail open stops limiting while its backend is down.
- **Trusted proxies are configuration.** Trusting a proxy that a client can
  reach directly lets that client choose its own address.
- **An external review** of v1.0 is planned before release (#181). Its
  findings will be fixed or documented here.

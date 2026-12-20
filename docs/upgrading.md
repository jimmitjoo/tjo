# Upgrade Guide Index

Every Tjo release documents its exact upgrade steps and breaking changes in
[CHANGELOG.md](../CHANGELOG.md). Use this index to jump straight to the
releases between your current version and the latest release.

## Standard upgrade steps

Run `tjo upgrade --dry-run` first to preview the `go.mod` update, any mechanical
source rewrites, and the remaining manual steps for your version range, then run
`tjo upgrade` (or bump the framework and CLI by hand):

```bash
tjo upgrade --dry-run
tjo upgrade
```

1. Or update the framework and CLI manually so generated templates match the
   library version:

   ```bash
   go get github.com/jimmitjoo/tjo@latest
   go install github.com/jimmitjoo/tjo/cmd/tjo@latest
   ```

2. Review every release between your old and new versions in the table below.
3. Run your full test suite with the race detector:

   ```bash
   go vet ./...
   go test -race ./...
   ```

## Release-by-release index

| Upgrade path | Highlights and required actions | Detailed notes |
|---|---|---|
| **v0.22.x -> v0.23.0** | Shop starter (`tjo new -t shop`), automatic off-session subscription renewals (`payments` customer + saved-method APIs), security fixes | [CHANGELOG v0.23.0](../CHANGELOG.md#0230---2026-12-19) |
| **v0.21.x -> v0.22.0** | Commerce packages (`tax`, `inventory`, `statemachine`, `payments` Stripe/Klarna/Swish, `pdf`), optional `PutExclusive` on filesystems, API mail drivers now deliver attachments | [CHANGELOG v0.22.0](../CHANGELOG.md#0220---2026-12-18) |
| **v0.20.x -> v0.21.0** | `images` pipeline, `search` (SQL + Meilisearch), `pubsub` realtime relays for SSE/WebSockets, `money` package | [CHANGELOG v0.21.0](../CHANGELOG.md#0210---2026-12-18) |
| **v0.19.x -> v0.20.0** | `httpclient`, `webhook`, `api.Idempotency`, `tjotest` clock/factories/parallel tests, `localfs`/`memfs`. **Check:** `S3.Put` stores under `folder/<base name>`; `auth.Authenticate` returns account alongside `ErrNotActivated` | [CHANGELOG v0.20.0](../CHANGELOG.md#0200---2026-12-18) |
| **v0.18.x -> v0.19.0** | `scheduler`, `jobs` unique/batches/`EnqueueTx`, `events`, `notify`, `views/mail` embedded mail templates. **Rolling deploy:** drain pre-v0.19 workers before dispatching job batches | [CHANGELOG v0.19.0](../CHANGELOG.md#0190---2026-12-18) |
| **v0.18.0 -> v0.18.1** | Security fix: HTML mail templates now render with `html/template` instead of `text/template` | [CHANGELOG v0.18.1](../CHANGELOG.md#0181---2026-12-18) |
| **v0.17.x -> v0.18.0** | `validate`, typed `api.Handle`, `authz`, `cache.SQLCache` + `cache.Locker`. **Breaking:** `cache.Cache` methods now take `context.Context` as first argument and return `cache.ErrNotFound` | [CHANGELOG v0.18.0](../CHANGELOG.md#0180---2026-12-18) |
| **v0.16.x -> v0.17.0** | Standard-library `html/template` replaces Jet. Follow the dedicated [Migrating from Jet](migrating-from-jet.md) guide | [CHANGELOG v0.17.0](../CHANGELOG.md#0170---2026-12-18) |
| **v0.15.x -> v0.16.0** | Go 1.26 language floor and dependency updates | [CHANGELOG v0.16.0](../CHANGELOG.md#0160---2026-12-18) |
| **v0.14.x -> v0.15.0** | **Breaking:** single Go module (drop separate `email`/`llm`/`otel`/`sms`/`websocket` module requires), `database.NewQueryBuilder` with context replaces upper/db, database-backed job queue, mandatory `KEY` | [CHANGELOG v0.15.0](../CHANGELOG.md#0150---2026-12-17) |

## Dedicated migration guides and policies

- [Migrating from Jet to `html/template`](migrating-from-jet.md)
- [Security policy and supported release lines](../.github/SECURITY.md)
- [Full CHANGELOG.md](../CHANGELOG.md)

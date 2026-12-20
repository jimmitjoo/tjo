- **Exact keys in the other stores on MySQL and MariaDB (#444):** `payments`,
  `inventory`, `flags`, `statemachine`, `activity`, `search` and `webhook`
  (inbound and outbound) now make their key columns NO PAD, as `jobs`,
  `cache` and `auth` do. So a SKU, a payment idempotency key, an activity
  subject or a webhook event id that differs only in a trailing space is a
  key of its own. An older table is not converted at start. Each `Migrate`
  logs the `ALTER TABLE` that converts it, with every `DEFAULT` and `NULL`
  kept. Run it once, at a quiet moment.

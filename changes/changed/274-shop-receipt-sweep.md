- **The shop's receipt sweep reads one index (#274):** orders get `paid_at`,
  written in the transaction that makes them paid, and the minute sweep
  finds unsent receipts through an index on `(receipt_sent_at, paid_at)`
  instead of every unsent order's history. With 500,000 orders, 40 % never
  paid, a sweep went from 23 ms to 0.08 ms on PostgreSQL, and from about
  0.7 s to well under a millisecond on MySQL and MariaDB. A shop generated
  earlier copies the new `create_shop_zpaid_at` migration (see
  `docs/shop.md`).

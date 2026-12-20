- **Keys a trailing space apart are two keys on MySQL and MariaDB (#444):**
  the key columns of `jobs`, `cache` and `auth`'s identities were
  `utf8mb4_bin`, which ignores trailing spaces. So `"s"` and `"s "` were
  one unique job key, queue, step, cache key, lock, counter or OIDC subject.
  New tables now use a NO PAD binary collation: `utf8mb4_0900_bin`, or
  `utf8mb4_nopad_bin` on MariaDB without it. `Migrate` needs MySQL 8.0 or
  MariaDB 10.2. `auth` converts an existing identity table in `Migrate`.
  `jobs` and `cache` log, on each start, the `ALTER TABLE` that converts an
  older table, and never run it, since it rebuilds the table. Run it once, at
  a quiet moment. Converting can no longer fail with a duplicate key on
  MySQL 8.

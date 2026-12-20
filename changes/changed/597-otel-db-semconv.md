- **Breaking: OpenTelemetry database span attributes migrated to semconv v1.43.0 (#597)**:
  `otel.TracedDB`, `otel.TracedStmt`, and `otel.TracedTx` now emit stable
  OpenTelemetry v1.43.0 database semantic convention attributes
  (`db.system.name`, `db.namespace`, `db.query.text`, `db.operation.name`)
  instead of legacy v1.24 names (`db.system`, `db.name`, `db.statement`,
  `db.operation`), removing the last `semconv/v1.24.0` import in the module.
  `db.system.name` normalizes `postgres`/`pgx` to `postgresql`, `sqlite3` to
  `sqlite`, and unknown drivers to `other_sql`. `db.operation.name` captures
  the leading SQL operation keyword as written (`SELECT`, `INSERT`, `UPDATE`,
  `DELETE`) and is omitted for unrecognized commands and `Begin`.
  **Upgrading:** update trace queries, dashboards, and alerts from `db.system`,
  `db.name`, `db.statement`, and `db.operation` to `db.system.name`,
  `db.namespace`, `db.query.text`, and `db.operation.name`. Span names
  (`db.query`, `db.insert`, `db.transaction`, etc.) are unchanged. To
  transition without a flag day, set
  `OTEL_SEMCONV_STABILITY_OPT_IN=database/dup` (or `http/dup,database/dup`) to
  emit both v1.43 and legacy v1.24 attribute names (with the original legacy
  values) side by side until dashboards are updated.

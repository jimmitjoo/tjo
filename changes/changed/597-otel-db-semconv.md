- **Breaking: OpenTelemetry database span attributes migrated to semconv v1.43.0 (#597)**:
  `otel.TracedDB`, `otel.TracedStmt`, and `otel.TracedTx` now emit stable
  OpenTelemetry v1.43.0 database semantic convention attributes
  (`db.system.name`, `db.namespace`, `db.query.text`, `db.operation.name`)
  instead of legacy v1.24 names (`db.system`, `db.name`, `db.statement`,
  `db.operation`), removing the last `semconv/v1.24.0` import in the module.
  Driver aliases (`postgres`/`pgx` -> `postgresql`, `sqlite3` -> `sqlite`) are
  normalized on `db.system.name`.
  **Upgrading:** update trace queries, dashboards, and alerts from `db.system`,
  `db.name`, `db.statement`, and `db.operation` to `db.system.name`,
  `db.namespace`, `db.query.text`, and `db.operation.name`. To transition
  without a flag day, set `OTEL_SEMCONV_STABILITY_OPT_IN=database/dup` (or
  `http/dup,database/dup`) to emit both v1.43 and legacy v1.24 attribute names
  side by side until dashboards are updated.

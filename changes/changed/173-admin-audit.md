- **Admin audit trail backed by `activity.Log` (#173)**: `admin.Audit` now
  writes to `activity.Log` (`tjo_activity` by default) instead of a separate
  `tjo_admin_audit` table, giving admin panel writes PII redaction, chi
  request ID capture, and one unified history alongside application activity.
  Admin actions are stored under an `"admin."` prefix (`admin.create`,
  `admin.update`, `admin.delete`, `admin.export`, `admin.run:<name>`),
  stripped when read through `admin.Audit`. Added `admin.NewAuditOn(db, log)`
  to share a pre-configured `*activity.Log`, `(*activity.Log).PrunePrefix`
  (used by `(*admin.Audit).Prune` so pruning admin history never deletes
  application entries), and idempotent `(*admin.Audit).CopyFrom(ctx, oldTable)`
  for migrating historical rows from legacy `tjo_admin_audit` tables.
  **Upgrade:** run `panel.Audit().Migrate(ctx)` to create `tjo_activity`; if
  you have existing `tjo_admin_audit` history to preserve, run
  `panel.Audit().CopyFrom(ctx, "tjo_admin_audit")` once before dropping the
  old table.

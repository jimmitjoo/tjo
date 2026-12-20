- **Admin audit trail backed by `activity.Log` (#173)**: `admin.Audit` now
  writes to `activity.Log` (`tjo_activity` by default) instead of a separate
  `tjo_admin_audit` table, giving admin panel writes PII redaction, request
  ID capture (`activity.WithRequestID`, populated automatically by `tjo`'s
  router and `api.New`), and one unified history alongside application
  activity. Admin actions are stored under an `"admin."` prefix
  (`admin.create`, `admin.update`, `admin.delete`, `admin.export`,
  `admin.run:<name>`), stripped when read through `admin.Audit`. Added
  `admin.NewAuditOn(db, log)` to share a pre-configured `*activity.Log`,
  case-sensitive `(*activity.Log).PrunePrefix` (used by `(*admin.Audit).Prune`
  so pruning admin history never deletes application entries), and
  `(*admin.Audit).CopyFrom(ctx, oldTable)` which moves historical rows out of
  a legacy `tjo_admin_audit` table in transactional batches, emptying it so
  re-runs after an interruption or GDPR erasure never duplicate or resurrect
  rows. **Upgrade:** run `panel.Audit().Migrate(ctx)` to create
  `tjo_activity`; if you have existing `tjo_admin_audit` history to preserve,
  run `panel.Audit().CopyFrom(ctx, "tjo_admin_audit")` before dropping the
  emptied legacy table.

- **`gdpr.Activity(log, subjects...)` covers the activity log (#175).** It
  works as `gdpr.AdminAudit` does. The export includes what the person did and
  what was done to their record. The erasure keeps the entries under
  `gdpr.Pseudonym`, without the changed values about the person. It uses the
  new `(*activity.Log).ByActor`, `About`, `ReplaceActor` and `Redact`.

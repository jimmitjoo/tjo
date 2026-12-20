- **GDPR sources for what the framework stores (#175).**
  - **`gdpr.Sessions(manager, key)`:** erasure signs the person out on every
    device. The export lists each session by its token's SHA-256 and expiry,
    never the token or its values.
  - **`gdpr.Notifications(notifier)`:** exports and deletes the person's
    notifications. They are the new `(*notify.Notifier).All` and `Forget`.
  - **`gdpr.AdminAudit(audit, resources...)`:** exports the audit entries the
    person made and those about their record. Erasure keeps the entries:
    `gdpr.Pseudonym` replaces the actor, and the changed values about the
    person are removed. These use the new `(*admin.Audit).ByActor`, `About`,
    `ReplaceActor` and `Redact`.

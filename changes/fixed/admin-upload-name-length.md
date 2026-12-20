- **Admin: a long upload name keeps the naming rules:** `FileStore` cuts an
  uploaded file's name to its last 128 bytes. A name that was cut now follows
  the same rules as a short one, so it neither starts nor ends with `.` or
  `-`. A fuzz target for upload names runs in CI.

- **CSRF and input validation: exemptions follow the route:** the `/api/`
  exemption, `ExemptCSRF`, and the `security` package's CSRF `ExemptPaths`
  and `ExemptGlobs` and `InputValidationConfig.ExemptPaths` now apply only
  to a path that is exempt both decoded and in the form chi routes on. A
  fuzz target for the CSRF exemptions runs in CI.

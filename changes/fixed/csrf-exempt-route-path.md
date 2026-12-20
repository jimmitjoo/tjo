- **CSRF and input validation: exemptions follow the route:** the `/api/`
  exemption, `ExemptCSRF`, and the `security` package's CSRF `ExemptPaths`
  and `ExemptGlobs` and `InputValidationConfig.ExemptPaths` now apply only
  to a path that is exempt both decoded and in the form chi routes on. The
  `/api/` exemption and `InputValidationConfig.ExemptPaths` also leave out a
  path with a `.` or `..` segment, which a router that cleans paths would
  send elsewhere. A fuzz target for the CSRF exemptions runs in CI.

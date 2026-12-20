- **New projects have the wiring for a cookie banner (#175).**
  `gdpr.NewCookieConsent` is its server side.
  - **It is hidden until the site has something to ask:** `optionalCookies`
    in `consent.go` starts empty, and the banner shows once the application
    adds a purpose, such as `"analytics"`.
  - **It asks before optional cookies are set:** a handler or view checks
    `gdpr.Allowed(ctx, purpose)` first.
  - **The answer is a signed `tjo_consent` cookie,** and raising `Version`
    asks every visitor again.
  - **The banner is a plain form,** `views/partials/consent.html`. It needs no
    JavaScript, passes the production CSP, carries the CSRF token, and posts to
    `POST /consent`, which returns only to a path on the same site.
  - **For a signed-in visitor the answer can be kept as proof:** set
    `Consents` and `Subject`.

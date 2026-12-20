- **Fuzz targets for JSON bodies, the consent cookie, `return_to` and money
  (#181):**
  - `FuzzDecodeRequest` checks that no body whose objects name a member twice
    gets through, and that a body over the size limit is refused.
  - `FuzzCookieConsentRead` checks that the consent cookie is an answer the
    server signed, for the current version and within `MaxAge`, or no answer.
  - `FuzzLocalPathRedirect` checks that the banner's redirect keeps the
    visitor on the site, as a browser reads the `Location`.
  - `FuzzParse` checks that `money.Parse` and `ParseLocale` read exactly the
    amount the text says, and that every amount reads back from `String`,
    `Format`, JSON and its column.

  They run in CI's fuzz job.

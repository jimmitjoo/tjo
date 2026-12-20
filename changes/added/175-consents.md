- **Consent records: `gdpr.NewConsents` (#175).** Records what each person
  agreed to, in `tjo_consents`.
  - **The record is history, only appended to.** `Record`, `Current`, `Given`
    and `History` read and add to it.
  - **A new version of a purpose's terms asks again.**
  - **As a `Source`,** the history is exported. An erasure keeps it under
    `gdpr.Pseudonym` as proof of consent.

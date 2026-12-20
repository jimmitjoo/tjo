- **`gdpr.Auth` covers the `auth` stores (#175).** It erases what they hold
  about a person: reset tokens, social identities, passkeys, memberships and
  invitations.
  - **The export leaves out every credential:** reset tokens, invitation
    hashes and stored passkey credentials.
  - **The last owner of an organization is kept.** The erasure fails with
    `auth.ErrLastOwner` and names the organization.
  - **Invitations the person sent are kept,** under `gdpr.Pseudonym`.
  - **New store methods:** `(*auth.SQLResetStore).DeleteUser`,
    `(*auth.SQLOrganizationStore).InvitationsInvolving` and
    `ForgetInvitations`.

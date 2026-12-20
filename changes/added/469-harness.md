- **Comparative failure-case eval harness (part of #469)**: Added `-compare`
  mode in `evals/` to pit a scaffolded Tjo project (`tjo` arm) against an empty
  Go module (`scratch` arm) using identical prompts and hidden failure-case
  checks (`shop-checkout` lost provider answer, concurrent last item, CSP and
  CSRF; `saas-teams` tenant authorization, role checks, CSP and CSRF;
  `idempotent-api` replay, conflict, concurrent same-key POST and `migrate
  up/down/up`), with deterministic self-tests and JSON/markdown reporting that
  explicitly lists where Tjo loses.

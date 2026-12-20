- **Evals: the first comparative run is published (#469)**: `evals/README.md`
  has the result of `claude-sonnet-5-5` on both arms on 2026-12-20, with every
  failure and the raw report in `evals/results/`. Both arms got 15 of 19 checks.
  The three checks tjo lost, and one of those scratch lost, are defects of the
  harness, which the README explains. The one failure case neither arm handled
  is a retry after a lost provider answer.

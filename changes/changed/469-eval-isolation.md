- **Evals: the comparative eval keeps the hidden checks from the agent, and
  runs from an unreleased checkout (#469)**: each arm's agent gets a Go module
  cache of its own, since the machine's holds every published tjo version and
  with it `evals/comparative.go`. The tjo arm's copy of the framework now has
  `docs/`, which `AGENTS.md` points to, and still no `evals/`, `changes/`,
  `CHANGELOG.md` or tests. When `tjo new`'s own `go mod tidy` fails because
  the checkout has packages the last release lacks, the setup adds the
  arm's `replace` and tidies itself. `evals/sandbox` runs `claude -p` in a
  container that sees only the arm, so the agent cannot read the checkout or
  the rest of the host. The container has no capabilities, and its copy of
  the login is removed with it when the agent exits or is stopped at its
  timeout.

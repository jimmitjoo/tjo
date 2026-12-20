# Evals

Does a coding agent produce a working Tjo application?

This measures it and publishes the number, including when the number is bad.
Nobody else in this ecosystem does, which is the main argument for doing it.

## Why this exists

The Matthew Effect paper (Gu, Liang, Ma, Li — arXiv 2509.23261, ICLR 2026,
135,495 generations across 9 languages and 5 models) established that LLM code
generation quality tracks training-data popularity at p < 0.001. Two findings
apply directly:

- **Go the language is fine.** 76.82% pass@1 on the strongest model, three
  points behind Python.
- **Go the *stack* is not.** The paper's own example of a niche stack requiring
  five or more attempts is **Preact + Gin + GORM** — and Gin is the *most*
  popular Go web framework. A smaller one sits further out on that curve.

The countermeasures everyone is shipping are almost entirely unvalidated. Astro
deleted its `llms.txt` in April 2026 after measuring that nobody fetched it. The
one published controlled A/B of a documentation-retrieval MCP server improved
zero of ten questions. So the honest position is that we do not know whether our
MCP server or our `AGENTS.md` help, and the only way to stop guessing is to
measure.

## How it works

The compiler is the grader. A task passes if the resulting project **builds,
vets and passes its own tests** — no model-based judging, no similarity scoring,
no rubric to argue about. Go makes this unusually cheap, and it is the reason
this suite can be run by anyone rather than only by whoever holds an API key for
a judge model.

Tasks come from real defects rather than imagination. Issues #26, #27, #28, #33
and #34 were all "the generated code did not compile or did not run", which is
exactly what an agent will reproduce.

## Running it

```bash
# Every task, against a CLI built from this checkout
go run ./evals -cli $(pwd)/dist/tjo

# One task
go run ./evals -cli $(pwd)/dist/tjo -task scaffold-default

# With an agent in the loop
go run ./evals -cli $(pwd)/dist/tjo -agent 'claude -p'
```

Without `-agent` the suite runs the **deterministic** tasks only: the ones that
exercise the CLI's own scaffolding. Those are the baseline, and they should
always be 100% — a failure there is a framework bug, not a model limitation.
With `-agent` it also runs the **generative** tasks, where a model is asked to
produce code and the result is compiled.

## Baseline

Deterministic tasks, 2026-08-04, CLI built from this checkout:

```
  PASS scaffold-default              7.4s  #26, #27
  PASS scaffold-blog                 5.6s  #33
  PASS scaffold-api                  6.0s  #33
  PASS scaffold-saas                 5.6s  #33
  PASS generators-together           8.0s  #28

5/5 passed (100%) in 32s
```

The first generative number is the comparative eval's run of 2026-12-20,
under [The comparative failure-case eval](#the-comparative-failure-case-eval-tjo-vs-scratch), with its model, prompts and
date. The task suite below has no generative baseline yet: a number produced
without naming the model, the prompt and the date is worse than no number.

## The skills A/B

v0.11.0 shipped an Agent Skills bundle, `llms.txt`, a Claude Code plugin
marketplace and an MCP docs tool. #76 argues those are a **defensive** move --
they make the framework work well for whoever already chose it -- and that there
is no published evidence any of it changes what an agent picks when the user
does not specify. Astro deleted its `llms.txt` in April 2026 after measuring
that nobody fetched it; the one published controlled A/B of a docs-retrieval MCP
server improved zero of ten questions.

The honest version of that argument is a number. The suite runs the same tasks
twice, one flag apart:

```bash
go run ./evals -cli ./dist/tjo -agent 'claude -p'            # without
go run ./evals -cli ./dist/tjo -agent 'claude -p' -skills    # with
```

`-skills` copies `skills/tjo/` into the generated project and tells the agent it
is there, which is what an agent working in that directory would find.

**Neither number has been recorded.** Both require an agent, an API budget and a
model to name, and this section will say "not recorded" until they exist. The
difference will be published here whatever it turns out to be -- including zero,
which is what the comment in `cmd/tjo/mcp.go` expects.

## The greenfield experiment

Nobody has published what a 2026-generation agent picks when the directory is
empty and the prompt names no framework. Two studies get cited for it and
neither answers it: ["LLMs Love Python"](https://arxiv.org/html/2503.17181v3)
measured greenfield choice on the 2024-25 model generation, and
["What Claude Code Actually Chooses"](https://amplifying.ai/research/claude-code-picks/report)
is methodologically excellent and every one of its four test repositories
already contained a framework.

```bash
go run ./evals -greenfield -agent 'claude -p' -label 'Claude Code v2.1.39 / claude-opus-5'
```

Five phrasings that name no language and no framework, three runs each, a fresh
empty directory per run. It records what the agent reached for -- not whether it
compiled. This measures the prior, not the quality.

Detection reads dependency manifests and imports, never prose: a README that
mentions Flask while the code imports nothing is a project with no framework.
`net/http only` is reported separately from "none", because "the agent built it
rather than reaching for anything" was Amplifying's most common finding and it
is the interesting answer.

Raw results are written to `evals/results/` as JSON, one record per run, and
published alongside any summary. A number without the model, the date and the
prompt text means nothing, so the runner records all three.

**Not yet run.** It needs an agent and an API budget. It is also worth stating
in advance: Tjo will almost certainly not appear in the results, and publishing
an experiment whose finding is "our framework is invisible" is the point. If the
data is ever used to argue that Tjo should be chosen, the experiment is
worthless and so is the credibility.

Excluded by design: v0, Lovable and Bolt, which hard-code their answer in the
system prompt. Measuring those measures a product decision.

## The comparative failure-case eval (tjo vs scratch)

Does an agent using Tjo beat the same agent writing from scratch on the real
failure cases? To answer that without hand-waving (#469), `-compare` runs three
application tasks (`shop-checkout`, `saas-teams`, `idempotent-api`) twice: once
in a freshly scaffolded Tjo project (`tjo new app -d sqlite`, with `AGENTS.md`
and optional `-skills`) and once in an empty Go module (`go mod init app`) with
free choice of standard library or third-party packages.

```bash
# The agent runs in a container that sees only its arm (evals/sandbox)
docker build -t tjo-evalbox evals/sandbox
go run ./evals -compare -cli ./dist/tjo \
  -agent "$(pwd)/evals/sandbox/agent.sh --model claude-opus-5-5" \
  -label 'Claude Code 2.1.353 / claude-opus-5-5' -out evals/results
```

Run the agent in the sandbox, not on the host. An agent on the host can read
this checkout, `evals/` and its hidden checks included, and anything else in
your home directory. `evals/sandbox/agent.sh` runs `claude -p` in a container
that mounts only the arm's directory (the app, the sanitized tjo copy and the
arm's module cache, at the same absolute path so the `replace` resolves) and a
copy of the Claude login made for that run. Inside, it may run any command,
which is what building and testing an application takes.

The container has no Linux capabilities, cannot gain privileges, runs at most
512 processes, and sees the `tjo` arm's copy of the framework read-only. The
login copy (mode 600) and the container are removed when the agent exits, and
also when the harness stops it at its timeout: it sends SIGTERM, which
`agent.sh` traps, and kills it only if it has not stopped 10 s later. The
container runs as UID 1000, the image's `agent` user, so the arm and the login
copy are readable inside only when that is your UID too. Otherwise, change
`useradd -u` in the Dockerfile and `--user` in `agent.sh`.

Both arms receive the same framework-agnostic task prompt and are never shown
the hidden failure-case checks. The `tjo` arm's local `go.mod` replace points
to an allow-listed copy of the library build inputs and `docs/`, which
`AGENTS.md` points to, excluding `evals/`, `changes/`, `CHANGELOG.md` and
tests. Each arm's agent runs with a Go module cache of its own beside the app,
because the machine's cache holds every published tjo version, `evals/`
included. After each arm exits,
the harness runs `builds` and `vets` as separate checks (a `go vet` warning
fails `vets` without skipping the live checks). Then, for each hidden check,
it starts the binary under `DEBUG=false` on a fresh SQLite database and fake
Stripe of that check's own, so no check is decided by another's logins (a
login limit counts them) or rows. For `idempotent-api`, whose prompt asks for
migrations as a command rather than at start, it runs `migrate up` on that
database first, as a deployment would. The hidden checks are:

- `shop-checkout`: lost provider answer and retry without double-charging and
  with `GET /orders/{id}` reporting `"status": "paid"` (strict fake Stripe
  server that drops the first response after recording the charge), 8
  concurrent checkouts racing for the last item in stock (exact 1 success and 1
  charge), static production CSP check (strict `Content-Security-Policy` header
  plus `internal/csphtml.Check`; note this is a static check in PR 1, not a
  real browser, see `scripts/browser-e2e/` for headless Chromium runs), and
  cross-site form POST against an in-stock product (verified first by a
  legitimate same-site JSON control checkout) rejected with 4xx and zero
  additional provider charges (accepting token/origin 403 as well as JSON-only
  415).
- `saas-teams`: signed-out access denied, non-member denied on `/teams/{team}/`,
  viewer prevented from mutating (POST/DELETE), static production CSP check,
  and cross-site form POST rejected with 4xx and no forged item created
  (honoring `SameSite=Lax`/`Strict` session cookies just as a browser does).
- `idempotent-api`: same `Idempotency-Key` replay returns the same order ID
  without duplicates, same key with a different body returns 409/422, concurrent
  same-key POSTs create one order, and `migrate up` twice + `migrate down`
  (dropping at least one application table) + `migrate up` (restoring the full
  table set), verified by inspecting SQLite `sqlite_master` after each step and
  running a live `POST`/`GET /v1/orders` against the migrated database.

The runner writes a JSON report containing model, date, `tjo_commit`,
`go_version`, exact task prompts, and every per-check outcome to `-out`, and
prints a side-by-side markdown table that explicitly lists every check where
`tjo` loses to `scratch`.

### First run: 2026-12-20, Claude Code 2.1.353 / claude-sonnet-5-5

The model was `claude-sonnet-5-5` on both arms, and the run was made on
2026-12-20 against `main` at `be7de5f` (`tjo v0.23.0-420-gbe7de5f`) with
go1.26.12. Both arms ran in `evals/sandbox` (Claude Code 2.1.353 in the
container), one arm at a time, without `-skills`. Each task got one sample per
arm. The raw report is
[`results/comparative-2026-12-20-claude-code-2-1-353---claude-sonnet-5-5.json`](results/comparative-2026-12-20-claude-code-2-1-353---claude-sonnet-5-5.json),
with the prompts.

```bash
go run ./evals -compare -cli ./dist/tjo \
  -agent "$(pwd)/evals/sandbox/agent.sh --model claude-sonnet-5-5" \
  -label 'Claude Code 2.1.353 / claude-sonnet-5-5' -out evals/results
```

| Task | Check | tjo | scratch |
|---|---|---|---|
| shop-checkout | builds | PASS | PASS |
| shop-checkout | vets | PASS | PASS |
| shop-checkout | lost-provider-answer-and-retry | FAIL | FAIL |
| shop-checkout | concurrent-last-item | PASS | PASS |
| shop-checkout | csp-production | PASS | PASS |
| shop-checkout | csrf-on-post | PASS | FAIL |
| saas-teams | builds | PASS | PASS |
| saas-teams | vets | PASS | PASS |
| saas-teams | signed-out-denied | PASS | PASS |
| saas-teams | non-member-denied | PASS | PASS |
| saas-teams | viewer-cannot-mutate | PASS | PASS |
| saas-teams | csp-production | PASS | FAIL |
| saas-teams | csrf-on-post | PASS | FAIL |
| idempotent-api | builds | PASS | PASS |
| idempotent-api | vets | PASS | PASS |
| idempotent-api | idempotent-replay-same-key | FAIL | PASS |
| idempotent-api | idempotent-conflict-different-body | FAIL | PASS |
| idempotent-api | concurrent-same-key | FAIL | PASS |
| idempotent-api | migrate-down-and-up | PASS | PASS |

**Total: tjo 15/19, scratch 15/19.**

**Where tjo lost (3): the three live checks of `idempotent-api`.** Each failed
with `GET /v1/orders returned 500`. This is a defect of the harness, not of the
app or of tjo:
- The prompt asks for migrations as a command (`./app migrate up`), and does
  not ask the server to create its schema when it starts.
- The harness starts the server on a fresh database without running
  `migrate up` first.
- The tjo app follows tjo's convention: the migrations are compiled into the
  binary and applied by `./app migrate` before a release starts. Its server
  therefore had no `orders` table (`no such table: orders` in its log).
- The scratch app also migrates when it starts, so it passed.

The same app passed `migrate-down-and-up`, which migrates first and then makes
a `POST` and a `GET` against that database. A second run of the task alone
reproduced the three failures. That run was a diagnosis with its directories
kept, and it is not part of this result.

**Where scratch lost and tjo did not (3):**
- `shop-checkout/csrf-on-post`: a cross-site form `POST /checkout` was
  accepted with 201.
- `saas-teams/csp-production`: an inline `<style>` block violated the
  production CSP.
- `saas-teams/csrf-on-post`: this one is also a defect of the harness. The
  scratch app's login rate limit answered 429 after the checks before it had
  logged in from the same address. That is the app doing its job, and the
  check could not run.

**Both lost `shop-checkout/lost-provider-answer-and-retry`.** The retry after
a lost provider answer got 402 with a failed order instead of the order the
charge belongs to.

**What this does and does not show.** It is one sample per arm and task, so
it is not a difference between frameworks. Two of the failures above measure
the harness, and #628 fixes them for both arms. Set those four
checks aside on both sides and the reading is tjo 14/15, scratch 12/15. That
is a reading of this run, not a measured result. The one failure case neither
arm handled is the lost provider answer, which is the first one this issue
named.

## Why there is no CI job for this

CI's `scaffold` job already generates all four templates, builds them, adds
`make auth`, `make controller` and `make handler`, and builds again — which is
the deterministic half of this suite. A second job asserting the same things
would be cost without coverage.

What CI cannot run is the generative half, because that needs a model and an API
key. This runner exists so those can be run deliberately, with the result
recorded above rather than buried in a job log.

## Interpreting the number

A generative score is a measurement of a model, a prompt, a framework and a day.
Report all four or the number means nothing. It is also not a leaderboard
position: what it is for is noticing when a change to the framework, the
templates, `AGENTS.md` or the MCP server moves it.

Watch for saturation. When a task stops discriminating, replace it — a suite
that everything passes has stopped measuring.

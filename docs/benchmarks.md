# Benchmarks and performance budget

Tjo tracks the cost of its five core hot paths with standard `testing.B`
benchmarks, a checked-in performance budget (`benchmarks/budget.json`), and a
CI workflow (`.github/workflows/benchmarks.yml`) that compares every pull
request against `main` on the same runner.

## What is measured

| Area | Benchmark | What it exercises |
|---|---|---|
| Routing (default stack) | `BenchmarkTjoRoutingDefaultStack` | Full default `tjo.New` middleware stack (request ID, real IP, structured logger, recoverer, security headers, CORS, cookie session load, cross-origin protection, CSRF, body cap) serving `GET /ping` through chi |
| Routing (param) | `BenchmarkTjoRoutingParam` | Same full default middleware stack matching `/users/{id}` |
| Rendering (page) | `BenchmarkTjoRenderPage` | Cached `html/template` layout + page via `render.Render.Page` (`TemplateData`, `t`, `n`, `can`) |
| Rendering (block) | `BenchmarkTjoRenderBlock` | Cached fragment block via `render.Render.Block` |
| Validation (struct) | `BenchmarkTjoValidateStruct` | `validate.Validator.Struct` on a 5-field signup struct |
| Validation (bind) | `BenchmarkTjoValidateBindJSON` | `validate.Bind` strict JSON decode + struct validation |
| Query building | `BenchmarkTjoQueryBuilderSelect` | `database.QueryBuilder.ToSQL` (PostgreSQL `$N` dialect, `Select`, `Join`, `Where`, `WhereIn`, `OrderBy`, `Limit`, `Offset`) |
| Job claiming | `BenchmarkTjoJobsClaimSQLite` | `jobs.SQLQueue.TryPop` + `Complete` on a WAL-mode SQLite database |

## v0.24.0 baseline

Measured with Go 1.26 (`go test -run='^$' -bench='^BenchmarkTjo' -benchmem -benchtime=200ms -count=5 . ./render ./validate ./database ./jobs`) on Linux amd64 (`Intel Core i9-13900K`, median of 5 runs):

| Benchmark | Median ns/op | B/op | allocs/op | Budget (ns / B / allocs) |
|---|---:|---:|---:|---:|
| `BenchmarkTjoRoutingDefaultStack` | 5,807 | 6,060 | 89 | 60,000 / 8,000 / 105 |
| `BenchmarkTjoRoutingParam` | 5,371 | 6,395 | 91 | 60,000 / 8,500 / 110 |
| `BenchmarkTjoRenderPage` | 19,971 | 21,480 | 248 | 150,000 / 28,000 / 290 |
| `BenchmarkTjoRenderBlock` | 12,399 | 17,249 | 202 | 100,000 / 22,000 / 240 |
| `BenchmarkTjoValidateStruct` | 1,002 | 756 | 27 | 15,000 / 1,200 / 35 |
| `BenchmarkTjoValidateBindJSON` | 4,872 | 8,831 | 81 | 50,000 / 12,000 / 100 |
| `BenchmarkTjoQueryBuilderSelect` | 19,428 | 27,805 | 372 | 150,000 / 36,000 / 430 |
| `BenchmarkTjoJobsClaimSQLite` | 78,994 | 5,111 | 118 | 600,000 / 7,500 / 145 |

## How the regression budget works

Shared CI runners have wall-clock jitter across runs, while `B/op` and
`allocs/op` are deterministic on the same Go toolchain. `scripts/benchcheck`
therefore enforces two complementary checks:

1. **Absolute ceilings (`benchmarks/budget.json`)**:
   - Every benchmark listed in `benchmarks/budget.json` must be present in the
     run (a deleted or renamed benchmark fails closed).
   - Tight deterministic ceilings on `B/op` and `allocs/op` catch accidental
     per-request allocations immediately.
   - Generous `ns/op` ceilings leave room for slower virtualized CI runners
     while still blocking order-of-magnitude slowdowns.
2. **Same-runner PR comparison (`.github/workflows/benchmarks.yml`)**:
   - On every pull request, CI runs the suite on the PR head and on `main` in
     the same `ubuntu-latest` job (`-count=5 -benchtime=200ms`), compares
     medians, writes the table to the GitHub job summary, and fails if any
     benchmark slows down or increases allocations by more than `25%`
     (`max_regression: 0.25`, ignoring wall-time jitter below `500 ns/op`).
   - Individual entries in `benchmarks/budget.json` can set a custom
     `max_regression` or `"skip_relative": true`. `BenchmarkTjoJobsClaimSQLite`
     sets `"skip_relative": true` because it writes to disk in WAL mode on
     shared runners where noisy neighbours can swing disk latency past `25%`
     between sequential runs; its absolute `ns/op`, `B/op`, and `allocs/op`
     ceilings remain enforced.

## When the gate fails

- **Suspected runner noise**: re-run the `Benchmarks` workflow job.
- **Intentional slowdown or extra work** (for example a new default security
  check): explain the change and measured numbers in the PR description, raise
  the absolute ceilings in `benchmarks/budget.json` (and update the baseline
  table above) in the same PR if needed, and add the `benchmark-regression-ok`
  label to the PR. That label bypasses the relative PR-vs-base gate while still
  publishing the comparison table to the job summary and enforcing the absolute
  ceilings in `benchmarks/budget.json`.

## Running locally

```bash
make bench
```

Or run and compare two branches directly:

```bash
go test -run='^$' -bench='^BenchmarkTjo' -benchmem -benchtime=200ms -count=5 \
  . ./render ./validate ./database ./jobs | tee /tmp/bench-head.txt
go run ./scripts/benchcheck -input /tmp/bench-head.txt -budget benchmarks/budget.json
go run ./scripts/benchcheck -base /tmp/bench-base.txt -input /tmp/bench-head.txt -budget benchmarks/budget.json
```

When a deliberate feature (such as a new default security middleware) raises
the expected allocation count, update `benchmarks/budget.json` and the baseline
table above in the same PR with the measured numbers.

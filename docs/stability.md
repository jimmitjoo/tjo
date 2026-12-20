# Stability and deprecation policy

What a release of tjo may change in an application built on it, how a change
that breaks one is announced, how long a version gets security fixes, and
which Go it needs. Each promise here names where it is already written down or
what enforces it. A promise that nothing enforces is one this page does not
make.

## Versions

Tjo follows [Semantic Versioning](https://semver.org/). One module,
`github.com/jimmitjoo/tjo`, and one tag per release cover the framework, its
opt-in packages and the `tjo` CLI.

| Release | Before v1.0 | From v1.0 |
|---|---|---|
| Patch (`x.y.Z`) | Never breaks an application | Never breaks an application |
| Minor (`x.Y.0`) | May break, deliberately and announced | Does not break, except for a security fix that cannot be made otherwise |
| Major (`X.0.0`) | | May break, deliberately and announced |

Before v1.0 the API still moves. A wrong API kept for compatibility is kept
forever, so a minor release breaks it when that makes it right. v1.0 is when
the API stops moving: from then on, existing applications do not break in a
minor or patch release. Breaking an application by accident, or silently, is a
bug at any version. These are the rules in [AGENTS.md](../AGENTS.md) ("Break
deliberately, never by accident"), which every change to this repository
follows.

`make release` enforces the table. It reads the section of `CHANGELOG.md`
that it is about to tag, and refuses a patch release, or a minor release from
v1.0, that holds an entry marked breaking or anything under `### Removed`. The
only exception is a breaking entry under `### Security` in a minor release
(`go run ./scripts/changelog -release <version>`, tested in
`scripts/changelog` and `scripts/release`).

## What counts as breaking

A change is breaking when an application that built and behaved correctly
before needs to change to build or behave the same afterwards. In particular:

- **Go API:** an exported identifier in a non-internal package is removed or
  renamed, or a function's signature, or a type's fields or methods, change in a
  way that stops a caller from compiling.
- **Interfaces you implement:** a method is added to an interface that the
  docs ask you to implement, such as the drivers in
  [extending.md](extending.md).
- **Behaviour:** a documented behaviour or a default changes, so the same call
  or the same configuration does something else. That includes a check that
  starts refusing input it used to accept, as when v0.23.0 made `api.CORS`
  answer `"*"` without credentials.
- **Configuration:** an environment variable or a config field is renamed or
  removed, or its meaning changes.
- **The CLI:** a `tjo` command or flag that scripts use is removed or renamed,
  or its output format changes where it is meant to be read by a program.
- **Data:** a table the framework owns, such as `tjo_jobs`, changes in a way
  that its own `Migrate` does not apply, so the upgrade needs a step by hand.

These are not breaking:

- Fixing behaviour that contradicted its documentation. When applications
  may have come to depend on the old behaviour, the fix is marked breaking
  all the same, as #362 and #368 were.
- Additions: new packages, functions, methods, struct fields, options and
  configuration. Use keyed struct literals so that an added field does not
  stop your code from compiling.
- The text of error messages and log lines, the markup of the admin and ops
  pages, and performance. Compare errors with `errors.Is` and `errors.As`, not
  by their text.
- Anything in an `internal` package or unexported.
- Code that `tjo new` and `tjo make` generate. It is plain Go that your
  application owns, and a release never rewrites it. When a template changes,
  only code generated after the upgrade has the change. The framework API that
  generated code calls is covered like any other API, and a flaw in generated
  code is a vulnerability (see [SECURITY.md](../.github/SECURITY.md)).

## How a breaking change is announced

- The commit is marked `!` (`feat(api)!:`), as [AGENTS.md](../AGENTS.md)
  requires.
- Its changelog entry is marked in bold: `**Breaking: ...**` or
  `**Area (breaking): ...**` as its lead, or `**Breaking change:**` further
  on. It says what breaks, and gives the upgrade steps under
  `**Upgrading:**`. This is how `make release` finds it.
- The release's section in `CHANGELOG.md` opens with **Upgrading from
  vX.Y.x**, which lists every deliberate breaking change in it with a pointer
  to its entry, as v0.23.0's does.

## Deprecation

Something that is going away is deprecated first, and keeps working while it
is deprecated:

- Its doc comment gets a paragraph that starts with `Deprecated:` and names
  what to use instead. `staticcheck` and editors warn every caller (SA1019),
  as with `Background.ScheduleCron` (#498).
- The release that deprecates it says so under `### Deprecated` in the
  changelog, with the upgrade steps.
- It is removed at the earliest in the next release that may break: before
  v1.0 a later minor release, from v1.0 the next major. So there is always at
  least one minor release with the warning before the removal.
- The removal's entry under `### Removed` names the release that deprecated
  it, as "deprecated in v0.24.0". `make release` refuses a removal that does
  not, or whose deprecation is in the same minor line.

## Security support

Security fixes go to the latest minor line only, and there is no LTS branch.
[SECURITY.md](../.github/SECURITY.md) is the single place that says which line
that is, how to report a vulnerability and how quickly a report is answered.
`make release` refuses a release whose minor line SECURITY.md does not name.

Upgrading within the supported line is meant to be safe at any time: a patch
release never breaks, and before v1.0 a minor release lists its breaking
changes and their upgrade steps first.

## Go versions

The `go` line in tjo's `go.mod` is the oldest Go that builds it, and `tjo new`
writes the same line into a new application
(`TestGeneratedGoModMatchesFramework`). It is currently Go 1.26.

The floor follows the Go releases that the Go project still supports, which
are the two most recent. When a Go release leaves that support, or a security
fix in a dependency needs a newer Go, the floor rises in a minor release and
never in a patch. The changelog says so under `### Changed` with the upgrade
steps. v0.15.0 raised it from 1.25 to 1.26, because the fixes for twelve
advisories needed it.

Raising the floor raises the `go` line of your application's `go.mod` when it
upgrades tjo. The go command then fetches that toolchain if the installed one
is older, or stops and says which version it needs when `GOTOOLCHAIN=local`.

## Databases

Every release is tested on SQLite, PostgreSQL, MySQL and MariaDB
([testing-the-framework.md](testing-the-framework.md)). Dropping support for
one of them is a breaking change.

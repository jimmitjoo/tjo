# Changelog fragments

A PR does not edit `CHANGELOG.md`. It adds its entry as a file of its own:

```
changes/<heading>/<issue-or-short-name>.md
```

`<heading>` is one of `added`, `changed`, `deprecated`, `removed`, `fixed` or
`security`, the `###` headings of [Keep a Changelog](https://keepachangelog.com/).
Name the file after the issue (`changes/fixed/258.md`), or with a short name
when there is none. Two PRs never write the same file, so they never conflict
over the changelog.

The file holds the entry exactly as it will read in `CHANGELOG.md`: one or
more list entries, wrapped at about 78 columns, with no heading.

```markdown
- **Stripe: refunds past the first page were missed (#258)**: `FetchIntent`
  read only the refunds Stripe expands on the charge ...
```

An entry that breaks an application says so in its bold lead,
`**Breaking: ...**` or `**Area (breaking): ...**` (a `**Breaking change:**`
further on is found too), with its steps under
`**Upgrading:**`. An entry under `removed` names the release that deprecated
what it removes ("deprecated in v0.24.0"). `make release` reads both, and
refuses a release that [docs/stability.md](../docs/stability.md) says may not
carry them.

At release, `make changelog` moves every fragment to the end of its heading in
`## [Unreleased]` (making the heading if it is missing), in file-name order,
and deletes the files. It changes nothing else in the changelog. A fragment it
cannot place, such as one under an unknown heading, one that is not a list
entry, or a file outside a heading's directory, stops it before it writes
anything. `go test ./scripts/changelog/` checks the fragments in this
directory, so CI fails the PR that adds a bad one.

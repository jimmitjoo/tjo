package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const base = `# Changelog

Intro.

## [Unreleased]

### Added

- **One (#1)**: first.
- **Two (#2)**: second,
  wrapped.

### Fixed

- **Three (#3)**: third.

## [0.1.0] - 2026-01-01

### Added

- **Old (#0)**: released.
`

func frag(section, name, body string) fragment {
	return fragment{section: section, name: name, body: body}
}

func TestAFragmentGoesLastUnderItsHeading(t *testing.T) {
	got, err := apply(base, []fragment{frag("added", "9.md", "- **Nine (#9)**: ninth.\n")})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(base, "  wrapped.\n", "  wrapped.\n- **Nine (#9)**: ninth.\n", 1)
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestFragmentsOfOneHeadingKeepTheirFilenameOrder(t *testing.T) {
	got, err := apply(base, []fragment{
		frag("fixed", "b.md", "- B."),
		frag("fixed", "a.md", "- A.\n  more of A.\n\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(base, "- **Three (#3)**: third.\n", "- **Three (#3)**: third.\n- A.\n  more of A.\n- B.\n", 1)
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestAMissingHeadingIsMadeInKeepAChangelogOrder(t *testing.T) {
	got, err := apply(base, []fragment{
		frag("security", "s.md", "- S."),
		frag("changed", "c.md", "- C."),
		frag("deprecated", "d.md", "- D."),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(base,
		"  wrapped.\n\n### Fixed\n\n- **Three (#3)**: third.\n\n## [0.1.0]",
		"  wrapped.\n\n### Changed\n\n- C.\n\n### Deprecated\n\n- D.\n\n### Fixed\n\n- **Three (#3)**: third.\n\n### Security\n\n- S.\n\n## [0.1.0]", 1)
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestAnEmptyUnreleasedGetsItsFirstHeading(t *testing.T) {
	in := "# Changelog\n\n## [Unreleased]\n\n## [0.1.0] - 2026-01-01\n\n- old\n"
	got, err := apply(in, []fragment{frag("removed", "r.md", "- R.")})
	if err != nil {
		t.Fatal(err)
	}
	want := "# Changelog\n\n## [Unreleased]\n\n### Removed\n\n- R.\n\n## [0.1.0] - 2026-01-01\n\n- old\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestAnUnreleasedAtTheEndOfTheFileTakesFragments(t *testing.T) {
	in := "# Changelog\n\n## [Unreleased]\n\n### Fixed\n"
	got, err := apply(in, []fragment{frag("fixed", "f.md", "- F.")})
	if err != nil {
		t.Fatal(err)
	}
	if want := "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- F.\n"; got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

// A released section can have the same headings. Its entries are history and
// must not take a fragment, even when [Unreleased] lacks that heading.
func TestReleasedSectionsAreNeverTouched(t *testing.T) {
	in := "## [Unreleased]\n\n### Fixed\n\n- F.\n\n## [0.1.0] - 2026-01-01\n\n### Added\n\n- old\n"
	got, err := apply(in, []fragment{frag("added", "a.md", "- A.")})
	if err != nil {
		t.Fatal(err)
	}
	want := "## [Unreleased]\n\n### Added\n\n- A.\n\n### Fixed\n\n- F.\n\n## [0.1.0] - 2026-01-01\n\n### Added\n\n- old\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestWithoutFragmentsTheChangelogIsUnchanged(t *testing.T) {
	got, err := apply(base, nil)
	if err != nil || got != base {
		t.Fatalf("apply(nil) = %q, %v", got, err)
	}
}

func TestAChangelogWithoutUnreleasedIsAnError(t *testing.T) {
	_, err := apply("# Changelog\n\n## [0.1.0]\n", []fragment{frag("added", "a.md", "- A.")})
	if err == nil {
		t.Fatal("no error for a changelog without [Unreleased]")
	}
}

func TestAFragmentThatIsNotAListEntryIsAnError(t *testing.T) {
	for _, body := range []string{"", "\n\n", "Just prose.", "### Added\n- A."} {
		if _, err := apply(base, []fragment{frag("added", "x.md", body)}); err == nil {
			t.Errorf("no error for fragment %q", body)
		}
	}
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunFoldsTheFragmentsInAndRemovesThem(t *testing.T) {
	root := t.TempDir()
	cl := filepath.Join(root, "CHANGELOG.md")
	dir := filepath.Join(root, "changes")
	write(t, root, "CHANGELOG.md", base)
	write(t, dir, "README.md", "How to write a fragment.\n")
	write(t, dir, "fixed/.gitkeep", "")
	write(t, dir, "fixed/406.md", "- **Four (#406)**: fourth.\n")
	write(t, dir, "added/9.md", "- **Nine (#9)**: ninth.\n")

	n, err := run(cl, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("folded %d fragments, want 2", n)
	}
	got, _ := os.ReadFile(cl)
	if !strings.Contains(string(got), "  wrapped.\n- **Nine (#9)**: ninth.\n") ||
		!strings.Contains(string(got), "third.\n- **Four (#406)**: fourth.\n") {
		t.Fatalf("changelog:\n%s", got)
	}
	for _, gone := range []string{"fixed/406.md", "added/9.md"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there (err %v)", gone, err)
		}
	}
	for _, kept := range []string{"README.md", "fixed/.gitkeep"} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
}

func TestCheckWritesAndRemovesNothing(t *testing.T) {
	root := t.TempDir()
	cl := filepath.Join(root, "CHANGELOG.md")
	dir := filepath.Join(root, "changes")
	write(t, root, "CHANGELOG.md", base)
	write(t, dir, "added/9.md", "- Nine.\n")

	if n, err := run(cl, dir, true); err != nil || n != 1 {
		t.Fatalf("run(check) = %d, %v", n, err)
	}
	if got, _ := os.ReadFile(cl); string(got) != base {
		t.Errorf("check changed the changelog:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "added/9.md")); err != nil {
		t.Errorf("check removed the fragment: %v", err)
	}
}

// A bad fragment anywhere stops the whole run before anything is written, so
// a release never ships with half of its fragments folded in and the rest lost.
func TestABadFragmentWritesNothing(t *testing.T) {
	for name, path := range map[string]string{
		"unknown heading":      "improved/1.md",
		"file outside heading": "1.md",
		"not markdown":         "added/1.txt",
		"nested":               "added/deep/1.md",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			cl := filepath.Join(root, "CHANGELOG.md")
			dir := filepath.Join(root, "changes")
			write(t, root, "CHANGELOG.md", base)
			write(t, dir, "added/ok.md", "- OK.\n")
			write(t, dir, path, "- Bad.\n")

			if _, err := run(cl, dir, false); err == nil {
				t.Fatal("no error")
			}
			if got, _ := os.ReadFile(cl); string(got) != base {
				t.Errorf("the changelog was written:\n%s", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "added/ok.md")); err != nil {
				t.Errorf("the good fragment was removed: %v", err)
			}
		})
	}
}

func TestAMissingFragmentDirectoryIsNothingToDo(t *testing.T) {
	root := t.TempDir()
	cl := filepath.Join(root, "CHANGELOG.md")
	write(t, root, "CHANGELOG.md", base)
	if n, err := run(cl, filepath.Join(root, "changes"), false); err != nil || n != 0 {
		t.Fatalf("run = %d, %v", n, err)
	}
}

// The repository's own fragments must fold into its own changelog. This runs
// in CI with every PR, so a fragment in the wrong place fails its own PR
// instead of the release.
func TestTheRepositorysFragmentsApply(t *testing.T) {
	if _, err := run("../../CHANGELOG.md", "../../changes", true); err != nil {
		t.Fatal(err)
	}
}

package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// changelogWith is a changelog whose only release is v, with body as its
// section.
func changelogWith(v, body string) string {
	return "# Changelog\n\n## [Unreleased]\n\n## [" + v + "] - 2099-01-01\n\n" + body +
		"\n## [0.1.0] - 2026-01-01\n\n### Added\n\n- **Old (#0)**: released.\n"
}

const breaking = "### Changed\n\n- **Breaking: `x.Y` takes a context (#7)**: callers pass one.\n  **Upgrading:** pass `ctx`.\n"

const removedFrom = "### Removed\n\n- **`x.Old` (#8)**: deprecated in v0.24.0 for `x.New`.\n"

// docs/stability.md says which releases may break an application: before
// v1.0 a minor release may, a patch release never does, and from v1.0 only
// a major release may. make release reads the section of CHANGELOG.md that
// it is about to tag and refuses one that breaks that promise (#179).
func TestOnlyAReleaseThatMayBreakCarriesABreakingEntry(t *testing.T) {
	for _, tc := range []struct {
		version  string
		mayBreak bool
	}{
		{"0.24.0", true},
		{"0.24.1", false},
		{"1.0.0", true},
		{"1.2.0", false},
		{"1.2.3", false},
		{"2.0.0", true},
	} {
		for name, body := range map[string]string{"breaking entry": breaking, "removed entry": strings.Replace(removedFrom, "v0.24.0", "v0.1.0", 1)} {
			err := checkRelease(changelogWith(tc.version, body), tc.version)
			if tc.mayBreak && err != nil {
				t.Errorf("%s with a %s was refused: %v", tc.version, name, err)
			}
			if !tc.mayBreak && err == nil {
				t.Errorf("%s with a %s was accepted; it may not break an application", tc.version, name)
			}
		}
	}
}

// The ways the changelog already marks a breaking entry.
func TestABreakingEntryIsFoundHoweverItIsMarked(t *testing.T) {
	for _, entry := range []string{
		"- **Breaking: the admin's bulk form posts elsewhere (#9)**: ...",
		"- **Auth (breaking): `AcceptInvitation` checks email (#368)**: ...",
		"- **Breaking:** `Scheduler.Add` refuses a zone (#362).",
		// Further on in the entry, as changes/fixed/370.md writes it.
		"- **`database`: bind a time (#370)**: it bound a string.\n  `Faker.Now()` returns `time.Time`. **Breaking change:** callers change.",
	} {
		body := "### Fixed\n\n" + entry + "\n"
		if err := checkRelease(changelogWith("0.24.1", body), "0.24.1"); err == nil {
			t.Errorf("a patch release accepted %q", entry)
		}
	}
	// Mentioning the word is not marking the entry.
	body := "### Fixed\n\n- **Jobs: a retry no longer breaks the lease (#10)**: it held.\n"
	if err := checkRelease(changelogWith("0.24.1", body), "0.24.1"); err != nil {
		t.Errorf("a fix that mentions breaking was refused: %v", err)
	}
}

// A removal comes after a deprecation that shipped in an earlier minor
// line, so an application had at least one release with the warning.
func TestARemovalNamesAnEarlierDeprecation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"deprecated in an earlier minor", removedFrom, true},
		{"deprecated in this minor", strings.Replace(removedFrom, "v0.24.0", "v0.25.0", 1), false},
		{"no deprecation named", "### Removed\n\n- **`x.Old` (#8)**: gone.\n", false},
	} {
		err := checkRelease(changelogWith("0.25.0", tc.body), "0.25.0")
		if tc.ok && err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

func TestAReleaseTheChangelogDoesNotNameIsRefused(t *testing.T) {
	if err := checkRelease(changelogWith("0.24.0", "### Added\n\n- **A (#1)**: a.\n"), "0.24.1"); err == nil {
		t.Error("checkRelease accepted a version with no section")
	}
	if err := checkRelease(changelogWith("0.24.0", ""), "v0.24"); err == nil {
		t.Error("checkRelease accepted a version that is not major.minor.patch")
	}
}

// Every patch release this repository has shipped passes, so the rule
// describes what was done rather than inventing a new one.
func TestEveryShippedPatchReleasePasses(t *testing.T) {
	b, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	patches := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.[1-9]\d*)\]`).FindAllStringSubmatch(string(b), -1)
	if len(patches) == 0 {
		t.Fatal("no patch release in CHANGELOG.md")
	}
	for _, m := range patches {
		if err := checkRelease(string(b), m[1]); err != nil {
			t.Errorf("v%s: %v", m[1], err)
		}
	}
}

// From v1.0 the one break a minor release may carry is a security fix that
// cannot be made without one. It goes under Security, marked breaking with
// its upgrade steps, as v0.23.0's CORS fix (#348) was. A patch still may not.
func TestFromV1OnlyASecurityFixMayBreakInAMinor(t *testing.T) {
	security := strings.Replace(breaking, "### Changed", "### Security", 1)
	if err := checkRelease(changelogWith("1.3.0", security), "1.3.0"); err != nil {
		t.Errorf("a breaking security fix in v1.3.0 was refused: %v", err)
	}
	if err := checkRelease(changelogWith("1.3.1", security), "1.3.1"); err == nil {
		t.Error("a breaking security fix in a patch release was accepted")
	}
	if err := checkRelease(changelogWith("1.3.0", breaking), "1.3.0"); err == nil {
		t.Error("a breaking change outside Security in v1.3.0 was accepted")
	}
}

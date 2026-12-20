package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// These tests run the Makefile's release targets against a throwaway clone of
// the repository, with the working tree's Makefile copied in, so they test the
// Makefile as it is about to be committed and never touch this checkout's tags.
// Issue #331: release-check printed "test FAILED" and still exited 0, and
// release committed whatever `git add -A` found.

// repoRoot is the repository this package sits in.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func needTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"git", "make", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
}

// gitEnv gives commits and tags in the clone an identity and no signing, so the
// tests do not depend on the machine's git configuration.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=tjo release test", "GIT_AUTHOR_EMAIL=release-test@example.invalid",
		"GIT_COMMITTER_NAME=tjo release test", "GIT_COMMITTER_EMAIL=release-test@example.invalid",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=commit.gpgsign", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=tag.gpgsign", "GIT_CONFIG_VALUE_1=false",
	)
}

func run(t *testing.T, dir, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	out, err := run(t, dir, name, args...)
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return out
}

// clone makes a clean clone of HEAD with this tree's Makefile committed on top.
func clone(t *testing.T) string {
	t.Helper()
	needTools(t)
	dir := filepath.Join(t.TempDir(), "tjo")
	mustRun(t, repoRoot(t), "git", "clone", "-q", "--no-hardlinks", repoRoot(t), dir)
	mk, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), mk, 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, dir, "git", "add", "Makefile")
	// diff --cached --quiet exits non-zero when the Makefile differs from HEAD.
	if _, err := run(t, dir, "git", "diff", "--cached", "--quiet"); err != nil {
		mustRun(t, dir, "git", "commit", "-q", "-m", "test: the Makefile under test")
	}
	return dir
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasTag(t *testing.T, dir, tag string) bool {
	t.Helper()
	return strings.TrimSpace(mustRun(t, dir, "git", "tag", "-l", tag)) != ""
}

// readyForRelease makes the clone what a release PR leaves behind for version
// v: no fragments left, and CHANGELOG.md, llms.txt and llms-full.txt naming it.
func readyForRelease(t *testing.T, dir, v string) {
	t.Helper()
	frags, _ := filepath.Glob(filepath.Join(dir, "changes", "*", "*.md"))
	for _, f := range frags {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(rel string, re *regexp.Regexp, repl string) {
		path := filepath.Join(dir, rel)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !re.Match(b) {
			t.Fatalf("%s: no line matching %s to stamp the version on", rel, re)
		}
		if err := os.WriteFile(path, re.ReplaceAll(b, []byte(repl)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	edit("CHANGELOG.md", regexp.MustCompile(`(?m)^## \[Unreleased\]\n`), "## [Unreleased]\n\n## ["+v+"] - 2099-01-01\n")
	edit("llms.txt", regexp.MustCompile(`(?m)^Version: v[0-9.]+\.`), "Version: v"+v+".")
	edit("llms-full.txt", regexp.MustCompile(`(?m)^Version v[0-9.]+\.`), "Version v"+v+".")
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		t.Fatalf("version %q has no major.minor", v)
	}
	edit(".github/SECURITY.md", regexp.MustCompile("`v[0-9]+\\.[0-9]+\\.x`"), "`v"+parts[0]+"."+parts[1]+".x`")
	mustRun(t, dir, "git", "add", "-A")
	mustRun(t, dir, "git", "commit", "-q", "-m", "test: release PR for v"+v)
}

func TestReleaseTestsFailWhenATestFails(t *testing.T) {
	dir := clone(t)
	write(t, dir, "zzrelease/fail_test.go", "package zzrelease\n\nimport \"testing\"\n\nfunc TestFails(t *testing.T) { t.Fatal(\"deliberately failing\") }\n")

	out, err := run(t, dir, "make", "--no-print-directory", "release-test", "PKGS=./zzrelease/")
	if err == nil {
		t.Fatalf("make release-test exited 0 with a failing test:\n%s", out)
	}
	if !strings.Contains(out, "deliberately failing") {
		t.Errorf("the failing test's output was hidden:\n%s", out)
	}
}

func TestReleaseTestsFailWhenVetFails(t *testing.T) {
	dir := clone(t)
	write(t, dir, "zzrelease/vet.go", "package zzrelease\n\nimport \"fmt\"\n\nfunc Bad() string { return fmt.Sprintf(\"%d\", \"not a number\") }\n")

	out, err := run(t, dir, "make", "--no-print-directory", "release-test", "PKGS=./zzrelease/")
	if err == nil {
		t.Fatalf("make release-test exited 0 with a vet finding:\n%s", out)
	}
}

func TestReleaseTestsPassWhenEverythingPasses(t *testing.T) {
	dir := clone(t)
	write(t, dir, "zzrelease/pass_test.go", "package zzrelease\n\nimport \"testing\"\n\nfunc TestPasses(t *testing.T) {}\n")

	if out, err := run(t, dir, "make", "--no-print-directory", "release-test", "PKGS=./zzrelease/"); err != nil {
		t.Fatalf("make release-test failed on passing tests: %v\n%s", err, out)
	}
}

func TestReleaseRefusesAnUntrackedFile(t *testing.T) {
	dir := clone(t)
	readyForRelease(t, dir, "9.9.9")
	write(t, dir, "scratch.txt", "left behind\n")

	out, err := run(t, dir, "make", "--no-print-directory", "release", "v=9.9.9")
	if err == nil || hasTag(t, dir, "v9.9.9") {
		t.Fatalf("make release went ahead with an untracked file:\n%s", out)
	}
}

func TestReleaseRefusesAStagedChange(t *testing.T) {
	dir := clone(t)
	readyForRelease(t, dir, "9.9.9")
	write(t, dir, "README.md", "staged, not committed\n")
	mustRun(t, dir, "git", "add", "README.md")

	out, err := run(t, dir, "make", "--no-print-directory", "release", "v=9.9.9")
	if err == nil || hasTag(t, dir, "v9.9.9") {
		t.Fatalf("make release went ahead with a staged change:\n%s", out)
	}
}

func TestReleaseRefusesAVersionTheDocsDoNotName(t *testing.T) {
	for _, file := range []string{"CHANGELOG.md", "llms.txt", "llms-full.txt", ".github/SECURITY.md"} {
		t.Run(file, func(t *testing.T) {
			dir := clone(t)
			readyForRelease(t, dir, "9.9.9")
			// Put this one file back as it was before the release PR.
			mustRun(t, dir, "git", "checkout", "HEAD~1", "--", file)
			mustRun(t, dir, "git", "commit", "-q", "-m", "test: "+file+" without the version")

			out, err := run(t, dir, "make", "--no-print-directory", "release", "v=9.9.9")
			if err == nil || hasTag(t, dir, "v9.9.9") {
				t.Fatalf("make release tagged v9.9.9 although %s does not name it:\n%s", file, out)
			}
			if !strings.Contains(out, file) {
				t.Errorf("the refusal does not say which file is missing the version:\n%s", out)
			}
		})
	}
}

// docs/stability.md says a patch release never breaks an application, and
// make release is where that is enforced: a patch whose section in the
// changelog has an entry marked breaking is not tagged (#179).
func TestReleaseRefusesAPatchThatBreaks(t *testing.T) {
	dir := clone(t)
	readyForRelease(t, dir, "9.9.1")
	path := filepath.Join(dir, "CHANGELOG.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := "## [9.9.1] - 2099-01-01\n\n### Changed\n\n- **Breaking: `x.Y` takes a context (#1)**: pass one.\n"
	b = []byte(strings.Replace(string(b), "## [9.9.1] - 2099-01-01\n", entry, 1))
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, dir, "git", "commit", "-q", "-am", "test: a breaking entry in a patch")

	out, err := run(t, dir, "make", "--no-print-directory", "release", "v=9.9.1")
	if err == nil || hasTag(t, dir, "v9.9.1") {
		t.Fatalf("make release tagged a patch release with a breaking entry:\n%s", out)
	}
	if !strings.Contains(out, "docs/stability.md") {
		t.Errorf("the refusal does not point to the policy:\n%s", out)
	}
}

func TestReleaseCommitsOnlyTheVersionReferences(t *testing.T) {
	dir := clone(t)
	readyForRelease(t, dir, "9.9.9")
	// An ignored build output must stay out of the release commit too.
	write(t, dir, "dist/tjo", "binary\n")

	out, err := run(t, dir, "make", "--no-print-directory", "release", "v=9.9.9")
	if err != nil {
		t.Fatalf("make release failed on a release-ready tree: %v\n%s", err, out)
	}
	if !hasTag(t, dir, "v9.9.9") {
		t.Fatalf("no tag v9.9.9:\n%s", out)
	}
	files := strings.Fields(mustRun(t, dir, "git", "show", "--name-only", "--format=", "v9.9.9^{commit}"))
	if len(files) != 1 || files[0] != "cmd/tjo/templates/go.mod.txt" {
		t.Errorf("the release commit holds %v, want only cmd/tjo/templates/go.mod.txt", files)
	}
	if !strings.Contains(mustRun(t, dir, "git", "show", "v9.9.9:cmd/tjo/templates/go.mod.txt"), "github.com/jimmitjoo/tjo v9.9.9") {
		t.Error("the scaffold template does not pin v9.9.9")
	}
}

// TestActionlintIsPinnedOnce: make lint-workflows and CI ran different
// actionlint releases, so a workflow could pass locally and fail in CI.
func TestActionlintIsPinnedOnce(t *testing.T) {
	pinnedOnce(t, `actionlint(?:/cmd/actionlint@v|:)([0-9]+\.[0-9]+\.[0-9]+)`, "Makefile", ".github/workflows/ci.yml")
}

// TestStaticcheckIsPinnedOnce: make lint and ci.yml's lint job run one
// staticcheck, or code that passes locally fails in CI (#333).
func TestStaticcheckIsPinnedOnce(t *testing.T) {
	pinnedOnce(t, `staticcheck@v([0-9]+\.[0-9]+\.[0-9]+)`, "Makefile", ".github/workflows/ci.yml")
}

// pinnedOnce checks that every file names the tool's version, and that they
// all name the same one.
func pinnedOnce(t *testing.T, pattern string, files ...string) {
	t.Helper()
	root := repoRoot(t)
	versions := map[string]string{}
	re := regexp.MustCompile(pattern)
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		m := re.FindAllStringSubmatch(string(b), -1)
		if len(m) == 0 {
			t.Fatalf("%s names no version for %s", rel, pattern)
		}
		for _, v := range m {
			versions[rel+" "+v[1]] = v[1]
		}
	}
	seen := map[string]bool{}
	for _, v := range versions {
		seen[v] = true
	}
	if len(seen) != 1 {
		t.Errorf("versions differ: %v", versions)
	}
}

// #179: the stability policy is read where a release is read. The readme,
// the notes that release.yml publishes with every release, and SECURITY.md
// link it.
func TestTheStabilityPolicyIsLinkedFromTheReleaseNotesAndTheReadme(t *testing.T) {
	for _, rel := range []string{"readme.md", ".github/workflows/release.yml", ".github/SECURITY.md"} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "docs/stability.md") {
			t.Errorf("%s does not link docs/stability.md", rel)
		}
	}
}

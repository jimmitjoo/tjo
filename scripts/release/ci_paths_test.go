package release

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// proseOnly returns the paths-ignore list of the pull_request trigger in
// ci.yml: the files a pull request may change without CI running (#427).
func proseOnly(t *testing.T, root string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?m)^  pull_request:\n    paths-ignore:\n((?:      - .*\n)+)`).FindSubmatch(b)
	if block == nil {
		t.Fatal("ci.yml: pull_request has no paths-ignore list")
	}
	var paths []string
	for _, line := range strings.Split(strings.TrimSpace(string(block[1])), "\n") {
		paths = append(paths, strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- ")), `'"`))
	}
	return paths
}

// TestCISkipsOnlyFilesNothingReads: a pull request that changes only the
// files in paths-ignore runs no CI. That is safe only while no test, tool or
// embed reads them, as docs/**, changes/**, readme.md, AGENTS.md, .github/SECURITY.md,
// skills/** and CHANGELOG.md are read. So the list names files, never globs:
// a new Markdown file runs CI until someone adds it here, and adding one that
// code names fails this test.
func TestCISkipsOnlyFilesNothingReads(t *testing.T) {
	root := repoRoot(t)
	ignored := proseOnly(t, root)

	for _, p := range ignored {
		if strings.ContainsAny(p, "*?[!") {
			t.Errorf("paths-ignore entry %q is a pattern; name the file", p)
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err != nil {
			t.Errorf("paths-ignore entry %q: %v", p, err)
		}
		// These are read as directories (docs/freshness_test.go lists every
		// docs/*.md, make changelog every fragment), so no file names them
		// and the check below cannot see it.
		for _, dir := range []string{"docs/", "changes/", "skills/"} {
			if strings.HasPrefix(p, dir) {
				t.Errorf("paths-ignore entry %q is under %s, which tests read as a directory", p, dir)
			}
		}
	}

	code := map[string]bool{".go": true, ".sh": true, ".yml": true, ".yaml": true, ".cjs": true, ".js": true, ".txt": true, ".json": true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" || rel == "node_modules" || strings.HasSuffix(rel, "/node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !code[filepath.Ext(path)] && d.Name() != "Makefile" {
			return nil
		}
		if rel == ".github/workflows/ci.yml" || rel == "scripts/release/ci_paths_test.go" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, p := range ignored {
			if name := filepath.Base(p); strings.Contains(string(b), name) {
				t.Errorf("%s names %s, which ci.yml lets a pull request change without CI", rel, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

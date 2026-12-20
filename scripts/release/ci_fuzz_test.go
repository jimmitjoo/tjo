package release

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEveryFuzzTargetRunsInCI: ci.yml's fuzz job lists each fuzz target in
// the repository, by package and name, so a new target cannot be left out of
// CI, nor a removed one stay in it (#181).
func TestEveryFuzzTargetRunsInCI(t *testing.T) {
	root := repoRoot(t)
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^          - \{ pkg: (\./[\w/.-]*), target: (Fuzz\w+) \}$`).FindAllSubmatch(ci, -1) {
		listed[string(m[1])+" "+string(m[2])] = true
	}
	if len(listed) == 0 {
		t.Fatal("ci.yml has no fuzz matrix: `- { pkg: ./x, target: FuzzY }` lines")
	}

	fuzz := regexp.MustCompile(`(?m)^func (Fuzz\w+)\(\w+ \*testing\.F\)`)
	found := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || d.Name() == "templates" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		for _, m := range fuzz.FindAllSubmatch(b, -1) {
			found["./"+filepath.ToSlash(rel)+" "+string(m[1])] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for k := range found {
		if !listed[k] {
			t.Errorf("fuzz target %s is not in ci.yml's fuzz matrix", k)
		}
	}
	for k := range listed {
		if !found[k] {
			t.Errorf("ci.yml's fuzz matrix lists %s, which does not exist", k)
		}
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The agent's go commands must not find the hidden checks in the machine's
// module cache: every published tjo version there carries
// evals/comparative.go. Each arm runs with a module cache of its own, next to
// its app, writable so the run can be removed afterwards (#469).
func TestComparativeAgentGetsAModuleCacheOfItsOwn(t *testing.T) {
	parent := t.TempDir()
	app := filepath.Join(parent, "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "agent.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ngo env GOMODCACHE > gomodcache.txt\ngo env GOFLAGS > goflags.txt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runAgentInDir(script, app, "prompt", time.Minute); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(app, "gomodcache.txt"))
	if err != nil {
		t.Fatal(err)
	}
	cache := strings.TrimSpace(string(got))
	machine, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	if cache == strings.TrimSpace(string(machine)) {
		t.Fatalf("the agent used the machine's module cache %s", cache)
	}
	if rel, err := filepath.Rel(parent, cache); err != nil || strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, filepath.Join("app", "")) {
		t.Errorf("module cache %s, want one beside the app in %s, outside the app itself", cache, parent)
	}
	flags, _ := os.ReadFile(filepath.Join(app, "goflags.txt"))
	if !strings.Contains(string(flags), "-modcacherw") {
		t.Errorf("GOFLAGS %q, want -modcacherw so the run's cache can be removed", flags)
	}
}

// The tjo arm gets the framework's docs, which AGENTS.md points to, but none
// of evals/, changes/ or CHANGELOG.md, and no tests (#469).
func TestSanitizedModuleCopyKeepsDocsAndNotTheEvals(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "tjo-module")
	if err := copyModuleWithoutEvals(root, dst); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"docs/activity.md", "docs/shop.md", "go.mod", "tjo.go"} {
		if _, err := os.Stat(filepath.Join(dst, want)); err != nil {
			t.Errorf("the copy lacks %s: %v", want, err)
		}
	}
	for _, gone := range []string{"evals", "changes", "CHANGELOG.md", "tjo_test.go"} {
		if _, err := os.Stat(filepath.Join(dst, gone)); err == nil {
			t.Errorf("the copy has %s", gone)
		}
	}
	err = filepath.WalkDir(dst, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, hidden := range []string{"lost-provider-answer-and-retry", "checkShopConcurrentLastItem", "comparative_test.go"} {
			if strings.Contains(string(b), hidden) {
				t.Errorf("%s names the hidden check %s", p, hidden)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The tjo arm is scaffolded by the CLI under test, whose go.mod pins the last
// released tjo. From a checkout with packages that release lacks, the CLI's
// own go mod tidy fails before the arm's replace points at the checkout. The
// setup then adds the replace and tidies itself, so the arm builds against
// the checkout it measures (#469).
func TestTjoArmSetupBuildsAgainstTheCheckoutBeforeARelease(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "tjo")
	script := `#!/bin/sh
mkdir -p app
cat > app/go.mod <<'MOD'
module app

go 1.26.0

require github.com/jimmitjoo/tjo v0.0.1
MOD
cat > app/main.go <<'SRC'
package main

import _ "github.com/jimmitjoo/tjo/gdpr"

func main() {}
SRC
echo "go mod tidy failed in app: exit status 1" >&2
exit 1
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if err := defaultSetupComparativeArm(ArmTjo, "probe", cli, parent, false); err != nil {
		t.Fatalf("setup: %v", err)
	}
	mod, err := os.ReadFile(filepath.Join(parent, "app", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mod), "replace github.com/jimmitjoo/tjo => "+filepath.Join(parent, "tjo-module")) {
		t.Fatalf("go.mod has no replace to the sanitized copy:\n%s", mod)
	}
	build := exec.Command("go", "build", "./...")
	build.Dir = filepath.Join(parent, "app")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("the arm does not build: %v\n%s", err, out)
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/core"
)

// TestGeneratedTestsRunThroughTheRouter covers issue #96. The handler test
// tjo generated opened with t.Skip, because nothing could build an
// application inside a test, and tjo make handler generated no test at all.
//
// This generates a handler and a resource controller into a throwaway project
// that uses this checkout of the framework, then runs the tests they came
// with. -v and the PASS lines prove they ran rather than skipped.
func TestGeneratedTestsRunThroughTheRouter(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}

	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	gomod := "module myapp\n\ngo 1.25.0\n\nrequire github.com/jimmitjoo/tjo v0.0.0\n\nreplace github.com/jimmitjoo/tjo => " + repo + "\n"
	for _, m := range []string{"email", "llm", "otel", "sms", "websocket"} {
		gomod += "replace github.com/jimmitjoo/tjo/" + m + " => " + filepath.Join(repo, m) + "\n"
	}
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", gomod)
	// The skeleton's Handlers, reduced to what generated code touches.
	write("handlers/handlers.go", "package handlers\n\nimport \"github.com/jimmitjoo/tjo\"\n\ntype Handlers struct {\n\tApp *tjo.Tjo\n}\n")

	previous := cfg
	cfg = &core.CLIConfig{RootPath: dir}
	t.Cleanup(func() { cfg = previous })

	if err := doHandler("thing"); err != nil {
		t.Fatal(err)
	}
	if err := doResourceController("widget"); err != nil {
		t.Fatal(err)
	}
	if err := doPolicy("Order"); err != nil {
		t.Fatal(err)
	}

	// tidy writes the go.sum the replaced framework needs. It reads the module
	// cache first and the proxy for what is missing. This ran with GOPROXY=off
	// on the theory that the cache holds everything, which is true on a
	// developer's machine and false on a CI runner: tidy also resolves the
	// tests of every dependency, and nothing else in the run had fetched those.
	env := append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	for _, args := range [][]string{{"mod", "tidy"}, {"test", goTestTimeout(t), "-count=1", "-v", "./handlers", "./policies"}} {
		cmd := exec.Command(gobin, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if args[0] == "test" {
			for _, want := range []string{"--- PASS: TestThing", "--- PASS: TestWidgetHandlers", "--- PASS: TestOrderPolicy"} {
				if !strings.Contains(string(out), want) {
					t.Errorf("%q not in the output:\n%s", want, out)
				}
			}
			if strings.Contains(string(out), "--- SKIP") {
				t.Errorf("a generated test skipped:\n%s", out)
			}
		}
	}
}

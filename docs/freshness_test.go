package docs_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestAgentDocsStayFresh guards issue #322: the files agents and humans read
// first (llms.txt, llms-full.txt, skills/tjo/*, SECURITY.md, readme.md) must
// match the current one-module repository, pinned template version, CLI flags,
// full docs/*.md set, and public package list.
func TestAgentDocsStayFresh(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	readRepo := func(rel string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(raw)
	}

	// 1. Pinned version in llms.txt and llms-full.txt matches cmd/tjo/templates/go.mod.txt.
	goModTpl := readRepo("cmd/tjo/templates/go.mod.txt")
	verMatch := regexp.MustCompile(`github\.com/jimmitjoo/tjo\s+(v[0-9]+\.[0-9]+\.[0-9]+)`).FindStringSubmatch(goModTpl)
	if verMatch == nil {
		t.Fatalf("could not find pinned tjo version in cmd/tjo/templates/go.mod.txt")
	}
	pinnedVersion := verMatch[1]

	llmsTxt := readRepo("llms.txt")
	llmsFull := readRepo("llms-full.txt")
	if !strings.Contains(llmsTxt, "Version: "+pinnedVersion) {
		t.Errorf("llms.txt does not declare Version: %s", pinnedVersion)
	}
	if !strings.Contains(llmsFull, "Version "+pinnedVersion) && !strings.Contains(llmsFull, "Version: "+pinnedVersion) {
		t.Errorf("llms-full.txt does not declare Version %s", pinnedVersion)
	}

	// 2. Every docs/*.md file is linked in llms.txt.
	docEntries, err := os.ReadDir(filepath.Join(repoRoot, "docs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range docEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		relLink := "docs/" + entry.Name()
		if !strings.Contains(llmsTxt, relLink) {
			t.Errorf("llms.txt does not link %s", relLink)
		}
	}

	// 3. Every public top-level library package in the repo is named in llms.txt.
	topEntries, err := os.ReadDir(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	skipDirs := map[string]bool{
		"cmd":      true,
		"docs":     true,
		"evals":    true,
		"internal": true,
		"scripts":  true,
		"skills":   true,
		"changes":  true,
	}
	var pkgs []string
	for _, entry := range topEntries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || skipDirs[entry.Name()] {
			continue
		}
		sub, err := os.ReadDir(filepath.Join(repoRoot, entry.Name()))
		if err != nil {
			continue
		}
		hasGo := false
		for _, f := range sub {
			if !f.IsDir() && strings.HasSuffix(f.Name(), ".go") && !strings.HasSuffix(f.Name(), "_test.go") {
				hasGo = true
				break
			}
		}
		if hasGo {
			pkgs = append(pkgs, entry.Name())
		}
	}
	sort.Strings(pkgs)
	if len(pkgs) < 30 {
		t.Fatalf("discovered only %d top-level packages, expected at least 30", len(pkgs))
	}
	for _, pkg := range pkgs {
		if !strings.Contains(llmsTxt, "`"+pkg+"`") {
			t.Errorf("llms.txt does not name top-level package `%s`", pkg)
		}
	}

	// 4. No stale five-module workspace claims in agent docs, SECURITY.md, or readme.md.
	staleChecks := []struct {
		file string
		bad  []string
	}{
		{
			file: "llms.txt",
			bad: []string{
				"the separate email, otel, sms and websocket modules",
			},
		},
		{
			file: "llms-full.txt",
			bad: []string{
				"It is a workspace.",
				"all five modules",
			},
		},
		{
			file: "skills/tjo/SKILL.md",
			bad: []string{
				"Testing is per module",
				"This is a Go workspace.",
				"all five modules",
			},
		},
		{
			file: "skills/tjo/reference/packages.md",
			bad: []string{
				"Separate modules, each with its own",
				"does not reach any of the four",
				"Redis, Badger, SQL",
			},
		},
		{
			file: "skills/tjo/reference/cli.md",
			bad: []string{
				"up|down|reset|to <n>",
				"see docs/deploy",
				"clones the skeleton tag",
			},
		},
		{
			file: "SECURITY.md",
			bad: []string{
				"v0.9.x",
				"All five modules",
				"across all five modules",
			},
		},
		{
			file: "readme.md",
			bad: []string{
				"across all five modules",
			},
		},
	}

	for _, tc := range staleChecks {
		body := readRepo(tc.file)
		for _, needle := range tc.bad {
			if strings.Contains(body, needle) {
				t.Errorf("%s still contains stale text %q", tc.file, needle)
			}
		}
	}

	// 5. CLI reference must document --watch/-w and embedded skeleton.
	cliDoc := readRepo("skills/tjo/reference/cli.md")
	if !strings.Contains(cliDoc, "--watch") {
		t.Errorf("skills/tjo/reference/cli.md should document --watch for live reload")
	}
	if !strings.Contains(cliDoc, "go:embed") && !strings.Contains(cliDoc, "embedded") {
		t.Errorf("skills/tjo/reference/cli.md should document that the skeleton is embedded")
	}
}

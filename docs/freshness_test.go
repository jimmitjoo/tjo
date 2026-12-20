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

	// 1. Pinned version in llms.txt and llms-full.txt matches cmd/tjo/templates/go.mod.txt,
	// and SECURITY.md's supported minor line matches its major.minor.
	goModTpl := readRepo("cmd/tjo/templates/go.mod.txt")
	verMatch := regexp.MustCompile(`github\.com/jimmitjoo/tjo\s+(v([0-9]+\.[0-9]+)\.[0-9]+)`).FindStringSubmatch(goModTpl)
	if verMatch == nil {
		t.Fatalf("could not find pinned tjo version in cmd/tjo/templates/go.mod.txt")
	}
	pinnedVersion := verMatch[1]
	minorLine := "v" + verMatch[2] + ".x"

	llmsTxt := readRepo("llms.txt")
	llmsFull := readRepo("llms-full.txt")
	securityMD := readRepo(".github/SECURITY.md")
	if !strings.Contains(llmsTxt, "Version: "+pinnedVersion) {
		t.Errorf("llms.txt does not declare Version: %s", pinnedVersion)
	}
	if !strings.Contains(llmsFull, "Version "+pinnedVersion) && !strings.Contains(llmsFull, "Version: "+pinnedVersion) {
		t.Errorf("llms-full.txt does not declare Version %s", pinnedVersion)
	}
	if !strings.Contains(securityMD, minorLine) {
		t.Errorf(".github/SECURITY.md does not mention supported minor line %s", minorLine)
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
			file: ".github/SECURITY.md",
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

// TestRelativeMarkdownLinksResolve guards issue #336: every relative Markdown
// link in readme.md, AGENTS.md, .github/SECURITY.md, llms*.txt, skills/tjo/** and
// docs/*.md must resolve to an existing file or directory in the repository.
func TestRelativeMarkdownLinksResolve(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	var files []string
	for _, rel := range []string{"readme.md", "AGENTS.md", ".github/SECURITY.md", "llms.txt", "llms-full.txt"} {
		files = append(files, filepath.Join(repoRoot, rel))
	}
	for _, dir := range []string{"docs", "skills/tjo"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, filepath.FromSlash(dir)), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Match Markdown inline links [text](target) and images ![alt](target),
	// ignoring fenced code blocks and inline code spans.
	linkRe := regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	inlineCodeRe := regexp.MustCompile("`[^`]*`")

	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		relFile, _ := filepath.Rel(repoRoot, file)
		inFence := false
		for lineNo, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			cleaned := inlineCodeRe.ReplaceAllString(line, "")
			for _, m := range linkRe.FindAllStringSubmatch(cleaned, -1) {
				target := m[1]
				if strings.HasPrefix(target, "http://") ||
					strings.HasPrefix(target, "https://") ||
					strings.HasPrefix(target, "mailto:") ||
					strings.HasPrefix(target, "#") {
					continue
				}
				pathPart, _, _ := strings.Cut(target, "#")
				pathPart, _, _ = strings.Cut(pathPart, "?")
				if pathPart == "" {
					continue
				}
				resolved := filepath.Join(filepath.Dir(file), filepath.FromSlash(pathPart))
				if _, err := os.Stat(resolved); err != nil {
					t.Errorf("%s:%d: broken relative link %q (resolved to %s): %v", relFile, lineNo+1, target, resolved, err)
				}
			}
		}
	}
}

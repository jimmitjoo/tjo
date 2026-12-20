package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderMarkdownElementsAndEscaping(t *testing.T) {
	input := strings.Join([]string{
		"# Getting Started",
		"",
		"Build apps with **Tjo** and *plain Go* using `tjo.New()` and ~~legacy~~.",
		"",
		"## Setup & Install",
		"",
		"- Install the CLI",
		"- Run `tjo new myapp`",
		"",
		"1. First step",
		"2. Second step",
		"",
		"> [!WARNING]",
		"> Keep `<script>alert(1)</script>` escaped.",
		"",
		"```go",
		`fmt.Println("<script>boom()</script>")`,
		"```",
		"",
		"| Name | Package |",
		"|---|---|",
		"| Validation | `validate` |",
		"| Payments | [Payments](payments.md#stripe) |",
		"",
		"See [Changelog](../CHANGELOG.md), [Bad](javascript:alert(1)), and [API](https://pkg.go.dev/github.com/jimmitjoo/tjo).",
	}, "\n")

	known := map[string]bool{"payments": true}
	doc := renderMarkdown(input, known)

	if doc.Title != "Getting Started" {
		t.Fatalf("Title = %q, want %q", doc.Title, "Getting Started")
	}
	if !strings.Contains(doc.Summary, "Build apps with Tjo") {
		t.Fatalf("Summary = %q, want plain text opening paragraph", doc.Summary)
	}

	checks := []struct {
		name string
		want string
	}{
		{"h1 with anchor", `<h1 id="getting-started">Getting Started</h1>`},
		{"h2 with anchor", `<h2 id="setup-install">Setup &amp; Install</h2>`},
		{"strong", `<strong>Tjo</strong>`},
		{"em", `<em>plain Go</em>`},
		{"inline code", `<code>tjo.New()</code>`},
		{"del", `<del>legacy</del>`},
		{"ul", `<ul>`},
		{"ol", `<ol>`},
		{"alert", `class="callout callout-warning"`},
		{"code block", `<pre><code class="language-go">`},
		{"escaped script in code", `&lt;script&gt;boom()&lt;/script&gt;`},
		{"table", `<table>`},
		{"md link rewritten", `href="payments.html#stripe"`},
		{"repo-root link rewritten", `href="https://github.com/jimmitjoo/tjo/blob/main/CHANGELOG.md"`},
		{"external link preserved", `href="https://pkg.go.dev/github.com/jimmitjoo/tjo"`},
	}
	for _, tc := range checks {
		if !strings.Contains(doc.HTML, tc.want) {
			t.Errorf("%s: missing %q in HTML:\n%s", tc.name, tc.want, doc.HTML)
		}
	}

	for _, forbidden := range []string{"<script>", "javascript:", "style="} {
		if strings.Contains(doc.HTML, forbidden) {
			t.Errorf("rendered HTML must not contain %q:\n%s", forbidden, doc.HTML)
		}
	}
}

func TestGenerateSiteVerifyAndDeterminism(t *testing.T) {
	src := t.TempDir()
	files := map[string]string{
		"getting-started.md": "# Getting Started\n\nStart building with Tjo.\n\nSee [Validation](validation.md) and [Upgrading](upgrading.md).\n",
		"validation.md":      "# Validation\n\nDeclarative struct validation.\n\nBack to [Getting Started](./getting-started.md#getting-started).\n",
		"upgrading.md":       "# Upgrading\n\nRelease upgrade notes.\n\nSee [CHANGELOG](../CHANGELOG.md).\n",
		"custom-topic.md":    "# Custom Topic\n\nAn uncategorized guide must still appear in navigation.\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	out1 := filepath.Join(t.TempDir(), "site1")
	out2 := filepath.Join(t.TempDir(), "site2")
	if err := generateSite(src, out1); err != nil {
		t.Fatalf("generateSite(1): %v", err)
	}
	if err := generateSite(src, out2); err != nil {
		t.Fatalf("generateSite(2): %v", err)
	}
	if err := verifySite(src, out1); err != nil {
		t.Fatalf("verifySite: %v", err)
	}

	for _, rel := range []string{
		"index.html",
		"404.html",
		"style.css",
		".nojekyll",
		"getting-started.html",
		"validation.html",
		"upgrading.html",
		"custom-topic.html",
	} {
		b1, err := os.ReadFile(filepath.Join(out1, rel))
		if err != nil {
			t.Fatalf("missing generated file %s: %v", rel, err)
		}
		b2, err := os.ReadFile(filepath.Join(out2, rel))
		if err != nil {
			t.Fatalf("missing generated file %s in second build: %v", rel, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Errorf("non-deterministic output for %s", rel)
		}
		if strings.HasSuffix(rel, ".html") {
			s := string(b1)
			if strings.Contains(s, "<script") || strings.Contains(s, "style=") {
				t.Errorf("%s contains inline script or style attribute (violates CSP)", rel)
			}
			if !strings.Contains(s, apiReferenceURL) {
				t.Errorf("%s missing API reference link %s", rel, apiReferenceURL)
			}
		}
	}

	indexHTML, _ := os.ReadFile(filepath.Join(out1, "index.html"))
	if !strings.Contains(string(indexHTML), "custom-topic.html") {
		t.Errorf("index.html did not include uncategorized guide custom-topic.html")
	}
}

func TestVerifySiteFailsClosedOnBrokenInternalLink(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "broken.md"), []byte("# Broken\n\nSee [Missing](does-not-exist.md).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "site")
	if err := generateSite(src, out); err != nil {
		t.Fatalf("generateSite: %v", err)
	}
	if err := verifySite(src, out); err == nil {
		t.Fatal("verifySite succeeded on a broken internal link; expected failure")
	}
}

func TestRepoDocsSiteBuildsAndVerifiesCleanly(t *testing.T) {
	docsDir := filepath.Join("..", "..", "docs")
	out := filepath.Join(t.TempDir(), "site")
	if err := generateSite(docsDir, out); err != nil {
		t.Fatalf("generateSite(repo docs): %v", err)
	}
	if err := verifySite(docsDir, out); err != nil {
		t.Fatalf("verifySite(repo docs): %v", err)
	}

	// Required top-level sections from #180.
	for _, want := range []string{"index.html", "getting-started.html", "upgrading.html", "cache.html", "jobs.html"} {
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Errorf("expected generated page %s: %v", want, err)
		}
	}
}

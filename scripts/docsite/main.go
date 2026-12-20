// Command docsite builds a static HTML documentation site from docs/*.md using
// only the Go standard library (#180).
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Guide represents one rendered Markdown guide page.
type Guide struct {
	Slug     string
	Title    string
	Summary  string
	HTML     template.HTML
	Headings []Heading
}

// NavSection groups guides in the sidebar and landing page.
type NavSection struct {
	Name   string
	Guides []Guide
}

type sectionSpec struct {
	name  string
	slugs []string
}

var navOrder = []sectionSpec{
	{
		name:  "Start",
		slugs: []string{"getting-started", "configuration", "upgrading", "migrating-from-jet", "framework-comparison"},
	},
	{
		name:  "Web & API",
		slugs: []string{"validation", "openapi", "idempotency", "authorization", "multi-tenancy", "social-login", "frontend", "i18n", "tls"},
	},
	{
		name:  "Data & Background",
		slugs: []string{"query-builder", "cache", "jobs", "scheduling", "events", "notifications", "mail", "filesystems", "images", "search", "realtime", "http-client", "webhooks"},
	},
	{
		name:  "Commerce",
		slugs: []string{"money", "tax", "inventory", "payments", "pdf", "shop"},
	},
	{
		name:  "Operations & Testing",
		slugs: []string{"admin", "activity", "gdpr", "feature-flags", "opentelemetry", "benchmarks", "modules", "extending", "testing", "testing-the-framework"},
	},
}

func loadGuides(docsDir string) ([]Guide, []NavSection, error) {
	entries, err := os.ReadDir(docsDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read docs dir %s: %w", docsDir, err)
	}

	var mdNames []string
	knownSlugs := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		mdNames = append(mdNames, e.Name())
		knownSlugs[strings.TrimSuffix(e.Name(), ".md")] = true
	}
	slices.Sort(mdNames)
	if len(mdNames) == 0 {
		return nil, nil, fmt.Errorf("no Markdown files found in %s", docsDir)
	}

	bySlug := make(map[string]Guide, len(mdNames))
	allGuides := make([]Guide, 0, len(mdNames))
	for _, name := range mdNames {
		raw, err := os.ReadFile(filepath.Join(docsDir, name))
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", name, err)
		}
		slug := strings.TrimSuffix(name, ".md")
		doc := renderMarkdown(string(raw), knownSlugs)
		title := doc.Title
		if title == "" {
			title = titleFromSlug(slug)
		}
		g := Guide{
			Slug:     slug,
			Title:    title,
			Summary:  truncateSummary(doc.Summary, 160),
			HTML:     template.HTML(doc.HTML),
			Headings: doc.Headings,
		}
		bySlug[slug] = g
		allGuides = append(allGuides, g)
	}

	used := map[string]bool{}
	var sections []NavSection
	for _, spec := range navOrder {
		var list []Guide
		for _, slug := range spec.slugs {
			if g, ok := bySlug[slug]; ok {
				list = append(list, g)
				used[slug] = true
			}
		}
		if len(list) > 0 {
			sections = append(sections, NavSection{Name: spec.name, Guides: list})
		}
	}

	var extra []Guide
	for _, g := range allGuides {
		if !used[g.Slug] {
			extra = append(extra, g)
		}
	}
	if len(extra) > 0 {
		sections = append(sections, NavSection{Name: "More Guides", Guides: extra})
	}

	return allGuides, sections, nil
}

func generateSite(docsDir, outDir string) error {
	guides, sections, err := loadGuides(docsDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", outDir, err)
	}

	if err := os.WriteFile(filepath.Join(outDir, ".nojekyll"), []byte(""), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "style.css"), []byte(siteCSS), 0o644); err != nil {
		return err
	}

	// Render index.html.
	if err := writeTemplate(filepath.Join(outDir, "index.html"), indexTmpl, pageData{
		PageTitle:       "Tjo Documentation",
		ActiveSlug:      "",
		Sections:        sections,
		APIReferenceURL: apiReferenceURL,
		RepoHomeURL:     repoHomeURL,
		GuideCount:      len(guides),
	}); err != nil {
		return err
	}

	// Render 404.html.
	if err := writeTemplate(filepath.Join(outDir, "404.html"), notFoundTmpl, pageData{
		PageTitle:       "Page not found | Tjo Documentation",
		ActiveSlug:      "",
		Sections:        sections,
		APIReferenceURL: apiReferenceURL,
		RepoHomeURL:     repoHomeURL,
	}); err != nil {
		return err
	}

	// Render each guide page in deterministic order.
	flat := flattenSections(sections)
	for idx, g := range flat {
		var prev, next *Guide
		if idx > 0 {
			p := flat[idx-1]
			prev = &p
		}
		if idx+1 < len(flat) {
			n := flat[idx+1]
			next = &n
		}
		data := pageData{
			PageTitle:       g.Title + " | Tjo Documentation",
			ActiveSlug:      g.Slug,
			Guide:           &g,
			Prev:            prev,
			Next:            next,
			Sections:        sections,
			APIReferenceURL: apiReferenceURL,
			RepoHomeURL:     repoHomeURL,
		}
		if err := writeTemplate(filepath.Join(outDir, g.Slug+".html"), guideTmpl, data); err != nil {
			return fmt.Errorf("render %s: %w", g.Slug, err)
		}
	}
	return nil
}

var (
	reHref        = regexp.MustCompile(`href="([^"]+)"`)
	reInlineStyle = regexp.MustCompile(`<[a-zA-Z][^>]*\sstyle\s*=`)
)

// verifySite checks that every docs/*.md file produced an HTML page, every
// relative href resolves to an existing file in outDir (no broken or
// un-rewritten .md links), the API reference link is present, and no inline
// scripts or style attributes exist.
func verifySite(docsDir, outDir string) error {
	entries, err := os.ReadDir(docsDir)
	if err != nil {
		return err
	}
	var errs []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		htmlName := strings.TrimSuffix(e.Name(), ".md") + ".html"
		if _, err := os.Stat(filepath.Join(outDir, htmlName)); err != nil {
			errs = append(errs, fmt.Sprintf("missing generated page for docs/%s: %s", e.Name(), htmlName))
		}
	}

	outEntries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, e := range outEntries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(outDir, e.Name()))
		if err != nil {
			errs = append(errs, fmt.Sprintf("read %s: %v", e.Name(), err))
			continue
		}
		body := string(raw)
		if !strings.Contains(body, apiReferenceURL) {
			errs = append(errs, fmt.Sprintf("%s: missing API reference link %s", e.Name(), apiReferenceURL))
		}
		if strings.Contains(body, "<script") {
			errs = append(errs, fmt.Sprintf("%s: contains inline <script> tag", e.Name()))
		}
		if reInlineStyle.MatchString(body) {
			errs = append(errs, fmt.Sprintf("%s: contains inline style= attribute", e.Name()))
		}
		for _, m := range reHref.FindAllStringSubmatch(body, -1) {
			href := m[1]
			if strings.HasPrefix(href, "http://") ||
				strings.HasPrefix(href, "https://") ||
				strings.HasPrefix(href, "mailto:") ||
				strings.HasPrefix(href, "#") {
				continue
			}
			pathPart, _, _ := strings.Cut(href, "#")
			pathPart, _, _ = strings.Cut(pathPart, "?")
			if pathPart == "" {
				continue
			}
			if strings.HasSuffix(pathPart, ".md") {
				errs = append(errs, fmt.Sprintf("%s: un-rewritten Markdown href %q", e.Name(), href))
				continue
			}
			target := filepath.Join(outDir, filepath.FromSlash(pathPart))
			if _, err := os.Stat(target); err != nil {
				errs = append(errs, fmt.Sprintf("%s: broken internal href %q", e.Name(), href))
			}
		}
	}

	if len(errs) > 0 {
		return errors.New("docsite verify failed:\n  - " + strings.Join(errs, "\n  - "))
	}
	return nil
}

func flattenSections(sections []NavSection) []Guide {
	var out []Guide
	for _, s := range sections {
		out = append(out, s.Guides...)
	}
	return out
}

func titleFromSlug(slug string) string {
	parts := strings.Split(slug, "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func truncateSummary(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	cut := strings.LastIndexByte(s[:maxLen], ' ')
	if cut < maxLen/2 {
		cut = maxLen
	}
	return strings.TrimSpace(s[:cut]) + "..."
}

type pageData struct {
	PageTitle       string
	ActiveSlug      string
	Guide           *Guide
	Prev            *Guide
	Next            *Guide
	Sections        []NavSection
	APIReferenceURL string
	RepoHomeURL     string
	GuideCount      int
}

func writeTemplate(path string, tmpl *template.Template, data pageData) error {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

const layoutHeader = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{ .PageTitle }}</title>
<link rel="stylesheet" href="style.css">
</head>
<body>
<header class="topbar">
  <div class="topbar-inner">
    <a class="brand" href="index.html">Tjo</a>
    <nav class="topnav" aria-label="Primary">
      <a href="getting-started.html">Getting Started</a>
      <a href="upgrading.html">Upgrading</a>
      <a href="{{ .APIReferenceURL }}">API Reference</a>
      <a href="{{ .RepoHomeURL }}">GitHub</a>
    </nav>
  </div>
</header>
<div class="shell">
  <aside class="sidebar" aria-label="Guides">
    {{- range .Sections }}
    <div class="nav-group">
      <h2 class="nav-heading">{{ .Name }}</h2>
      <ul>
        {{- range .Guides }}
        <li><a href="{{ .Slug }}.html"{{ if eq $.ActiveSlug .Slug }} class="active" aria-current="page"{{ end }}>{{ .Title }}</a></li>
        {{- end }}
      </ul>
    </div>
    {{- end }}
  </aside>
  <main class="content">
`

const layoutFooter = `  </main>
</div>
<footer class="footer">
  <p>Tjo web framework for Go. <a href="{{ .APIReferenceURL }}">API Reference on pkg.go.dev</a> | <a href="{{ .RepoHomeURL }}">Source on GitHub</a></p>
</footer>
</body>
</html>
`

var indexTmpl = template.Must(template.New("index").Parse(layoutHeader + `
    <section class="hero">
      <h1>Tjo Documentation</h1>
      <p class="lead">A batteries-included web framework for Go built on <code>net/http</code>, chi, and the standard library.</p>
      <pre><code class="language-bash">go install github.com/jimmitjoo/tjo/cmd/tjo@latest
tjo new myapp
cd myapp &amp;&amp; tjo serve</code></pre>
      <div class="cta-row">
        <a class="btn btn-primary" href="getting-started.html">Getting Started</a>
        <a class="btn" href="upgrading.html">Upgrade Guide Index</a>
        <a class="btn" href="{{ .APIReferenceURL }}">API Reference (pkg.go.dev)</a>
      </div>
    </section>
    {{- range .Sections }}
    <section class="card-section">
      <h2>{{ .Name }}</h2>
      <div class="cards">
        {{- range .Guides }}
        <a class="card" href="{{ .Slug }}.html">
          <h3>{{ .Title }}</h3>
          {{- if .Summary }}<p>{{ .Summary }}</p>{{ end }}
        </a>
        {{- end }}
      </div>
    </section>
    {{- end }}
` + layoutFooter))

var guideTmpl = template.Must(template.New("guide").Parse(layoutHeader + `
    <article class="prose">
      {{ .Guide.HTML }}
    </article>
    <nav class="pager" aria-label="Guide pagination">
      <div>{{- if .Prev }}<a href="{{ .Prev.Slug }}.html">&larr; {{ .Prev.Title }}</a>{{ end }}</div>
      <div>{{- if .Next }}<a href="{{ .Next.Slug }}.html">{{ .Next.Title }} &rarr;</a>{{ end }}</div>
    </nav>
` + layoutFooter))

var notFoundTmpl = template.Must(template.New("notfound").Parse(layoutHeader + `
    <article class="prose">
      <h1>Page not found</h1>
      <p>That documentation page does not exist. Start from the <a href="index.html">documentation index</a>, read <a href="getting-started.html">Getting Started</a>, or browse the <a href="{{ .APIReferenceURL }}">API Reference on pkg.go.dev</a>.</p>
    </article>
` + layoutFooter))

const siteCSS = `:root {
  --bg: #ffffff;
  --surface: #f8fafc;
  --border: #e2e8f0;
  --text: #0f172a;
  --muted: #475569;
  --accent: #0f766e;
  --accent-bg: #f0fdfa;
  --code-bg: #f1f5f9;
}

@media (prefers-color-scheme: dark) {
  :root {
    --bg: #0b1120;
    --surface: #111827;
    --border: #1e293b;
    --text: #e2e8f0;
    --muted: #94a3b8;
    --accent: #2dd4bf;
    --accent-bg: #134e4a;
    --code-bg: #1e293b;
  }
}

* { box-sizing: border-box; }

body {
  margin: 0;
  font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  line-height: 1.65;
  color: var(--text);
  background: var(--bg);
}

a { color: var(--accent); text-decoration: none; }
a:hover { text-decoration: underline; }

.topbar {
  position: sticky;
  top: 0;
  z-index: 10;
  background: var(--surface);
  border-bottom: 1px solid var(--border);
}

.topbar-inner {
  max-width: 1280px;
  margin: 0 auto;
  padding: 0.75rem 1.25rem;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
  flex-wrap: wrap;
}

.brand {
  font-weight: 700;
  font-size: 1.15rem;
  color: var(--text);
}

.topnav {
  display: flex;
  gap: 1.25rem;
  flex-wrap: wrap;
  font-size: 0.95rem;
}

.shell {
  max-width: 1280px;
  margin: 0 auto;
  display: grid;
  grid-template-columns: 260px minmax(0, 1fr);
  gap: 2rem;
  padding: 1.5rem 1.25rem 3rem;
}

.sidebar {
  border-right: 1px solid var(--border);
  padding-right: 1rem;
}

.nav-group { margin-bottom: 1.25rem; }

.nav-heading {
  font-size: 0.75rem;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: var(--muted);
  margin: 0 0 0.4rem;
}

.sidebar ul {
  list-style: none;
  margin: 0;
  padding: 0;
}

.sidebar li { margin: 0.15rem 0; }

.sidebar a {
  display: block;
  padding: 0.25rem 0.5rem;
  border-radius: 6px;
  color: var(--text);
  font-size: 0.92rem;
}

.sidebar a:hover { background: var(--surface); text-decoration: none; }
.sidebar a.active {
  background: var(--accent-bg);
  color: var(--accent);
  font-weight: 600;
}

.content { min-width: 0; }

.hero {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 1.75rem;
  margin-bottom: 2rem;
}

.hero h1 { margin-top: 0; }
.lead { font-size: 1.08rem; color: var(--muted); }

.cta-row {
  display: flex;
  gap: 0.75rem;
  flex-wrap: wrap;
  margin-top: 1rem;
}

.btn {
  display: inline-block;
  padding: 0.5rem 0.95rem;
  border-radius: 6px;
  border: 1px solid var(--border);
  color: var(--text);
  background: var(--bg);
  font-weight: 500;
}

.btn-primary {
  background: var(--accent);
  border-color: var(--accent);
  color: #ffffff;
}

.card-section { margin-bottom: 2rem; }

.cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(240px, 1fr));
  gap: 0.9rem;
}

.card {
  display: block;
  padding: 1rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--surface);
  color: var(--text);
}

.card:hover { border-color: var(--accent); text-decoration: none; }
.card h3 { margin: 0 0 0.35rem; font-size: 1rem; color: var(--accent); }
.card p { margin: 0; font-size: 0.88rem; color: var(--muted); }

.prose { max-width: 820px; }
.prose h1 { margin-top: 0; font-size: 2rem; line-height: 1.25; }
.prose h2 { margin-top: 2rem; padding-bottom: 0.3rem; border-bottom: 1px solid var(--border); }
.prose h3 { margin-top: 1.5rem; }

pre {
  background: var(--code-bg);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 1rem;
  overflow-x: auto;
  font-size: 0.88rem;
  line-height: 1.5;
}

code {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 0.9em;
}

p code, li code, td code, th code {
  background: var(--code-bg);
  padding: 0.12rem 0.35rem;
  border-radius: 4px;
}

pre code { background: transparent; padding: 0; }

.table-wrap { overflow-x: auto; margin: 1rem 0; }

table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.92rem;
}

th, td {
  border: 1px solid var(--border);
  padding: 0.5rem 0.7rem;
  text-align: left;
}

th { background: var(--surface); }

blockquote, .callout {
  margin: 1rem 0;
  padding: 0.75rem 1rem;
  border-left: 4px solid var(--accent);
  background: var(--surface);
  border-radius: 0 6px 6px 0;
}

.callout-title { font-weight: 700; margin: 0 0 0.25rem; }
.callout p:last-child, blockquote p:last-child { margin-bottom: 0; }

.pager {
  max-width: 820px;
  margin-top: 2.5rem;
  padding-top: 1rem;
  border-top: 1px solid var(--border);
  display: flex;
  justify-content: space-between;
  gap: 1rem;
}

.footer {
  border-top: 1px solid var(--border);
  padding: 1.25rem;
  text-align: center;
  color: var(--muted);
  font-size: 0.88rem;
}

@media (max-width: 860px) {
  .shell { grid-template-columns: 1fr; }
  .sidebar { border-right: none; border-bottom: 1px solid var(--border); padding-right: 0; padding-bottom: 1rem; }
}
`

func main() {
	inDir := flag.String("in", "docs", "directory containing Markdown guides")
	outDir := flag.String("out", "dist/docs", "output directory for generated HTML")
	verify := flag.Bool("verify", true, "verify generated pages and internal links after building")
	flag.Parse()

	if err := generateSite(*inDir, *outDir); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if *verify {
		if err := verifySite(*inDir, *outDir); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	}
	fmt.Printf("Built docs site from %s into %s\n", *inDir, *outDir)
}

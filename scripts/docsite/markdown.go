package main

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

const (
	repoBlobBaseURL = "https://github.com/jimmitjoo/tjo/blob/main/"
	apiReferenceURL = "https://pkg.go.dev/github.com/jimmitjoo/tjo"
	repoHomeURL     = "https://github.com/jimmitjoo/tjo"
)

// Heading records one section heading for table-of-contents rendering.
type Heading struct {
	Level int
	ID    string
	Text  string
}

// RenderedDoc is the parsed result of a single Markdown document.
type RenderedDoc struct {
	Title    string
	Summary  string
	HTML     string
	Headings []Heading
}

var (
	reHeading = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	reOL      = regexp.MustCompile(`^\d+\.\s+(.*)$`)
	reHR      = regexp.MustCompile(`^(\*\s*\*\s*\*|-\s*-\s*-|_\s*_\s_)\s*$`)
	reAlert   = regexp.MustCompile(`^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]$`)
	rePipeSep = regexp.MustCompile(`^\|?(\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?$`)
	reLink    = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)(?:\s+"([^"]*)")?\)`)
	reBold    = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reStrike  = regexp.MustCompile(`~~([^~]+)~~`)
	reItalicA = regexp.MustCompile(`\*([^*]+)\*`)
	reItalicU = regexp.MustCompile(`(^|[^a-zA-Z0-9_])_([^_\n]+)_([^a-zA-Z0-9_]|$)`)
)

func renderMarkdown(src string, knownSlugs map[string]bool) RenderedDoc {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")

	var out strings.Builder
	var doc RenderedDoc
	slugCounts := map[string]int{}

	nextID := func(text string) string {
		base := slugify(text)
		if base == "" {
			base = "section"
		}
		slugCounts[base]++
		if slugCounts[base] == 1 {
			return base
		}
		return fmt.Sprintf("%s-%d", base, slugCounts[base])
	}

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			i++
			continue
		}

		// Fenced code blocks (``` or ~~~).
		if fence, lang, ok := parseFenceOpen(trimmed); ok {
			i++
			var codeLines []string
			for i < len(lines) {
				if isFenceClose(strings.TrimSpace(lines[i]), fence) {
					i++
					break
				}
				codeLines = append(codeLines, lines[i])
				i++
			}
			code := html.EscapeString(strings.Join(codeLines, "\n"))
			if lang != "" {
				fmt.Fprintf(&out, "<pre><code class=\"language-%s\">%s</code></pre>\n", html.EscapeString(lang), code)
			} else {
				fmt.Fprintf(&out, "<pre><code>%s</code></pre>\n", code)
			}
			continue
		}

		// ATX headings.
		if m := reHeading.FindStringSubmatch(trimmed); m != nil {
			level := len(m[1])
			rawText := strings.TrimSpace(m[2])
			plain := stripInlineSyntax(rawText)
			id := nextID(plain)
			if level == 1 && doc.Title == "" {
				doc.Title = plain
			}
			if level == 2 || level == 3 {
				doc.Headings = append(doc.Headings, Heading{Level: level, ID: id, Text: plain})
			}
			fmt.Fprintf(&out, "<h%d id=\"%s\">%s</h%d>\n", level, id, renderInline(rawText, knownSlugs), level)
			i++
			continue
		}

		// Horizontal rule.
		if reHR.MatchString(trimmed) {
			out.WriteString("<hr>\n")
			i++
			continue
		}

		// Blockquote / GitHub alert.
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				q := strings.TrimSpace(lines[i])
				q = strings.TrimPrefix(q, ">")
				q = strings.TrimPrefix(q, " ")
				qLines = append(qLines, q)
				i++
			}
			writeBlockquote(&out, qLines, knownSlugs)
			continue
		}

		// GFM table (header line with '|' followed by separator row).
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && rePipeSep.MatchString(strings.TrimSpace(lines[i+1])) {
			header := splitTableRow(trimmed)
			i += 2
			var rows [][]string
			for i < len(lines) {
				rowLine := strings.TrimSpace(lines[i])
				if rowLine == "" || !strings.Contains(rowLine, "|") {
					break
				}
				rows = append(rows, splitTableRow(rowLine))
				i++
			}
			writeTable(&out, header, rows, knownSlugs)
			continue
		}

		// Unordered list.
		if isULItem(trimmed) {
			var items []string
			for i < len(lines) {
				cur := strings.TrimSpace(lines[i])
				if cur == "" {
					break
				}
				if item, ok := cutULItem(cur); ok {
					items = append(items, item)
					i++
					continue
				}
				if len(items) > 0 && (strings.HasPrefix(lines[i], "  ") || strings.HasPrefix(lines[i], "\t")) {
					items[len(items)-1] += " " + cur
					i++
					continue
				}
				break
			}
			out.WriteString("<ul>\n")
			for _, it := range items {
				fmt.Fprintf(&out, "<li>%s</li>\n", renderInline(it, knownSlugs))
			}
			out.WriteString("</ul>\n")
			continue
		}

		// Ordered list.
		if m := reOL.FindStringSubmatch(trimmed); m != nil {
			var items []string
			for i < len(lines) {
				cur := strings.TrimSpace(lines[i])
				if cur == "" {
					break
				}
				if om := reOL.FindStringSubmatch(cur); om != nil {
					items = append(items, om[1])
					i++
					continue
				}
				if len(items) > 0 && (strings.HasPrefix(lines[i], "  ") || strings.HasPrefix(lines[i], "\t")) {
					items[len(items)-1] += " " + cur
					i++
					continue
				}
				break
			}
			out.WriteString("<ol>\n")
			for _, it := range items {
				fmt.Fprintf(&out, "<li>%s</li>\n", renderInline(it, knownSlugs))
			}
			out.WriteString("</ol>\n")
			continue
		}

		// Paragraph: accumulate until blank line or next block construct.
		var para []string
		for i < len(lines) {
			cur := strings.TrimSpace(lines[i])
			if cur == "" || startsBlock(lines, i) {
				break
			}
			para = append(para, cur)
			i++
		}
		joined := strings.Join(para, " ")
		if doc.Summary == "" {
			doc.Summary = stripInlineSyntax(joined)
		}
		fmt.Fprintf(&out, "<p>%s</p>\n", renderInline(joined, knownSlugs))
	}

	doc.HTML = out.String()
	return doc
}

func startsBlock(lines []string, i int) bool {
	trimmed := strings.TrimSpace(lines[i])
	if _, _, ok := parseFenceOpen(trimmed); ok {
		return true
	}
	if reHeading.MatchString(trimmed) || reHR.MatchString(trimmed) || strings.HasPrefix(trimmed, ">") {
		return true
	}
	if isULItem(trimmed) || reOL.MatchString(trimmed) {
		return true
	}
	if strings.Contains(trimmed, "|") && i+1 < len(lines) && rePipeSep.MatchString(strings.TrimSpace(lines[i+1])) {
		return true
	}
	return false
}

func parseFenceOpen(trimmed string) (fence, lang string, ok bool) {
	for _, ch := range []byte{'`', '~'} {
		prefix := string([]byte{ch, ch, ch})
		if strings.HasPrefix(trimmed, prefix) {
			n := 0
			for n < len(trimmed) && trimmed[n] == ch {
				n++
			}
			rest := strings.TrimSpace(trimmed[n:])
			if ch == '`' && strings.ContainsRune(rest, '`') {
				return "", "", false
			}
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				lang = fields[0]
			}
			return trimmed[:n], lang, true
		}
	}
	return "", "", false
}

func isFenceClose(trimmed, fence string) bool {
	if len(trimmed) < len(fence) {
		return false
	}
	ch := fence[0]
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isULItem(trimmed string) bool {
	_, ok := cutULItem(trimmed)
	return ok
}

func cutULItem(trimmed string) (string, bool) {
	for _, prefix := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(trimmed[len(prefix):]), true
		}
	}
	return "", false
}

func writeBlockquote(out *strings.Builder, lines []string, knownSlugs map[string]bool) {
	if len(lines) == 0 {
		return
	}
	if m := reAlert.FindStringSubmatch(strings.TrimSpace(lines[0])); m != nil {
		kind := strings.ToLower(m[1])
		label := strings.ToUpper(kind[:1]) + kind[1:]
		body := strings.TrimSpace(strings.Join(lines[1:], " "))
		fmt.Fprintf(out, "<aside class=\"callout callout-%s\"><p class=\"callout-title\">%s</p><p>%s</p></aside>\n",
			kind, label, renderInline(body, knownSlugs))
		return
	}
	body := strings.TrimSpace(strings.Join(lines, " "))
	fmt.Fprintf(out, "<blockquote><p>%s</p></blockquote>\n", renderInline(body, knownSlugs))
}

func splitTableRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	raw := strings.Split(line, "|")
	cells := make([]string, len(raw))
	for i, c := range raw {
		cells[i] = strings.TrimSpace(c)
	}
	return cells
}

func writeTable(out *strings.Builder, header []string, rows [][]string, knownSlugs map[string]bool) {
	out.WriteString("<div class=\"table-wrap\"><table>\n<thead><tr>")
	for _, h := range header {
		fmt.Fprintf(out, "<th>%s</th>", renderInline(h, knownSlugs))
	}
	out.WriteString("</tr></thead>\n<tbody>\n")
	for _, row := range rows {
		out.WriteString("<tr>")
		for idx := range header {
			cell := ""
			if idx < len(row) {
				cell = row[idx]
			}
			fmt.Fprintf(out, "<td>%s</td>", renderInline(cell, knownSlugs))
		}
		out.WriteString("</tr>\n")
	}
	out.WriteString("</tbody>\n</table></div>\n")
}

// renderInline escapes HTML, protects inline code spans and links from
// emphasis markers, rewrites relative docs links, and applies bold/italic/del.
func renderInline(text string, knownSlugs map[string]bool) string {
	var tokens []string
	stash := func(rendered string) string {
		key := fmt.Sprintf("\x00TOK%d\x00", len(tokens))
		tokens = append(tokens, rendered)
		return key
	}

	// 1. Inline code spans first so special characters inside code stay literal.
	var b strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '`' {
			end := strings.IndexByte(text[i+1:], '`')
			if end >= 0 {
				code := text[i+1 : i+1+end]
				b.WriteString(stash("<code>" + html.EscapeString(code) + "</code>"))
				i += end + 2
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	s := b.String()

	// 2. Escape remaining raw HTML before generating safe markup.
	s = html.EscapeString(s)

	// 3. Links [label](target).
	s = reLink.ReplaceAllStringFunc(s, func(match string) string {
		m := reLink.FindStringSubmatch(match)
		label := m[1]
		target := html.UnescapeString(m[2])
		href, ok := rewriteLink(target, knownSlugs)
		if !ok {
			return label
		}
		return stash(fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(href), formatEmphasis(label)))
	})

	// 4. Emphasis on non-code, non-link text.
	s = formatEmphasis(s)

	// 5. Restore stashed tokens (in reverse in case a link wrapped code).
	for i := len(tokens) - 1; i >= 0; i-- {
		s = strings.ReplaceAll(s, fmt.Sprintf("\x00TOK%d\x00", i), tokens[i])
	}
	return s
}

func formatEmphasis(s string) string {
	s = reBold.ReplaceAllString(s, "<strong>$1</strong>")
	s = reStrike.ReplaceAllString(s, "<del>$1</del>")
	s = reItalicA.ReplaceAllString(s, "<em>$1</em>")
	s = reItalicU.ReplaceAllString(s, "${1}<em>${2}</em>${3}")
	return s
}

func rewriteLink(target string, knownSlugs map[string]bool) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(target))
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "vbscript:") {
		return "", false
	}
	if strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(target, "#") {
		return target, true
	}

	pathPart, frag, hasFrag := strings.Cut(target, "#")
	clean := strings.TrimPrefix(pathPart, "./")

	// Links to repo-root files outside docs/ (e.g. ../CHANGELOG.md, ../AGENTS.md).
	if strings.HasPrefix(clean, "../") {
		repoRel := strings.TrimPrefix(clean, "../")
		out := repoBlobBaseURL + repoRel
		if hasFrag {
			out += "#" + frag
		}
		return out, true
	}

	// Links referencing docs/<slug>.md or <slug>.md inside docs/.
	if strings.HasSuffix(clean, ".md") {
		slug := strings.TrimSuffix(strings.TrimPrefix(clean, "docs/"), ".md")
		if knownSlugs[slug] {
			out := slug + ".html"
			if hasFrag {
				out += "#" + frag
			}
			return out, true
		}
		// Keep un-rewritten .md so verifySite catches broken internal doc links.
		return target, true
	}

	return target, true
}

func stripInlineSyntax(s string) string {
	s = reLink.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "~~", "")
	s = strings.ReplaceAll(s, "*", "")
	return strings.TrimSpace(s)
}

func slugify(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case r == ' ' || r == '-' || r == '_' || r == '/' || r == '.':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

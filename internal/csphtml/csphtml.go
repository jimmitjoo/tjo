// Package csphtml finds what a production Content-Security-Policy of
// script-src 'self' and style-src 'self' would block in an HTML document or a
// Go html/template source.
//
// It lives in internal/ because the CLI's template tests, the admin panel's
// and the ops dashboard's all need the same scan, and a copy in each would
// drift. Nothing here is part of the public API, and it is used by tests.
package csphtml

import (
	"html"
	"strings"
)

// Check scans HTML start tags and attributes using pure stdlib parsing
// and reports constructs blocked by production CSP (script-src 'self',
// style-src 'self'): inline <script> (without a src attribute), <style>,
// inline on*= event handlers, inline style= attributes, and javascript: URLs
// (including HTML entity and control-char obfuscation).
func Check(doc string) []string {
	var violations []string
	i, n := 0, len(doc)
	for i < n {
		lt := strings.IndexByte(doc[i:], '<')
		if lt < 0 {
			break
		}
		i += lt
		if strings.HasPrefix(doc[i:], "<!--") {
			end := strings.Index(doc[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		i++ // skip '<'
		if i >= n || doc[i] == '/' || doc[i] == '!' || doc[i] == '?' {
			continue
		}
		// Read tag name.
		nameStart := i
		for i < n && isHTMLNameChar(doc[i]) {
			i++
		}
		tagName := strings.ToLower(doc[nameStart:i])
		if tagName == "" {
			continue
		}
		hasSrc := false
		// Parse attributes until unquoted '>'. Treat Go template actions
		// ({{...}}) inside start tags as separators so attributes immediately
		// following an action (e.g. `{{if .X}}onclick="x()"`) are scanned too.
		for i < n {
			for i < n && (isHTMLSpace(doc[i]) || doc[i] == '/') {
				i++
			}
			if strings.HasPrefix(doc[i:], "{{") {
				if end := strings.Index(doc[i+2:], "}}"); end >= 0 {
					i += 2 + end + 2
					continue
				}
			}
			if i >= n || doc[i] == '>' {
				if i < n {
					i++
				}
				break
			}
			aStart := i
			for i < n && !isHTMLSpace(doc[i]) && doc[i] != '=' && doc[i] != '>' && doc[i] != '/' && !strings.HasPrefix(doc[i:], "{{") {
				i++
			}
			attrName := strings.ToLower(doc[aStart:i])
			for i < n && isHTMLSpace(doc[i]) {
				i++
			}
			var attrVal string
			hasVal := false
			if i < n && doc[i] == '=' {
				hasVal = true
				i++
				for i < n && isHTMLSpace(doc[i]) {
					i++
				}
				if i < n && (doc[i] == '"' || doc[i] == '\'') {
					quote := doc[i]
					i++
					vStart := i
					for i < n && doc[i] != quote {
						i++
					}
					attrVal = doc[vStart:i]
					if i < n {
						i++
					}
				} else {
					vStart := i
					for i < n && !isHTMLSpace(doc[i]) && doc[i] != '>' {
						i++
					}
					attrVal = doc[vStart:i]
				}
			}
			if attrName == "" {
				continue
			}
			if tagName == "script" && attrName == "src" && hasVal && strings.TrimSpace(attrVal) != "" {
				hasSrc = true
			}
			if len(attrName) > 2 && strings.HasPrefix(attrName, "on") && isASCIIAlpha(attrName[2]) {
				violations = append(violations, "inline event handler "+attrName+" on <"+tagName+">")
			}
			if attrName == "style" {
				violations = append(violations, "inline style attribute on <"+tagName+">")
			}
			if hasVal && isJavaScriptURL(attrVal) {
				violations = append(violations, "javascript: URL in "+attrName+" on <"+tagName+">")
			}
		}
		if tagName == "script" && !hasSrc {
			violations = append(violations, "inline <script> without src")
		}
		if tagName == "style" {
			violations = append(violations, "inline <style> block")
		}
	}
	return violations
}

func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isHTMLNameChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-' || c == ':'
}

func isJavaScriptURL(raw string) bool {
	unescaped := html.UnescapeString(raw)
	var b strings.Builder
	for i := 0; i < len(unescaped); i++ {
		c := unescaped[i]
		// Browsers strip ASCII tabs, newlines, and leading control/whitespace
		// before matching URL schemes.
		if c <= 0x20 {
			continue
		}
		b.WriteByte(c)
	}
	return strings.HasPrefix(strings.ToLower(b.String()), "javascript:")
}

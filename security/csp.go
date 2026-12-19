package security

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// ExtendCSP returns middleware that appends the given Content-Security-Policy
// directive sources to the policy already set on the response by
// SecurityHeadersMiddleware (falling back to ProductionSecurityConfig when no
// Content-Security-Policy header is present).
//
// Mount ExtendCSP after SecurityHeadersMiddleware (for example on a route
// group inside chi); mounting it before SecurityHeadersMiddleware lets the
// base middleware overwrite the extension.
//
// ExtendCSP panics if directives tries to add unsafe script-execution sources
// ('unsafe-inline', 'unsafe-eval', 'unsafe-hashes', '*', or scheme-only
// sources such as https:, http:, data:, blob:) to script-src, script-src-elem,
// script-src-attr, object-src, or default-src, so that mistake is caught at
// startup rather than in production.
func ExtendCSP(directives map[string][]string) func(http.Handler) http.Handler {
	cloned := cloneCSPDirectives(directives)
	for rawName, srcs := range cloned {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if !isScriptGuardedDirective(name) {
			continue
		}
		for _, src := range srcs {
			if isUnsafeScriptSource(src) {
				panic(fmt.Sprintf("security.ExtendCSP: unsafe source %q is not allowed in directive %q", src, name))
			}
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ApplyCSPExtension(w, cloned)
			next.ServeHTTP(w, r)
		})
	}
}

// ApplyCSPExtension merges directives into the response's current
// Content-Security-Policy header (or ProductionSecurityConfig's policy when
// none is set yet). Call it inside handlers running behind
// SecurityHeadersMiddleware when the required CSP depends on the request (for
// example choosing Stripe vs Klarna sources per order).
func ApplyCSPExtension(w http.ResponseWriter, directives map[string][]string) {
	base := w.Header().Get("Content-Security-Policy")
	w.Header().Set("Content-Security-Policy", MergeCSP(base, directives))
}

// MergeCSP appends directives to base and returns the merged policy string.
// When base is empty, ProductionSecurityConfig().ContentSecurityPolicy is used
// so routes fail closed with a complete policy.
//
// When extending a fetch directive that is absent from base, MergeCSP seeds it
// from its CSP3 fallback chain (for example child-src -> default-src for
// frame-src, script-src -> default-src for script-src-elem, and default-src
// for script-src or connect-src) so extending never narrows the effective
// policy. Non-fetch directives (such as form-action or base-uri) have no
// fallback and are added as given.
//
// Existing directive order is preserved and new directives are appended in
// sorted order for deterministic output. Duplicate sources are skipped, making
// repeated application idempotent. When an existing or inherited directive's
// only source is "'none'" and non-"'none'" sources are added, "'none'" is
// replaced so the resulting directive remains valid under CSP3. Directive
// names and source tokens containing header-injection or separator characters,
// as well as unsafe script-execution tokens in script-src, script-src-elem,
// script-src-attr, object-src, and default-src, are ignored.
func MergeCSP(base string, directives map[string][]string) string {
	if strings.TrimSpace(base) == "" {
		base = ProductionSecurityConfig().ContentSecurityPolicy
	}

	type directive struct {
		name    string
		sources []string
	}

	var ordered []directive
	index := make(map[string]int)

	for _, part := range strings.Split(base, ";") {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		name := strings.ToLower(fields[0])
		if !validCSPDirectiveName(name) {
			continue
		}
		// Under CSP3, duplicate directive names are ignored after the first.
		if _, exists := index[name]; exists {
			continue
		}
		sources := make([]string, 0, len(fields)-1)
		for _, src := range fields[1:] {
			if validCSPSourceToken(src) && !slices.Contains(sources, src) {
				sources = append(sources, src)
			}
		}
		index[name] = len(ordered)
		ordered = append(ordered, directive{name: name, sources: sources})
	}

	if len(directives) > 0 {
		names := make([]string, 0, len(directives))
		for rawName := range directives {
			names = append(names, rawName)
		}
		// Apply fallback parent directives before children (default-src ->
		// child-src/script-src/style-src -> leaf directives), then
		// alphabetically, so extending both a fallback and an absent child in
		// one call seeds the child from the merged fallback deterministically.
		sort.Slice(names, func(i, j int) bool {
			ni := strings.ToLower(strings.TrimSpace(names[i]))
			nj := strings.ToLower(strings.TrimSpace(names[j]))
			di, dj := cspFallbackDepth(ni), cspFallbackDepth(nj)
			if di != dj {
				return di < dj
			}
			return names[i] < names[j]
		})

		for _, rawName := range names {
			name := strings.ToLower(strings.TrimSpace(rawName))
			if !validCSPDirectiveName(name) {
				continue
			}
			rawSources := directives[rawName]
			guarded := isScriptGuardedDirective(name)

			var additions []string
			for _, src := range rawSources {
				if !validCSPSourceToken(src) {
					continue
				}
				if guarded && isUnsafeScriptSource(src) {
					continue
				}
				if !slices.Contains(additions, src) {
					additions = append(additions, src)
				}
			}

			// If the caller supplied tokens and every single one was rejected
			// as invalid or unsafe, leave the policy untouched.
			if len(rawSources) > 0 && len(additions) == 0 {
				continue
			}

			if pos, exists := index[name]; exists {
				ordered[pos].sources = mergeDirectiveSources(ordered[pos].sources, additions)
				continue
			}

			var seeded []string
			for _, fb := range cspFallbackChain(name) {
				if pos, ok := index[fb]; ok {
					seeded = slices.Clone(ordered[pos].sources)
					break
				}
			}
			merged := mergeDirectiveSources(seeded, additions)
			index[name] = len(ordered)
			ordered = append(ordered, directive{name: name, sources: merged})
		}
	}

	out := make([]string, 0, len(ordered))
	for _, d := range ordered {
		if len(d.sources) == 0 {
			out = append(out, d.name)
			continue
		}
		out = append(out, d.name+" "+strings.Join(d.sources, " "))
	}
	return strings.Join(out, "; ")
}

func mergeDirectiveSources(existing, additions []string) []string {
	if len(additions) == 0 {
		return slices.Clone(existing)
	}
	if len(existing) == 1 && strings.EqualFold(existing[0], "'none'") && !strings.EqualFold(additions[0], "'none'") {
		return slices.Clone(additions)
	}
	out := slices.Clone(existing)
	for _, src := range additions {
		if !slices.Contains(out, src) {
			out = append(out, src)
		}
	}
	return out
}

// cspFallbackChain mirrors CSP3 §6.8.3 ("Get the effective directive") for
// fetch directives. Non-fetch directives (form-action, base-uri,
// frame-ancestors, sandbox, etc.) have no fallback and return nil.
func cspFallbackChain(name string) []string {
	switch name {
	case "script-src-elem", "script-src-attr":
		return []string{"script-src", "default-src"}
	case "style-src-elem", "style-src-attr":
		return []string{"style-src", "default-src"}
	case "frame-src":
		return []string{"child-src", "default-src"}
	case "worker-src":
		return []string{"child-src", "script-src", "default-src"}
	case "child-src", "connect-src", "font-src", "img-src", "manifest-src",
		"media-src", "object-src", "prefetch-src", "script-src", "style-src":
		return []string{"default-src"}
	default:
		return nil
	}
}

func cspFallbackDepth(name string) int {
	switch name {
	case "default-src":
		return 0
	case "child-src", "script-src", "style-src":
		return 1
	default:
		return 2
	}
}

func isScriptGuardedDirective(name string) bool {
	switch name {
	case "script-src", "script-src-elem", "script-src-attr", "object-src", "default-src":
		return true
	default:
		return false
	}
}

func isUnsafeScriptSource(tok string) bool {
	t := strings.ToLower(strings.TrimSpace(tok))
	switch t {
	case "'unsafe-inline'", "'unsafe-eval'", "'unsafe-hashes'", "*":
		return true
	}
	return isSchemeOnlySource(t) || isBareWildcardHostSource(t)
}

func isBareWildcardHostSource(t string) bool {
	rest := t
	if idx := strings.Index(rest, "://"); idx >= 0 {
		rest = rest[idx+3:]
	} else if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	return rest == "*"
}

func isSchemeOnlySource(t string) bool {
	if !strings.HasSuffix(t, ":") || len(t) < 2 {
		return false
	}
	for i := 0; i < len(t)-1; i++ {
		c := t[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func cloneCSPDirectives(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for k, v := range src {
		dst[k] = slices.Clone(v)
	}
	return dst
}

func validCSPDirectiveName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validCSPSourceToken(tok string) bool {
	if tok == "" {
		return false
	}
	for _, r := range tok {
		if r <= 0x20 || r == 0x7f || r == ';' || r == ',' {
			return false
		}
	}
	return true
}

package security

import (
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
// Using ExtendCSP lets payment, checkout, or admin routes add only the sources
// they require instead of copying the full framework policy string, so changes
// to the application's base CSP still reach those routes.
func ExtendCSP(directives map[string][]string) func(http.Handler) http.Handler {
	cloned := cloneCSPDirectives(directives)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ApplyCSPExtension(w, cloned)
			next.ServeHTTP(w, r)
		})
	}
}

// ApplyCSPExtension merges directives into the response's current
// Content-Security-Policy header (or ProductionSecurityConfig's policy when
// none is set yet). Use this inside handlers whose required CSP depends on the
// request (for example choosing Stripe vs Klarna sources per order).
func ApplyCSPExtension(w http.ResponseWriter, directives map[string][]string) {
	base := w.Header().Get("Content-Security-Policy")
	w.Header().Set("Content-Security-Policy", MergeCSP(base, directives))
}

// MergeCSP appends directives to base and returns the merged policy string.
// When base is empty, ProductionSecurityConfig().ContentSecurityPolicy is used
// so routes fail closed with a complete policy.
//
// Existing directive order is preserved and new directives are appended in
// sorted order for deterministic output. Duplicate sources are skipped, making
// repeated application idempotent. When an existing directive's only source is
// "'none'" and non-"'none'" sources are added, "'none'" is replaced so the
// resulting directive remains valid under CSP3. Directive names and source
// tokens containing header-injection or separator characters are ignored.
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
		sort.Strings(names)

		for _, rawName := range names {
			name := strings.ToLower(strings.TrimSpace(rawName))
			if !validCSPDirectiveName(name) {
				continue
			}
			var additions []string
			for _, src := range directives[rawName] {
				if validCSPSourceToken(src) && !slices.Contains(additions, src) {
					additions = append(additions, src)
				}
			}

			if pos, exists := index[name]; exists {
				existing := ordered[pos].sources
				if len(additions) > 0 && len(existing) == 1 && strings.EqualFold(existing[0], "'none'") && !strings.EqualFold(additions[0], "'none'") {
					ordered[pos].sources = additions
					continue
				}
				for _, src := range additions {
					if !slices.Contains(ordered[pos].sources, src) {
						ordered[pos].sources = append(ordered[pos].sources, src)
					}
				}
				continue
			}

			index[name] = len(ordered)
			ordered = append(ordered, directive{name: name, sources: additions})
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

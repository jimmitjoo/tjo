package security

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalidReturnURL is returned by ResolveReturnURL when raw is not a
// same-origin relative path or base is not a valid http(s) origin.
var ErrInvalidReturnURL = errors.New("security: return_url must be a relative same-origin path")

// ResolveReturnURL validates that raw is empty or a safe same-origin relative
// path and resolves it against base. An empty raw returns ("", nil).
//
// It rejects schemes, hosts, userinfo, opaque URLs, protocol-relative paths
// ("//..."), backslashes, ASCII control characters, and percent-encoded slash
// or backslash sequences ("%2f", "%5c") in the path component, which WHATWG
// URL parsers and reverse proxies can normalize into cross-origin redirects.
func ResolveReturnURL(base *url.URL, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	for _, r := range raw {
		if r == '\\' || r < 0x20 || r == 0x7f {
			return "", ErrInvalidReturnURL
		}
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", ErrInvalidReturnURL
	}

	// Reject percent-encoded slashes and backslashes in the path component
	// before decoding: reverse proxies and browsers differ on whether %2f/%5c
	// act as path separators or host delimiters (#234, #335). Query values
	// may still carry percent-encoded paths such as ?next=%2Fdashboard.
	rawPath := raw
	if idx := strings.IndexAny(rawPath, "?#"); idx >= 0 {
		rawPath = rawPath[:idx]
	}
	lowerPath := strings.ToLower(rawPath)
	if strings.Contains(lowerPath, "%2f") || strings.Contains(lowerPath, "%5c") {
		return "", ErrInvalidReturnURL
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return "", ErrInvalidReturnURL
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "", ErrInvalidReturnURL
	}
	for _, r := range u.Path {
		if r == '\\' || r < 0x20 || r == 0x7f {
			return "", ErrInvalidReturnURL
		}
	}

	if base == nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return "", fmt.Errorf("%w: base URL must be an http(s) origin", ErrInvalidReturnURL)
	}
	resolved := base.ResolveReference(u)
	if resolved.Scheme != base.Scheme || resolved.Host != base.Host || resolved.User != nil {
		return "", ErrInvalidReturnURL
	}
	return resolved.String(), nil
}

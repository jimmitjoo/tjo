package gdpr

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// A consent cookie of any shape is either an answer this server signed, for
// the current version and within MaxAge, or no answer at all (#181).
func FuzzCookieConsentRead(f *testing.F) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	consent := func(version int, at time.Time) *CookieConsent {
		c, err := NewCookieConsent(CookieConfig{
			Purposes: []string{"analytics", "marketing"},
			Version:  version,
			Secret:   []byte("0123456789abcdef0123456789abcdef"),
			Now:      func() time.Time { return at },
		})
		if err != nil {
			f.Fatal(err)
		}
		return c
	}
	c := consent(2, now)

	// The payloads this server signed, and the answer each carries.
	signed := map[string][]string{}
	for _, allowed := range [][]string{nil, {"analytics"}, {"marketing"}, {"analytics", "marketing"}} {
		value := c.sign(allowed)
		enc, _, _ := strings.Cut(value, ".")
		raw, _ := base64.RawURLEncoding.DecodeString(enc)
		signed[string(raw)] = allowed
		f.Add(value)
	}
	f.Add(consent(1, now).sign([]string{"analytics"}))                        // an older version
	f.Add(consent(2, now.Add(-181*24*time.Hour)).sign([]string{"analytics"})) // past MaxAge
	f.Add(base64.RawURLEncoding.EncodeToString([]byte("2|1797768000|analytics,marketing")) + ".")
	f.Add("")
	f.Add(".")
	f.Add(`"quoted.value"`)

	f.Fuzz(func(t *testing.T, value string) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Cookie", CookieName+"="+value)
		got, ok := c.read(r)
		if !ok {
			return
		}
		cookie, err := r.Cookie(CookieName)
		if err != nil {
			t.Fatalf("%q read as an answer, but the request has no cookie: %v", value, err)
		}
		enc, _, _ := strings.Cut(cookie.Value, ".")
		raw, _ := base64.RawURLEncoding.DecodeString(enc)
		want, isSigned := signed[string(raw)]
		if !isSigned {
			t.Fatalf("%q read as %v, but this server never signed %q", value, got.allowed, raw)
		}
		if !slices.Equal(got.allowed, want) {
			t.Fatalf("%q read as %v, but it was signed as %v", value, got.allowed, want)
		}
	})
}

var urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// leavesSite reports whether a browser that follows location from a page on
// this site ends up on another one. It applies what the WHATWG URL parser
// does before it resolves a reference: leading and trailing C0 controls and
// spaces are dropped, tabs and newlines anywhere are removed, and for http
// and https a backslash is a slash.
func leavesSite(location string) bool {
	s := strings.TrimFunc(location, func(r rune) bool { return r <= ' ' })
	s = strings.NewReplacer("\t", "", "\n", "", "\r", "", `\`, "/").Replace(s)
	return urlScheme.MatchString(s) || strings.HasPrefix(s, "//")
}

// The banner form's return_to is the client's to choose. Whatever it is,
// the redirect that follows keeps the visitor on this site, and a local
// path is kept as it was given (#181).
func FuzzLocalPathRedirect(f *testing.F) {
	for _, seed := range []string{
		"/", "/account?tab=privacy#top", "/a/../b",
		"//evil.example", "///evil.example", `/\evil.example`, `\/evil.example`,
		"/\t/evil.example", "/\n/evil.example", " //evil.example",
		"https://evil.example", "javascript:alert(1)", "/%2F%2Fevil.example",
		"/.//evil.example", "/..//evil.example", "evil.example",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, target string) {
		got := localPath(target)
		if got != "/" && got != target {
			t.Fatalf("localPath(%q) = %q, want the target or /", target, got)
		}
		w := httptest.NewRecorder()
		http.Redirect(w, httptest.NewRequest("POST", "/consent", nil), got, http.StatusSeeOther)
		if location := w.Header().Get("Location"); leavesSite(location) {
			t.Fatalf("return_to %q redirects to %q, another site", target, location)
		}
	})
}

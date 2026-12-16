package tjo

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// newBareApp builds an application with nothing but New: no skeleton, no
// routes.go, nothing mounted by hand. Whatever it serves is what the framework
// guarantees.
func newBareApp(t *testing.T) *Tjo {
	t.Helper()

	// t.Setenv rather than a .env file: godotenv writes into the process
	// environment and nothing restores it, so values from a .env leak into
	// every test that runs after this one.
	for k, v := range map[string]string{
		"APP_NAME": "Bare", "DEBUG": "false", "PORT": "4000",
		"SESSION_TYPE": "cookie", "COOKIE_NAME": "tjo", "COOKIE_LIFETIME": "1440",
		"DATABASE_TYPE": "", "CACHE": "", "CORS_ALLOWED_ORIGINS": "",
		"KEY": "12345678901234567890123456789012",
	} {
		t.Setenv(k, v)
	}

	g := &Tjo{}
	if err := g.New(t.TempDir()); err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return g
}

// TestNewServesSecurityHeaders covers issue #93. The headers were mounted by
// one line in the skeleton's routes.go, so an application that did not start
// from the skeleton, or lost that line, served without CSP, frame protection
// or nosniff and nothing said so.
func TestNewServesSecurityHeaders(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Router.Get("/page", func(w http.ResponseWriter, r *http.Request) {})

	cases := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"a route", httptest.NewRequest(http.MethodGet, "/page", nil), http.StatusOK},
		{"a 404", httptest.NewRequest(http.MethodGet, "/missing", nil), http.StatusNotFound},
		// Rejected by CSRF, and still carrying the headers: the security
		// layer sits outside the session and CSRF middleware.
		{"a CSRF rejection", httptest.NewRequest(http.MethodPost, "/page", nil), http.StatusForbidden},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			g.HTTP.Router.ServeHTTP(w, c.req)

			if w.Code != c.want {
				t.Fatalf("status %d, want %d", w.Code, c.want)
			}
			for _, h := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy"} {
				if w.Header().Get(h) == "" {
					t.Errorf("%s is missing", h)
				}
			}
		})
	}
}

// TestSecurityConfigIsReadAtFirstRequest lets an application change the
// defaults after New, which is where it has the configuration in hand.
func TestSecurityConfigIsReadAtFirstRequest(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Router.Get("/page", func(w http.ResponseWriter, r *http.Request) {})
	g.HTTP.Security.ContentSecurityPolicy = "default-src 'none'"

	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/page", nil))

	if got := w.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
		t.Errorf("Content-Security-Policy = %q, want the application's", got)
	}
}

// TestSecurityHeadersOptOutIsExplicit: turning the layer off is a call, so it
// cannot happen by leaving something out.
func TestSecurityHeadersOptOutIsExplicit(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Router.Get("/page", func(w http.ResponseWriter, r *http.Request) {})
	g.HTTP.DisableSecurityMiddleware()

	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/page", nil))

	if got := w.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("Content-Security-Policy = %q after DisableSecurityMiddleware", got)
	}
}

// TestSecurityDefaultsFollowDebugAndCORS: the defaults the skeleton used to
// build by hand. Debug drops HSTS and relaxes CSP; CORS_ALLOWED_ORIGINS is the
// variable CrossOriginProtection already reads.
func TestSecurityDefaultsFollowDebugAndCORS(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", " https://a.example , https://b.example")

	prod := defaultSecurityConfig(false)
	if prod.HSTSMaxAge == 0 {
		t.Error("production defaults have no HSTS")
	}
	if len(prod.AllowedOrigins) != 2 || prod.AllowedOrigins[0] != "https://a.example" || prod.AllowedOrigins[1] != "https://b.example" {
		t.Errorf("AllowedOrigins = %q", prod.AllowedOrigins)
	}

	if dev := defaultSecurityConfig(true); dev.HSTSMaxAge != 0 {
		t.Errorf("debug defaults send HSTS (max-age %d)", dev.HSTSMaxAge)
	}
}

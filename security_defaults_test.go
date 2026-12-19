package tjo

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/api"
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
	prod := defaultSecurityConfig(false, " https://a.example , https://b.example")
	if prod.HSTSMaxAge == 0 {
		t.Error("production defaults have no HSTS")
	}
	if len(prod.AllowedOrigins) != 2 || prod.AllowedOrigins[0] != "https://a.example" || prod.AllowedOrigins[1] != "https://b.example" {
		t.Errorf("AllowedOrigins = %q", prod.AllowedOrigins)
	}

	if dev := defaultSecurityConfig(true, ""); dev.HSTSMaxAge != 0 {
		t.Errorf("debug defaults send HSTS (max-age %d)", dev.HSTSMaxAge)
	}
}

// TestPreflightsReachTheApplicationWithoutConfiguredOrigins: CORSMiddleware
// answers every OPTIONS itself. Mounted at the root with no origins
// configured, it would answer preflights meant for api.CORS or a generated
// middleware/cors.go further in, with none of their headers, and the browser
// would refuse the real request.
func TestPreflightsReachTheApplicationWithoutConfiguredOrigins(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Router.Options("/api/thing", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://app.example")
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodOptions, "/api/thing", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Errorf("preflight answered with %d and ACAO %q; the application's handler did not run",
			w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}
}

// TestConfiguredOriginsArePreflightedWithPATCH: with origins configured the
// framework answers, and PATCH is a method it allows.
func TestConfiguredOriginsArePreflightedWithPATCH(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Security.AllowedOrigins = []string{"https://app.example"}
	g.HTTP.Router.Get("/page", func(w http.ResponseWriter, r *http.Request) {})

	req := httptest.NewRequest(http.MethodOptions, "/page", nil)
	req.Header.Set("Origin", "https://app.example")
	w := httptest.NewRecorder()
	g.HTTP.Router.ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
	if !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "PATCH") {
		t.Errorf("Access-Control-Allow-Methods = %q, want PATCH in it", w.Header().Get("Access-Control-Allow-Methods"))
	}
}

// TestPreflightForAnotherOriginReachesTheApplication: with origins configured,
// the root CORS layer answered every preflight, including those for an origin
// it does not list. An API group that allows more than the root does, here
// api.CORS("*"), then never saw its own preflights: the browser got a 204
// without Access-Control-Allow-Origin and refused the real request.
func TestPreflightForAnotherOriginReachesTheApplication(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Security.AllowedOrigins = []string{"https://app.example"}
	g.HTTP.Router.Route("/api", func(r chi.Router) {
		r.Use(api.CORS([]string{"*"}))
		r.Get("/thing", func(w http.ResponseWriter, r *http.Request) {})
	})

	preflight := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, "/api/thing", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		w := httptest.NewRecorder()
		g.HTTP.Router.ServeHTTP(w, req)
		return w
	}

	// api.CORS answers "*" for a wildcard, not the request's origin: the
	// origin came with Allow-Credentials, which let any site read
	// credentialed answers (#348). "*" here is the API's answer; the root
	// layer, which does not list partner.example, gives none.
	if got := preflight("https://partner.example").Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("an origin only the API allows: Access-Control-Allow-Origin = %q, the API's CORS did not answer", got)
	}

	// The origin the framework does list is still answered by the framework,
	// and a cache has to key on Origin either way.
	w := preflight("https://app.example")
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("a configured origin: Access-Control-Allow-Origin = %q", got)
	}
	for _, origin := range []string{"https://partner.example", "https://app.example"} {
		if got := preflight(origin).Header().Values("Vary"); !contains(got, "Origin") {
			t.Errorf("%s: Vary = %q, want Origin in it", origin, got)
		}
	}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.TrimSpace(part) == want {
				return true
			}
		}
	}
	return false
}

// TestCrossOriginProtectionTrustsTheConfiguredOrigins: the framework kept two
// lists. CORS answered from app.HTTP.Security.AllowedOrigins, and
// CrossOriginProtection read CORS_ALLOWED_ORIGINS for itself. An application
// that set the first in code, as the field's documentation says to, got a
// preflight that passed and a PATCH that was rejected as cross-origin.
func TestCrossOriginProtectionTrustsTheConfiguredOrigins(t *testing.T) {
	g := newBareApp(t)
	g.HTTP.Security.AllowedOrigins = []string{"https://app.example"}
	g.HTTP.Router.Patch("/thing", func(w http.ResponseWriter, r *http.Request) {})

	patch := func(origin string) string {
		req := httptest.NewRequest(http.MethodPatch, "/thing", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		w := httptest.NewRecorder()
		g.HTTP.Router.ServeHTTP(w, req)
		return w.Body.String()
	}

	// The request has no CSRF token and is refused for that further in. What
	// matters here is which gate refused it.
	const rejected = "cross-origin request rejected"
	if body := patch("https://app.example"); strings.Contains(body, rejected) {
		t.Errorf("a configured origin was rejected as cross-origin: %q", body)
	}
	if body := patch("https://attacker.example"); !strings.Contains(body, rejected) {
		t.Errorf("an unknown origin got past CrossOriginProtection: %q", body)
	}
}

// TestRequestBodiesAreCappedByDefault: the skeleton's SecureMiddleware capped
// every request body at 10 MB. The layer the framework mounts left the cap
// out, because 10 MB at the root refuses the admin panel's uploads, and that
// left a new application reading whatever a client sends for as long as
// ReadTimeout allows. The cap is back, at the size of the largest body the
// framework itself accepts, and it is a field an application can change.
func TestRequestBodiesAreCappedByDefault(t *testing.T) {
	read := func(g *Tjo) {
		g.HTTP.Router.Get("/read", func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
	}
	send := func(g *Tjo, size int, declared bool) int {
		req := httptest.NewRequest(http.MethodGet, "/read", strings.NewReader(strings.Repeat("x", size)))
		if !declared {
			// A chunked body announces no length, so only reading it finds out.
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		g.HTTP.Router.ServeHTTP(w, req)
		return w.Code
	}

	t.Run("default", func(t *testing.T) {
		g := newBareApp(t)
		if g.HTTP.Security.MaxRequestBytes != 32<<20 {
			t.Fatalf("MaxRequestBytes = %d, want 32 MiB", g.HTTP.Security.MaxRequestBytes)
		}
	})

	t.Run("a body over the cap is refused", func(t *testing.T) {
		g := newBareApp(t)
		g.HTTP.Security.MaxRequestBytes = 16
		read(g)

		if got := send(g, 16, true); got != http.StatusOK {
			t.Errorf("a body at the cap: status %d", got)
		}
		if got := send(g, 17, true); got != http.StatusRequestEntityTooLarge {
			t.Errorf("a declared body over the cap: status %d, want 413", got)
		}
		if got := send(g, 17, false); got != http.StatusRequestEntityTooLarge {
			t.Errorf("a chunked body over the cap: status %d, want the read to fail", got)
		}
	})

	t.Run("zero turns it off", func(t *testing.T) {
		g := newBareApp(t)
		g.HTTP.Security.MaxRequestBytes = 0
		read(g)

		if got := send(g, 4096, false); got != http.StatusOK {
			t.Errorf("status %d with the cap off", got)
		}
	})
}

// TestNewRefusesAnEmptyKeyOutsideDebug: the start-up half of issue #93.
func TestNewRefusesAnEmptyKeyOutsideDebug(t *testing.T) {
	newBareApp(t) // sets the environment
	t.Setenv("KEY", "")

	if err := (&Tjo{}).New(t.TempDir()); err == nil || !strings.Contains(err.Error(), "KEY") {
		t.Fatalf("New() = %v, want an error naming KEY", err)
	}

	t.Setenv("DEBUG", "true")
	if err := (&Tjo{}).New(t.TempDir()); err != nil {
		t.Fatalf("New() in debug mode = %v", err)
	}
}

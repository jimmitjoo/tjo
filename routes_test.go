package tjo

import (
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/CloudyKit/jet/v6"
	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/render"
)

// newRoutableApp returns a Tjo with just enough wired up for routes() to
// succeed: a session manager, which is what SessionLoad and NoSurf need.
func newRoutableApp(debug bool) *Tjo {
	return &Tjo{
		HTTP: &HTTPService{
			Router:  chi.NewRouter(),
			Session: scs.New(),
		},
		Debug: debug,
	}
}

// TestRoutesRequiresASessionManager pins the contract that replaced a silent
// degradation. routes() used to skip SessionLoad and NoSurf when the session
// manager was missing and return a router anyway, which is how every
// application ended up serving requests with no CSRF protection at all --
// GHSA-9m5v-pvgv-cv8j. It refuses now.
func TestRoutesRequiresASessionManager(t *testing.T) {
	t.Run("no HTTP service", func(t *testing.T) {
		g := &Tjo{}
		if _, err := g.routes(); err == nil {
			t.Error("expected an error rather than an unprotected router")
		}
	})

	t.Run("no session manager", func(t *testing.T) {
		g := &Tjo{HTTP: &HTTPService{Router: chi.NewRouter()}}
		if _, err := g.routes(); err == nil {
			t.Error("expected an error rather than a router missing SessionLoad and NoSurf")
		}
	})

	t.Run("session manager present", func(t *testing.T) {
		if _, err := newRoutableApp(false).routes(); err != nil {
			t.Errorf("expected success, got %v", err)
		}
	})
}

func TestRoutes(t *testing.T) {
	g := newRoutableApp(false)

	routes, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	// Test that routes is not nil
	if routes == nil {
		t.Error("Expected routes to be initialized")
	}

	// Test middleware is applied
	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()

	routes.ServeHTTP(rr, req)

	// Check that we get a 404 (no routes defined, but middleware should work)
	if status := rr.Code; status != http.StatusNotFound {
		t.Errorf("Expected status 404, got %v", status)
	}
}

func TestRoutesWithDebug(t *testing.T) {
	g := newRoutableApp(true)

	routes, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	if routes == nil {
		t.Error("Expected routes to be initialized in debug mode")
	}
}

func TestRoutesMiddleware(t *testing.T) {
	g := &Tjo{
		HTTP: &HTTPService{
			Router:  chi.NewRouter(),
			Session: scs.New(),
		},
		Logging: &LoggingService{
			Info: log.New(os.Stdout, "INFO\t", log.Ldate|log.Ltime),
		},
		Debug: false,
		Config: &config.Config{
			Cookie: config.CookieConfig{
				Secure: false,
				Domain: "localhost",
			},
		},
	}

	// Get the router with middleware
	router, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	// Add a test route
	router.Get("/test", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("test"))
	})

	// Test the route
	req := httptest.NewRequest("GET", "/test", nil)
	rr := httptest.NewRecorder()

	router.ServeHTTP(rr, req)

	// Check response
	if status := rr.Code; status != http.StatusOK {
		t.Errorf("Expected status 200, got %v", status)
	}

	if body := rr.Body.String(); body != "test" {
		t.Errorf("Expected body 'test', got %s", body)
	}
}

func TestStaticFileServing(t *testing.T) {
	g := newRoutableApp(false)
	g.RootPath = "./"

	routes, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	// Test static file route
	req := httptest.NewRequest("GET", "/public/test.css", nil)
	rr := httptest.NewRecorder()

	routes.ServeHTTP(rr, req)

	// Should get 404 if file doesn't exist
	if status := rr.Code; status != http.StatusNotFound {
		t.Errorf("Expected status 404 for non-existent file, got %v", status)
	}
}

// TestRouterDoesNotTrustForwardedHeadersForRemoteAddr pins the fix for a bypass
// that survived GHSA-hm83-wmj9-52fm.
//
// v0.7.0 corrected IPThrottler.getRealIP so that proxy headers are consulted
// only when the peer is a configured trusted proxy. But routes() mounted chi's
// middleware.RealIP two lines above, and that middleware rewrites
// r.RemoteAddr from X-Forwarded-For unconditionally. getRealIP therefore
// inspected a peer address the attacker had chosen, found it was not a trusted
// proxy, and returned it -- one fresh rate-limit bucket, penalty record and
// blacklist entry per forged header value.
//
// Without the fix this test sees RemoteAddr rewritten to 1.2.3.4.
func TestRouterDoesNotTrustForwardedHeadersForRemoteAddr(t *testing.T) {
	g := newRoutableApp(false)
	g.Config = &config.Config{}

	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}

	const peer = "192.0.2.10:44321"

	var seen string
	mux.Get("/", func(w http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
	})

	for _, header := range []string{"X-Forwarded-For", "X-Real-IP"} {
		t.Run(header, func(t *testing.T) {
			seen = ""

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = peer
			req.Header.Set(header, "1.2.3.4")

			mux.ServeHTTP(httptest.NewRecorder(), req)

			if seen != peer {
				t.Errorf("RemoteAddr = %q, want %q -- a client-supplied %s reached the handler as the peer address", seen, peer, header)
			}
		})
	}
}

// TestCrossOriginProtectionRejectsCrossSitePosts covers the stdlib gate added
// alongside the nosurf upgrade.
//
// nosurf v1.1.1 checked same-origin against r.URL.Scheme, which is empty on a
// server-side request, so the comparison never matched and the check never ran
// (CVE-2025-46721). v1.2.0 fixes that. http.CrossOriginProtection is a second,
// independent gate that does not depend on a template author remembering to
// render a token.
//
// The third case is the deliberate gap, pinned so nobody mistakes it for a bug:
// requests with neither Sec-Fetch-Site nor Origin are allowed, because they are
// either same-origin or not from a browser.
func TestCrossOriginProtectionRejectsCrossSitePosts(t *testing.T) {
	g := newRoutableApp(false)
	g.Config = &config.Config{}

	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}
	mux.Post("/submit", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	post := func(headers map[string]string) int {
		req := httptest.NewRequest(http.MethodPost, "/submit", nil)
		req.Host = "example.test"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("cross-site is rejected before it reaches CSRF token checking", func(t *testing.T) {
		if got := post(map[string]string{"Sec-Fetch-Site": "cross-site"}); got != http.StatusForbidden {
			t.Errorf("status = %d, want %d", got, http.StatusForbidden)
		}
	})

	t.Run("mismatched Origin is rejected", func(t *testing.T) {
		if got := post(map[string]string{"Origin": "https://attacker.example"}); got != http.StatusForbidden {
			t.Errorf("status = %d, want %d", got, http.StatusForbidden)
		}
	})

	// Not a bug: documented stdlib behaviour, and what keeps curl and
	// server-to-server clients working. The token layer behind it covers this
	// half, and does reject the request -- so the assertion has to name which
	// layer answered rather than just checking for a 403.
	t.Run("no fetch metadata and no Origin passes the origin gate", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/submit", nil)
		req.Host = "example.test"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if strings.Contains(rec.Body.String(), "cross-origin request rejected") {
			t.Error("a request with neither Sec-Fetch-Site nor Origin was rejected by the origin gate")
		}
		// It is rejected, by the token check, which is the correct outcome for
		// a POST carrying no token.
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CSRF token mismatch") {
			t.Errorf("status %d body %q; want the token layer to reject it", rec.Code, rec.Body.String())
		}
	})

	// GET must never be blocked; issue #18 was a CSRF layer 403ing ordinary
	// traffic behind a standard nginx config.
	t.Run("safe methods are always allowed", func(t *testing.T) {
		mux.Get("/read", func(w http.ResponseWriter, r *http.Request) {})

		req := httptest.NewRequest(http.MethodGet, "/read", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code == http.StatusForbidden {
			t.Error("a GET was rejected as cross-origin")
		}
	})
}

type failingTemplateValue struct{}

func (failingTemplateValue) Boom() (string, error) {
	return "", errors.New("template failure after partial write")
}

// TestRenderHalfwayFailureAnswers500WithoutPartialOutput verifies through the
// router that when a Go or Jet template fails after writing initial markup, the
// response is a clean 500 with none of the partial output leaked into the body.
// Without buffering in render/render.go, Execute writes 200 and the partial
// HTML directly to w before returning the error, so Error500 cannot change the
// status code. See issue #122.
func TestRenderHalfwayFailureAnswers500WithoutPartialOutput(t *testing.T) {
	const sentinel = "PARTIAL_HTML_BEFORE_ERROR"

	goViews := fstest.MapFS{
		"broken.page.tmpl": &fstest.MapFile{
			Data: []byte("<h1>" + sentinel + "</h1>{{ .Data.v.Boom }}"),
		},
	}

	jetLoader := jet.NewInMemLoader()
	jetLoader.Set("broken.jet", "<h1>"+sentinel+"</h1>{{ .Data.v.DoesNotExist() }}")
	jetViews := jet.NewSet(jetLoader)

	for _, engine := range []string{"go", "jet"} {
		t.Run(engine, func(t *testing.T) {
			g := newRoutableApp(false)
			g.Config = &config.Config{}
			g.HTTP.Render = &render.Render{
				Renderer: engine,
				Views:    goViews,
				JetViews: jetViews,
				Session:  g.HTTP.Session,
			}

			mux, err := g.routes()
			if err != nil {
				t.Fatal(err)
			}

			mux.Get("/broken", func(w http.ResponseWriter, r *http.Request) {
				td := &render.TemplateData{
					Data: map[string]interface{}{"v": failingTemplateValue{}},
				}
				if err := g.HTTP.Render.Page(w, r, "broken", nil, td); err != nil {
					g.Error500(w, r)
				}
			})

			req := httptest.NewRequest(http.MethodGet, "/broken", nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want 500 (body: %q)", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), sentinel) {
				t.Errorf("response body leaked partial output before error: %q", rec.Body.String())
			}
		})
	}
}

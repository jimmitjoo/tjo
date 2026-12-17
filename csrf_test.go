package tjo

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/config"
)

// csrfApp returns a router with the real middleware chain, so these exercise
// what a request actually traverses rather than the middleware in isolation.
// The v0.8.0 rate-limit bypass survived precisely because it was verified at
// the function rather than through the router.
func csrfApp(t *testing.T) (*chi.Mux, *scs.SessionManager) {
	t.Helper()

	session := scs.New()
	g := &Tjo{
		HTTP:   &HTTPService{Router: chi.NewRouter(), Session: session},
		Config: &config.Config{},
	}

	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}
	mux.Post("/submit", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.Get("/form", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	return mux, session
}

// get issues a GET and returns the token the server minted plus the cookies it
// set, which is how a browser obtains one.
func get(t *testing.T, mux *chi.Mux) (string, []*http.Cookie) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/form", nil)
	req.Host = "example.test"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	return rec.Header().Get("X-CSRF-Token"), rec.Result().Cookies()
}

func TestCSRFAcceptsAValidTokenAndRejectsEverythingElse(t *testing.T) {
	mux, _ := csrfApp(t)

	token, cookies := get(t, mux)
	if token == "" {
		t.Fatal("no token was issued; AJAX clients would have no way to obtain one")
	}

	post := func(field, header string) *httptest.ResponseRecorder {
		body := url.Values{}
		if field != "" {
			body.Set("csrf_token", field)
		}

		req := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader(body.Encode()))
		req.Host = "example.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if header != "" {
			req.Header.Set("X-CSRF-Token", header)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	t.Run("valid token in a form field", func(t *testing.T) {
		if got := post(token, "").Code; got != http.StatusOK {
			t.Errorf("status = %d, want 200", got)
		}
	})

	t.Run("valid token in a header", func(t *testing.T) {
		if got := post("", token).Code; got != http.StatusOK {
			t.Errorf("status = %d, want 200", got)
		}
	})

	t.Run("no token", func(t *testing.T) {
		if got := post("", "").Code; got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})

	t.Run("forged token", func(t *testing.T) {
		if got := post("not-the-token", "").Code; got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})

	// A token from a different session must not work here. This is what makes
	// it a CSRF token rather than a constant.
	t.Run("token from another session", func(t *testing.T) {
		otherMux, _ := csrfApp(t)
		otherToken, _ := get(t, otherMux)

		if otherToken == token {
			t.Fatal("two sessions were issued the same token")
		}
		if got := post(otherToken, "").Code; got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})
}

// GET must never be checked; issue #18 was a CSRF layer 403ing ordinary traffic
// behind a standard nginx config.
func TestCSRFDoesNotCheckSafeMethods(t *testing.T) {
	mux, _ := csrfApp(t)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		req := httptest.NewRequest(method, "/form", nil)
		req.Host = "example.test"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code == http.StatusForbidden {
			t.Errorf("%s was rejected by the CSRF check", method)
		}
	}
}

// Bearer-token API clients carry no ambient credential for an attacker to ride,
// so a CSRF token adds nothing and would break every non-browser client.
func TestCSRFExemptsAPIRoutes(t *testing.T) {
	mux, _ := csrfApp(t)
	mux.Post("/api/v1/things", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/things", nil)
	req.Host = "example.test"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code == http.StatusForbidden {
		t.Error("an /api/ route was rejected for want of a CSRF token")
	}
}

// A token that survived session renewal would outlive the anonymous session it
// was minted for. `tjo make auth` renews on login and after 2FA.
func TestRotateCSRFTokenIssuesANewOne(t *testing.T) {
	session := scs.New()

	var before, after string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before = CSRFToken(session, r)
		RotateCSRFToken(session, r)
		after = CSRFToken(session, r)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	session.LoadAndSave(h).ServeHTTP(httptest.NewRecorder(), req)

	if before == "" || after == "" {
		t.Fatalf("tokens were not issued: %q %q", before, after)
	}
	if before == after {
		t.Error("the token survived rotation")
	}
}

// The token is stable within a session, or every page load would invalidate the
// form on the previous one.
func TestCSRFTokenIsStableWithinASession(t *testing.T) {
	session := scs.New()

	var first, second string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first = CSRFToken(session, r)
		second = CSRFToken(session, r)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	session.LoadAndSave(h).ServeHTTP(httptest.NewRecorder(), req)

	if first != second || first == "" {
		t.Errorf("token is not stable within a request: %q then %q", first, second)
	}
}

// TestCSRFHeaderCarriesRotatedToken verifies through the router that when a
// handler rotates the CSRF token (as login and 2FA do), the X-CSRF-Token header
// on that response carries the new token rather than the stale pre-rotation
// one, so an AJAX client reading the header succeeds on its next POST.
// See issue #121.
func TestCSRFHeaderCarriesRotatedToken(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		wantStatus int
		register   func(mux *chi.Mux, session *scs.SessionManager)
	}{
		{
			name:       "redirect after RenewToken and RotateCSRFToken",
			path:       "/login",
			wantStatus: http.StatusSeeOther,
			register: func(mux *chi.Mux, session *scs.SessionManager) {
				mux.Post("/login", func(w http.ResponseWriter, r *http.Request) {
					if err := session.RenewToken(r.Context()); err != nil {
						t.Errorf("RenewToken: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					RotateCSRFToken(session, r)
					http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
				})
			},
		},
		{
			name:       "body write after RotateCSRFToken",
			path:       "/login-json",
			wantStatus: http.StatusOK,
			register: func(mux *chi.Mux, session *scs.SessionManager) {
				mux.Post("/login-json", func(w http.ResponseWriter, r *http.Request) {
					if err := session.RenewToken(r.Context()); err != nil {
						t.Errorf("RenewToken: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					RotateCSRFToken(session, r)
					_, _ = w.Write([]byte(`{"ok":true}`))
				})
			},
		},
		{
			name:       "implicit 200 without Write or WriteHeader",
			path:       "/rotate-empty",
			wantStatus: http.StatusOK,
			register: func(mux *chi.Mux, session *scs.SessionManager) {
				mux.Post("/rotate-empty", func(w http.ResponseWriter, r *http.Request) {
					RotateCSRFToken(session, r)
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, session := csrfApp(t)
			tc.register(mux, session)

			initialToken, cookies := get(t, mux)
			if initialToken == "" {
				t.Fatal("no initial CSRF token issued")
			}

			// Step 1: POST to the rotating handler with the initial token.
			loginReq := httptest.NewRequest(http.MethodPost, tc.path, nil)
			loginReq.Host = "example.test"
			loginReq.Header.Set("Sec-Fetch-Site", "same-origin")
			loginReq.Header.Set("X-CSRF-Token", initialToken)
			for _, c := range cookies {
				loginReq.AddCookie(c)
			}
			loginRec := httptest.NewRecorder()
			mux.ServeHTTP(loginRec, loginReq)

			if loginRec.Code != tc.wantStatus {
				t.Fatalf("POST %s status = %d, want %d", tc.path, loginRec.Code, tc.wantStatus)
			}

			rotatedToken := loginRec.Header().Get("X-CSRF-Token")
			if rotatedToken == "" {
				t.Fatal("X-CSRF-Token header missing on rotation response")
			}
			if rotatedToken == initialToken {
				t.Fatalf("X-CSRF-Token header on rotation response is stale (%q == initial token)", rotatedToken)
			}

			// Merge cookies from the login response over the initial jar.
			jar := map[string]*http.Cookie{}
			for _, c := range cookies {
				jar[c.Name] = c
			}
			for _, c := range loginRec.Result().Cookies() {
				jar[c.Name] = c
			}

			// Step 2: next POST using the header token from the login response must succeed.
			nextReq := httptest.NewRequest(http.MethodPost, "/submit", nil)
			nextReq.Host = "example.test"
			nextReq.Header.Set("Sec-Fetch-Site", "same-origin")
			nextReq.Header.Set("X-CSRF-Token", rotatedToken)
			for _, c := range jar {
				nextReq.AddCookie(c)
			}
			nextRec := httptest.NewRecorder()
			mux.ServeHTTP(nextRec, nextReq)

			if nextRec.Code != http.StatusOK {
				t.Fatalf("POST /submit with rotated header token returned %d, want 200", nextRec.Code)
			}

			// Step 3: replaying the pre-rotation token must be rejected.
			staleReq := httptest.NewRequest(http.MethodPost, "/submit", nil)
			staleReq.Host = "example.test"
			staleReq.Header.Set("Sec-Fetch-Site", "same-origin")
			staleReq.Header.Set("X-CSRF-Token", initialToken)
			for _, c := range jar {
				staleReq.AddCookie(c)
			}
			staleRec := httptest.NewRecorder()
			mux.ServeHTTP(staleRec, staleReq)

			if staleRec.Code != http.StatusForbidden {
				t.Fatalf("POST /submit with stale pre-rotation token returned %d, want 403", staleRec.Code)
			}
		})
	}
}

// TestCSRFDoesNotResurrectDestroyedSession guards against writing a fresh token
// into a session the handler just destroyed (such as logout), which in scs
// flips the session status from Destroyed back to Modified.
func TestCSRFDoesNotResurrectDestroyedSession(t *testing.T) {
	mux, session := csrfApp(t)
	mux.Post("/logout", func(w http.ResponseWriter, r *http.Request) {
		if err := session.Destroy(r.Context()); err != nil {
			t.Errorf("Destroy: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})

	token, cookies := get(t, mux)

	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.Host = "example.test"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-CSRF-Token", token)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("X-CSRF-Token"); got != "" {
		t.Errorf("X-CSRF-Token after session.Destroy = %q, want empty", got)
	}
	// SCS clears the cookie by setting MaxAge < 0 when the session stays Destroyed.
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == session.Cookie.Name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Errorf("session cookie was not cleared on logout; cookies = %+v", rec.Result().Cookies())
	}
}

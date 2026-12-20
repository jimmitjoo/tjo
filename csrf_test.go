package tjo

import (
	"bufio"
	"bytes"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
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

// TestCSRFPreservesHijackerAndFlusherThroughRouter guards WebSocket upgrades
// and direct Flusher assertions through the full router middleware chain.
// gorilla/websocket asserts w.(http.Hijacker) directly rather than going
// through http.ResponseController, so any ResponseWriter wrapper in routes()
// that does not implement Hijack breaks every WebSocket handshake with 500.
func TestCSRFPreservesHijackerAndFlusherThroughRouter(t *testing.T) {
	t.Run("direct http.Hijacker upgrade over real HTTP server", func(t *testing.T) {
		mux, _ := csrfApp(t)
		mux.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "response does not implement http.Hijacker", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer conn.Close()

			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhello-hijacked\n")
			_ = rw.Flush()
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatalf("dial test server: %v", err)
		}
		defer conn.Close()

		if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: example.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
			t.Fatalf("write request: %v", err)
		}

		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read status line: %v", err)
		}
		if !strings.Contains(statusLine, "101 Switching Protocols") {
			t.Fatalf("status line = %q, want 101 Switching Protocols", statusLine)
		}
		// Drain headers until blank line.
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read header: %v", err)
			}
			if line == "\r\n" {
				break
			}
		}
		msg, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read hijacked message: %v", err)
		}
		if msg != "hello-hijacked\n" {
			t.Fatalf("hijacked payload = %q, want %q", msg, "hello-hijacked\n")
		}
	})

	t.Run("direct http.Flusher assertion", func(t *testing.T) {
		mux, _ := csrfApp(t)
		var flusherOK bool
		mux.Get("/stream", func(w http.ResponseWriter, r *http.Request) {
			f, ok := w.(http.Flusher)
			flusherOK = ok
			if !ok {
				http.Error(w, "response does not implement http.Flusher", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("chunk"))
			f.Flush()
		})

		req := httptest.NewRequest(http.MethodGet, "/stream", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if !flusherOK {
			t.Fatal("handler could not assert w.(http.Flusher) through router")
		}
		if rec.Code != http.StatusOK || !rec.Flushed {
			t.Fatalf("status=%d flushed=%v, want 200 and flushed=true", rec.Code, rec.Flushed)
		}
		if rec.Header().Get("X-CSRF-Token") == "" {
			t.Error("expected X-CSRF-Token header on flushed response")
		}
	})
}

// A multipart form carries the token as an ordinary field. ParseForm leaves
// r.PostForm empty but non-nil for multipart bodies, so PostFormValue never
// parsed it and every upload form was refused (#241).
func TestCSRFReadsTheTokenFromAMultipartForm(t *testing.T) {
	mux, _ := csrfApp(t)

	var gotName, gotFile string
	mux.Post("/upload", func(w http.ResponseWriter, r *http.Request) {
		gotName = r.FormValue("name")
		f, _, err := r.FormFile("file")
		if err == nil {
			b, _ := io.ReadAll(f)
			gotFile = string(b)
			_ = f.Close()
		}
		w.WriteHeader(http.StatusOK)
	})

	token, cookies := get(t, mux)

	post := func(field string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if field != "" {
			_ = mw.WriteField("csrf_token", field)
		}
		_ = mw.WriteField("name", "widget")
		fw, _ := mw.CreateFormFile("file", "a.txt")
		_, _ = fw.Write([]byte("hello"))
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/upload", &body)
		req.Host = "example.test"
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	t.Run("valid token", func(t *testing.T) {
		gotName, gotFile = "", ""
		if got := post(token).Code; got != http.StatusOK {
			t.Fatalf("status = %d, want 200", got)
		}
		// The handler must still see the fields and the file the middleware
		// already parsed.
		if gotName != "widget" || gotFile != "hello" {
			t.Errorf("handler saw name=%q file=%q, want widget/hello", gotName, gotFile)
		}
	})

	t.Run("no token", func(t *testing.T) {
		if got := post("").Code; got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})

	t.Run("forged token", func(t *testing.T) {
		if got := post("not-the-token").Code; got != http.StatusForbidden {
			t.Errorf("status = %d, want 403", got)
		}
	})
}

// Parts larger than the memory budget spill to temporary files. net/http only
// removes those for the request the server created, and the middleware chain
// hands the CSRF layer a copy (SessionLoad calls WithContext), so the
// middleware has to clean up what it parsed itself.
func TestCSRFRemovesTheMultipartFilesItParsed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	old := csrfMultipartMemory
	csrfMultipartMemory = 1 // force every file part onto disk
	t.Cleanup(func() { csrfMultipartMemory = old })

	mux, _ := csrfApp(t)
	var spilled bool
	mux.Post("/upload", func(w http.ResponseWriter, r *http.Request) {
		entries, _ := os.ReadDir(tmp)
		spilled = len(entries) > 0
		w.WriteHeader(http.StatusOK)
	})
	token, cookies := get(t, mux)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf_token", token)
	fw, _ := mw.CreateFormFile("file", "big.bin")
	_, _ = fw.Write(bytes.Repeat([]byte("x"), 64<<10))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Host = "example.test"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !spilled {
		t.Fatal("the file part did not spill to disk, so this test proves nothing")
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("%d temporary multipart file(s) left behind after the request", len(entries))
	}
}

// multipartUpload builds a multipart POST to /upload with a 64 KiB file part.
func multipartUpload(t *testing.T, token string, cookies []*http.Cookie) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if token != "" {
		_ = mw.WriteField("csrf_token", token)
	}
	fw, _ := mw.CreateFormFile("file", "big.bin")
	_, _ = fw.Write(bytes.Repeat([]byte("x"), 64<<10))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Host = "example.test"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

// A refused request must clean up too: the 403 path returns before the
// handler runs.
func TestCSRFRemovesMultipartFilesWhenItRefuses(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	old := csrfMultipartMemory
	csrfMultipartMemory = 1
	t.Cleanup(func() { csrfMultipartMemory = old })

	mux, _ := csrfApp(t)
	mux.Post("/upload", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	_, cookies := get(t, mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, multipartUpload(t, "forged", cookies))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("%d temporary multipart file(s) left behind after a refused request", len(entries))
	}
}

// A body over the size cap is a 413, as it is when Content-Length announces
// it, not a CSRF failure. A chunked body only hits the cap while the form is
// being parsed.
func TestCSRFAnswers413WhenTheFormIsTooLarge(t *testing.T) {
	mux, _ := csrfApp(t)
	mux.Post("/upload", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	token, cookies := get(t, mux)

	for _, kind := range []string{"multipart", "urlencoded"} {
		t.Run(kind, func(t *testing.T) {
			var req *http.Request
			if kind == "multipart" {
				req = multipartUpload(t, token, cookies)
			} else {
				form := url.Values{"csrf_token": {token}, "blob": {strings.Repeat("x", 64<<10)}}
				req = httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(form.Encode()))
				req.Host = "example.test"
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				for _, c := range cookies {
					req.AddCookie(c)
				}
			}
			req.ContentLength = -1 // chunked: the size is only known while reading
			rec := httptest.NewRecorder()
			req.Body = http.MaxBytesReader(rec, req.Body, 1<<10)
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("status = %d, want 413", rec.Code)
			}
		})
	}
}

// A form something earlier in the chain parsed belongs to that layer; the
// CSRF middleware must not remove its files.
func TestCSRFLeavesAFormItDidNotParse(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	old := csrfMultipartMemory
	csrfMultipartMemory = 1
	t.Cleanup(func() { csrfMultipartMemory = old })

	mux, _ := csrfApp(t)
	mux.Post("/upload", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	token, cookies := get(t, mux)

	req := multipartUpload(t, token, cookies)
	if err := req.ParseMultipartForm(1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = req.MultipartForm.RemoveAll() })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) == 0 {
		t.Error("the middleware removed temporary files of a form it did not parse")
	}
}

// A path is exempt as the router reads it: a same-origin POST with no token
// that the router sends to a protected route is refused, however its path
// is written. CrossOriginProtection stops a cross-origin one first; this is
// the layer behind it.
func TestCSRFExemptionFollowsTheRoute(t *testing.T) {
	g := &Tjo{
		HTTP:   &HTTPService{Router: chi.NewRouter(), Session: scs.New()},
		Config: &config.Config{},
	}
	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}
	g.ExemptCSRF("/webhooks/stripe")
	var reached string
	exempt := func(w http.ResponseWriter, _ *http.Request) { reached = "exempt" }
	protected := func(w http.ResponseWriter, _ *http.Request) { reached = "protected" }
	mux.Post("/api/*", exempt)
	mux.Post("/webhooks/stripe", exempt)
	mux.Post("/{page}", protected)
	mux.Post("/{page}/*", protected)

	post := func(target string) int {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Fatalf("%q: %v", target, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.URL, req.RequestURI, req.Host = u, target, "example.test"
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		reached = ""
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, target := range []string{"/api/x", "/webhooks/stripe"} {
		if code := post(target); code != http.StatusOK || reached != "exempt" {
			t.Errorf("POST %s with no token: %d, reached %q; want the exempt route", target, code, reached)
		}
	}
	for _, target := range []string{"/%61pi/x", "/webhooks/%73tripe", "/%77ebhooks/stripe", "/other/x"} {
		if code := post(target); code != http.StatusForbidden || reached != "" {
			t.Errorf("POST %s with no token: %d, reached %q; want 403", target, code, reached)
		}
	}
}

// A router that cleans paths routes /api/../settings to /settings, so the
// /api/ exemption must not cover a path with a dot segment.
func TestCSRFExemptionRefusesDotSegments(t *testing.T) {
	g := &Tjo{
		HTTP:   &HTTPService{Router: chi.NewRouter(), Session: scs.New()},
		Config: &config.Config{},
	}
	mux, err := g.routes()
	if err != nil {
		t.Fatal(err)
	}
	mux.Use(middleware.CleanPath)
	var reached string
	mux.Post("/api/*", func(w http.ResponseWriter, _ *http.Request) { reached = "exempt" })
	mux.Post("/{page}", func(w http.ResponseWriter, _ *http.Request) { reached = "protected" })
	mux.Post("/{page}/*", func(w http.ResponseWriter, _ *http.Request) { reached = "protected" })

	post := func(target string) int {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Fatalf("%q: %v", target, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.URL, req.RequestURI, req.Host = u, target, "example.test"
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		reached = ""
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, target := range []string{"/api/x", "/api/v1..v2"} {
		if code := post(target); code != http.StatusOK || reached != "exempt" {
			t.Errorf("POST %s with no token: %d, reached %q; want the exempt route", target, code, reached)
		}
	}
	for _, target := range []string{"/api/../settings", "/api/%2e%2e/settings", "/api/./../settings", "/api/.."} {
		if code := post(target); code != http.StatusForbidden || reached != "" {
			t.Errorf("POST %s with no token: %d, reached %q; want 403", target, code, reached)
		}
	}
}

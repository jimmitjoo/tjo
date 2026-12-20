package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
)

// TestAPIStarterRoutesAuthAndCORS scaffolds a real api starter application
// against this checkout of the framework and verifies through the application's
// real routes() router that /api/v1/* is mounted, login authenticates against
// the users table via auth.Authenticate (rejecting bad credentials, unknown
// emails, inactive accounts and 2FA accounts, and returning 503 when users does
// not exist), JWT_SECRET fails closed below 32 bytes with HS256 pinning, and
// CORS obeys CORS_ALLOWED_ORIGINS without reflecting untrusted origins (#309).
func TestAPIStarterRoutesAuthAndCORS(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}

	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	rootGoSum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	rootGoMod, err := os.ReadFile(filepath.Join(framework, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	appDir := filepath.Join(work, "apidemo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "apidemo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=apidemo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	gomod := strings.Replace(string(rootGoMod), "module github.com/jimmitjoo/tjo", "module apidemo", 1) +
		"\nrequire github.com/jimmitjoo/tjo v0.0.0\n" +
		"replace github.com/jimmitjoo/tjo => " + framework + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.sum"), rootGoSum, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", "sqlite")
	origAppURL := appUrl
	appUrl = "apidemo"
	t.Cleanup(func() { appUrl = origAppURL })

	t.Chdir(appDir)
	updateSource()
	if err := applyStarterTemplate("api", "apidemo"); err != nil {
		t.Fatalf("applyStarterTemplate(api): %v", err)
	}

	// Verify .env received JWT_SECRET= and CORS_ALLOWED_ORIGINS= (both empty by default).
	envAfter, err := os.ReadFile(filepath.Join(appDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envAfter), "\nJWT_SECRET=\n") && !strings.HasSuffix(string(envAfter), "\nJWT_SECRET=") {
		t.Errorf(".env should declare an empty JWT_SECRET= default, got:\n%s", envAfter)
	}
	if !strings.Contains(string(envAfter), "\nCORS_ALLOWED_ORIGINS=\n") && !strings.HasSuffix(string(envAfter), "\nCORS_ALLOWED_ORIGINS=") {
		t.Errorf(".env should declare an empty CORS_ALLOWED_ORIGINS= default, got:\n%s", envAfter)
	}

	// Drop a regression test inside the scaffolded app that drives a.routes()
	// end-to-end with a real SQLite database.
	if err := os.WriteFile(filepath.Join(appDir, "api_security_regression_test.go"), []byte(apiStarterRegressionTest), 0o644); err != nil {
		t.Fatal(err)
	}

	runGo := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = appDir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	runGo("build", "./...")
	runGo("vet", "./...")
	runGo("test", goTestTimeout(t), "-race", "-v", "./...")

	// `go run . openapi` must emit clean OpenAPI 3.1 JSON on stdout without
	// exposing /openapi.json over HTTP, and `tjo make ts` must convert it
	// cleanly (#399).
	openapiCmd := exec.Command("go", "run", ".", "openapi")
	openapiCmd.Dir = appDir
	openapiCmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	var openapiStderr bytes.Buffer
	openapiCmd.Stderr = &openapiStderr
	openapiBytes, err := openapiCmd.Output()
	if err != nil {
		t.Fatalf("go run . openapi failed: %v\nstderr:\n%s", err, openapiStderr.String())
	}
	if !strings.Contains(string(openapiBytes), `"/api/v1/resources"`) {
		t.Fatalf("go run . openapi missing /api/v1/resources:\n%s", string(openapiBytes))
	}
	specFile := filepath.Join(appDir, "openapi.json")
	if err := os.WriteFile(specFile, openapiBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tsOut := filepath.Join(appDir, "web", "src", "api.d.ts")
	if err := runMakeTS([]string{"-o", tsOut, specFile}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runMakeTS on api starter openapi.json failed: %v", err)
	}
	tsBytes, err := os.ReadFile(tsOut)
	if err != nil {
		t.Fatalf("read generated api.d.ts: %v", err)
	}
	for _, want := range []string{`export interface Resource`, `export interface Paths`, `"GET /api/v1/resources"`, `"POST /api/v1/auth/login"`, `"DELETE /api/v1/resources/{id}"`, `export type Problem`} {
		if !strings.Contains(string(tsBytes), want) {
			t.Errorf("api starter api.d.ts missing %q:\n%s", want, string(tsBytes))
		}
	}

	// Running tjo make auth on top of the api starter must succeed cleanly so
	// users can follow the 503 guidance and get the users table + auth routes.
	origCfg := cfg
	cfg = &core.CLIConfig{
		RootPath: appDir,
		DBType:   "sqlite",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: filepath.Join(t.TempDir(), "authcheck.db")},
		},
	}
	t.Cleanup(func() { cfg = origCfg })

	if err := doAuth(); err != nil {
		t.Fatalf("doAuth on api starter failed: %v", err)
	}
	// totp-handlers.go imports github.com/pquerna/otp which is not in the root
	// go.sum; remove it and its generated test, and replace it with no-op stubs
	// so the full binary (including the injected routes.go) compiles offline
	// under GOPROXY=off.
	_ = os.Remove(filepath.Join(appDir, "handlers/totp-handlers.go"))
	_ = os.Remove(filepath.Join(appDir, "handlers/totp_test.go"))
	totpStub := `package handlers

import "net/http"

func (h *Handlers) UserSecurity(w http.ResponseWriter, r *http.Request)         {}
func (h *Handlers) TwoFactorChallenge(w http.ResponseWriter, r *http.Request)   {}
func (h *Handlers) TwoFactorVerify(w http.ResponseWriter, r *http.Request)      {}
func (h *Handlers) TwoFactorSetup(w http.ResponseWriter, r *http.Request)       {}
func (h *Handlers) TwoFactorVerifySetup(w http.ResponseWriter, r *http.Request) {}
func (h *Handlers) TwoFactorDisable(w http.ResponseWriter, r *http.Request)     {}
func (h *Handlers) TwoFactorDisablePost(w http.ResponseWriter, r *http.Request) {}
`
	if err := os.WriteFile(filepath.Join(appDir, "handlers/totp-stub.go"), []byte(totpStub), 0o644); err != nil {
		t.Fatal(err)
	}

	runGo("build", "./...")
	runGo("vet", "./...")
	runGo("test", goTestTimeout(t), "-race", ".")
}

const apiStarterRegressionTest = `package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jimmitjoo/tjo/auth"
)

const testJWTSecret = "0123456789abcdef0123456789abcdef"

func newTestApp(t *testing.T, jwtSecret, corsOrigins string, createUsers bool) *application {
	t.Helper()
	t.Setenv("DATABASE_TYPE", "sqlite")
	t.Setenv("DATABASE_NAME", filepath.Join(t.TempDir(), "test.db"))
	t.Setenv("JWT_SECRET", jwtSecret)
	t.Setenv("CORS_ALLOWED_ORIGINS", corsOrigins)

	a := initApplication()
	t.Cleanup(func() {
		if a.App != nil && a.App.Data != nil && a.App.Data.DB.Pool != nil {
			_ = a.App.Data.DB.Pool.Close()
		}
	})

	if createUsers {
		_, err := a.App.Data.DB.Pool.Exec(` + "`" + `
			CREATE TABLE users (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				first_name TEXT NOT NULL DEFAULT '',
				last_name TEXT NOT NULL DEFAULT '',
				user_active INTEGER NOT NULL DEFAULT 0,
				email TEXT NOT NULL UNIQUE,
				password TEXT NOT NULL,
				totp_secret TEXT DEFAULT '',
				totp_enabled INTEGER NOT NULL DEFAULT 0,
				totp_last_step INTEGER NOT NULL DEFAULT 0,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
			);
		` + "`" + `)
		if err != nil {
			t.Fatalf("create users table: %v", err)
		}
	}
	return a
}

func insertUser(t *testing.T, a *application, id int, email, password string, active int, totpEnabled int) {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	_, err = a.App.Data.DB.Pool.Exec(
		` + "`" + `INSERT INTO users (id, first_name, last_name, user_active, email, password, totp_enabled) VALUES (?, 'Test', 'User', ?, ?, ?, ?)` + "`" + `,
		id, active, email, string(hash), totpEnabled,
	)
	if err != nil {
		t.Fatalf("insert user %s: %v", email, err)
	}
}

func TestApplicationRoutesMountAPIAndAuthenticateUsers(t *testing.T) {
	a := newTestApp(t, testJWTSecret, "", true)
	insertUser(t, a, 7, "alice@example.com", "correct-horse-battery-staple", 1, 0)
	insertUser(t, a, 8, "inactive@example.com", "correct-horse-battery-staple", 0, 0)
	insertUser(t, a, 9, "twofa@example.com", "correct-horse-battery-staple", 1, 1)

	router := a.App.HTTP.Router

	// Rejected login cases must all return 401 and no token.
	rejected := []struct {
		name string
		body string
	}{
		{"wrong password", ` + "`" + `{"email":"alice@example.com","password":"wrong-password"}` + "`" + `},
		{"unknown email", ` + "`" + `{"email":"nobody@example.com","password":"correct-horse-battery-staple"}` + "`" + `},
		{"inactive account", ` + "`" + `{"email":"inactive@example.com","password":"correct-horse-battery-staple"}` + "`" + `},
		{"2fa enabled account", ` + "`" + `{"email":"twofa@example.com","password":"correct-horse-battery-staple"}` + "`" + `},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got status %d, want 401; body: %s", rec.Code, rec.Body.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err == nil {
				if tok, ok := payload["token"]; ok && tok != "" {
					t.Fatalf("expected no token on 401, got %v", tok)
				}
			}
		})
	}

	// Valid credentials receive 200 and a JWT carrying user_id=7 (not hardcoded 1).
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(` + "`" + `{"email":"alice@example.com","password":"correct-horse-battery-staple"}` + "`" + `))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid login got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	var loginResp struct {
		Token     string ` + "`" + `json:"token"` + "`" + `
		ExpiresAt int64  ` + "`" + `json:"expires_at"` + "`" + `
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	if loginResp.Token == "" {
		t.Fatal("expected non-empty token")
	}

	parsed, err := jwt.Parse(loginResp.Token, func(tok *jwt.Token) (any, error) {
		return []byte(testJWTSecret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil || !parsed.Valid {
		t.Fatalf("token did not verify with HS256 and JWT_SECRET: %v", err)
	}
	mapClaims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatalf("unexpected claims type %T", parsed.Claims)
	}
	if gotID := int(mapClaims["user_id"].(float64)); gotID != 7 {
		t.Fatalf("token user_id = %d, want 7", gotID)
	}

	// The issued token grants access to protected routes and token refresh.
	resReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
	resReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	resRec := httptest.NewRecorder()
	router.ServeHTTP(resRec, resReq)
	if resRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/resources with valid token got %d, want 200; body: %s", resRec.Code, resRec.Body.String())
	}

	refReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	refReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	refRec := httptest.NewRecorder()
	router.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/refresh with valid token got %d, want 200; body: %s", refRec.Code, refRec.Body.String())
	}

	// Disabling the user blocks refresh.
	if _, err := a.App.Data.DB.Pool.Exec(` + "`" + `UPDATE users SET user_active = 0 WHERE id = 7` + "`" + `); err != nil {
		t.Fatal(err)
	}
	refReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	refReq2.Header.Set("Authorization", "Bearer "+loginResp.Token)
	refRec2 := httptest.NewRecorder()
	router.ServeHTTP(refRec2, refReq2)
	if refRec2.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/auth/refresh after deactivation got %d, want 401; body: %s", refRec2.Code, refRec2.Body.String())
	}

	// Token signed with the old public fallback secret is refused.
	forged := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id": 7,
		"email":   "alice@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	})
	forgedStr, err := forged.SignedString([]byte("your-secret-key-change-in-production"))
	if err != nil {
		t.Fatal(err)
	}
	forgedReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
	forgedReq.Header.Set("Authorization", "Bearer "+forgedStr)
	forgedRec := httptest.NewRecorder()
	router.ServeHTTP(forgedRec, forgedReq)
	if forgedRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged fallback-secret token got %d, want 401", forgedRec.Code)
	}

	// Non-HS256 token (HS384 signed with the real secret) is refused because HS256 is pinned.
	wrongAlg := jwt.NewWithClaims(jwt.SigningMethodHS384, jwt.MapClaims{
		"user_id": 7,
		"email":   "alice@example.com",
		"exp":     time.Now().Add(time.Hour).Unix(),
	})
	wrongAlgStr, err := wrongAlg.SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	wrongAlgReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
	wrongAlgReq.Header.Set("Authorization", "Bearer "+wrongAlgStr)
	wrongAlgRec := httptest.NewRecorder()
	router.ServeHTTP(wrongAlgRec, wrongAlgReq)
	if wrongAlgRec.Code != http.StatusUnauthorized {
		t.Fatalf("HS384 token got %d, want 401", wrongAlgRec.Code)
	}
}

func TestAPIWithoutUsersTableReturns503(t *testing.T) {
	a := newTestApp(t, testJWTSecret, "", false)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(` + "`" + `{"email":"alice@example.com","password":"secret"}` + "`" + `))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.App.HTTP.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("login without users table got %d, want 503; body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "tjo make auth") {
		t.Fatalf("503 body should mention tjo make auth, got: %s", rec.Body.String())
	}
}

func TestAPIWithoutValidJWTSecretFailsClosedWith503(t *testing.T) {
	for _, secret := range []string{"", "too-short-secret"} {
		name := "unset"
		if secret != "" {
			name = "short"
		}
		t.Run(name, func(t *testing.T) {
			a := newTestApp(t, secret, "", true)
			insertUser(t, a, 7, "alice@example.com", "correct-horse-battery-staple", 1, 0)

			loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(` + "`" + `{"email":"alice@example.com","password":"correct-horse-battery-staple"}` + "`" + `))
			loginReq.Header.Set("Content-Type", "application/json")
			loginRec := httptest.NewRecorder()
			a.App.HTTP.Router.ServeHTTP(loginRec, loginReq)
			if loginRec.Code != http.StatusServiceUnavailable {
				t.Fatalf("login with %s JWT_SECRET got %d, want 503; body: %s", name, loginRec.Code, loginRec.Body.String())
			}

			// A token signed with the old public fallback secret must not get 200.
			forged := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
				"user_id": 1,
				"email":   "attacker@example.com",
				"exp":     time.Now().Add(time.Hour).Unix(),
			})
			forgedStr, err := forged.SignedString([]byte("your-secret-key-change-in-production"))
			if err != nil {
				t.Fatal(err)
			}
			resReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
			resReq.Header.Set("Authorization", "Bearer "+forgedStr)
			resRec := httptest.NewRecorder()
			a.App.HTTP.Router.ServeHTTP(resRec, resReq)
			if resRec.Code != http.StatusServiceUnavailable {
				t.Fatalf("protected route with %s JWT_SECRET and forged token got %d, want 503; body: %s", name, resRec.Code, resRec.Body.String())
			}
		})
	}
}

func TestAPICORSRespectsAllowedOriginsAndNeverReflectsEvilOrigin(t *testing.T) {
	t.Run("unset denies cross-origin", func(t *testing.T) {
		a := newTestApp(t, testJWTSecret, "", false)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		a.App.HTTP.Router.ServeHTTP(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want empty", got)
		}
		if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "Origin") {
			t.Fatalf("expected Vary: Origin header, got %v", rec.Header().Values("Vary"))
		}
	})

	t.Run("wildcard sends literal star without reflecting", func(t *testing.T) {
		a := newTestApp(t, testJWTSecret, "*", false)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		a.App.HTTP.Router.ServeHTTP(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want literal *", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want empty with wildcard", got)
		}
		if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "Origin") {
			t.Fatalf("expected Vary: Origin header, got %v", rec.Header().Values("Vary"))
		}
	})

	t.Run("explicit allowlist allows listed origin and blocks evil", func(t *testing.T) {
		a := newTestApp(t, testJWTSecret, "https://app.example, https://other.example", false)

		allowedReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
		allowedReq.Header.Set("Origin", "https://app.example")
		allowedRec := httptest.NewRecorder()
		a.App.HTTP.Router.ServeHTTP(allowedRec, allowedReq)
		if got := allowedRec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
			t.Fatalf("allowed origin ACAO = %q, want https://app.example", got)
		}
		if !strings.Contains(strings.Join(allowedRec.Header().Values("Vary"), ","), "Origin") {
			t.Fatalf("expected Vary: Origin header, got %v", allowedRec.Header().Values("Vary"))
		}

		evilReq := httptest.NewRequest(http.MethodGet, "/api/v1/resources", nil)
		evilReq.Header.Set("Origin", "https://evil.example")
		evilRec := httptest.NewRecorder()
		a.App.HTTP.Router.ServeHTTP(evilRec, evilReq)
		if got := evilRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("evil origin ACAO = %q, want empty", got)
		}
	})
}
`

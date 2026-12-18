package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
)

// TestMakeAuthPostResetPassword scaffolds a real app with `tjo make auth`
// against this checkout of the framework and exercises PostResetPassword
// through the router's SessionLoad + CSRF middleware chain:
//   - mismatched password / verify_password redirects back to
//     /reset-password?token=<escaped> with a password-mismatch error and does
//     NOT consume the reset token (#246);
//   - a subsequent submission with matching passwords and the same token
//     updates the password hash and redirects to /login.
func TestMakeAuthPostResetPassword(t *testing.T) {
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
	goDirective := "go 1.26.0"
	for _, line := range strings.Split(string(rootGoMod), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "go ") {
			goDirective = strings.TrimSpace(line)
			break
		}
	}

	work := t.TempDir()
	appDir := filepath.Join(work, "authdemo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatalf("read env.txt: %v", err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "authdemo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=authdemo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	gomod := "module authdemo\n\n" + goDirective + "\n\n" +
		"require (\n" +
		"\tgithub.com/alexedwards/scs/v2 v2.9.0\n" +
		"\tgithub.com/go-chi/chi/v5 v5.3.1\n" +
		"\tgithub.com/jimmitjoo/tjo v0.0.0\n" +
		"\tgithub.com/joho/godotenv v1.5.1\n" +
		"\tgolang.org/x/crypto v0.60.0\n" +
		"\tgolang.org/x/text v0.36.0\n" +
		"\tmodernc.org/sqlite v1.56.0\n" +
		")\n\n" +
		"replace github.com/jimmitjoo/tjo => " + framework + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.sum"), rootGoSum, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", "sqlite")
	origAppURL := appUrl
	appUrl = "authdemo"
	t.Cleanup(func() { appUrl = origAppURL })

	origCfg := cfg
	cfg = &core.CLIConfig{
		RootPath: appDir,
		DBType:   "sqlite",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: "authdemo"},
		},
	}
	t.Cleanup(func() { cfg = origCfg })

	t.Chdir(appDir)
	updateSource()
	if err := doAuth(); err != nil {
		t.Fatalf("doAuth: %v", err)
	}
	// totp-handlers.go imports github.com/pquerna/otp which is not in the root
	// go.sum; remove it so this test compiles completely offline (GOPROXY=off).
	_ = os.Remove(filepath.Join(appDir, "handlers/totp-handlers.go"))

	testSrc := `package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"authdemo/data"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/logging"
	"golang.org/x/text/language"
	_ "modernc.org/sqlite"
)

func TestPostResetPasswordMismatchKeepsTokenAndMatchingSucceeds(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reset.db")
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)

	if _, err := sqlDB.Exec(` + "`" + `
		CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			first_name TEXT NOT NULL,
			last_name TEXT NOT NULL,
			email TEXT NOT NULL UNIQUE,
			password TEXT NOT NULL,
			user_active INTEGER NOT NULL DEFAULT 1,
			totp_secret TEXT NOT NULL DEFAULT '',
			totp_enabled INTEGER NOT NULL DEFAULT 0,
			totp_last_step INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);` + "`" + `); err != nil {
		t.Fatal(err)
	}

	models, err := data.New(data.NewDB(sqlDB, "sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := models.Users.Create(context.Background(), data.User{
		FirstName: "Ada",
		LastName:  "Lovelace",
		Email:     "ada@example.com",
		Password:  "InitialPass123!",
		Active:    1,
	})
	if err != nil {
		t.Fatal(err)
	}

	session := scs.New()
	app := &tjo.Tjo{
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite"},
		},
		Data: &tjo.DataService{
			DB: tjo.Database{Pool: sqlDB},
		},
		HTTP: &tjo.HTTPService{
			Session: session,
		},
		Logging: &tjo.LoggingService{
			Logger: logging.NewDefault(),
		},
	}
	h := &Handlers{App: app, Models: models}

	cat := i18n.NewWithFramework(language.English)

	mux := chi.NewRouter()
	mux.Use(session.LoadAndSave)
	mux.Use(cat.Middleware)
	mux.Use(app.CSRF)
	mux.Get("/csrf", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(tjo.CSRFToken(session, r)))
	})
	mux.Get("/session-flash", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("error=" + session.PopString(r.Context(), "error") + "|flash=" + session.PopString(r.Context(), "flash")))
	})
	mux.Post("/reset-password", h.PostResetPassword)

	rt, err := auth.NewResetToken(strconv.Itoa(created.ID), auth.PurposePasswordReset, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ResetTokens().Save(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
	tok := rt.PlainText

	getReq := httptest.NewRequest(http.MethodGet, "/csrf", nil)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	csrfTok := getRec.Body.String()
	cookies := getRec.Result().Cookies()

	postReset := func(token, pass, verify string) (*httptest.ResponseRecorder, string) {
		form := url.Values{
			"csrf_token":      {csrfTok},
			"token":           {token},
			"password":        {pass},
			"verify_password": {verify},
		}
		req := httptest.NewRequest(http.MethodPost, "/reset-password", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if nextCookies := rec.Result().Cookies(); len(nextCookies) > 0 {
			cookies = nextCookies
		}
		fReq := httptest.NewRequest(http.MethodGet, "/session-flash", nil)
		for _, c := range cookies {
			fReq.AddCookie(c)
		}
		fRec := httptest.NewRecorder()
		mux.ServeHTTP(fRec, fReq)
		return rec, fRec.Body.String()
	}

	// 1. Mismatch must redirect back to /reset-password?token=<escaped> with
	// a password-mismatch error and must NOT consume the token.
	rec1, flash1 := postReset(tok, "NewStrongPass123!", "DifferentPass123!")
	if rec1.Code != http.StatusSeeOther {
		t.Fatalf("mismatch status = %d, want 303", rec1.Code)
	}
	wantLoc := "/reset-password?token=" + url.QueryEscape(tok)
	if gotLoc := rec1.Header().Get("Location"); gotLoc != wantLoc {
		t.Fatalf("mismatch Location = %q, want %q", gotLoc, wantLoc)
	}
	if !strings.Contains(flash1, "do not match") {
		t.Fatalf("mismatch session error = %q, want password mismatch message", flash1)
	}

	// 2. Submitting the SAME token with matching passwords must succeed.
	rec2, flash2 := postReset(tok, "NewStrongPass123!", "NewStrongPass123!")
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("matching status = %d, want 303", rec2.Code)
	}
	if gotLoc := rec2.Header().Get("Location"); gotLoc != "/login" {
		t.Fatalf("matching Location = %q, want /login (flash=%q)", gotLoc, flash2)
	}
	if !strings.Contains(flash2, "flash=Password reset") {
		t.Fatalf("matching session flash = %q, want Password reset", flash2)
	}
	var newHash string
	if err := sqlDB.QueryRow("SELECT password FROM users WHERE id = ?", created.ID).Scan(&newHash); err != nil {
		t.Fatal(err)
	}
	if err := auth.VerifyPassword([]byte(newHash), "NewStrongPass123!"); err != nil {
		t.Fatalf("VerifyPassword(new) failed: %v", err)
	}
}
`
	if err := os.WriteFile(filepath.Join(appDir, "handlers/reset_password_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	cmd := exec.Command("go", "test", "-race", "-count=1", "-v", "./handlers")
	cmd.Dir = appDir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated auth handler test failed: %v\n%s", err, out)
	}
}

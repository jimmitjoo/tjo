package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jimmitjoo/tjo/core"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/render"
)

// Template .go.txt files are never compiled: they are embedded data, so neither
// `go build` nor `go vet` nor CI ever looks at them. Both defects in issue #14
// -- a middleware that never called next.ServeHTTP, and an unguarded
// strings.Split index that panicked on any malformed cookie -- shipped that way.
// These tests are the only thing standing between a broken template and a
// scaffolded project that does not work.

func goTemplateFiles(t *testing.T) []string {
	t.Helper()

	var files []string
	err := fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".go.txt") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no .go.txt templates found; this test is not checking anything")
	}
	return files
}

// placeholderPattern matches the $FOO$ markers the scaffolder substitutes.
var placeholderPattern = regexp.MustCompile(`\$[A-Z_]+\$`)

// substitutePlaceholders fills in every marker so the result is parseable Go.
// $APPURL$ appears in import paths and needs a path; the rest stand in for
// identifiers, and an identifier is also valid inside the string literals and
// comments some of them land in.
func substitutePlaceholders(src string) string {
	src = strings.ReplaceAll(src, "$APPURL$", "example.com/app")
	return placeholderPattern.ReplaceAllString(src, "Placeholder")
}

func TestGoTemplatesParse(t *testing.T) {
	for _, file := range goTemplateFiles(t) {
		t.Run(path.Base(file), func(t *testing.T) {
			data, err := templateFS.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			src := substitutePlaceholders(string(data))
			if _, err := parser.ParseFile(token.NewFileSet(), file, src, parser.AllErrors); err != nil {
				t.Errorf("template does not parse as Go: %v", err)
			}
		})
	}
}

func TestMiddlewareTemplatesCallNext(t *testing.T) {
	for _, file := range goTemplateFiles(t) {
		if !strings.Contains(file, "/middleware/") {
			continue
		}

		t.Run(path.Base(file), func(t *testing.T) {
			data, err := templateFS.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			src := string(data)
			if !strings.Contains(src, "next http.Handler") {
				t.Skip("not a wrapping middleware")
			}

			if !strings.Contains(src, "next.ServeHTTP") {
				t.Error("wrapping middleware never calls next.ServeHTTP; every route behind it returns an empty response")
			}
		})
	}
}

// TestLoginTemplatesRotateTheSession guards against session fixation in
// generated code. Logout renewed the session token; login did not, so an
// attacker who fixed a session ID on the victim's browser beforehand still
// held a valid authenticated session afterwards. Both places where
// authentication completes -- the plain login and the 2FA verification --
// must rotate before writing userID.
func TestLoginTemplatesRotateTheSession(t *testing.T) {
	files := map[string]string{
		"auth-handlers.go.txt": "templates/handlers/auth-handlers.go.txt",
		"totp-handlers.go.txt": "templates/handlers/totp-handlers.go.txt",
	}

	for name, path := range files {
		t.Run(name, func(t *testing.T) {
			data, err := templateFS.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src := string(data)

			idx := strings.Index(src, `Session.Put(r.Context(), "userID"`)
			if idx < 0 {
				t.Skip("this template does not establish a session")
			}

			// Look back a short way for the renewal that must precede it.
			start := idx - 600
			if start < 0 {
				start = 0
			}

			if !strings.Contains(src[start:idx], "RenewToken") {
				t.Error("userID is written without renewing the session token first; " +
					"a fixed session ID would survive login")
			}
		})
	}
}

// TestGeneratedGoModMatchesFramework guards the scaffolded go.mod against the
// drift that shipped two releases. The pin sat at v0.5.4 -- a tag published
// before the gemquick to tjo rename, so its go.mod declares a different module
// path and every generated project failed `go mod tidy` with:
//
//	module declares its path as: github.com/jimmitjoo/gemquick
//	but was required as: github.com/jimmitjoo/tjo
//
// It stayed there because `make release` used GNU sed syntax that fails on
// macOS, so the rewrite silently never ran. The real guard is the CI job that
// scaffolds and builds (#29); this catches the cheap half without a network.
func TestGeneratedGoModMatchesFramework(t *testing.T) {
	data, err := templateFS.ReadFile("templates/go.mod.txt")
	if err != nil {
		t.Fatal(err)
	}
	tmpl := string(data)

	t.Run("go directive matches the framework", func(t *testing.T) {
		root, err := os.ReadFile("../../go.mod")
		if err != nil {
			t.Fatal(err)
		}

		want := goDirective(string(root))
		got := goDirective(tmpl)

		if want == "" {
			t.Fatal("could not read the framework's go directive")
		}
		if got != want {
			t.Errorf("template targets go %s, framework requires go %s", got, want)
		}
	})

	t.Run("does not pin a version that cannot resolve", func(t *testing.T) {
		// v0.5.4 and earlier declare module github.com/jimmitjoo/gemquick.
		// v0.6.0 and v0.6.1 require their submodules at 000000000000
		// placeholders that consumers cannot resolve. See #25 and #26.
		unresolvable := []string{"v0.5.4", "v0.6.0", "v0.6.1"}

		for _, bad := range unresolvable {
			if strings.Contains(tmpl, "github.com/jimmitjoo/tjo "+bad) {
				t.Errorf("template pins %s, which no consumer can resolve", bad)
			}
		}
	})
}

// goDirective extracts the version from a go.mod's `go` line.
func goDirective(mod string) string {
	for _, line := range strings.Split(mod, "\n") {
		if strings.HasPrefix(line, "go ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "go "))
		}
	}
	return ""
}

// Every string a generated application shows a user is a key, not English.
//
// Grep is the test, as #83 asked for. A flash message written as a literal
// compiles perfectly and is invisible until somebody reads the application in
// a language it was not written in.
func TestGeneratedAuthHandlersContainNoEnglishMessages(t *testing.T) {
	// The literals that used to be here, and the ones most likely to come back.
	banned := []string{
		"These credentials do not match",
		"Your account is not active",
		"You have been registered",
		"has been activated",
		"a reset link is on its way",
		"Password reset. You can now log in",
		"Invalid verification code",
		"Invalid recovery code",
		"Setup session expired",
		"Two-factor authentication has been",
	}

	for _, name := range []string{
		"templates/handlers/auth-handlers.go.txt",
		"templates/handlers/totp-handlers.go.txt",
	} {
		content, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, phrase := range banned {
			if bytes.Contains(content, []byte(phrase)) {
				t.Errorf("%s contains the literal %q -- it should be a translation key", name, phrase)
			}
		}
		if !bytes.Contains(content, []byte("i18n.From(")) {
			t.Errorf("%s does not translate anything", name)
		}
	}
}

// The login view is what #83's definition of done is measured on, so its
// labels are keys rather than words.
func TestTheLoginViewIsTranslatable(t *testing.T) {
	content, err := templateFS.ReadFile("templates/views/login.html")
	if err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"login.title", "login.email", "login.password", "login.submit"} {
		if !bytes.Contains(content, []byte(key)) {
			t.Errorf("login.html does not use %q", key)
		}
	}
	// The English that used to be in it.
	for _, english := range []string{">Sign in<", ">Email address<", ">Password<"} {
		if bytes.Contains(content, []byte(english)) {
			t.Errorf("login.html still contains the literal %q", english)
		}
	}
}

// TestGeneratedHandlersAnswer500OnRenderError verifies that every generated
// handler calling Render.Page responds with an HTTP 500 error (via Error500
// or http.Error) when rendering fails, instead of logging and returning an
// empty 200. See issue #122.
func TestGeneratedHandlersAnswer500OnRenderError(t *testing.T) {
	hasErrorResponse := func(block *ast.BlockStmt) bool {
		found := false
		ast.Inspect(block, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name == "Error500" {
				found = true
				return false
			}
			return true
		})
		return found
	}

	callsRenderPage := func(node ast.Node) bool {
		found := false
		ast.Inspect(node, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Page" {
				return true
			}
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "Render" {
				found = true
				return false
			}
			return true
		})
		return found
	}

	checked := 0
	for _, file := range goTemplateFiles(t) {
		data, err := templateFS.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("Render.Page(")) {
			continue
		}

		src := substitutePlaceholders(string(data))
		// Starter templates also use ${APP_NAME}.
		src = strings.ReplaceAll(src, "${APP_NAME}", "example.com/app")

		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, src, 0)
		if err != nil {
			t.Fatalf("%s failed to parse: %v", file, err)
		}

		ast.Inspect(parsed, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for i, stmt := range block.List {
				// Case 1: if err := h.App.HTTP.Render.Page(...); err != nil { ... }
				if ifStmt, ok := stmt.(*ast.IfStmt); ok && ifStmt.Init != nil && callsRenderPage(ifStmt.Init) {
					checked++
					if !hasErrorResponse(ifStmt.Body) {
						pos := fset.Position(ifStmt.Pos())
						t.Errorf("%s:%d: Render.Page error branch does not write a 500 response", file, pos.Line)
					}
					continue
				}
				// Case 2: err := h.App.HTTP.Render.Page(...)\n if err != nil { ... }
				if assign, ok := stmt.(*ast.AssignStmt); ok && callsRenderPage(assign) {
					checked++
					if i+1 >= len(block.List) {
						pos := fset.Position(assign.Pos())
						t.Errorf("%s:%d: Render.Page error is not checked", file, pos.Line)
						continue
					}
					ifStmt, ok := block.List[i+1].(*ast.IfStmt)
					if !ok || !hasErrorResponse(ifStmt.Body) {
						pos := fset.Position(assign.Pos())
						t.Errorf("%s:%d: Render.Page error branch does not write a 500 response", file, pos.Line)
					}
				}
			}
			return true
		})
	}

	if checked == 0 {
		t.Fatal("checked 0 Render.Page call sites; test is asserting nothing")
	}
}

// TestBuildTemplatesTargetExistingMainPackage guards Dockerfile, air.toml and
// the deploy Makefile against pointing `go build` at a directory (such as
// ./cmd/web) that the project skeleton does not have. See issue #120.
func TestBuildTemplatesTargetExistingMainPackage(t *testing.T) {
	skeletonDir := filepath.Join(t.TempDir(), "demo")
	if err := extractSkeleton(skeletonDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	extractGoBuildTarget := func(t *testing.T, tmplPath string) string {
		t.Helper()
		raw, err := templateFS.ReadFile(tmplPath)
		if err != nil {
			t.Fatalf("read %s: %v", tmplPath, err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "BINARY_PATH :=") {
				return strings.TrimSpace(strings.TrimPrefix(line, "BINARY_PATH :="))
			}
			if idx := strings.Index(line, "go build "); idx >= 0 {
				cmd := strings.TrimRight(line[idx:], `"`)
				fields := strings.Fields(cmd)
				return fields[len(fields)-1]
			}
		}
		t.Fatalf("no go build target found in %s", tmplPath)
		return ""
	}

	assertMainPackage := func(t *testing.T, tmplPath, relTarget string) {
		t.Helper()
		targetDir := filepath.Join(skeletonDir, filepath.FromSlash(relTarget))
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			t.Errorf("%s builds %q, which does not exist in a generated project: %v", tmplPath, relTarget, err)
			return
		}
		fset := token.NewFileSet()
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(targetDir, e.Name()), nil, parser.PackageClauseOnly)
			if err == nil && f.Name.Name == "main" {
				return
			}
		}
		t.Errorf("%s builds %q, which contains no package main in a generated project", tmplPath, relTarget)
	}

	for _, tmplPath := range []string{
		"templates/docker/Dockerfile.txt",
		"templates/docker/air.toml.txt",
		"templates/deploy/Makefile.txt",
	} {
		t.Run(tmplPath, func(t *testing.T) {
			target := extractGoBuildTarget(t, tmplPath)
			assertMainPackage(t, tmplPath, target)
		})
	}
}

// Generated code queries through the framework's query builder, and nothing
// else (#94). Models used to be generated against upper/db while the docs
// taught the query builder, so a reader of either learned a different
// framework, and every generated model dereferenced a package-global session
// that bootstrap had to treat as fatal.
func TestTemplatesUseOneDataAccessLibrary(t *testing.T) {
	err := fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := templateFS.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("github.com/upper/db")) {
			t.Errorf("%s uses upper/db", p)
		}
		if bytes.Contains(data, []byte("upper.Collection")) {
			t.Errorf("%s uses the upper/db session", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Generated code and skeleton files must log through Logging.Logger, never the
// removed legacy Logging.Info / Logging.Error *log.Logger fields (issue #110).
func TestTemplatesUseSingleStructuredLogger(t *testing.T) {
	legacy := regexp.MustCompile(`Logging\.(Info|Error)\b`)
	checkFS := func(fsys fs.FS, root string) {
		t.Helper()
		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			if m := legacy.Find(data); m != nil {
				t.Errorf("%s still references legacy %s", p, m)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	checkFS(templateFS, "templates")
	checkFS(skeletonFS, "skeleton")
}

// TestNoJetTemplatesOrImportsRemain guards issue #111: all embedded skeleton
// and generated templates must use html/template (.html) without Jet.
func TestNoJetTemplatesOrImportsRemain(t *testing.T) {
	checkFS := func(fsys fs.FS, root string) {
		t.Helper()
		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if strings.HasSuffix(p, ".jet") {
				t.Errorf("%s is a legacy .jet template", p)
			}
			data, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			if bytes.Contains(data, []byte("github.com/CloudyKit/jet")) {
				t.Errorf("%s still imports CloudyKit/jet", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	checkFS(templateFS, "templates")
	checkFS(skeletonFS, "skeleton")
}

// TestUsedKeysExtractsHTMLTemplateI18n verifies that `tjo make locale` finds
// html/template translation calls (`{{ t "key" }}` and `{{ n "key" ... }}`).
func TestUsedKeysExtractsHTMLTemplateI18n(t *testing.T) {
	dir := t.TempDir()
	viewDir := filepath.Join(dir, "views")
	if err := os.MkdirAll(viewDir, 0o755); err != nil {
		t.Fatal(err)
	}
	html := `<h1>{{ t "login.title" }}</h1><p>{{ n "cart.items" .Data.Count "count" .Data.Count }}</p>`
	if err := os.WriteFile(filepath.Join(viewDir, "login.html"), []byte(html), 0o644); err != nil {
		t.Fatal(err)
	}

	keys, err := usedKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"login.title": false, "cart.items": false}
	for _, k := range keys {
		if _, ok := want[k]; ok {
			want[k] = true
		}
	}
	for k, found := range want {
		if !found {
			t.Errorf("usedKeys missed %q from html/template view (got %v)", k, keys)
		}
	}
}

type samplePost struct {
	ID        int
	Title     string
	Slug      string
	Content   string
	CreatedAt time.Time
}

func (p samplePost) Excerpt(limit int) string { return p.Content }

type samplePlan struct {
	ID          string
	Name        string
	Description string
	PriceMonth  int
	Features    []string
}

func (p samplePlan) MonthlyDollars() int { return p.PriceMonth / 100 }

// TestAllEmbeddedHTMLViewsRender renders every skeleton, auth, blog, and saas
// view through render.Render against skeleton/views/layouts/base.html. This
// catches syntax errors, broken block names, and html/template escaping bugs
// (such as data: URLs turning into #ZgotmplZ in 2fa-setup.html).
func TestAllEmbeddedHTMLViewsRender(t *testing.T) {
	baseHTML, err := skeletonFS.ReadFile("skeleton/views/layouts/base.html")
	if err != nil {
		t.Fatal(err)
	}
	homeHTML, err := skeletonFS.ReadFile("skeleton/views/home.html")
	if err != nil {
		t.Fatal(err)
	}

	fsys := fstest.MapFS{
		"layouts/base.html": {Data: baseHTML},
		"home.html":         {Data: homeHTML},
	}

	addFromTemplates := func(src, dst string) {
		t.Helper()
		b, err := templateFS.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		fsys[dst] = &fstest.MapFile{Data: b}
	}

	for _, name := range []string{
		"login.html", "register.html", "forgot.html", "reset-password.html",
		"2fa-setup.html", "2fa-challenge.html", "2fa-disable.html", "2fa-recovery-codes.html",
	} {
		addFromTemplates("templates/views/"+name, name)
	}
	for _, name := range []string{"index.html", "show.html", "new.html", "edit.html"} {
		addFromTemplates("templates/starters/blog/views/posts/"+name, "posts/"+name)
	}
	addFromTemplates("templates/starters/saas/views/billing/plans.html", "billing/plans.html")
	addFromTemplates("templates/starters/saas/views/billing/checkout.html", "billing/checkout.html")
	addFromTemplates("templates/starters/saas/views/billing/invoices.html", "billing/invoices.html")
	addFromTemplates("templates/starters/saas/views/dashboard/index.html", "dashboard/index.html")
	addFromTemplates("templates/starters/shop/views/partials/shop.html", "partials/shop.html")
	for _, name := range []string{"index.html", "products.html", "product.html", "cart.html", "checkout.html", "order.html", "pay.html"} {
		addFromTemplates("templates/starters/shop/views/shop/"+name, "shop/"+name)
	}

	renderer := &render.Render{Views: fsys}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	post := &samplePost{ID: 1, Title: "Hello", Slug: "hello", Content: "Body", CreatedAt: now}

	cases := []struct {
		view        string
		data        any
		wantContain string
	}{
		{"home", nil, "Go build something awesome"},
		{"login", struct {
			SocialProviders []struct{ Name, Label string }
		}{SocialProviders: []struct{ Name, Label string }{{"github", "GitHub"}}}, "/auth/github"},
		{"register", nil, "Sign up for an account"},
		{"forgot", nil, "Forgot your password?"},
		{"reset-password", struct{ Token string }{Token: "tok123"}, `value="tok123"`},
		{"2fa-setup", struct {
			QRCode template.URL
			Secret string
		}{QRCode: template.URL("data:image/png;base64,AAAA"), Secret: "JBSWY3DPEHPK3PXP"}, `src="data:image/png;base64,AAAA"`},
		{"2fa-challenge", nil, "Two-Factor Authentication"},
		{"2fa-disable", nil, "Disable Two-Factor Authentication"},
		{"2fa-recovery-codes", struct{ Codes []string }{Codes: []string{"CODE-1", "CODE-2"}}, "CODE-1"},
		{"posts/index", struct {
			Posts []*samplePost
			Query string
		}{Posts: []*samplePost{post}, Query: "hello"}, "Hello"},
		{"posts/show", struct{ Post *samplePost }{Post: post}, "Hello"},
		{"posts/new", nil, "Create Post"},
		{"posts/edit", struct{ Post *samplePost }{Post: post}, `value="Hello"`},
		{"billing/plans", struct {
			Team                struct{ Slug string }
			Plans               []samplePlan
			CurrentSubscription *struct{ PlanID string }
			IdempotencyKey      string
		}{
			Team:                struct{ Slug string }{Slug: "acme"},
			Plans:               []samplePlan{{ID: "pro", Name: "Pro", Description: "Grow", PriceMonth: 4900, Features: []string{"Unlimited"}}},
			CurrentSubscription: &struct{ PlanID string }{PlanID: "pro"},
			IdempotencyKey:      "idem-123",
		}, "$49"},
		{"billing/checkout", struct {
			Team           struct{ Slug, Name string }
			Plan           samplePlan
			IntentID       string
			ClientSecret   string
			PublishableKey string
		}{
			Team:           struct{ Slug, Name string }{Slug: "acme", Name: "Acme"},
			Plan:           samplePlan{ID: "pro", Name: "Pro", PriceMonth: 4900},
			IntentID:       "pi_test_123",
			ClientSecret:   "pi_test_123_secret_abc",
			PublishableKey: "pk_test_123",
		}, `data-client-secret="pi_test_123_secret_abc"`},
		{"billing/invoices", struct {
			Team     struct{ Slug string }
			Invoices []struct {
				ID          string
				Description string
				Status      string
				Amount      money.Money
			}
		}{
			Team: struct{ Slug string }{Slug: "acme"},
			Invoices: []struct {
				ID          string
				Description string
				Status      string
				Amount      money.Money
			}{{ID: "pi_test_123", Description: "Pro plan", Status: "succeeded", Amount: money.New(4900, "USD")}},
		}, "pi_test_123"},
		{"dashboard/index", struct {
			Teams []struct {
				Slug      string
				Name      string
				CreatedAt time.Time
			}
		}{Teams: []struct {
			Slug      string
			Name      string
			CreatedAt time.Time
		}{{Slug: "acme", Name: "Acme", CreatedAt: now}}}, "Acme"},
	}

	reSubmitControl := regexp.MustCompile(`(?is)<(?:button|input)\b[^>]*\btype\s*=\s*"submit"`)
	rePublicAsset := regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*"/public/([^"?#]+)"`)

	authFormViews := map[string]bool{
		"login":          true,
		"register":       true,
		"forgot":         true,
		"reset-password": true,
		"2fa-setup":      true,
		"2fa-challenge":  true,
		"2fa-disable":    true,
	}

	cases = append(cases, shopViewCases()...)

	for _, tc := range cases {
		t.Run(tc.view, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if err := renderer.Page(rec, req, tc.view, tc.data); err != nil {
				t.Fatalf("Page(%q): %v", tc.view, err)
			}
			body := rec.Body.String()
			if strings.Contains(body, "ZgotmplZ") {
				t.Errorf("Page(%q) emitted #ZgotmplZ escaping sentinel:\n%s", tc.view, body)
			}
			if !strings.Contains(body, tc.wantContain) {
				t.Errorf("Page(%q) missing %q", tc.view, tc.wantContain)
			}
			// Regression (#246): production CSP sends script-src 'self' and
			// style-src 'self', so embedded views must not rely on inline
			// <script>, inline <style>, inline on*= or style= attributes, or
			// javascript: URLs.
			for _, v := range checkHTMLCSP(body) {
				t.Errorf("Page(%q) violates production CSP: %s", tc.view, v)
			}
			for _, m := range rePublicAsset.FindAllStringSubmatch(body, -1) {
				rel := m[1]
				// A starter's views ship with that starter's public assets:
				// shop/* views with the shop starter, the rest with saas.
				starter := "saas"
				if strings.HasPrefix(tc.view, "shop/") {
					starter = "shop"
				}
				if _, err := fs.Stat(skeletonFS, "skeleton/public/"+rel); err != nil {
					if _, err2 := fs.Stat(templateFS, "templates/starters/"+starter+"/public/"+rel); err2 != nil {
						t.Errorf("Page(%q) references /public/%s which does not exist in skeleton/public or the %s starter's public assets", tc.view, rel, starter)
					}
				}
			}
			if authFormViews[tc.view] {
				if !reSubmitControl.MatchString(body) {
					t.Errorf("Page(%q) is missing a native submit button (<button type=\"submit\">)", tc.view)
				}
				if !strings.Contains(body, `name="csrf_token"`) {
					t.Errorf("Page(%q) is missing hidden csrf_token field", tc.view)
				}
				if strings.Contains(strings.ToLower(body), "novalidate") {
					t.Errorf("Page(%q) uses novalidate, disabling native HTML5 validation", tc.view)
				}
			}
		})
	}
}

// checkHTMLCSP scans HTML start tags and attributes using pure stdlib parsing
// and reports constructs blocked by production CSP (script-src 'self',
// style-src 'self'): inline <script> (without a src attribute), <style>,
// inline on*= event handlers, inline style= attributes, and javascript: URLs
// (including HTML entity and control-char obfuscation).
func checkHTMLCSP(doc string) []string {
	var violations []string
	i, n := 0, len(doc)
	for i < n {
		lt := strings.IndexByte(doc[i:], '<')
		if lt < 0 {
			break
		}
		i += lt
		if strings.HasPrefix(doc[i:], "<!--") {
			end := strings.Index(doc[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		i++ // skip '<'
		if i >= n || doc[i] == '/' || doc[i] == '!' || doc[i] == '?' {
			continue
		}
		// Read tag name.
		nameStart := i
		for i < n && isHTMLNameChar(doc[i]) {
			i++
		}
		tagName := strings.ToLower(doc[nameStart:i])
		if tagName == "" {
			continue
		}
		hasSrc := false
		// Parse attributes until unquoted '>'. Treat Go template actions
		// ({{...}}) inside start tags as separators so attributes immediately
		// following an action (e.g. `{{if .X}}onclick="x()"`) are scanned too.
		for i < n {
			for i < n && (isHTMLSpace(doc[i]) || doc[i] == '/') {
				i++
			}
			if strings.HasPrefix(doc[i:], "{{") {
				if end := strings.Index(doc[i+2:], "}}"); end >= 0 {
					i += 2 + end + 2
					continue
				}
			}
			if i >= n || doc[i] == '>' {
				if i < n {
					i++
				}
				break
			}
			aStart := i
			for i < n && !isHTMLSpace(doc[i]) && doc[i] != '=' && doc[i] != '>' && doc[i] != '/' && !strings.HasPrefix(doc[i:], "{{") {
				i++
			}
			attrName := strings.ToLower(doc[aStart:i])
			for i < n && isHTMLSpace(doc[i]) {
				i++
			}
			var attrVal string
			hasVal := false
			if i < n && doc[i] == '=' {
				hasVal = true
				i++
				for i < n && isHTMLSpace(doc[i]) {
					i++
				}
				if i < n && (doc[i] == '"' || doc[i] == '\'') {
					quote := doc[i]
					i++
					vStart := i
					for i < n && doc[i] != quote {
						i++
					}
					attrVal = doc[vStart:i]
					if i < n {
						i++
					}
				} else {
					vStart := i
					for i < n && !isHTMLSpace(doc[i]) && doc[i] != '>' {
						i++
					}
					attrVal = doc[vStart:i]
				}
			}
			if attrName == "" {
				continue
			}
			if tagName == "script" && attrName == "src" && hasVal && strings.TrimSpace(attrVal) != "" {
				hasSrc = true
			}
			if len(attrName) > 2 && strings.HasPrefix(attrName, "on") && isASCIIAlpha(attrName[2]) {
				violations = append(violations, "inline event handler "+attrName+" on <"+tagName+">")
			}
			if attrName == "style" {
				violations = append(violations, "inline style attribute on <"+tagName+">")
			}
			if hasVal && isJavaScriptURL(attrVal) {
				violations = append(violations, "javascript: URL in "+attrName+" on <"+tagName+">")
			}
		}
		if tagName == "script" && !hasSrc {
			violations = append(violations, "inline <script> without src")
		}
		if tagName == "style" {
			violations = append(violations, "inline <style> block")
		}
	}
	return violations
}

func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isHTMLNameChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-' || c == ':'
}

func isJavaScriptURL(raw string) bool {
	unescaped := html.UnescapeString(raw)
	var b strings.Builder
	for i := 0; i < len(unescaped); i++ {
		c := unescaped[i]
		// Browsers strip ASCII tabs, newlines, and leading control/whitespace
		// before matching URL schemes.
		if c <= 0x20 {
			continue
		}
		b.WriteByte(c)
	}
	return strings.HasPrefix(strings.ToLower(b.String()), "javascript:")
}

func TestCheckHTMLCSPEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		blocked bool
	}{
		{"plain inline script", `<script>x()</script>`, true},
		{"upper-case SCRIPT", `<SCRIPT>x()</SCRIPT>`, true},
		{"module script", `<script type="module">x()</script>`, true},
		{"external script", `<script src="/public/x.js"></script>`, false},
		{"external script, spaces around =", `<script src = "/public/x.js"></script>`, false},
		{"inline script with data-src attr", `<script data-src="x">x()</script>`, true},
		{"onclick", `<button onclick="x()">`, true},
		{"ONCLICK with spaces", `<button ONCLICK = "x()">`, true},
		{"unquoted onload", `<img src=x onload=x()>`, true},
		{"newline before =", "<body onload\n=\"x()\">", true},
		{"slash-separated handler", `<img/onerror="x()" src=x>`, true},
		{"query string onboarding=1", `<a href="/x?onboarding=1">`, false},
		{"javascript: href", `<a href="javascript:void(0)">`, true},
		{"JavaScript: href", `<a href="JavaScript:x()">`, true},
		{"entity-encoded javascript:", `<a href="javascript&colon;x()">`, true},
		{"tab-split javascript:", "<a href=\"java\tscript:x()\">", true},
		{"inline style attribute", `<div style="color:red">`, true},
		{"inline <style> block", `<style>.a{}</style>`, true},
		{"handler after template action", `<button {{if .Confirm}}onclick="return confirm('x')">`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkHTMLCSP(tc.body)
			if (len(got) > 0) != tc.blocked {
				t.Fatalf("checkHTMLCSP(%q) = %v, want blocked=%v", tc.body, got, tc.blocked)
			}
		})
	}
}

// TestAllEmbeddedHTMLTemplatesWalkCSP walks every .html file embedded in
// templateFS (excluding email templates, which are not served over HTTP with
// CSP) and skeletonFS so any newly added view is checked automatically (#246).
func TestAllEmbeddedHTMLTemplatesWalkCSP(t *testing.T) {
	walk := func(fsys fs.FS, root string) {
		t.Helper()
		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".html") {
				return nil
			}
			if strings.Contains(p, "/mail/") {
				return nil
			}
			raw, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			for _, v := range checkHTMLCSP(string(raw)) {
				t.Errorf("%s violates production CSP: %s", p, v)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	walk(templateFS, "templates")
	walk(skeletonFS, "skeleton/views")
}

// shopViewCases are the shop starter's views with data shaped like the
// storefront handlers' view models.
func shopViewCases() []struct {
	view        string
	data        any
	wantContain string
} {
	type card struct{ Slug, Name, ImageURL, FromPrice string }
	type list struct {
		Products           []card
		Query              string
		NextPage, PrevPage int
	}
	type option struct {
		ID        int64
		Name      string
		Price     string
		Available int64
		InStock   bool
	}
	type product struct {
		Name, Description, ImageURL, Srcset string
		Variants                            []option
		MaxQuantity                         int
		Buyable                             bool
	}
	type line struct {
		VariantID                                       int64
		Slug, Name, Variant, ImageURL, UnitPrice, Total string
		Quantity, Available                             int64
		InStock                                         bool
	}
	type rate struct{ Percent, VAT string }
	type cart struct {
		Lines       []line
		VAT, Gross  string
		Rates       []rate
		Removed     int
		MaxQuantity int
		Empty       bool

		CheckoutOpen bool
	}
	type checkout struct {
		Lines      []line
		VAT, Gross string
		Rates      []rate
		Key        string
	}
	type orderLine struct {
		Name, Variant, UnitPrice, Total string
		Quantity                        int64
	}
	type order struct {
		ID, Status, Email, Total, VAT string
		Lines                         []orderLine
		Pending, Paid, Cancelled      bool
		Review                        bool
		Receipt                       bool
		Error                         string
	}
	type pay struct {
		ID, Total                                       string
		Uncertain, Review                               bool
		Driver, ClientSecret, PublishableKey, ReturnURL string
		Error, RetryToken                               string
	}
	blue := line{VariantID: 1, Slug: "mug", Name: "Stoneware mug", Variant: "Blue", UnitPrice: "229,00 kr", Total: "458,00 kr", Quantity: 2, Available: 3, InStock: true}
	placed := order{ID: "0123456789abcdef0123456789abcdef", Status: "pending", Email: "kim@example.com", Total: "458,00 kr", VAT: "91,60 kr",
		Lines: []orderLine{{Name: "Stoneware mug", Variant: "Blue", UnitPrice: "229,00 kr", Total: "458,00 kr", Quantity: 2}}}
	pending, paid := placed, placed
	pending.Pending, pending.Error = true, "The payment is still being processed."
	paid.Paid, paid.Receipt = true, true

	mug := card{Slug: "mug", Name: "Stoneware mug", ImageURL: "/media/_v/products/mug.png/thumb.webp", FromPrice: "229,00 kr"}
	return []struct {
		view        string
		data        any
		wantContain string
	}{
		{"shop/index", list{Products: []card{mug}}, `href="/products/mug"`},
		{"shop/products", list{Products: []card{mug}, Query: "mug", PrevPage: 1, NextPage: 3}, `href="/products?page=3"`},
		{"shop/products", list{}, "No products here"},
		{"shop/product", product{
			Name: "Stoneware mug", ImageURL: "/media/_v/products/mug.png/large.webp",
			Srcset:      "/media/_v/products/mug.png/thumb.webp 480w, /media/_v/products/mug.png/large.webp 1200w",
			Variants:    []option{{ID: 1, Name: "Blue", Price: "229,00 kr", Available: 3, InStock: true}, {ID: 2, Name: "Sand", Price: "229,00 kr"}},
			MaxQuantity: 99, Buyable: true,
		}, `<option value="2" disabled>`},
		{"shop/product", product{Name: "Sold out", Variants: []option{{ID: 3, Name: "Only", Price: "1,00 kr"}}}, "Out of stock."},
		{"shop/cart", cart{
			Lines: []line{{VariantID: 1, Slug: "mug", Name: "Stoneware mug", Variant: "Blue", UnitPrice: "229,00 kr", Total: "458,00 kr", Quantity: 2, Available: 1}},
			Gross: "458,00 kr", VAT: "91,60 kr", Rates: []rate{{Percent: "25 %", VAT: "91,60 kr"}}, MaxQuantity: 99,
		}, "Only 1 left"},
		{"shop/cart", cart{Empty: true}, "Your cart is empty"},
		{"shop/cart", cart{Lines: []line{blue}, Gross: "458,00 kr", CheckoutOpen: true}, `href="/checkout"`},
		{"shop/checkout", checkout{Lines: []line{blue}, Gross: "458,00 kr", VAT: "91,60 kr", Rates: []rate{{Percent: "25 %", VAT: "91,60 kr"}}, Key: "abc123"}, `name="checkout_key" value="abc123"`},
		{"shop/order", pending, `action="/orders/0123456789abcdef0123456789abcdef/cancel"`},
		{"shop/order", paid, "Paid. Thank you"},
		{"shop/order", paid, `href="/orders/0123456789abcdef0123456789abcdef/receipt"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "stripe", ClientSecret: "pi_1_secret_2", PublishableKey: "pk_test_1", ReturnURL: "https://shop.example/orders/" + placed.ID}, `src="/public/js/shop-pay.js"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "fake"}, `action="/orders/0123456789abcdef0123456789abcdef/fake-pay"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Uncertain: true}, "Trying again cannot charge you twice"},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "klarna", ClientSecret: "ct_1"}, `data-client-token="ct_1"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "klarna", ClientSecret: "ct_1"}, `src="/public/js/shop-klarna.js"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "klarna", RetryToken: "tok_1", Error: "Klarna did not answer clearly."}, `name="authorization_token" value="tok_1"`},
		{"shop/pay", pay{ID: placed.ID, Total: "458,00 kr", Driver: "klarna", Review: true}, "Klarna is reviewing the payment"},
	}
}

// skeletonDataDB mirrors data/db.go in jimmitjoo/tjo-bare: the handle every
// generated model is given. The scaffold job in CI builds against the real
// one; this copy lets the test below run without cloning it.
const skeletonDataDB = `package data

import (
	"database/sql"

	"github.com/jimmitjoo/tjo/database"
)

type DB struct {
	pool    *sql.DB
	dialect database.Dialect
}

func NewDB(pool *sql.DB, databaseType string) DB {
	return DB{pool: pool, dialect: database.DialectFor(databaseType)}
}

func (db DB) Table(name string) *database.QueryBuilder {
	return database.NewQueryBuilder(db.pool).WithDialect(db.dialect).Table(name)
}
`

const skeletonDataModels = `package data

type Models struct {
}

func New(db DB) (Models, error) {
	return Models{}, nil
}
`

// tjo make model output has to compile against this checkout of the
// framework, with nothing but the framework (#94). It used to import upper/db
// and dereference a session the skeleton kept in a package variable.
func TestMakeModelOutputCompiles(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}
	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module app\n\ngo 1.25.0\n\nrequire github.com/jimmitjoo/tjo v0.0.0\n\nreplace github.com/jimmitjoo/tjo => "+framework+"\n")
	write("go.sum", string(sum))
	write("data/db.go", skeletonDataDB)
	write("data/models.go", skeletonDataModels)

	// A configured database type, so doModel writes the migration and goes on
	// to add the model to models.go instead of stopping at the prompt.
	originalCfg := cfg
	cfg = &core.CLIConfig{RootPath: dir, DBType: "postgres"}
	t.Cleanup(func() { cfg = originalCfg })
	if err := os.MkdirAll(filepath.Join(dir, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	if err := doModel("product"); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("go", "vet", "./...")
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		models, _ := os.ReadFile(filepath.Join(dir, "data/models.go"))
		t.Fatalf("generated model does not build: %v\n%s\n--- data/models.go\n%s", err, out, models)
	}
}

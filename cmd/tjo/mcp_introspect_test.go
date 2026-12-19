package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

func TestFindRoutesReadsRegisteredRoutes(t *testing.T) {
	dir := t.TempDir()

	routes := `package main

import "github.com/go-chi/chi/v5"

func (a *application) routes() *chi.Mux {
	a.App.HTTP.Router.Get("/", a.Handlers.Home)
	a.App.HTTP.Router.Post("/login", a.Handlers.PostLogin)
	a.App.HTTP.Router.Get("/users/{id}", a.Handlers.ShowUser)
	a.App.HTTP.Router.Delete("/users/{id}", a.Handlers.DeleteUser)
	a.App.HTTP.Router.Handle("/public/*", fileServer)
	return a.App.HTTP.Router
}
`
	if err := os.WriteFile(filepath.Join(dir, "routes.go"), []byte(routes), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := findRoutes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("found %d routes, want 5: %+v", len(got), got)
	}

	// Sorted by pattern then method, so an agent diffing two calls sees a real
	// change rather than map iteration order.
	want := []struct{ method, pattern, handler string }{
		{"GET", "/", "a.Handlers.Home"},
		{"POST", "/login", "a.Handlers.PostLogin"},
		{"HANDLE", "/public/*", "fileServer"},
		{"DELETE", "/users/{id}", "a.Handlers.DeleteUser"},
		{"GET", "/users/{id}", "a.Handlers.ShowUser"},
	}
	for i, w := range want {
		if got[i].Method != w.method || got[i].Pattern != w.pattern || got[i].Handler != w.handler {
			t.Errorf("route %d = %s %s %s, want %s %s %s",
				i, got[i].Method, got[i].Pattern, got[i].Handler, w.method, w.pattern, w.handler)
		}
		if got[i].Line == 0 {
			t.Errorf("route %d has no line number", i)
		}
	}
}

// The tool has to work while the project does not compile, because that is when
// an agent is most likely to be asking what exists.
func TestFindRoutesWorksOnCodeThatDoesNotCompile(t *testing.T) {
	dir := t.TempDir()

	routes := `package main

func (a *application) routes() *chi.Mux {
	a.App.HTTP.Router.Get("/health", a.Handlers.Health)
	undefinedHelper(thisDoesNotExist)
	return a.App.HTTP.Router
}
`
	if err := os.WriteFile(filepath.Join(dir, "routes.go"), []byte(routes), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := findRoutes(dir)
	if err != nil {
		t.Fatalf("parsing failed on a file that does not type-check: %v", err)
	}
	if len(got) != 1 || got[0].Pattern != "/health" {
		t.Fatalf("got %+v", got)
	}
}

func TestFindRoutesRejectsANonProject(t *testing.T) {
	if _, err := findRoutes(t.TempDir()); err == nil {
		t.Error("expected an error for a directory with no routes.go")
	}
	// The message has to say what to do about it, not just that something
	// failed -- an agent acting on "error" will retry the same call.
	if _, err := findRoutes(t.TempDir()); !strings.Contains(err.Error(), "Tjo project") {
		t.Errorf("unhelpful error: %v", err)
	}
}

// Secrets must not reach a transcript that is sent to a model provider.
func TestDescribeConfigRedactsSecrets(t *testing.T) {
	dir := t.TempDir()

	env := `APP_NAME=demo
PORT=4000
KEY=supersecretencryptionkey1234567
DATABASE_TYPE=sqlite
DATABASE_PASS=hunter2
TWILIO_API_KEY=ACxxxxxxxx
SOMETHING_CUSTOM=yes
# a comment
`
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := describeConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, secret := range []string{"supersecretencryptionkey1234567", "hunter2", "ACxxxxxxxx"} {
		if strings.Contains(out, secret) {
			t.Errorf("a secret value reached the output: %q", secret)
		}
	}

	for _, want := range []string{
		"APP_NAME", "demo",
		"KEY", "(set, redacted)",
		"CORS_ALLOWED_ORIGINS", "(not set)",
		"SOMETHING_CUSTOM",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not mention %q", want)
		}
	}

	// An unrecognised key is worth surfacing: a typo in a variable name is
	// otherwise indistinguishable from a setting that does nothing.
	if !strings.Contains(out, "not recognised by the framework") {
		t.Error("unrecognised keys were not reported")
	}
}

func TestDescribeConfigRejectsAMissingEnv(t *testing.T) {
	if _, err := describeConfig(t.TempDir()); err == nil {
		t.Error("expected an error when there is no .env")
	}
}

// TestToolListIsDeterministicAndCacheable pins the two properties that make a
// cached tool list useful, carried over from #40 where they were deferred.
//
// A client caches tools/list and diffs it to notice a server quietly
// redefining a tool -- one of the ways MCP servers are attacked. That check is
// worthless if the list reorders itself between calls, which is what happens
// the moment anything in the registration path iterates a map.
func TestToolListIsDeterministicAndCacheable(t *testing.T) {
	ctx := context.Background()

	list := func() *mcp.ListToolsResult {
		t.Helper()

		serverTransport, clientTransport := mcp.NewInMemoryTransports()

		srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
		registerTools(srv)

		ss, err := srv.Connect(ctx, serverTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ss.Close() })

		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })

		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	first, second := list(), list()

	var a, b []string
	for _, tool := range first.Tools {
		a = append(a, tool.Name)
	}
	for _, tool := range second.Tools {
		b = append(b, tool.Name)
	}

	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Errorf("tool order is not stable:\n  %v\n  %v", a, b)
	}
	if len(a) == 0 {
		t.Fatal("no tools registered")
	}

	// Every name namespaced, so a client merging several servers' tools does
	// not end up with two called "list".
	for _, name := range a {
		if !strings.HasPrefix(name, "tjo_") {
			t.Errorf("tool %q is not namespaced", name)
		}
	}

	if first.TTLMs <= 0 {
		t.Errorf("TTLMs = %d; a list with no freshness hint is immediately stale", first.TTLMs)
	}
	if first.CacheScope != "private" {
		t.Errorf("CacheScope = %q, want private", first.CacheScope)
	}
}

// The docs tool answers with the documentation compiled into this binary, which
// is the only reason it exists: fetching from the internet returns the default
// branch, and a model's own idea of this framework is months old and averaged
// over every version that existed then.
func TestDocsToolServesTheInstalledVersion(t *testing.T) {
	ctx := context.Background()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
	registerTools(srv)

	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tjo_docs", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) == 0 {
			t.Fatal("no content")
		}
		text, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("content is %T", res.Content[0])
		}
		return text.Text
	}

	listing := call(nil)
	if !strings.Contains(listing, "query-builder") {
		t.Errorf("the topic list is missing a document:\n%s", listing)
	}

	page := call(map[string]any{"topic": "query-builder"})
	if len(page) < 500 {
		t.Errorf("the document came back too short to be one:\n%s", page)
	}

	// A topic is matched against the embedded set, never joined onto a path: a
	// docs tool that took a path would be a file-read primitive with a
	// documentation label on it.
	escape := call(map[string]any{"topic": "../../go.mod"})
	if !strings.Contains(escape, "no such topic") {
		t.Errorf("a path escaped the embedded set:\n%s", escape)
	}

	hits := call(map[string]any{"search": "OpenTelemetry"})
	if strings.Contains(hits, "No mention") {
		t.Errorf("search found nothing for a term that is in the docs:\n%s", hits)
	}
}

// Regression (#320): tjo_run_migrations, tjo_rollback, and doMigrate must
// honor positive step counts and reject unparsable or non-positive counts.
func TestMCPMigrationStepsAndRollback(t *testing.T) {
	dir := t.TempDir()
	migDir := filepath.Join(dir, "migrations")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		t.Fatal(err)
	}

	migs := []struct {
		num, table string
	}{
		{"000001", "alpha"},
		{"000002", "beta"},
		{"000003", "gamma"},
	}
	for _, m := range migs {
		up := "CREATE TABLE " + m.table + " (id INTEGER PRIMARY KEY);"
		down := "DROP TABLE IF EXISTS " + m.table + ";"
		if err := os.WriteFile(filepath.Join(migDir, m.num+"_create_"+m.table+".up.sql"), []byte(up), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(migDir, m.num+"_create_"+m.table+".down.sql"), []byte(down), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(dir, "test.db")
	t.Setenv("DATABASE_TYPE", "sqlite")
	t.Setenv("DATABASE_NAME", dbPath)

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg = &core.CLIConfig{
		RootPath: dir,
		DBType:   "sqlite",
		Config:   loaded,
	}

	tableExists := func(name string) bool {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var got string
		err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&got)
		return err == nil && got == name
	}

	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
	registerTools(srv)

	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s call failed: %v", name, err)
		}
		return res
	}

	// Up 2 steps: alpha and beta exist, gamma does not.
	if res := call("tjo_run_migrations", map[string]any{"steps": 2}); res.IsError {
		t.Fatalf("tjo_run_migrations steps=2 error: %+v", res.Content)
	}
	if !tableExists("alpha") || !tableExists("beta") || tableExists("gamma") {
		t.Fatalf("after up 2: alpha=%v beta=%v gamma=%v, want true/true/false",
			tableExists("alpha"), tableExists("beta"), tableExists("gamma"))
	}

	// Up with omitted steps runs the remaining migration (gamma).
	if res := call("tjo_run_migrations", map[string]any{}); res.IsError {
		t.Fatalf("tjo_run_migrations all error: %+v", res.Content)
	}
	if !tableExists("gamma") {
		t.Fatal("after up all: gamma does not exist")
	}

	// Rollback 2 steps drops gamma and beta, leaving alpha.
	if res := call("tjo_rollback", map[string]any{"steps": 2}); res.IsError {
		t.Fatalf("tjo_rollback steps=2 error: %+v", res.Content)
	}
	if !tableExists("alpha") || tableExists("beta") || tableExists("gamma") {
		t.Fatalf("after rollback 2: alpha=%v beta=%v gamma=%v, want true/false/false",
			tableExists("alpha"), tableExists("beta"), tableExists("gamma"))
	}

	// Invalid step arguments must return an error, never silently roll back 1.
	for _, tc := range []struct{ dir, steps string }{
		{"down", "abc"},
		{"down", "0"},
		{"down", "-2"},
		{"up", "abc"},
		{"up", "0"},
		{"up", "-1"},
	} {
		if err := doMigrate(tc.dir, tc.steps); err == nil {
			t.Errorf("doMigrate(%q, %q) = nil, want error", tc.dir, tc.steps)
		}
	}
	if res := call("tjo_rollback", map[string]any{"steps": -1}); !res.IsError {
		t.Error("tjo_rollback steps=-1 succeeded, want error")
	}
	if !tableExists("alpha") {
		t.Fatal("invalid step calls unexpectedly rolled back alpha")
	}

	// Down with no count stays 1 step (drops alpha).
	if err := doMigrate("down", ""); err != nil {
		t.Fatalf("doMigrate down default: %v", err)
	}
	if tableExists("alpha") {
		t.Fatal("after down default: alpha still exists")
	}
}

// Regression (#320): findRoutes parses routes*.go (excluding _test.go),
// understands chi's Method/Route/Group/Mount calls, and carries Route prefixes
// into local route helper functions.
func TestFindRoutesCoversStartersMethodAndPrefixes(t *testing.T) {
	t.Run("api starter routes", func(t *testing.T) {
		dir := t.TempDir()
		writeTemplate := func(tplPath, outName string) {
			t.Helper()
			data, err := templateFS.ReadFile(tplPath)
			if err != nil {
				t.Fatal(err)
			}
			content := strings.ReplaceAll(string(data), "${APP_NAME}", "demo")
			if err := os.WriteFile(filepath.Join(dir, outName), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeTemplate("templates/starters/api/routes.go.txt", "routes.go")
		writeTemplate("templates/starters/api/routes-api.go.txt", "routes-api.go")
		// _test.go files must be ignored even when named routes-*_test.go.
		writeTemplate("templates/starters/api/routes-api_test.go.txt", "routes-api_test.go")

		got, err := findRoutes(dir)
		if err != nil {
			t.Fatal(err)
		}

		has := func(method, pattern, file string) bool {
			for _, r := range got {
				if r.Method == method && r.Pattern == pattern && r.File == file {
					return true
				}
			}
			return false
		}
		for _, want := range []struct{ method, pattern, file string }{
			{"GET", "/", "routes.go"},
			{"HANDLE", "/public/*", "routes.go"},
			{"POST", "/api/v1/auth/login", "routes-api.go"},
			{"POST", "/api/v1/auth/refresh", "routes-api.go"},
			{"GET", "/api/v1/resources", "routes-api.go"},
			{"POST", "/api/v1/resources", "routes-api.go"},
			{"GET", "/api/v1/resources/{id}", "routes-api.go"},
			{"PUT", "/api/v1/resources/{id}", "routes-api.go"},
			{"DELETE", "/api/v1/resources/{id}", "routes-api.go"},
		} {
			if !has(want.method, want.pattern, want.file) {
				t.Errorf("missing %s %s (%s) in routes:\n%+v", want.method, want.pattern, want.file, got)
			}
		}
		for _, r := range got {
			if strings.HasSuffix(r.File, "_test.go") {
				t.Errorf("test file leaked into routes: %+v", r)
			}
		}

		// Verify the MCP tjo_routes_list tool prints the actual source filename
		// (routes-api.go:<line>), not hardcoded routes.go:<line>.
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		ctx := context.Background()
		serverTransport, clientTransport := mcp.NewInMemoryTransports()
		srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
		registerTools(srv)
		ss, err := srv.Connect(ctx, serverTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()

		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tjo_routes_list"})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError || len(res.Content) == 0 {
			t.Fatalf("tjo_routes_list failed: %+v", res)
		}
		out := res.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(out, "routes-api.go:") {
			t.Errorf("tjo_routes_list output does not report routes-api.go filename:\n%s", out)
		}
		if !strings.Contains(out, "/api/v1/auth/login") || !strings.Contains(out, "/api/v1/resources") {
			t.Errorf("tjo_routes_list output missing API routes:\n%s", out)
		}
	})

	t.Run("saas and shop prefixes and mount", func(t *testing.T) {
		dir := t.TempDir()
		writeTemplate := func(tplPath, outName string) {
			t.Helper()
			data, err := templateFS.ReadFile(tplPath)
			if err != nil {
				t.Fatal(err)
			}
			content := strings.ReplaceAll(string(data), "${APP_NAME}", "demo")
			if err := os.WriteFile(filepath.Join(dir, outName), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeTemplate("templates/starters/saas/routes.go.txt", "routes.go")
		writeTemplate("templates/starters/saas/routes-saas.go.txt", "routes-saas.go")

		got, err := findRoutes(dir)
		if err != nil {
			t.Fatal(err)
		}
		foundCheckout := false
		for _, r := range got {
			if r.Method == "POST" && r.Pattern == "/team/{team}/billing/subscribe/{plan}" && r.File == "routes-saas.go" {
				foundCheckout = true
			}
		}
		if !foundCheckout {
			t.Errorf("saas routes missing POST /team/{team}/billing/subscribe/{plan}: %+v", got)
		}

		shopDir := t.TempDir()
		shopWrite := func(tplPath, outName string) {
			t.Helper()
			data, err := templateFS.ReadFile(tplPath)
			if err != nil {
				t.Fatal(err)
			}
			content := strings.ReplaceAll(string(data), "${APP_NAME}", "demo")
			if err := os.WriteFile(filepath.Join(shopDir, outName), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		shopWrite("templates/starters/shop/routes.go.txt", "routes.go")
		shopWrite("templates/starters/shop/routes-shop.go.txt", "routes-shop.go")

		shopRoutes, err := findRoutes(shopDir)
		if err != nil {
			t.Fatal(err)
		}
		foundMount := false
		for _, r := range shopRoutes {
			if r.Method == "MOUNT" && r.File == "routes-shop.go" {
				foundMount = true
			}
		}
		if !foundMount {
			t.Errorf("shop routes missing MOUNT entry: %+v", shopRoutes)
		}
	})

	t.Run("blog starter group routes", func(t *testing.T) {
		dir := t.TempDir()
		writeTemplate := func(tplPath, outName string) {
			t.Helper()
			data, err := templateFS.ReadFile(tplPath)
			if err != nil {
				t.Fatal(err)
			}
			content := strings.ReplaceAll(string(data), "${APP_NAME}", "demo")
			if err := os.WriteFile(filepath.Join(dir, outName), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeTemplate("templates/starters/blog/routes.go.txt", "routes.go")
		writeTemplate("templates/starters/blog/routes-blog.go.txt", "routes-blog.go")

		got, err := findRoutes(dir)
		if err != nil {
			t.Fatal(err)
		}
		has := func(method, pattern, file string) bool {
			for _, r := range got {
				if r.Method == method && r.Pattern == pattern && r.File == file {
					return true
				}
			}
			return false
		}
		for _, want := range []struct{ method, pattern, file string }{
			{"GET", "/posts", "routes-blog.go"},
			{"GET", "/posts/new", "routes-blog.go"},
			{"POST", "/posts", "routes-blog.go"},
			{"POST", "/posts/{id}/delete", "routes-blog.go"},
		} {
			if !has(want.method, want.pattern, want.file) {
				t.Errorf("blog routes missing %s %s (%s): %+v", want.method, want.pattern, want.file, got)
			}
		}
	})
}

// Regression (#320): every key in skeleton/.env.example, templates/env.txt,
// starter env.inject.txt files, and config/config.go must be recognised by
// describeConfig so agents are not told to delete working configuration.
func TestDescribeConfigRecognisesSkeletonTemplatesAndConfigKeys(t *testing.T) {
	// Match KEY=value lines (and commented example assignments like
	// "# MINIO_ENDPOINT=127.0.0.1:9000"), ignoring prose comments containing
	// shell snippets such as "# LC_ALL=C tr -dc ...".
	keyRe := regexp.MustCompile(`^(?:#\s*)?([A-Z][A-Z0-9_]+)=[^\s]*$`)
	collectEnvFile := func(t *testing.T, data []byte, dst map[string]bool) {
		t.Helper()
		for _, line := range strings.Split(string(data), "\n") {
			if m := keyRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				dst[m[1]] = true
			}
		}
	}

	keys := map[string]bool{}

	skeletonEnv, err := os.ReadFile(filepath.Join("skeleton", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	collectEnvFile(t, skeletonEnv, keys)

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatal(err)
	}
	collectEnvFile(t, envTpl, keys)

	for _, starter := range []string{"api", "blog", "shop"} {
		inject, err := templateFS.ReadFile("templates/starters/" + starter + "/env.inject.txt")
		if err != nil {
			t.Fatal(err)
		}
		collectEnvFile(t, inject, keys)
	}

	configSrc, err := os.ReadFile(filepath.Join("..", "..", "config", "config.go"))
	if err != nil {
		t.Fatal(err)
	}
	cfgKeyRe := regexp.MustCompile(`\bs\.(?:get|def|int|bool|float|boolWithLegacy)\(([^)]+)\)`)
	quotedRe := regexp.MustCompile(`"([A-Z][A-Z0-9_]+)"`)
	for _, m := range cfgKeyRe.FindAllStringSubmatch(string(configSrc), -1) {
		// boolWithLegacy takes two key names; all other helpers take the key as arg 1.
		args := m[1]
		if strings.Contains(m[0], "boolWithLegacy") {
			for _, q := range quotedRe.FindAllStringSubmatch(args, -1) {
				keys[q[1]] = true
			}
		} else if q := quotedRe.FindStringSubmatch(args); q != nil {
			keys[q[1]] = true
		}
	}

	if len(keys) < 60 {
		t.Fatalf("collected only %d keys; expected at least 60 from skeleton/templates/config.go", len(keys))
	}

	var b strings.Builder
	for k := range keys {
		b.WriteString(k + "=value\n")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := describeConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "not recognised by the framework") {
		idx := strings.Index(out, "not recognised by the framework")
		t.Fatalf("describeConfig flagged real framework/skeleton keys as unknown:\n%s", out[idx:])
	}

	// Genuine typos must still be surfaced.
	b.WriteString("TYPO_UNKNOWN_KEY=1\n")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	outWithTypo, err := describeConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outWithTypo, "not recognised by the framework") || !strings.Contains(outWithTypo, "TYPO_UNKNOWN_KEY") {
		t.Errorf("describeConfig did not flag TYPO_UNKNOWN_KEY:\n%s", outWithTypo)
	}
}

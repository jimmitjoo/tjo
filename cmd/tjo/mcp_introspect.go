package main

import (
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Introspection over the user's actual application, rather than prose about the
// framework in general.
//
// The failure mode a framework's MCP server should attack is not "the agent has
// not read the docs". It is the agent inventing an API that resembles Chi's or
// Gin's, or writing a handler against a table that does not exist. Neither is
// helped by a documentation dump: the one published controlled A/B of a
// docs-retrieval MCP server improved zero of ten questions, and Astro deleted
// its llms.txt after measuring that nobody fetched it.
//
// What does help is answering questions about *this* project that the agent
// cannot otherwise answer without reading every file.

// routeInfo is one registered route.
type routeInfo struct {
	Method  string
	Pattern string
	Handler string
	File    string
	Line    int
}

type parsedFunc struct {
	file string
	decl *ast.FuncDecl
}

// findRoutes parses every routes*.go file in root (excluding *_test.go) and
// reports what the application registers, carrying chi Route/Group prefixes
// and Mount registrations.
//
// Static analysis rather than running the app: an agent asking "what routes
// exist" is usually mid-edit, when the project may not compile, and that is
// exactly when the answer is most useful.
func findRoutes(root string) ([]routeInfo, error) {
	mainPath := filepath.Join(root, "routes.go")
	if _, err := os.Stat(mainPath); err != nil {
		return nil, fmt.Errorf("no routes.go in %s -- is this a Tjo project?", root)
	}

	matches, err := filepath.Glob(filepath.Join(root, "routes*.go"))
	if err != nil {
		return nil, fmt.Errorf("listing routes*.go: %w", err)
	}
	var paths []string
	for _, p := range matches {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	fset := token.NewFileSet()
	funcs := make(map[string]parsedFunc)
	var funcOrder []string

	for _, p := range paths {
		base := filepath.Base(p)
		file, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", base, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if _, exists := funcs[name]; !exists {
				funcOrder = append(funcOrder, name)
			}
			funcs[name] = parsedFunc{file: base, decl: fn}
		}
	}

	// Track which local route helpers are called from another function in
	// routes*.go so helpers like resourceRoutes(r, ...) are walked with their
	// caller's Route prefix instead of twice (once with "" and once with the
	// prefix).
	called := make(map[string]bool)
	for _, name := range funcOrder {
		pf := funcs[name]
		ast.Inspect(pf.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if callee := localFuncName(call.Fun); callee != "" && callee != name {
				if _, ok := funcs[callee]; ok {
					called[callee] = true
				}
			}
			return true
		})
	}

	var routes []routeInfo
	walked := make(map[string]bool)

	var walk func(node ast.Node, prefix, fileName string, stack map[string]bool)
	walk = func(node ast.Node, prefix, fileName string, stack map[string]bool) {
		ast.Inspect(node, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			// Follow calls into local route helpers (e.g. apiRoutes, resourceRoutes)
			// while preserving the active Route prefix.
			if callee := localFuncName(call.Fun); callee != "" {
				if target, exists := funcs[callee]; exists && !stack[callee] {
					walked[callee] = true
					stack[callee] = true
					walk(target.decl.Body, prefix, target.file, stack)
					delete(stack, callee)
					return true
				}
			}

			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}

			switch sel.Sel.Name {
			case "Route":
				if len(call.Args) >= 2 {
					if pat, ok := patternString(call.Args[0]); ok {
						subPrefix := joinRoutePrefix(prefix, pat)
						walkRouteTarget(call.Args[1], subPrefix, fileName, funcs, walked, stack, walk)
						return false
					}
				}
			case "Group":
				if len(call.Args) >= 1 {
					walkRouteTarget(call.Args[0], prefix, fileName, funcs, walked, stack, walk)
					return false
				}
			case "Mount":
				if len(call.Args) >= 2 {
					pat, ok := patternString(call.Args[0])
					if !ok {
						pat = exprString(call.Args[0])
					}
					pos := fset.Position(call.Pos())
					routes = append(routes, routeInfo{
						Method:  "MOUNT",
						Pattern: joinRoutePrefix(prefix, pat),
						Handler: exprString(call.Args[1]),
						File:    fileName,
						Line:    pos.Line,
					})
				}
			case "Method", "MethodFunc":
				if len(call.Args) >= 3 {
					verb, okVerb := methodVerbString(call.Args[0])
					pat, okPat := patternString(call.Args[1])
					if okVerb && okPat {
						pos := fset.Position(call.Pos())
						routes = append(routes, routeInfo{
							Method:  strings.ToUpper(verb),
							Pattern: joinRoutePrefix(prefix, pat),
							Handler: exprString(call.Args[2]),
							File:    fileName,
							Line:    pos.Line,
						})
					}
				}
			case "Get", "Post", "Put", "Patch", "Delete", "Head", "Options", "Handle", "HandleFunc":
				if len(call.Args) >= 2 {
					if pat, ok := patternString(call.Args[0]); ok {
						method := strings.ToUpper(sel.Sel.Name)
						if method == "HANDLEFUNC" {
							method = "HANDLE"
						}
						pos := fset.Position(call.Pos())
						routes = append(routes, routeInfo{
							Method:  method,
							Pattern: joinRoutePrefix(prefix, pat),
							Handler: exprString(call.Args[1]),
							File:    fileName,
							Line:    pos.Line,
						})
					}
				}
			}
			return true
		})
	}

	for _, name := range funcOrder {
		if called[name] {
			continue
		}
		pf := funcs[name]
		walked[name] = true
		stack := map[string]bool{name: true}
		walk(pf.decl.Body, "", pf.file, stack)
	}
	// Fallback in case mutually recursive helpers were all marked called.
	for _, name := range funcOrder {
		if walked[name] {
			continue
		}
		pf := funcs[name]
		walked[name] = true
		stack := map[string]bool{name: true}
		walk(pf.decl.Body, "", pf.file, stack)
	}

	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Pattern != routes[j].Pattern {
			return routes[i].Pattern < routes[j].Pattern
		}
		if routes[i].Method != routes[j].Method {
			return routes[i].Method < routes[j].Method
		}
		if routes[i].File != routes[j].File {
			return routes[i].File < routes[j].File
		}
		return routes[i].Line < routes[j].Line
	})

	return routes, nil
}

func walkRouteTarget(
	arg ast.Expr,
	prefix, fileName string,
	funcs map[string]parsedFunc,
	walked, stack map[string]bool,
	walk func(ast.Node, string, string, map[string]bool),
) {
	switch target := arg.(type) {
	case *ast.FuncLit:
		walk(target.Body, prefix, fileName, stack)
	default:
		if callee := localFuncName(arg); callee != "" {
			if pf, ok := funcs[callee]; ok && !stack[callee] {
				walked[callee] = true
				stack[callee] = true
				walk(pf.decl.Body, prefix, pf.file, stack)
				delete(stack, callee)
			}
		}
	}
}

func localFuncName(fun ast.Expr) string {
	switch v := fun.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return v.Sel.Name
	default:
		return ""
	}
}

func patternString(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		if err != nil {
			return strings.Trim(v.Value, `"`), true
		}
		return s, true
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		left, okL := patternString(v.X)
		if !okL {
			left = exprString(v.X)
		}
		right, okR := patternString(v.Y)
		if !okR {
			right = exprString(v.Y)
		}
		if !okL && !okR {
			return "", false
		}
		return left + right, true
	default:
		return "", false
	}
}

func methodVerbString(e ast.Expr) (string, bool) {
	if s, ok := patternString(e); ok {
		return s, true
	}
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	switch sel.Sel.Name {
	case "MethodGet":
		return "GET", true
	case "MethodPost":
		return "POST", true
	case "MethodPut":
		return "PUT", true
	case "MethodPatch":
		return "PATCH", true
	case "MethodDelete":
		return "DELETE", true
	case "MethodHead":
		return "HEAD", true
	case "MethodOptions":
		return "OPTIONS", true
	default:
		return "", false
	}
}

func joinRoutePrefix(prefix, pattern string) string {
	if prefix == "" {
		return pattern
	}
	if pattern == "" {
		return prefix
	}
	if strings.HasPrefix(pattern, "/") {
		return strings.TrimRight(prefix, "/") + pattern
	}
	return strings.TrimRight(prefix, "/") + "/" + pattern
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	case *ast.Ident:
		return v.Name
	case *ast.CallExpr:
		return exprString(v.Fun) + "(...)"
	default:
		return "?"
	}
}

// describeSchema lists tables and columns from the live database.
//
// Reads the database rather than the migration files, because those describe
// what should have been applied and this answers what actually is. A handler
// written against a migration that failed halfway is a real and confusing bug.
func describeSchema(dbType, dsn string) (string, error) {
	driver := dbType
	switch dbType {
	case "postgres", "postgresql":
		driver = "pgx"
	case "sqlite3":
		driver = "sqlite"
	case "mariadb":
		driver = "mysql"
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return "", err
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return "", fmt.Errorf("cannot reach the database (%s): %w", driver, err)
	}

	var query string
	switch driver {
	case "pgx":
		query = `SELECT table_name, column_name, data_type
			FROM information_schema.columns
			WHERE table_schema = 'public'
			ORDER BY table_name, ordinal_position`
	case "mysql":
		query = `SELECT table_name, column_name, data_type
			FROM information_schema.columns
			WHERE table_schema = DATABASE()
			ORDER BY table_name, ordinal_position`
	default:
		query = `SELECT m.name, p.name, p.type
			FROM sqlite_master m
			JOIN pragma_table_info(m.name) p
			WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'
			ORDER BY m.name, p.cid`
	}

	rows, err := db.Query(query)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var (
		b       strings.Builder
		current string
	)
	for rows.Next() {
		var table, column, typ string
		if err := rows.Scan(&table, &column, &typ); err != nil {
			return "", err
		}
		if table != current {
			if current != "" {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "%s\n", table)
			current = table
		}
		fmt.Fprintf(&b, "  %-24s %s\n", column, typ)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	if current == "" {
		return "No tables. Run `tjo migrate up`.", nil
	}
	return b.String(), nil
}

type configKeyGroup struct {
	name     string
	optional bool
	keys     []string
}

// configKeyGroups lists every environment variable recognised by config.Load,
// the opt-in modules, and the starter templates. Kept in step with
// config/config.go, cmd/tjo/skeleton/.env.example, cmd/tjo/templates/env.txt,
// and cmd/tjo/templates/starters/*/env.inject.txt by
// TestDescribeConfigRecognisesSkeletonTemplatesAndConfigKeys.
var configKeyGroups = []configKeyGroup{
	{
		name: "Application",
		keys: []string{
			"APP_NAME", "APP_URL", "DEBUG", "PORT", "SERVER_NAME", "SECURE",
			"KEY", "RENDERER", "LOG_LEVEL", "LOG_FORMAT",
			"JOB_WORKERS", "JOB_ENABLE_PERSISTENCE",
		},
	},
	{
		name: "Database",
		keys: []string{
			"DATABASE_TYPE", "DATABASE_HOST", "DATABASE_PORT",
			"DATABASE_USER", "DATABASE_PASS", "DATABASE_NAME",
			"DATABASE_SSL_MODE", "DATABASE_TABLE_PREFIX",
		},
	},
	{
		name: "Cache and session",
		keys: []string{
			"CACHE", "SESSION_TYPE",
			"REDIS_HOST", "REDIS_PORT", "REDIS_PASSWORD", "REDIS_PREFIX",
			"COOKIE_NAME", "COOKIE_LIFETIME", "COOKIE_PERSIST", "COOKIE_PERSISTS",
			"COOKIE_SECURE", "COOKIE_DOMAIN",
		},
	},
	{
		name: "Security",
		keys: []string{
			"CORS_ALLOWED_ORIGINS", "TRUSTED_PROXIES",
			"CSP_POLICY", "FRAME_OPTIONS", "XSS_PROTECTION_MODE",
			"REFERRER_POLICY", "PERMISSIONS_POLICY",
		},
	},
	{
		name: "Mail",
		keys: []string{
			"SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "SMTP_ENCRYPTION",
			"MAIL_DOMAIN", "MAIL_FROM_ADDRESS", "MAIL_FROM_NAME",
			"MAILER_API", "MAILER_KEY", "MAILER_URL", "EMAIL_TEMPLATES",
		},
	},
	{
		name:     "Storage",
		optional: true,
		keys: []string{
			"S3_BUCKET", "S3_REGION", "S3_KEY", "S3_SECRET", "S3_ENDPOINT",
			"MINIO_ENDPOINT", "MINIO_ACCESS_KEY", "MINIO_SECRET",
			"MINIO_USE_SSL", "MINIO_REGION", "MINIO_BUCKET",
		},
	},
	{
		name: "SMS",
		keys: []string{
			"SMS_PROVIDER",
			"TWILIO_ACCOUNT_SID", "TWILIO_API_KEY", "TWILIO_API_SECRET", "TWILIO_FROM_NUMBER",
			"VONAGE_API_KEY", "VONAGE_API_SECRET", "VONAGE_FROM_NUMBER",
		},
	},
	{
		name:     "Social login",
		optional: true,
		keys: []string{
			"GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET",
			"GITHUB_CLIENT_ID", "GITHUB_CLIENT_SECRET",
			"MICROSOFT_TENANT", "MICROSOFT_CLIENT_ID", "MICROSOFT_CLIENT_SECRET",
			"OIDC_NAME", "OIDC_ISSUER", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET",
		},
	},
	{
		name: "Tracing",
		keys: []string{
			"OTEL_ENABLED", "OTEL_SERVICE_NAME", "OTEL_SERVICE_VERSION",
			"OTEL_ENVIRONMENT", "OTEL_EXPORTER", "OTEL_ENDPOINT",
			"OTEL_INSECURE", "OTEL_SAMPLER", "OTEL_SAMPLE_RATIO",
			"OTEL_ENABLE_METRICS", "OTEL_METRICS_ENABLED",
		},
	},
	{
		name:     "Payments and starters",
		optional: true,
		keys: []string{
			"JWT_SECRET",
			"BLOG_AUTHOR_USER_IDS",
			"PAYMENTS_DRIVER",
			"STRIPE_SECRET_KEY", "STRIPE_PUBLISHABLE_KEY", "STRIPE_WEBHOOK_SECRET",
			"KLARNA_USERNAME", "KLARNA_PASSWORD", "KLARNA_NOTIFICATION_TOKEN", "KLARNA_API_URL",
			"SHOP_ADMIN_USER_IDS", "SHOP_SUPPORT_USER_IDS", "SHOP_WAREHOUSE_USER_IDS",
			"SHOP_CURRENCY", "SHOP_COUNTRY", "SHOP_LOCALE", "SHOP_MEDIA_DIR",
			"SHOP_SELLER_NAME", "SHOP_SELLER_ORG_NUMBER", "SHOP_SELLER_VAT_NUMBER",
			"SHOP_SELLER_ADDRESS", "SHOP_RECEIPTS_DIR", "SHOP_MAIL_DIR",
		},
	},
	{
		// Test-only database override injected via app.Env by tjotest (#401).
		name:     "Testing",
		optional: true,
		keys: []string{
			"TJOTEST_DSN",
		},
	},
}

// describeConfig reports which environment variables the project sets, which
// the framework recognises, and which are missing.
//
// Values are redacted. The point is to answer "is this configured", which an
// agent cannot determine from the code, without putting credentials into a
// transcript that will be sent to a model provider.
func describeConfig(root string) (string, error) {
	set := map[string]string{}

	data, err := os.ReadFile(filepath.Join(root, ".env"))
	if err != nil {
		return "", fmt.Errorf("no .env in %s: %w", root, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		set[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	var b strings.Builder
	for _, g := range configKeyGroups {
		if g.optional && !groupHasAnyKey(g, set) {
			continue
		}
		fmt.Fprintf(&b, "%s\n", g.name)
		for _, k := range g.keys {
			v, ok := set[k]
			switch {
			case !ok:
				fmt.Fprintf(&b, "  %-24s (not set)\n", k)
			case v == "":
				fmt.Fprintf(&b, "  %-24s (empty)\n", k)
			case isSecretKey(k):
				fmt.Fprintf(&b, "  %-24s (set, redacted)\n", k)
			default:
				fmt.Fprintf(&b, "  %-24s %s\n", k, v)
			}
		}
		b.WriteString("\n")
	}

	var unknown []string
	for k := range set {
		if !isKnownKey(k, configKeyGroups) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		fmt.Fprintf(&b, "Set in .env but not recognised by the framework:\n  %s\n",
			strings.Join(unknown, "\n  "))
	}

	return b.String(), nil
}

func groupHasAnyKey(g configKeyGroup, set map[string]string) bool {
	for _, k := range g.keys {
		if _, ok := set[k]; ok {
			return true
		}
	}
	return false
}

func isSecretKey(k string) bool {
	for _, marker := range []string{"KEY", "PASS", "SECRET", "TOKEN", "SID", "DSN"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

func isKnownKey(k string, groups []configKeyGroup) bool {
	for _, g := range groups {
		for _, known := range g.keys {
			if k == known {
				return true
			}
		}
	}
	return false
}

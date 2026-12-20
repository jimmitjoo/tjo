package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fatih/color"
)

func doAuth() error {
	rootPath := getRootPath()

	// The handlers send activation and reset links through
	// app.Background.Mail, which the core no longer fills by itself (issue
	// #97), so the email module has to be registered in bootstrap.go. Worked
	// out before anything is written: a bootstrap.go this cannot edit should
	// stop make auth, not leave it half applied and refusing a rerun.
	bootstrapFile := filepath.Join(rootPath, "bootstrap.go")
	bootstrapContent, err := os.ReadFile(bootstrapFile)
	if err != nil {
		return err
	}
	bootstrapOutput, err := registerEmailModule(bootstrapContent)
	if err != nil {
		return err
	}

	// Prompt for database if not configured
	dbType, err := promptForDatabase()
	if err != nil {
		return err
	}

	// Create required directories
	dirs := []string{
		rootPath + "/migrations",
		rootPath + "/data",
		rootPath + "/middleware",
		rootPath + "/handlers",
		rootPath + "/email",
		rootPath + "/views",
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	// migrations
	fileName := fmt.Sprintf("%d_create_auth_tables", time.Now().UnixMicro())
	var pathBuilder strings.Builder

	// Build upFile path
	pathBuilder.WriteString(rootPath)
	pathBuilder.WriteString("/migrations/")
	pathBuilder.WriteString(fileName)
	pathBuilder.WriteString(".up.sql")
	upFile := pathBuilder.String()

	// Build downFile path
	pathBuilder.Reset()
	pathBuilder.WriteString(rootPath)
	pathBuilder.WriteString("/migrations/")
	pathBuilder.WriteString(fileName)
	pathBuilder.WriteString(".down.sql")
	downFile := pathBuilder.String()

	// Build routesFile path
	pathBuilder.Reset()
	pathBuilder.WriteString(rootPath)
	pathBuilder.WriteString("/routes.go")
	routesFile := pathBuilder.String()

	// Map the driver name to the dialect family that actually has a migration.
	// This used to interpolate dbType straight into the filename, so `make auth`
	// failed outright on two of the four databases `tjo new -d` accepts:
	// sqlite had no file, and mariadb looked for one instead of reusing mysql's.
	dialect := migrationDialect(dbType)
	err = copyFileFromTemplate("templates/migrations/auth_tables."+dialect+".up.sql", upFile)
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/migrations/auth_tables."+dialect+".down.sql", downFile)
	if err != nil {
		return err
	}

	// run migrations
	err = doMigrate("up", "")
	if err != nil {
		return err
	}

	// create models
	err = copyFileFromTemplate("templates/data/user.go.txt", rootPath+"/data/user.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/data/token.go.txt", rootPath+"/data/token.go")
	if err != nil {
		return err
	}

	// create middleware
	err = copyFileFromTemplate("templates/middleware/auth.go.txt", rootPath+"/middleware/auth.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/middleware/auth-token.go.txt", rootPath+"/middleware/auth-token.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/middleware/remember.go.txt", rootPath+"/middleware/remember.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/handlers/auth-handlers.go.txt", rootPath+"/handlers/auth-handlers.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/handlers/totp-handlers.go.txt", rootPath+"/handlers/totp-handlers.go")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/handlers/social-handlers.go.txt", rootPath+"/handlers/social-handlers.go")
	if err != nil {
		return err
	}

	mailDir := filepath.Join(rootPath, "views", "mail")
	if err = ensureMailLayout(mailDir); err != nil {
		return err
	}
	for _, name := range []string{"welcome.html", "welcome.txt", "password-reset.html", "password-reset.txt"} {
		if err = copyFileFromTemplate("templates/mail/"+name, filepath.Join(mailDir, name)); err != nil {
			return err
		}
	}

	// Tests of the handlers just written, through the router with fakes. A
	// project that already has the file keeps its own.
	if testFile := filepath.Join(rootPath, "handlers", "auth_test.go"); !fileExists(testFile) {
		if err = copyFileFromTemplate("templates/tests/auth_test.go.txt", testFile); err != nil {
			return err
		}
	}
	if testFile := filepath.Join(rootPath, "handlers", "totp_test.go"); !fileExists(testFile) {
		if err = copyFileFromTemplate("templates/tests/totp_test.go.txt", testFile); err != nil {
			return err
		}
	}

	err = copyFileFromTemplate("templates/views/login.html", rootPath+"/views/login.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/2fa-recovery-codes.html", rootPath+"/views/2fa-recovery-codes.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/register.html", rootPath+"/views/register.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/forgot.html", rootPath+"/views/forgot.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/reset-password.html", rootPath+"/views/reset-password.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/2fa-setup.html", rootPath+"/views/2fa-setup.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/2fa-challenge.html", rootPath+"/views/2fa-challenge.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/2fa-disable.html", rootPath+"/views/2fa-disable.html")
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/views/user-security.html", rootPath+"/views/user-security.html")
	if err != nil {
		return err
	}

	// read models.go
	modelsContent, err := os.ReadFile(rootPath + "/data/models.go")
	if err != nil {
		return err
	}

	// check if auth models are already added
	if bytes.Contains(modelsContent, []byte("// authentication models - added by make auth command")) {
		return errors.New("auth models are probably already added to data/models.go")
	}

	// copy data/auth.models.txt into a variable
	authModels, err := templateFS.ReadFile("templates/data/auth.models.txt")
	if err != nil {
		return err
	}

	returnAuthModels, err := templateFS.ReadFile("templates/data/return.auth.models.txt")
	if err != nil {
		return err
	}

	// find the line with 'return models' in modelsContent
	output := bytes.Replace(modelsContent, []byte("type Models struct {"), []byte("type Models struct {\n\t"+string(authModels)+"\n"), 1)
	output = bytes.Replace(output, []byte("return Models{"), []byte("return Models{\n\t"+string(returnAuthModels)+"\n\t"), 1)
	if err = os.WriteFile(rootPath+"/data/models.go", output, 0644); err != nil {
		return err
	}

	// read routes.go
	routesContent, err := os.ReadFile(routesFile)
	if err != nil {
		return err
	}

	// check if auth routes are already added
	if bytes.Contains(routesContent, []byte("// authentication routes - added by make auth command")) {
		return errors.New("auth routes are probably already added to routes.go")
	}

	// copy templates/auth.routes.txt into a variable
	authRoutes, err := templateFS.ReadFile("templates/auth.routes.txt")
	if err != nil {
		return err
	}

	// copy templates/2fa.routes.txt into a variable
	tfaRoutes, err := templateFS.ReadFile("templates/2fa.routes.txt")
	if err != nil {
		return err
	}

	// copy templates/social.routes.txt into a variable
	socialRoutes, err := templateFS.ReadFile("templates/social.routes.txt")
	if err != nil {
		return err
	}

	// Insert before the router is returned.
	//
	// The marker used to be "return route.App.Routes", which the routes.go
	// template has not contained for several releases -- so make auth wrote the
	// handlers, wrote nothing to routes.go, and reported success. Every project
	// scaffolded in that window had a complete authentication system that no
	// URL reached. The scaffold job did not catch it because unreachable
	// handlers compile perfectly.
	//
	// Failing loudly now, because "generated an auth system you cannot log in
	// to" is not an outcome worth reporting as done.
	const returnMarker = "return a.App.HTTP.Router"

	if !bytes.Contains(routesContent, []byte(returnMarker)) {
		return fmt.Errorf("could not find %q in routes.go, so the authentication routes were not added -- add them by hand or restore the generated routes() function", returnMarker)
	}

	routesOutput, err := insertAuthMiddleware(routesContent)
	if err != nil {
		return err
	}
	routesOutput = bytes.Replace(routesOutput, []byte(returnMarker),
		[]byte(string(authRoutes)+"\n"+string(tfaRoutes)+"\n"+string(socialRoutes)+"\n\t"+returnMarker), 1)

	if err = os.WriteFile(routesFile, routesOutput, 0644); err != nil {
		return err
	}

	if err = os.WriteFile(bootstrapFile, bootstrapOutput, 0644); err != nil {
		return err
	}

	color.Yellow("  - users and tokens migrations created and ran")
	color.Yellow("  - user and token models created")
	color.Yellow("  - auth middleware created")
	color.Yellow("  - 2FA (TOTP) support included")
	color.Yellow("  - social sign-in wired up; add a provider's credentials to .env to switch it on")
	color.Yellow("")
	color.Yellow("Don't forget to add user and token models in data/models.go, and to add appropriate middlewares to your routes.")
	color.Yellow("Users turn 2FA on and off at /user/security")

	return nil
}

// migrationDialect maps a driver name to the migration file family it shares.
func migrationDialect(dbType string) string {
	switch strings.ToLower(dbType) {
	case "postgres", "postgresql", "pgx":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "sqlite", "sqlite3":
		return "sqlite"
	default:
		return strings.ToLower(dbType)
	}
}

// Where make auth puts its middleware in routes.go. chi panics if a middleware
// is registered after a route, so it has to land above the first one.
//
// Skeletons up to v0.14.0 mounted security.SecureMiddleware at the top of
// routes() and the middleware goes after that line, so the security layer
// stays outermost. From issue #93 the framework mounts the security layer
// itself and the skeleton no longer has the line. There the middleware becomes
// the first thing in routes(), found by parsing the file. Both are accepted,
// because a new CLI meets old projects.
const (
	legacyMiddlewareMarker = "a.App.HTTP.Router.Use(security.SecureMiddleware(a.securityConfig()))"
	chiImport              = `"github.com/go-chi/chi/v5"`
)

const authMiddleware = `// Negotiates the reader's language from Accept-Language, a ?lang= parameter
	// or a cookie, and puts it in the request context. Without it every
	// framework-produced string -- validation, flash messages, the admin panel
	// -- comes out in the fallback language.
	a.App.HTTP.Router.Use(i18n.Default().Middleware)

	// Logs a returning visitor back in from their remember cookie, renewing the
	// session as it does. Registered here because chi requires every middleware
	// to be declared before the first route.
	a.App.HTTP.Router.Use(a.Middleware.CheckRemember)`

// insertAuthMiddleware adds the i18n and remember-me middleware, and the i18n
// import they need, to a routes.go.
func insertAuthMiddleware(routes []byte) ([]byte, error) {
	// Next to the chi import, which every skeleton has, so the block stays
	// gofmt-clean: chi, i18n, then security where an old skeleton has it.
	if !bytes.Contains(routes, []byte(chiImport)) {
		return nil, fmt.Errorf("could not find the %s import in routes.go, so the remember-me middleware was not added", chiImport)
	}
	routes = bytes.Replace(routes, []byte(chiImport),
		[]byte(chiImport+"\n\t\"github.com/jimmitjoo/tjo/i18n\""), 1)

	// Behind a line that is itself a middleware, nothing above can be a route:
	// the application would not have started.
	if bytes.Contains(routes, []byte(legacyMiddlewareMarker)) {
		return bytes.Replace(routes, []byte(legacyMiddlewareMarker),
			[]byte(legacyMiddlewareMarker+"\n\n\t"+authMiddleware), 1), nil
	}

	// Otherwise first in the function. This used to go above the skeleton's
	// "// Public routes" comment, which held only until somebody added a route
	// above that comment: make auth succeeded, the project built, and the
	// application panicked at start.
	body, err := routesBodyStart(routes)
	if err != nil {
		return nil, fmt.Errorf("%w, so the remember-me middleware was not added -- add a.App.HTTP.Router.Use(a.Middleware.CheckRemember) above your first route", err)
	}
	out := append([]byte{}, routes[:body]...)
	out = append(out, "\n\t"+authMiddleware+"\n"...)
	return append(out, routes[body:]...), nil
}

// routesBodyStart returns the offset just past the opening brace of the routes
// method.
func routesBodyStart(src []byte) (int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "routes.go", src, parser.SkipObjectResolution)
	if err != nil {
		return 0, fmt.Errorf("could not parse routes.go: %w", err)
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Name.Name == "routes" && fn.Body != nil {
			return fset.Position(fn.Body.Lbrace).Offset + 1, nil
		}
	}
	return 0, errors.New("could not find the routes method in routes.go")
}

// registerEmailModule passes email.NewModule() to the application in a
// bootstrap.go: inside tjo.WithModules in a tjo.New call, which it adds when
// there is none, or, in a bootstrap.go from before #178, as an argument of
// app.New.
func registerEmailModule(bootstrap []byte) ([]byte, error) {
	const (
		tjoImport   = `"github.com/jimmitjoo/tjo"`
		emailImport = `"github.com/jimmitjoo/tjo/email"`
		module      = "email.NewModule()"
	)
	addImport := func(src []byte) []byte {
		return bytes.Replace(src, []byte(tjoImport), []byte(tjoImport+"\n\t"+emailImport), 1)
	}

	if loc := regexp.MustCompile(`tjo\.New\(path`).FindIndex(bootstrap); loc != nil && bytes.Contains(bootstrap, []byte(tjoImport)) {
		open := loc[0] + len("tjo.New")
		args := callArgs(bootstrap[open:])
		if bytes.Contains(args, []byte(module)) {
			return bootstrap, nil
		}
		if at := bytes.Index(args, []byte("tjo.WithModules(")); at >= 0 {
			wmOpen := open + at + len("tjo.WithModules")
			wmClose := wmOpen + len(callArgs(bootstrap[wmOpen:])) - 1
			return addImport(appendArg(bootstrap, wmOpen, wmClose, module)), nil
		}
		return addImport(appendArg(bootstrap, open, open+len(args)-1, "tjo.WithModules("+module+")")), nil
	}

	call := regexp.MustCompile(`app\.New\(path(, )?`)
	loc := call.FindIndex(bootstrap)
	if loc == nil || !bytes.Contains(bootstrap, []byte(tjoImport)) {
		return nil, fmt.Errorf("could not find tjo.New(path...) in bootstrap.go, so the email module was not registered -- pass tjo.WithModules(%s) to tjo.New, or sign-up and password-reset mail fails with tjo.ErrNoMailer", module)
	}

	// Already registered, judged by the call itself, to its closing
	// parenthesis and over as many lines as it takes: the skeleton names the
	// module in a comment, which is not a registration.
	if bytes.Contains(callArgs(bootstrap[loc[0]:]), []byte(module)) {
		return bootstrap, nil
	}

	var out []byte
	out = append(out, bootstrap[:loc[1]]...)
	if loc[1]-loc[0] == len("app.New(path") {
		out = append(out, ", "+module...)
	} else {
		out = append(out, module+", "...)
	}
	out = append(out, bootstrap[loc[1]:]...)

	return addImport(out), nil
}

// appendArg adds arg as the last argument of the call whose parentheses are
// at open and closing in src: on a line of its own when the call is spread
// over lines, as gofmt leaves it, else after a comma.
func appendArg(src []byte, open, closing int, arg string) []byte {
	var out []byte
	lineStart := bytes.LastIndexByte(src[:closing], '\n') + 1
	if lineStart > open && len(bytes.TrimSpace(src[lineStart:closing])) == 0 {
		indent := string(src[lineStart:closing]) + "\t"
		out = append(out, src[:lineStart]...)
		out = append(out, indent+arg+",\n"...)
		return append(out, src[lineStart:]...)
	}
	sep := ", "
	if len(bytes.TrimSpace(src[open+1:closing])) == 0 {
		sep = ""
	}
	out = append(out, src[:closing]...)
	out = append(out, sep+arg...)
	return append(out, src[closing:]...)
}

// callArgs returns a call from its opening parenthesis to the matching close.
func callArgs(src []byte) []byte {
	depth := 0
	for i, c := range src {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return src[:i+1]
			}
		}
	}
	return src
}

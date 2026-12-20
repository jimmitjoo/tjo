package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/gertd/go-pluralize"
	"github.com/iancoleman/strcase"
	"github.com/jimmitjoo/tjo/core"
	"github.com/joho/godotenv"
)

// promptForDatabase asks the user to select a database if none is configured
func promptForDatabase() (string, error) {
	if cfg != nil && cfg.DBType != "" {
		return cfg.DBType, nil
	}

	color.Yellow("No database configured. Please select one:")
	fmt.Println("  1) postgres")
	fmt.Println("  2) mysql")
	fmt.Println("  3) mariadb")
	fmt.Println("  4) sqlite")
	fmt.Print("\nEnter choice [1-4]: ")

	reader := bufio.NewReader(os.Stdin)
	input, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}

	input = strings.TrimSpace(input)

	var dbType string
	switch input {
	case "1", "postgres":
		dbType = "postgres"
	case "2", "mysql":
		dbType = "mysql"
	case "3", "mariadb":
		dbType = "mariadb"
	case "4", "sqlite":
		dbType = "sqlite"
	default:
		return "", errors.New("invalid selection")
	}

	// Update .env file
	if err := updateEnvDatabase(dbType); err != nil {
		color.Yellow("Warning: Could not update .env file: %v", err)
	} else {
		color.Green("Updated .env with DATABASE_TYPE=%s", dbType)
		// Fill only empty process env vars from .env so subsequent steps in
		// this command (such as doAuth's doMigrate) see the new DATABASE_TYPE
		// and DATABASE_NAME without clobbering shell-exported values like
		// DATABASE_PASS or DATABASE_HOST.
		if vals, err := godotenv.Read(filepath.Join(getRootPath(), ".env")); err == nil {
			for k, v := range vals {
				if os.Getenv(k) == "" && v != "" {
					_ = os.Setenv(k, v)
				}
			}
		}
		if reloaded, err := core.LoadCLIConfig(); err == nil {
			cfg = reloaded
		}
	}

	// Update cfg so subsequent operations use the new db type
	if cfg != nil {
		cfg.DBType = dbType
	}

	return dbType, nil
}

// defaultDatabaseName derives the default database name from go.mod's module
// path (last path segment, matching `tjo new`) or falls back to the directory
// name when go.mod is absent.
func defaultDatabaseName(rootPath string) string {
	if data, err := os.ReadFile(filepath.Join(rootPath, "go.mod")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "module ") {
				mod := strings.TrimSpace(strings.TrimPrefix(line, "module "))
				mod = strings.Trim(mod, `"`)
				if idx := strings.LastIndex(mod, "/"); idx >= 0 {
					mod = mod[idx+1:]
				}
				if mod != "" {
					return strings.ToLower(mod)
				}
			}
		}
	}

	abs, err := filepath.Abs(rootPath)
	if err != nil {
		return strings.ToLower(filepath.Base(rootPath))
	}
	return strings.ToLower(filepath.Base(abs))
}

// updateEnvDatabase updates the database settings in the .env file.
func updateEnvDatabase(dbType string) error {
	rootPath := getRootPath()
	envFile := filepath.Join(rootPath, ".env")

	content, err := os.ReadFile(envFile)
	if err != nil {
		return err
	}

	lines := strings.Split(string(content), "\n")
	updated := false
	hasName := false
	dbName := defaultDatabaseName(rootPath)

	dbConfigs := map[string]struct {
		host    string
		port    string
		sslMode string
	}{
		"postgres": {"localhost", "5432", "disable"},
		"mysql":    {"localhost", "3306", ""},
		"mariadb":  {"localhost", "3306", ""},
		"sqlite":   {"", "", ""},
	}

	config := dbConfigs[dbType]

	for i, line := range lines {
		if strings.HasPrefix(line, "DATABASE_TYPE=") {
			lines[i] = "DATABASE_TYPE=" + dbType
			updated = true
		} else if strings.HasPrefix(line, "DATABASE_NAME=") {
			hasName = true
			if strings.TrimSpace(strings.TrimPrefix(line, "DATABASE_NAME=")) == "" && dbName != "" {
				lines[i] = "DATABASE_NAME=" + dbName
			}
		} else if strings.HasPrefix(line, "DATABASE_HOST=") && config.host != "" {
			lines[i] = "DATABASE_HOST=" + config.host
		} else if strings.HasPrefix(line, "DATABASE_PORT=") && config.port != "" {
			lines[i] = "DATABASE_PORT=" + config.port
		} else if strings.HasPrefix(line, "DATABASE_SSL_MODE=") && config.sslMode != "" {
			lines[i] = "DATABASE_SSL_MODE=" + config.sslMode
		}
	}

	if !updated {
		return errors.New(".env file does not contain DATABASE_TYPE")
	}
	if !hasName && dbName != "" {
		lines = append(lines, "DATABASE_NAME="+dbName)
	}

	return os.WriteFile(envFile, []byte(strings.Join(lines, "\n")), 0644)
}

// writesFrameworkCode lists the generators whose output is Go written against
// the framework. key, migration, locale, docker and deploy write nothing that
// a framework version can break.
var writesFrameworkCode = map[string]bool{
	"auth": true, "mail": true, "handler": true, "model": true, "session": true,
	"api-controller": true, "controller": true, "middleware": true, "test": true,
	"listener": true, "factory": true,
}

type makeCommand struct {
	name string
	args string
	help string
	run  func(arg3 string) error
}

// makeCommands is the single table used by both doMake and showHelp, so a new
// generator cannot be added without appearing in `tjo help`.
func makeCommands() []makeCommand {
	return []makeCommand{
		{name: "key", help: "generates a 32-character encryption key", run: func(string) error { handleKey(); return nil }},
		{name: "auth", help: "creates authentication system", run: func(string) error { return doAuth() }},
		{name: "handler", args: "<name>", help: "creates a new handler", run: doHandler},
		{name: "controller", args: "<name>", help: "creates a resource controller", run: doResourceController},
		{name: "api-controller", args: "<name>", help: "creates a JSON API controller", run: doAPIController},
		{name: "middleware", args: "<name>", help: "creates a middleware", run: doMiddleware},
		{name: "model", args: "<name> [--tenant|--shared]", help: "creates a new model; --tenant makes its table a tenant's (#171)", run: doModel},
		{name: "columns", args: "[table]", help: "regenerates column constants from the database", run: doMakeColumns},
		{name: "migration", args: "<name>", help: "creates up/down migrations", run: doMigration},
		{name: "factory", args: "<name>", help: "creates a test factory", run: doFactory},
		{name: "event", args: "<name>", help: "creates a domain event", run: doEvent},
		{name: "listener", args: "<name>", help: "creates an event listener", run: doListener},
		{name: "policy", args: "<name>", help: "creates an authorization policy and its test", run: doPolicy},
		{name: "session", help: "creates session table", run: func(string) error { return doSession() }},
		{name: "mail", args: "<name>", help: "creates email template", run: doMail},
		{name: "locale", args: "<tag>", help: "creates an i18n message catalogue", run: doLocale},
		{name: "ts", args: "[-o <file>] <spec>", help: "generates TypeScript types from an OpenAPI document", run: doMakeTS},
		{name: "test", args: "<name>", help: "creates a test file", run: doTest},
		{name: "docker", help: "creates Dockerfile and docker-compose config", run: func(string) error { return doDocker() }},
		{name: "deploy", help: "creates deploy.sh, GitHub Actions workflow and Makefile", run: func(string) error { return doMakeDeployScripts() }},
	}
}

// makeArgs is make's subcommand and everything after it, from the command
// line, so a generator's flags reach it.
func makeArgs(osArgs []string) (sub string, rest []string) {
	if len(osArgs) < 3 {
		return "", nil
	}
	return osArgs[2], osArgs[3:]
}

func doMake(arg2 string, args ...string) error {
	arg3 := ""
	if len(args) > 0 {
		arg3 = args[0]
	}
	if writesFrameworkCode[arg2] {
		pinned, err := pinnedFrameworkVersion()
		if err != nil {
			return err
		}
		if err := requireFrameworkAtLeast(getRootPath(), pinned); err != nil {
			return err
		}
	}

	if arg2 == "model" {
		return doModelArgs(args)
	}
	for _, cmd := range makeCommands() {
		if cmd.name == arg2 {
			return cmd.run(arg3)
		}
	}

	return errors.New("Unknown subcommand " + arg2)
}

func handleKey() {
	rnd := core.RandomString(32)
	color.Green("Your new encryption key is: %s", rnd)
}

// getRootPath returns the root path, falling back to current directory if cfg is nil
func getRootPath() string {
	if cfg != nil && cfg.RootPath != "" {
		return cfg.RootPath
	}
	// Fallback to current directory for tests
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

func doHandler(name string) error {
	if name == "" {
		return errors.New("you must give the handler a name")
	}

	rootPath := getRootPath()

	// Create handlers directory if needed
	if err := os.MkdirAll(rootPath+"/handlers", 0755); err != nil {
		return err
	}

	fileName := rootPath + "/handlers/" + strings.ToLower(name) + ".go"
	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	data, err := templateFS.ReadFile("templates/handlers/handler.go.txt")
	if err != nil {
		return err
	}

	handler := string(data)
	handler = strings.ReplaceAll(handler, "$HANDLERNAME$", strcase.ToCamel(name))

	err = os.WriteFile(fileName, []byte(handler), 0644)
	if err != nil {
		return err
	}

	// A test that goes through the router, which the generated tests used to
	// skip until someone wrote a setupTestApp (issue #96).
	testFileName := rootPath + "/handlers/" + strings.ToLower(name) + "_test.go"
	if fileExists(testFileName) {
		return nil
	}
	return os.WriteFile(testFileName, []byte(handlerTest(name)), 0644)
}

// handlerTest is the generated test for handler name.
func handlerTest(name string) string {
	test, err := templateFS.ReadFile("templates/tests/handler_test.go.txt")
	if err != nil {
		panic(err) // embedded at build time
	}
	return strings.NewReplacer(
		"$HANDLERNAME$", strcase.ToCamel(name),
		"$HANDLERPATH$", strcase.ToKebab(name),
	).Replace(string(test))
}

func doPolicy(name string) error {
	if name == "" {
		return errors.New("you must give the policy a name")
	}

	rootPath := getRootPath()
	dir := filepath.Join(rootPath, "policies")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	plur := pluralize.NewClient()
	camel := strcase.ToCamel(name)
	snake := strcase.ToSnake(name)
	resource := strings.ToLower(plur.Plural(snake))

	fileName := filepath.Join(dir, snake+"_policy.go")
	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	data, err := templateFS.ReadFile("templates/policies/policy.go.txt")
	if err != nil {
		return err
	}
	replacer := strings.NewReplacer(
		"$POLICYNAME$", camel,
		"$POLICYRESOURCE$", resource,
	)
	if err := os.WriteFile(fileName, []byte(replacer.Replace(string(data))), 0644); err != nil {
		return err
	}

	testFileName := filepath.Join(dir, snake+"_policy_test.go")
	if fileExists(testFileName) {
		return nil
	}
	testData, err := templateFS.ReadFile("templates/tests/policy_test.go.txt")
	if err != nil {
		return err
	}
	return os.WriteFile(testFileName, []byte(replacer.Replace(string(testData))), 0644)
}

func doMigration(name string) error {
	if name == "" {
		return errors.New("migration name is required")
	}

	// Prompt for database if not configured
	dbType, err := promptForDatabase()
	if err != nil {
		return err
	}
	fileName := fmt.Sprintf("%d_%s.%s", time.Now().UnixMicro(), name, dbType)

	rootPath := getRootPath()

	// Create migrations directory if needed
	if err := os.MkdirAll(rootPath+"/migrations", 0755); err != nil {
		return err
	}

	migrationUpFile := rootPath + "/migrations/" + fileName + ".up.sql"
	migrationDownFile := rootPath + "/migrations/" + fileName + ".down.sql"

	err = copyFileFromTemplate("templates/migrations/migration."+migrationDialect(dbType)+".up.sql", migrationUpFile)
	if err != nil {
		return err
	}

	err = copyFileFromTemplate("templates/migrations/migration."+migrationDialect(dbType)+".down.sql", migrationDownFile)
	if err != nil {
		return err
	}

	err = reformatMigration(migrationUpFile, name)
	if err != nil {
		return err
	}

	err = reformatMigration(migrationDownFile, name)
	if err != nil {
		return err
	}

	return nil
}

func reformatMigration(migrationFile string, tableName string) error {
	content, err := os.ReadFile(migrationFile)
	if err != nil {
		return err
	}

	if bytes.Contains(content, []byte("TABLENAME")) {
		content = bytes.ReplaceAll(content, []byte("TABLENAME"), []byte(tableName))
		if err = os.WriteFile(migrationFile, content, 0644); err != nil {
			return err
		}
	}

	return nil
}

func doModel(name string) error { return doModelWith(name, tenancyDefault) }

// doModelWith is make model, told whether the table is a tenant's (#171).
func doModelWith(name string, tenancy modelTenancy) error {
	if name == "" {
		return errors.New("model name is required")
	}

	modelFileBase, modelCamelName, modelCamelNamePlural, tableName := resolveModelAndTable(name)

	rootPath := getRootPath()

	// Create data directory if needed
	if err := os.MkdirAll(rootPath+"/data", 0755); err != nil {
		return err
	}

	fileName := rootPath + "/data/" + modelFileBase + ".go"
	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}
	colsFileName := rootPath + "/data/" + modelFileBase + "_columns.go"
	if err := checkWritableColumnsFile(rootPath, colsFileName); err != nil {
		return err
	}

	cols, foundTable, fromDB := introspectProjectTable(rootPath, tableName, strings.ToLower(name))
	if fromDB {
		tableName = foundTable
	} else {
		cols = defaultModelColumns()
	}

	// Before any file is written: a tenant's table the app cannot scope
	// would be queried unscoped (#171).
	plan, err := planTenancy(rootPath, tenancy)
	if err != nil {
		return err
	}
	tenantCol := ""
	if plan.owned {
		tenantCol = plan.column
		if fromDB && !hasColumn(cols, tenantCol) {
			return fmt.Errorf("table %s has no %s column, so its rows name no tenant: add the column, or pass --shared", tableName, tenantCol)
		}
		if !fromDB {
			cols = withTenantColumn(cols, tenantCol)
		}
	}

	td := buildModelTemplateData(modelCamelName, tableName, cols)
	if err := checkPackageCollisions(filepath.Join(rootPath, "data"), colsFileName, modelAndColumnPackageDecls(td)); err != nil {
		return err
	}

	modelSrc, err := renderModelSource(modelCamelName, tableName, cols, fromDB, tenantCol)
	if err != nil {
		return err
	}
	colsSrc, err := renderColumnsSource(modelCamelName, tableName, cols)
	if err != nil {
		return err
	}

	if err := copyDataToFile(modelSrc, fileName); err != nil {
		return err
	}
	color.Green(modelCamelName+" created: %s", fileName)

	if err := os.WriteFile(colsFileName, colsSrc, 0644); err != nil {
		return err
	}
	color.Green(modelCamelName+" columns created: %s", colsFileName)

	if err := plan.apply(rootPath, tableName); err != nil {
		return err
	}
	switch {
	case plan.owned:
		color.Green("%s: tenant-owned (%s)", tableName, tenancyFile)
	case plan.announce:
		color.Green("%s: shared", tableName)
	}

	// When the table already exists in the configured database, skip creating a
	// duplicate create_<table>_table migration (#396).
	if !fromDB {
		// create a migration for the model - prompt for database if not configured
		dbType, err := promptForDatabase()
		if err != nil {
			color.Yellow("Skipping migration creation: %v", err)
			return nil
		}

		// A project that has not run yet has no migrations directory: before
		// issue #95 it was tjo.New that created it, on first boot.
		if err := os.MkdirAll(rootPath+"/migrations", 0755); err != nil {
			return err
		}

		migrationFileName := fmt.Sprintf("%d_%s.%s", time.Now().UnixMicro(), "create_"+tableName+"_table", dbType)

		migrationUpFile := rootPath + "/migrations/" + migrationFileName + ".up.sql"
		migrationDownFile := rootPath + "/migrations/" + migrationFileName + ".down.sql"

		err = copyFileFromTemplate("templates/migrations/migration."+migrationDialect(dbType)+".up.sql", migrationUpFile)
		if err != nil {
			return err
		}

		err = copyFileFromTemplate("templates/migrations/migration."+migrationDialect(dbType)+".down.sql", migrationDownFile)
		if err != nil {
			return err
		}

		err = reformatMigration(migrationUpFile, tableName)
		if err != nil {
			return err
		}
		if plan.owned {
			if err := tenantMigrationLines(migrationUpFile, migrationDialect(dbType), tableName, tenantCol); err != nil {
				return err
			}
		}

		err = reformatMigration(migrationDownFile, tableName)
		if err != nil {
			return err
		}

		color.Green("Migrations for model %s created: %s", modelCamelName, migrationFileName)
	}

	// add model to models.go
	modelsContent, err := os.ReadFile(rootPath + "/data/models.go")
	if err != nil {
		return err
	}

	// replace stubfile with the new model
	if bytes.Contains(modelsContent, []byte(modelCamelName)) {
		return errors.New(modelCamelName + " already exists in models.go")
	}

	modelsContent = bytes.Replace(modelsContent, []byte("type Models struct {"), []byte("type Models struct {\n\t"+modelCamelNamePlural+" "+modelCamelName+"Model\n"), 1)
	modelsContent = bytes.Replace(modelsContent, []byte("return Models{"), []byte("return Models{\n\t\t"+modelCamelNamePlural+": "+modelCamelName+"Model{db: db},\n"), 1)
	if err = os.WriteFile(rootPath+"/data/models.go", modelsContent, 0644); err != nil {
		return err
	}

	color.Green(modelCamelName + " added to models.go")

	return nil
}

// doAPIController creates a new API controller
func doAPIController(name string) error {
	if name == "" {
		return errors.New("you must give the API controller a name")
	}

	rootPath := getRootPath()
	controllerName := strcase.ToCamel(name)
	fileName := rootPath + "/controllers/" + strings.ToLower(name) + "_controller.go"

	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	data, err := templateFS.ReadFile("templates/controllers/api-controller.go.txt")
	if err != nil {
		return err
	}

	controller := string(data)
	controller = strings.ReplaceAll(controller, "$CONTROLLERNAME$", controllerName)
	controller = strings.ReplaceAll(controller, "$CONTROLLERNAME_LOWER$", strings.ToLower(name))
	controller = strings.ReplaceAll(controller, "$MODEL_NAME$", controllerName)
	controller = strings.ReplaceAll(controller, "$ROUTE_PREFIX$", pluralize.NewClient().Plural(strings.ToLower(name)))

	// Create controllers directory if it doesn't exist
	if err := os.MkdirAll(rootPath+"/controllers", 0755); err != nil {
		return err
	}

	err = os.WriteFile(fileName, []byte(controller), 0644)
	if err != nil {
		return err
	}

	color.Green("API Controller created: %s", fileName)

	// Also create the test file
	testFileName := rootPath + "/controllers/" + strings.ToLower(name) + "_controller_test.go"

	testData, err := templateFS.ReadFile("templates/tests/api_controller_test.go.txt")
	if err == nil {
		test := string(testData)
		test = strings.ReplaceAll(test, "$CONTROLLERNAME$", controllerName)
		test = strings.ReplaceAll(test, "$ROUTE_PREFIX$", pluralize.NewClient().Plural(strings.ToLower(name)))

		err = os.WriteFile(testFileName, []byte(test), 0644)
		if err == nil {
			color.Green("Test file created: %s", testFileName)
		}
	}

	return nil
}

// doResourceController creates a new resource controller
func doResourceController(name string) error {
	if name == "" {
		return errors.New("you must give the resource controller a name")
	}

	rootPath := getRootPath()
	controllerName := strcase.ToCamel(name)
	fileName := rootPath + "/handlers/" + strings.ToLower(name) + "_handlers.go"

	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	data, err := templateFS.ReadFile("templates/controllers/resource-controller.go.txt")
	if err != nil {
		return err
	}

	controller := string(data)
	controller = strings.ReplaceAll(controller, "$CONTROLLERNAME$", controllerName)
	controller = strings.ReplaceAll(controller, "$CONTROLLERNAME_LOWER$", strings.ToLower(name))

	err = os.WriteFile(fileName, []byte(controller), 0644)
	if err != nil {
		return err
	}

	color.Green("Resource Controller created: %s", fileName)

	// Also create the test file
	testFileName := rootPath + "/handlers/" + strings.ToLower(name) + "_handlers_test.go"

	testData, err := templateFS.ReadFile("templates/tests/resource_test.go.txt")
	if err == nil {
		test := string(testData)
		test = strings.ReplaceAll(test, "$CONTROLLERNAME$", controllerName)
		test = strings.ReplaceAll(test, "$CONTROLLERNAME_LOWER$", strings.ToLower(name))

		err = os.WriteFile(testFileName, []byte(test), 0644)
		if err == nil {
			color.Green("Test file created: %s", testFileName)
		}
	}

	return nil
}

// doMiddleware creates a new middleware
func doMiddleware(name string) error {
	if name == "" {
		return errors.New("you must give the middleware a name")
	}

	rootPath := getRootPath()
	middlewareName := strcase.ToCamel(name)
	fileName := rootPath + "/middleware/" + strings.ToLower(name) + ".go"

	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	// Create middleware directory if it doesn't exist
	if err := os.MkdirAll(rootPath+"/middleware", 0755); err != nil {
		return err
	}

	var templateName string
	if strings.ToLower(name) == "cors" {
		templateName = "templates/middleware/cors.go.txt"
	} else {
		templateName = "templates/middleware/middleware.go.txt"
	}

	data, err := templateFS.ReadFile(templateName)
	if err != nil {
		return err
	}

	middleware := string(data)
	middleware = strings.ReplaceAll(middleware, "$MIDDLEWARENAME$", middlewareName)
	middleware = strings.ReplaceAll(middleware, "$MIDDLEWARE_DESCRIPTION$", "performs "+strings.ToLower(name)+" middleware logic")

	err = os.WriteFile(fileName, []byte(middleware), 0644)
	if err != nil {
		return err
	}

	color.Green("Middleware created: %s", fileName)
	return nil
}

// doTest creates a test file for existing handlers/controllers
func doTest(name string) error {
	if name == "" {
		return errors.New("you must specify what to create a test for")
	}

	rootPath := getRootPath()
	fileName := rootPath + "/handlers/" + strings.ToLower(name) + "_test.go"

	if fileExists(fileName) {
		return errors.New(fileName + " already exists.")
	}

	err := os.WriteFile(fileName, []byte(handlerTest(name)), 0644)
	if err != nil {
		return err
	}

	color.Green("Test file created: %s", fileName)
	return nil
}

// dockerFileSpecs is the single list of files doDocker writes, in stable order,
// shared with the tjo_setup_docker MCP reply so the two cannot drift (#319).
var dockerFileSpecs = []struct {
	fileName     string
	templatePath string
}{
	{"Dockerfile", "templates/docker/Dockerfile.txt"},
	{"Dockerfile.dev", "templates/docker/Dockerfile.dev.txt"},
	{"docker-compose.yml", "templates/docker/docker-compose.yml.txt"},
	{"docker-compose.dev.yml", "templates/docker/docker-compose.dev.yml.txt"},
	{"nginx.conf", "templates/docker/nginx.conf.txt"},
	{".air.toml", "templates/docker/air.toml.txt"},
}

func dockerFileNames() []string {
	out := make([]string, len(dockerFileSpecs))
	for i, spec := range dockerFileSpecs {
		out[i] = spec.fileName
	}
	return out
}

// doDocker creates Docker configuration files
func doDocker() error {
	rootPath := getRootPath()
	for _, spec := range dockerFileSpecs {
		fileName := spec.fileName
		templatePath := spec.templatePath
		filePath := rootPath + "/" + fileName

		if fileExists(filePath) {
			color.Yellow("File %s already exists, skipping...", fileName)
			continue
		}

		data, err := templateFS.ReadFile(templatePath)
		if err != nil {
			return err
		}

		content := string(data)
		// Replace placeholders with actual app name
		var appName string
		if cfg != nil && cfg.AppName != "" {
			appName = strings.ToLower(cfg.AppName)
		} else {
			appName = "testapp"
		}
		content = strings.ReplaceAll(content, "$APPNAME", appName)
		content = strings.ReplaceAll(content, "$PORT", os.Getenv("PORT"))

		err = os.WriteFile(filePath, []byte(content), 0644)
		if err != nil {
			return err
		}

		color.Green("Docker file created: %s", fileName)
	}

	return nil
}

// doMakeDeployScripts creates deployment scripts and configuration.
//
// This is `tjo make deploy`, which writes a deploy.sh, a GitHub Actions
// workflow and a Makefile into the project. It is unrelated to `tjo deploy`,
// which ships the app itself; the name is qualified so the two do not collide.
func doMakeDeployScripts() error {
	files := map[string]string{
		"deploy.sh":                    "templates/deploy/deploy.sh.txt",
		".github/workflows/deploy.yml": "templates/deploy/github-actions.yml.txt",
		"Makefile":                     "templates/deploy/Makefile.txt",
	}

	rootPath := getRootPath()
	for fileName, templatePath := range files {
		filePath := rootPath + "/" + fileName

		// Create directory if it doesn't exist
		dir := rootPath + "/" + strings.Join(strings.Split(fileName, "/")[:len(strings.Split(fileName, "/"))-1], "/")
		if dir != rootPath+"/" {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return err
			}
		}

		if fileExists(filePath) {
			color.Yellow("File %s already exists, skipping...", fileName)
			continue
		}

		data, err := templateFS.ReadFile(templatePath)
		if err != nil {
			return err
		}

		content := string(data)
		// Replace placeholders with actual app name
		var appName string
		if cfg != nil && cfg.AppName != "" {
			appName = strings.ToLower(cfg.AppName)
		} else {
			appName = "testapp"
		}
		content = strings.ReplaceAll(content, "$APPNAME", appName)
		content = strings.ReplaceAll(content, "$GITHUB_REPOSITORY", "user/"+appName)
		content = strings.ReplaceAll(content, "$SERVER_NAME", appName+".com")

		// Make deploy.sh executable
		var fileMode os.FileMode = 0644
		if fileName == "deploy.sh" {
			fileMode = 0755
		}

		err = os.WriteFile(filePath, []byte(content), fileMode)
		if err != nil {
			return err
		}

		color.Green("Deploy file created: %s", fileName)
	}

	return nil
}

// frameworkRequirement matches the framework's own line in a go.mod, in a
// require block or on its own, and not a submodule's.
var frameworkRequirement = regexp.MustCompile(`(?m)^\s*(?:require\s+)?github\.com/jimmitjoo/tjo\s+(v\d+\.\d+\.\d+)`)

// frameworkReplaced matches a replace directive for the framework itself.
var frameworkReplaced = regexp.MustCompile(`(?m)^\s*(?:replace\s+)?github\.com/jimmitjoo/tjo\s+(?:v\S+\s+)?=>`)

// pinnedFrameworkVersion is the framework version this binary generates code
// for: the one its embedded go.mod template requires.
func pinnedFrameworkVersion() (string, error) {
	template, err := templateFS.ReadFile("templates/go.mod.txt")
	if err != nil {
		return "", err
	}
	m := frameworkRequirement.FindSubmatch(template)
	if m == nil {
		return "", errors.New("templates/go.mod.txt does not require the framework")
	}
	return string(m[1]), nil
}

// requireFrameworkAtLeast refuses a project whose go.mod requires a framework
// older than pinned.
//
// Generated code is written for one framework version and compiled against
// whichever the project has. A CLI one release ahead of the project wrote a
// model against an API the project's framework did not have, exited 0, and
// left a package that did not build. Stopping before anything is written is
// the only place the two can be connected.
//
// A newer project is let through, because this binary cannot know what changed
// after it was built. So is a replaced framework: the requirement says nothing
// about the code a replace directive points at, which is how CI and a local
// checkout build. A directory without a go.mod is not judged at all.
func requireFrameworkAtLeast(rootPath, pinned string) error {
	goMod, err := os.ReadFile(rootPath + "/go.mod")
	if err != nil || frameworkReplaced.Match(goMod) {
		return nil
	}
	m := frameworkRequirement.FindSubmatch(goMod)
	if m == nil {
		return nil
	}
	have := string(m[1])

	var h, p [3]int
	fmt.Sscanf(have, "v%d.%d.%d", &h[0], &h[1], &h[2])
	fmt.Sscanf(pinned, "v%d.%d.%d", &p[0], &p[1], &p[2])
	for i := range h {
		if h[i] > p[i] {
			return nil
		}
		if h[i] < p[i] {
			return fmt.Errorf("this tjo generates code for framework %s and this project requires %s, so what it writes here would not build. "+
				"Upgrade the project (go get github.com/jimmitjoo/tjo@%s) or install the CLI that matches it (go install github.com/jimmitjoo/tjo/cmd/tjo@%s)",
				pinned, have, pinned, have)
		}
	}
	return nil
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type upgradeOptions struct {
	target string
	dryRun bool
	noGet  bool
	noCLI  bool
}

type semver struct {
	major int
	minor int
	patch int
	raw   string
}

func parseSemver(s string) (semver, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "v") {
		return semver{}, fmt.Errorf("upgrade: version %q must have the form vMAJOR.MINOR.PATCH", s)
	}
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != 3 {
		return semver{}, fmt.Errorf("upgrade: version %q must have the form vMAJOR.MINOR.PATCH", s)
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semver{}, fmt.Errorf("upgrade: version %q must have the form vMAJOR.MINOR.PATCH", s)
	}
	return semver{major: maj, minor: min, patch: pat, raw: fmt.Sprintf("v%d.%d.%d", maj, min, pat)}, nil
}

func (a semver) compare(b semver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	return 0
}

type upgradeChange struct {
	File    string
	Line    int
	Rule    string
	Summary string
}

type upgradeWarning struct {
	File    string
	Line    int
	Message string
}

type releaseUpgradeNotes struct {
	Version string
	Steps   []string
}

// upgradeReleaseNotes holds the manual steps from CHANGELOG.md that cannot be
// applied mechanically, embedded in the CLI so `tjo upgrade` can print them
// inside any user project directory (#183).
var upgradeReleaseNotes = []releaseUpgradeNotes{
	{
		Version: "v0.15.0",
		Steps: []string{
			"Register any opt-in modules you use in bootstrap.go (email.NewModule(), sms.NewModule(), otel.NewModule(), s3filesystem.NewModule(), miniofilesystem.NewModule(), badgercache.NewModule()).",
			"Remove security.SecureMiddleware and securityConfig() from routes.go; the framework mounts security headers, CORS, and body cap automatically.",
			"Set KEY in .env wherever DEBUG=false (empty KEY stops New).",
			"Pass context.Context as the first argument to database.QueryBuilder methods (Get, Insert, Update, Delete, Transaction).",
		},
	},
	{
		Version: "v0.16.0",
		Steps: []string{
			"Logging.Info and Logging.Error now emit structured log lines; update any log parsers and prefer Logging.Logger directly in new code.",
		},
	},
	{
		Version: "v0.17.0",
		Steps: []string{
			"Convert any remaining .jet view templates to .html and update non-nil 5-argument Render.Page calls to typed structs (see docs/migrating-from-jet.md).",
			"filesystems.FS.Delete now returns error instead of bool; check any Delete call sites.",
			"On a large tjo_jobs table, create index tjo_jobs_claim_order ahead of deploying and drop legacy tjo_jobs_claim after rollout.",
		},
	},
	{
		Version: "v0.18.0",
		Steps: []string{
			"Pass context.Context as the first argument to cache.Cache methods (Has, Get, Set, Forget, EmptyByMatch, Flush, GetTyped, MustGet) and check misses with errors.Is(err, cache.ErrNotFound).",
		},
	},
	{
		Version: "v0.19.0",
		Steps: []string{
			"For rolling deploys using jobs.Batches, drain pre-v0.19 workers before dispatching batches.",
		},
	},
	{
		Version: "v0.20.0",
		Steps: []string{
			"S3.Put(fileName, folder) now stores under folder/<base name>; keep compatibility lookups for objects uploaded under older keys until migrated.",
			"auth.Authenticate returns the account alongside ErrNotActivated; always check err before using the account.",
		},
	},
	{
		Version: "v0.21.0",
		Steps: []string{
			"No breaking changes. Multi-instance apps using SSE or WebSockets can optionally configure pubsub relays.",
		},
	},
	{
		Version: "v0.22.0",
		Steps: []string{
			"API mail drivers (Mailgun, SparkPost, SendGrid) now deliver attachments; verify outgoing mail only attaches intended files.",
		},
	},
	{
		Version: "v0.23.0",
		Steps: []string{
			"api.CORS with \"*\" no longer sends credentials; list explicit origins if cross-origin cookies are required.",
			"Mount api.APIKeyFunc rate limiters after your auth middleware and call api.WithVerifiedAPIKey.",
			"notify webhook channel blocks private/internal URLs and redirects; pass notify.WithAllowPrivateURLs() for internal targets or httptest.",
			"Admin bulk forms now POST to {mount}/bulk/{resource} and check admin.RunAction(Name) instead of ActionUpdate; grant each bulk action in your authorizer.",
			"Set MAIL_FROM_ADDRESS; sending mail without a sender is now an error.",
			"Check admin models with embedded structs: embedded fields are now columns unless tagged admin:\"hidden\" or db:\"-\".",
		},
	},
	{
		Version: "v0.24.0",
		Steps: []string{
			"OpenTelemetry HTTP metrics/spans moved to semconv v1.43.0 (opt into old names temporarily with OTEL_SEMCONV_STABILITY_OPT_IN=http/dup) and the deprecated Zipkin exporter was removed (use OTLP).",
			"QueryBuilder now accepts quoted identifiers only with the active dialect's own quote character around a bare identifier (\"col\" on PostgreSQL, `col` on MySQL/MariaDB/SQLite).",
			"Pass a context.Context first to (*tjo.Tjo).OpenDB, Migrate, MigrateUp, MigrateDownAll and MigrateForce, and to core.MigrateUp, MigrateDownAll, MigrateSteps and MigrateForce; (*tjo.Tjo).Steps is now MigrateSteps(ctx, steps, dsn). tjo upgrade inserts context.TODO(): replace it with the context the caller has (signal.NotifyContext in main's migrate step).",
			"Logging.Info and Logging.Error were removed: log through Logging.Logger (Infof/Errorf for Printf-style calls), and take Logging.ErrorLog() where a *log.Logger is needed.",
			"jobs.ManagerConfig.EnablePersistence and JobManager.SetPersistence were removed: with a database, tjo.New already uses jobs.SQLQueue; drop the calls.",
			"tjo's routers give request IDs themselves, so chi's middleware.GetReqID returns \"\" on them: read tjo.RequestID(ctx) (the request-id rule rewrites calls in files that import tjo). A router of your own that mounts middleware.RequestID sets the ID for tjo's logging and activity log with activity.WithRequestID(ctx, middleware.GetReqID(ctx)).",
		},
	},
}

// upgradeExec runs external go commands (`go get`, `go mod tidy`, `go install`).
// Tests replace it so upgrades are verified deterministically with zero network.
var upgradeExec = defaultUpgradeExec

func defaultUpgradeExec(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// foldedSubmodules were separate Go modules before v0.15.0 and are now packages
// of github.com/jimmitjoo/tjo.
var foldedSubmodules = []string{
	"github.com/jimmitjoo/tjo/email",
	"github.com/jimmitjoo/tjo/llm",
	"github.com/jimmitjoo/tjo/otel",
	"github.com/jimmitjoo/tjo/sms",
	"github.com/jimmitjoo/tjo/websocket",
}

const (
	tjoModulePath   = "github.com/jimmitjoo/tjo"
	jetImportPath   = "github.com/CloudyKit/jet/v6"
	minGoFloorMajor = 1
	minGoFloorMinor = 26
	minGoFloorStr   = "1.26.0"
)

// doUpgrade implements `tjo upgrade [--to <version>] [--dry-run] [--no-get] [--no-cli]` (#183).
func doUpgrade(root string, args []string, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}

	opts, err := parseUpgradeArgs(args)
	if err != nil {
		return err
	}
	if opts.target == "" {
		opts.target, err = defaultUpgradeTarget()
		if err != nil {
			return err
		}
	}
	targetVer, err := parseSemver(opts.target)
	if err != nil {
		return err
	}

	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}

	goModPath := filepath.Join(rootAbs, "go.mod")
	goModBytes, err := os.ReadFile(goModPath)
	if err != nil {
		return fmt.Errorf("upgrade: read go.mod: %w", err)
	}
	modInfo, err := parseGoModInfo(string(goModBytes))
	if err != nil {
		return err
	}

	var fromVer semver
	if modInfo.tjoVersion != "" {
		if parsed, parseErr := parseSemver(modInfo.tjoVersion); parseErr == nil {
			fromVer = parsed
		}
	}

	// Scan and plan Go source rewrites and project-specific manual warnings.
	goChanges, warnings, jetStillUsed, err := processUpgradeSourceFiles(rootAbs, modInfo, opts.dryRun)
	if err != nil {
		return err
	}

	// Plan and optionally apply go.mod updates.
	newGoMod, modChanges := rewriteGoMod(string(goModBytes), modInfo, targetVer.raw, !jetStillUsed)
	if !opts.dryRun && newGoMod != string(goModBytes) {
		if err := os.WriteFile(goModPath, []byte(newGoMod), 0o644); err != nil {
			return fmt.Errorf("upgrade: write go.mod: %w", err)
		}
	}

	allChanges := append(modChanges, goChanges...)
	modeLabel := "Upgrading"
	if opts.dryRun {
		modeLabel = "Upgrade dry-run"
	}
	fromLabel := modInfo.tjoVersion
	if fromLabel == "" {
		fromLabel = "unknown"
	}
	fmt.Fprintf(stdout, "%s: %s -> %s\n", modeLabel, fromLabel, targetVer.raw)

	if len(allChanges) == 0 {
		fmt.Fprintln(stdout, "\nMechanical changes: none")
	} else {
		fmt.Fprintf(stdout, "\nMechanical changes (%d):\n", len(allChanges))
		for _, ch := range allChanges {
			if ch.Line > 0 {
				fmt.Fprintf(stdout, "  - %s:%d [%s] %s\n", ch.File, ch.Line, ch.Rule, ch.Summary)
			} else {
				fmt.Fprintf(stdout, "  - %s [%s] %s\n", ch.File, ch.Rule, ch.Summary)
			}
		}
	}

	// Build go get / go install plan.
	getArgs := buildGoGetArgs(targetVer.raw, modInfo.folded)
	cliPkg := tjoModulePath + "/cmd/tjo@" + targetVer.raw
	alreadyUpToDate := len(allChanges) == 0 && modInfo.tjoVersion == targetVer.raw && len(modInfo.folded) == 0

	if !opts.noGet {
		if modInfo.hasReplace {
			fmt.Fprintln(stdout, "\nDependency update: skipped (go.mod has a local replace directive for github.com/jimmitjoo/tjo)")
		} else if alreadyUpToDate {
			fmt.Fprintf(stdout, "\nDependency update: skipped (already at %s)\n", targetVer.raw)
		} else if opts.dryRun {
			fmt.Fprintf(stdout, "\nCommands that would run:\n  go %s\n  go mod tidy\n", strings.Join(getArgs, " "))
			if !opts.noCLI {
				fmt.Fprintf(stdout, "  go install %s\n", cliPkg)
			}
		} else {
			if err := upgradeExec(rootAbs, "go", getArgs...); err != nil {
				return fmt.Errorf("upgrade: %w", err)
			}
			if err := upgradeExec(rootAbs, "go", "mod", "tidy"); err != nil {
				return fmt.Errorf("upgrade: %w", err)
			}
			fmt.Fprintf(stdout, "\nUpdated framework module to %s\n", targetVer.raw)
		}
	}

	if !opts.noCLI && !opts.dryRun && !modInfo.hasReplace && !alreadyUpToDate {
		if err := upgradeExec(rootAbs, "go", "install", cliPkg); err != nil {
			return fmt.Errorf("upgrade: %w", err)
		}
		fmt.Fprintf(stdout, "Installed CLI %s\n", cliPkg)
	}

	if len(warnings) > 0 {
		fmt.Fprintf(stdout, "\nManual checks found in this project (%d):\n", len(warnings))
		for _, w := range warnings {
			if w.Line > 0 {
				fmt.Fprintf(stdout, "  - %s:%d: %s\n", w.File, w.Line, w.Message)
			} else {
				fmt.Fprintf(stdout, "  - %s: %s\n", w.File, w.Message)
			}
		}
	}

	notes := notesBetween(fromVer, targetVer)
	if len(notes) > 0 {
		fmt.Fprintln(stdout, "\nRemaining manual steps from CHANGELOG:")
		for _, rel := range notes {
			fmt.Fprintf(stdout, "\n  %s:\n", rel.Version)
			for _, step := range rel.Steps {
				fmt.Fprintf(stdout, "    - %s\n", step)
			}
		}
	} else {
		fmt.Fprintln(stdout, "\nRemaining manual steps from CHANGELOG: none")
	}

	if opts.dryRun {
		fmt.Fprintln(stdout, "\nDry run complete; no files were modified.")
	} else {
		fmt.Fprintln(stdout, "\nNext: run `go vet ./... && go test -race ./...` to verify the upgraded project.")
	}
	_ = stderr
	return nil
}

func parseUpgradeArgs(args []string) (upgradeOptions, error) {
	var opts upgradeOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--dry-run":
			opts.dryRun = true
		case arg == "--no-get":
			opts.noGet = true
		case arg == "--no-cli":
			opts.noCLI = true
		case arg == "--to":
			if i+1 >= len(args) {
				return opts, errors.New("upgrade: --to requires a version (e.g. --to v0.24.0)")
			}
			i++
			opts.target = args[i]
		case strings.HasPrefix(arg, "--to="):
			opts.target = strings.TrimPrefix(arg, "--to=")
		default:
			return opts, fmt.Errorf("upgrade: unknown flag %q (supported: --to <version>, --dry-run, --no-get, --no-cli)", arg)
		}
	}
	return opts, nil
}

func defaultUpgradeTarget() (string, error) {
	if releaseTag.MatchString(version) {
		return version, nil
	}
	return pinnedFrameworkVersion()
}

func buildGoGetArgs(target string, folded []string) []string {
	args := []string{"get", tjoModulePath + "@" + target}
	for _, sub := range folded {
		args = append(args, sub+"@none")
	}
	return args
}

type goModInfo struct {
	tjoVersion    string
	hasReplace    bool
	replaceTarget string
	folded        []string
	hasJet        bool
	goLine        string
}

var goDirectiveRe = regexp.MustCompile(`^go\s+(\d+)\.(\d+)(?:\.(\d+))?\s*$`)

func parseGoModInfo(content string) (goModInfo, error) {
	var info goModInfo
	foldedSet := make(map[string]bool)
	section := ""
	for _, line := range strings.Split(content, "\n") {
		var kind, body string
		section, kind, body = classifyGoModLine(line, section)
		switch kind {
		case "go":
			info.goLine = body
		case "replace":
			if fields := strings.Fields(body); len(fields) >= 2 && fields[0] == tjoModulePath {
				info.hasReplace = true
				for i, f := range fields {
					if f == "=>" && i+1 < len(fields) {
						info.replaceTarget = strings.Trim(fields[i+1], `"`)
						break
					}
				}
			}
		case "require":
			fields := strings.Fields(body)
			if len(fields) < 2 {
				continue
			}
			modPath, modVer := fields[0], fields[1]
			if modPath == tjoModulePath && info.tjoVersion == "" {
				info.tjoVersion = modVer
			}
			for _, sub := range foldedSubmodules {
				if modPath == sub && !foldedSet[sub] {
					foldedSet[sub] = true
					info.folded = append(info.folded, sub)
				}
			}
			if modPath == jetImportPath {
				info.hasJet = true
			}
		}
	}
	if info.tjoVersion == "" && !info.hasReplace {
		return info, errors.New("upgrade: go.mod does not require github.com/jimmitjoo/tjo")
	}
	sort.Strings(info.folded)
	return info, nil
}

// stripGoModComment removes any trailing // comment outside double-quoted strings.
func stripGoModComment(line string) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		if line[i] == '"' && (i == 0 || line[i-1] != '\\') {
			inQuote = !inQuote
		}
		if !inQuote && line[i] == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}

// classifyGoModLine tracks multi-line block state (require, replace, exclude, retract,
// tool, ignore) so lines inside replace/exclude blocks are never mistaken for requires.
func classifyGoModLine(line, section string) (nextSection, kind, body string) {
	trimmed := strings.TrimSpace(stripGoModComment(line))
	if trimmed == "" {
		return section, "", ""
	}
	if section != "" {
		if trimmed == ")" {
			return "", "", ""
		}
		return section, section, trimmed
	}

	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", "", ""
	}
	kw := fields[0]
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, kw))

	switch kw {
	case "require", "replace", "exclude", "retract", "tool", "ignore":
		if strings.HasPrefix(rest, "(") {
			if strings.HasSuffix(rest, ")") {
				inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(rest, "("), ")"))
				if inner == "" {
					return "", "", ""
				}
				return "", kw, inner
			}
			return kw, "", ""
		}
		return "", kw, rest
	case "go":
		return "", "go", trimmed
	default:
		return "", "", ""
	}
}

func isRequireMod(kind, body, modPath string) bool {
	if kind != "require" {
		return false
	}
	fields := strings.Fields(body)
	return len(fields) >= 2 && fields[0] == modPath
}

func rewriteGoMod(content string, info goModInfo, target string, dropJet bool) (string, []upgradeChange) {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	var changes []upgradeChange
	section := ""

	for idx, line := range lines {
		lineNo := idx + 1
		var kind, body string
		section, kind, body = classifyGoModLine(line, section)

		// Bump go directive if older than the 1.26 floor.
		if kind == "go" {
			if m := goDirectiveRe.FindStringSubmatch(body); m != nil {
				maj, _ := strconv.Atoi(m[1])
				min, _ := strconv.Atoi(m[2])
				if maj < minGoFloorMajor || (maj == minGoFloorMajor && min < minGoFloorMinor) {
					out = append(out, "go "+minGoFloorStr)
					changes = append(changes, upgradeChange{
						File:    "go.mod",
						Line:    lineNo,
						Rule:    "go-floor",
						Summary: fmt.Sprintf("bump %s -> go %s", body, minGoFloorStr),
					})
					continue
				}
			}
		}

		if kind == "require" {
			// Drop folded v0.15.0 submodules.
			dropped := false
			for _, sub := range foldedSubmodules {
				if isRequireMod(kind, body, sub) {
					changes = append(changes, upgradeChange{
						File:    "go.mod",
						Line:    lineNo,
						Rule:    "one-module",
						Summary: fmt.Sprintf("remove folded submodule require %s", sub),
					})
					dropped = true
					break
				}
			}
			if dropped {
				continue
			}

			// Drop legacy Jet module when no source file imports it.
			if dropJet && isRequireMod(kind, body, jetImportPath) {
				changes = append(changes, upgradeChange{
					File:    "go.mod",
					Line:    lineNo,
					Rule:    "drop-jet",
					Summary: fmt.Sprintf("remove unused require %s", jetImportPath),
				})
				continue
			}

			// Bump github.com/jimmitjoo/tjo version when different.
			if isRequireMod(kind, body, tjoModulePath) && info.tjoVersion != "" && info.tjoVersion != target {
				updated := strings.Replace(line, info.tjoVersion, target, 1)
				out = append(out, updated)
				changes = append(changes, upgradeChange{
					File:    "go.mod",
					Line:    lineNo,
					Rule:    "bump-tjo",
					Summary: fmt.Sprintf("bump %s %s -> %s", tjoModulePath, info.tjoVersion, target),
				})
				continue
			}
		}

		out = append(out, line)
	}

	return strings.Join(out, "\n"), changes
}

func notesBetween(from, to semver) []releaseUpgradeNotes {
	var out []releaseUpgradeNotes
	for _, rel := range upgradeReleaseNotes {
		v, err := parseSemver(rel.Version)
		if err != nil {
			continue
		}
		if v.compare(to) <= 0 && (from.raw == "" || v.compare(from) > 0) {
			out = append(out, rel)
		}
	}
	return out
}

type parsedUpgradeFile struct {
	absPath string
	relPath string
	dir     string
	pkgName string
	file    *ast.File
}

type goListPkg struct {
	ImportPath string
	Export     string
	Dir        string
}

type upgradeImporter struct {
	rootAbs    string
	fset       *token.FileSet
	exports    map[string]string
	dirs       map[string]string
	gcImp      types.Importer
	stdImp     types.Importer
	cache      map[string]*types.Package
	inProgress map[string]bool
}

func newUpgradeImporter(rootAbs string, modInfo goModInfo, fset *token.FileSet, tjoImports []string) *upgradeImporter {
	exports, dirs := loadGoListExports(rootAbs, modInfo, tjoImports)
	imp := &upgradeImporter{
		rootAbs:    rootAbs,
		fset:       fset,
		exports:    exports,
		dirs:       dirs,
		stdImp:     importer.Default(),
		cache:      make(map[string]*types.Package),
		inProgress: make(map[string]bool),
	}
	imp.gcImp = importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		expPath, ok := imp.exports[path]
		if !ok || expPath == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(expPath)
	})
	return imp
}

func (u *upgradeImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := u.cache[path]; ok {
		return pkg, nil
	}
	if expPath, ok := u.exports[path]; ok && expPath != "" {
		pkg, err := u.gcImp.Import(path)
		if err == nil {
			u.cache[path] = pkg
			return pkg, nil
		}
	}
	if dir, ok := u.dirs[path]; ok && isPathWithin(u.rootAbs, dir) && !u.inProgress[path] {
		u.inProgress[path] = true
		pkg, err := u.checkDirFromSource(path, dir)
		delete(u.inProgress, path)
		if err == nil && pkg != nil {
			u.cache[path] = pkg
			return pkg, nil
		}
	}
	pkg, err := u.stdImp.Import(path)
	if err == nil {
		u.cache[path] = pkg
	}
	return pkg, err
}

func (u *upgradeImporter) checkDirFromSource(pkgPath, dir string) (*types.Package, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, parseErr := parser.ParseFile(u.fset, filepath.Join(dir, e.Name()), nil, 0)
		if parseErr != nil {
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no go files in %s", dir)
	}
	conf := types.Config{
		Importer: u,
		Error:    func(error) {},
	}
	pkg, _ := conf.Check(pkgPath, u.fset, files, nil)
	return pkg, nil
}

func isPathWithin(rootAbs, target string) bool {
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// loadGoListExports asks `go list` (strictly offline and read-only) for compiled
// export paths so go/types can verify receiver types against the module's actual
// dependencies without modifying go.mod or hitting the network.
func loadGoListExports(rootAbs string, modInfo goModInfo, tjoImports []string) (map[string]string, map[string]string) {
	exports := make(map[string]string)
	dirs := make(map[string]string)

	runList := func(dir string, extraEnv []string, patterns ...string) {
		args := append([]string{"list", "-mod=readonly", "-export", "-e", "-deps", "-json"}, patterns...)
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(append(os.Environ(), "GOPROXY=off"), extraEnv...)
		out, _ := cmd.Output()
		if len(out) == 0 {
			return
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for dec.More() {
			var pkg goListPkg
			if err := dec.Decode(&pkg); err != nil {
				break
			}
			if pkg.ImportPath == "" {
				continue
			}
			if pkg.Export != "" {
				exports[pkg.ImportPath] = pkg.Export
			}
			if pkg.Dir != "" {
				dirs[pkg.ImportPath] = pkg.Dir
			}
		}
	}

	missingTjo := func() []string {
		var missing []string
		for _, imp := range tjoImports {
			if exports[imp] == "" {
				missing = append(missing, imp)
			}
		}
		return missing
	}

	runList(rootAbs, nil, "./...")

	if missing := missingTjo(); len(missing) > 0 {
		runList(rootAbs, nil, missing...)
	}

	// If the project's go.mod has an older Go floor or missing go.sum entries
	// (e.g. a legacy Jet require), fall back to listing the replaced local tjo
	// tree or the cached module version read-only so receiver types still resolve.
	if missing := missingTjo(); len(missing) > 0 && modInfo.replaceTarget != "" {
		repDir := modInfo.replaceTarget
		if !filepath.IsAbs(repDir) {
			repDir = filepath.Join(rootAbs, repDir)
		}
		if st, err := os.Stat(filepath.Join(repDir, "go.mod")); err == nil && !st.IsDir() {
			runList(repDir, []string{"GOWORK=off"}, missing...)
		}
	}

	if missing := missingTjo(); len(missing) > 0 && modInfo.tjoVersion != "" {
		if out, err := exec.Command("go", "env", "GOMODCACHE").Output(); err == nil {
			cacheDir := filepath.Join(strings.TrimSpace(string(out)), "github.com", "jimmitjoo", "tjo@"+modInfo.tjoVersion)
			if st, err := os.Stat(filepath.Join(cacheDir, "go.mod")); err == nil && !st.IsDir() {
				runList(cacheDir, []string{"GOWORK=off"}, missing...)
			}
		}
	}

	return exports, dirs
}

func processUpgradeSourceFiles(rootAbs string, modInfo goModInfo, dryRun bool) ([]upgradeChange, []upgradeWarning, bool, error) {
	var (
		changes      []upgradeChange
		warnings     []upgradeWarning
		jetStillUsed bool
	)

	fset := token.NewFileSet()
	var parsedFiles []parsedUpgradeFile
	tjoImportSet := make(map[string]bool)

	err := filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == rootAbs {
				return walkErr
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			if errors.Is(walkErr, fs.ErrPermission) || os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if p != rootAbs && doctorIgnoredDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(rootAbs, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if strings.HasSuffix(d.Name(), ".jet") {
			warnings = append(warnings, upgradeWarning{
				File:    rel,
				Message: "legacy .jet template found; convert to .html (see docs/migrating-from-jet.md)",
			})
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if parseErr != nil {
			return fmt.Errorf("upgrade: parse %s: %w", rel, parseErr)
		}
		for _, imp := range file.Imports {
			if impPath, uErr := strconv.Unquote(imp.Path.Value); uErr == nil {
				if impPath == tjoModulePath || strings.HasPrefix(impPath, tjoModulePath+"/") {
					tjoImportSet[impPath] = true
				}
			}
		}
		parsedFiles = append(parsedFiles, parsedUpgradeFile{
			absPath: p,
			relPath: rel,
			dir:     filepath.Dir(p),
			pkgName: file.Name.Name,
			file:    file,
		})
		return nil
	})
	if err != nil {
		return nil, nil, false, err
	}

	if len(parsedFiles) > 0 {
		tjoImports := make([]string, 0, len(tjoImportSet))
		for imp := range tjoImportSet {
			tjoImports = append(tjoImports, imp)
		}
		sort.Strings(tjoImports)

		imp := newUpgradeImporter(rootAbs, modInfo, fset, tjoImports)

		// Group files by (dir, pkgName) and type-check each package before rewriting
		// so every rewrite rule can verify the receiver's actual type.
		type pkgKey struct {
			dir     string
			pkgName string
		}
		groups := make(map[pkgKey][]parsedUpgradeFile)
		var keys []pkgKey
		for _, pf := range parsedFiles {
			k := pkgKey{dir: pf.dir, pkgName: pf.pkgName}
			if _, exists := groups[k]; !exists {
				keys = append(keys, k)
			}
			groups[k] = append(groups[k], pf)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].dir != keys[j].dir {
				return keys[i].dir < keys[j].dir
			}
			return keys[i].pkgName < keys[j].pkgName
		})

		for _, k := range keys {
			group := groups[k]
			sort.Slice(group, func(i, j int) bool {
				return group[i].relPath < group[j].relPath
			})
			astFiles := make([]*ast.File, len(group))
			for i, pf := range group {
				astFiles[i] = pf.file
			}
			info := &types.Info{
				Types: make(map[ast.Expr]types.TypeAndValue),
				Uses:  make(map[*ast.Ident]types.Object),
				Defs:  make(map[*ast.Ident]types.Object),
			}
			conf := types.Config{
				Importer: imp,
				Error:    func(error) {},
			}
			_, _ = conf.Check(k.pkgName, fset, astFiles, info)

			for _, pf := range group {
				fileChanges, fileWarnings, updatedSrc, usesJet, rewriteErr := rewriteGoFile(fset, pf.file, pf.relPath, info)
				if rewriteErr != nil {
					return nil, nil, false, rewriteErr
				}
				if usesJet {
					jetStillUsed = true
				}
				changes = append(changes, fileChanges...)
				warnings = append(warnings, fileWarnings...)

				if len(fileChanges) > 0 && !dryRun {
					if err := os.WriteFile(pf.absPath, updatedSrc, 0o644); err != nil {
						return nil, nil, false, fmt.Errorf("upgrade: write %s: %w", pf.relPath, err)
					}
				}
			}
		}
	}

	sort.Slice(warnings, func(i, j int) bool {
		if warnings[i].File != warnings[j].File {
			return warnings[i].File < warnings[j].File
		}
		if warnings[i].Line != warnings[j].Line {
			return warnings[i].Line < warnings[j].Line
		}
		return warnings[i].Message < warnings[j].Message
	})
	return changes, warnings, jetStillUsed, nil
}

func isNamedOrEmbeddedType(t types.Type, matchPkg func(string) bool, wantName string, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	if basic, ok := t.(*types.Basic); ok && basic.Kind() == types.Invalid {
		return false
	}
	if visited == nil {
		visited = make(map[types.Type]bool)
	}
	if visited[t] {
		return false
	}
	visited[t] = true

	if named, ok := t.(*types.Named); ok {
		if obj := named.Obj(); obj != nil && obj.Pkg() != nil {
			if matchPkg(obj.Pkg().Path()) && (wantName == "" || obj.Name() == wantName) {
				return true
			}
		}
		t = named.Underlying()
	}

	switch u := t.(type) {
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i)
			if f.Embedded() && isNamedOrEmbeddedType(f.Type(), matchPkg, wantName, visited) {
				return true
			}
		}
	case *types.Interface:
		for i := 0; i < u.NumEmbeddeds(); i++ {
			if isNamedOrEmbeddedType(u.EmbeddedType(i), matchPkg, wantName, visited) {
				return true
			}
		}
	}
	return false
}

func isTjoAppType(t types.Type) bool {
	return isNamedOrEmbeddedType(t, func(p string) bool { return p == tjoModulePath }, "Tjo", nil)
}

func isTjoLoggingType(t types.Type) bool {
	return isNamedOrEmbeddedType(t, func(p string) bool { return p == tjoModulePath }, "LoggingService", nil)
}

func isTjoJobsType(t types.Type, name string) bool {
	return isNamedOrEmbeddedType(t, func(p string) bool { return p == tjoModulePath+"/jobs" }, name, nil)
}

func isTjoRenderType(t types.Type) bool {
	return isNamedOrEmbeddedType(t, func(p string) bool { return p == tjoModulePath+"/render" }, "Render", nil)
}

func isTjoFSType(t types.Type) bool {
	return isNamedOrEmbeddedType(t, func(p string) bool {
		return p == tjoModulePath+"/filesystems" || strings.HasPrefix(p, tjoModulePath+"/filesystems/")
	}, "", nil)
}

func isUnresolvedType(t types.Type) bool {
	if t == nil {
		return true
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return isUnresolvedType(ptr.Elem())
	}
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == types.Invalid
}

func isPkgSelector(info *types.Info, importIdentByPath map[string]string, expr ast.Expr, wantPkgPath string) bool {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	if info != nil {
		if obj, exists := info.Uses[id]; exists {
			if pkgName, ok := obj.(*types.PkgName); ok {
				return pkgName.Imported().Path() == wantPkgPath
			}
			return false
		}
	}
	alias, imported := importIdentByPath[wantPkgPath]
	return imported && alias == id.Name
}

var majorVersionSegmentRe = regexp.MustCompile(`^v[2-9]\d*$`)

func defaultImportName(impPath string) string {
	base := filepath.Base(impPath)
	if majorVersionSegmentRe.MatchString(base) {
		parent := filepath.Base(filepath.Dir(impPath))
		if parent != "." && parent != "/" {
			return parent
		}
	}
	return base
}

func rewriteGoFile(fset *token.FileSet, file *ast.File, rel string, info *types.Info) ([]upgradeChange, []upgradeWarning, []byte, bool, error) {
	// Track existing import aliases by import path.
	importIdentByPath := make(map[string]string)
	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := defaultImportName(impPath)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		importIdentByPath[impPath] = name
	}

	pkgAlias := func(impPath, defaultName string) string {
		if existing, ok := importIdentByPath[impPath]; ok && existing != "_" && existing != "." {
			return existing
		}
		return defaultName
	}

	recvTypeOf := func(expr ast.Expr) types.Type {
		if info == nil {
			return nil
		}
		return info.TypeOf(expr)
	}

	_, importsTjo := importIdentByPath[tjoModulePath]
	_, importsJobs := importIdentByPath[tjoModulePath+"/jobs"]
	_, importsRender := importIdentByPath[tjoModulePath+"/render"]
	importsFS := false
	for impPath := range importIdentByPath {
		if impPath == tjoModulePath+"/filesystems" || strings.HasPrefix(impPath, tjoModulePath+"/filesystems/") {
			importsFS = true
			break
		}
	}

	neededImports := make(map[string]bool)
	rewroteReqID := false
	var changes []upgradeChange
	var warnings []upgradeWarning

	record := func(pos token.Pos, rule, summary string) {
		changes = append(changes, upgradeChange{
			File:    rel,
			Line:    fset.Position(pos).Line,
			Rule:    rule,
			Summary: summary,
		})
	}
	warn := func(pos token.Pos, msg string) {
		warnings = append(warnings, upgradeWarning{
			File:    rel,
			Line:    fset.Position(pos).Line,
			Message: msg,
		})
	}
	warnUnresolved := func(pos token.Pos, symbol string) {
		warn(pos, fmt.Sprintf("could not verify receiver type for %s; run `go mod download` first or inspect manually", symbol))
	}

	// Walk the AST and apply mechanical rewrites only when the receiver's type is
	// positively verified to belong to github.com/jimmitjoo/tjo.
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			callPos := node.Pos()
			recvType := recvTypeOf(sel.X)
			method := sel.Sel.Name

			switch method {
			case "BuildDSN":
				if len(node.Args) == 0 && isPureSelectorChain(sel.X) {
					if isTjoAppType(recvType) {
						// recv.BuildDSN() -> recv.Config.Database.DSN(recv.RootPath)
						base := cloneSelectorChain(sel.X)
						rootArg := &ast.SelectorExpr{X: cloneSelectorChain(sel.X), Sel: ast.NewIdent("RootPath")}
						sel.X = &ast.SelectorExpr{
							X:   &ast.SelectorExpr{X: base, Sel: ast.NewIdent("Config")},
							Sel: ast.NewIdent("Database"),
						}
						sel.Sel = ast.NewIdent("DSN")
						node.Args = []ast.Expr{rootArg}
						record(callPos, "shim-dsn", "rewrite BuildDSN() -> Config.Database.DSN(RootPath)")
					} else if importsTjo && isUnresolvedType(recvType) {
						warnUnresolved(callPos, method)
					}
				}

			case "GetReqID":
				// chi's middleware.GetReqID returns "" on tjo's routers from
				// v0.24.0, which give request IDs without chi's middleware
				// package and so without net/http/pprof (#596).
				if len(node.Args) != 1 || !isChiMiddlewarePkg(sel.X, info, importIdentByPath) {
					break
				}
				if tjoIdent := importIdentByPath[tjoModulePath]; !importsTjo || tjoIdent == "_" || tjoIdent == "." {
					warn(callPos, "middleware.GetReqID returns \"\" on tjo's routers since v0.24.0; use tjo.RequestID(ctx) for a request tjo serves, and keep this only for a router of your own that mounts middleware.RequestID")
					break
				}
				tjoName := pkgAlias(tjoModulePath, "tjo")
				sel.X = ast.NewIdent(tjoName)
				sel.Sel = ast.NewIdent("RequestID")
				rewroteReqID = true
				record(callPos, "request-id", fmt.Sprintf("rewrite middleware.GetReqID(...) -> %s.RequestID(...)", tjoName))

			case "RandomString", "CreateDirIfNotExists", "CreateFileIfNotExists":
				if len(node.Args) == 1 {
					if isTjoAppType(recvType) {
						coreName := pkgAlias(tjoModulePath+"/core", "core")
						sel.X = ast.NewIdent(coreName)
						neededImports[tjoModulePath+"/core"] = true
						record(callPos, "shim-core", fmt.Sprintf("rewrite %s(...) -> %s.%s(...)", method, coreName, method))
					} else if importsTjo && isUnresolvedType(recvType) {
						warnUnresolved(callPos, method)
					}
				}

			case "ReadJson":
				if isTjoAppType(recvType) {
					apiName := pkgAlias(tjoModulePath+"/api", "api")
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("ReadJSON")
					neededImports[tjoModulePath+"/api"] = true
					record(callPos, "helper-api", fmt.Sprintf("rewrite ReadJson(...) -> %s.ReadJSON(...)", apiName))
				} else if importsTjo && isUnresolvedType(recvType) {
					warnUnresolved(callPos, method)
				}

			case "WriteJson":
				if isTjoAppType(recvType) {
					apiName := pkgAlias(tjoModulePath+"/api", "api")
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("JSON")
					neededImports[tjoModulePath+"/api"] = true
					record(callPos, "helper-api", fmt.Sprintf("rewrite WriteJson(...) -> %s.JSON(...)", apiName))
				} else if importsTjo && isUnresolvedType(recvType) {
					warnUnresolved(callPos, method)
				}

			case "WriteXML":
				if isTjoAppType(recvType) {
					apiName := pkgAlias(tjoModulePath+"/api", "api")
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("XML")
					neededImports[tjoModulePath+"/api"] = true
					record(callPos, "helper-api", fmt.Sprintf("rewrite WriteXML(...) -> %s.XML(...)", apiName))
				} else if importsTjo && isUnresolvedType(recvType) {
					warnUnresolved(callPos, method)
				}

			case "SanitizeHTML", "SanitizeRichText":
				if len(node.Args) == 1 {
					if isTjoAppType(recvType) {
						sanName := pkgAlias(tjoModulePath+"/sanitize", "sanitize")
						targetMethod := strings.TrimPrefix(method, "Sanitize")
						sel.X = ast.NewIdent(sanName)
						sel.Sel = ast.NewIdent(targetMethod)
						neededImports[tjoModulePath+"/sanitize"] = true
						record(callPos, "helper-sanitize", fmt.Sprintf("rewrite %s(...) -> %s.%s(...)", method, sanName, targetMethod))
					} else if importsTjo && isUnresolvedType(recvType) {
						warnUnresolved(callPos, method)
					}
				}

			case "Migrate", "MigrateUp", "MigrateDownAll", "MigrateForce", "Steps", "OpenDB":
				// v0.24.0 (#178 C): a context first, and Steps renamed
				// MigrateSteps. Only the old arity is rewritten, so a call
				// that already passes a context is left alone.
				oldArity := map[string]int{"Migrate": 0, "MigrateUp": 1, "MigrateDownAll": 1, "MigrateForce": 1, "Steps": 2, "OpenDB": 2}[method]
				if len(node.Args) == oldArity {
					if isTjoAppType(recvType) {
						ctxName := pkgAlias("context", "context")
						todo := &ast.CallExpr{Fun: &ast.SelectorExpr{X: ast.NewIdent(ctxName), Sel: ast.NewIdent("TODO")}}
						node.Args = append([]ast.Expr{todo}, node.Args...)
						newName := method
						if method == "Steps" {
							newName = "MigrateSteps"
							sel.Sel = ast.NewIdent(newName)
						}
						neededImports["context"] = true
						record(callPos, "migrate-context", fmt.Sprintf("rewrite %s(...) -> %s(%s.TODO(), ...)", method, newName, ctxName))
					} else if importsTjo && isUnresolvedType(recvType) {
						warnUnresolved(callPos, method)
					}
				}

			case "PutContext", "GetContext", "ListContext", "DeleteContext":
				if len(node.Args) >= 1 {
					if isTjoFSType(recvType) {
						newName := strings.TrimSuffix(method, "Context")
						sel.Sel = ast.NewIdent(newName)
						record(callPos, "fs-context", fmt.Sprintf("rewrite %s(...) -> %s(...)", method, newName))
					} else if importsFS && isUnresolvedType(recvType) {
						warnUnresolved(callPos, method)
					}
				}

			case "GoPage":
				if len(node.Args) == 4 {
					if isTjoRenderType(recvType) {
						sel.Sel = ast.NewIdent("Page")
						record(callPos, "render-page", "rewrite Render.GoPage(...) -> Render.Page(...)")
					} else if (importsTjo || importsRender) && isUnresolvedType(recvType) && isRenderReceiver(sel.X) {
						warnUnresolved(callPos, method)
					}
				}

			case "Page", "JetPage":
				if len(node.Args) == 5 {
					if ident, ok := node.Args[3].(*ast.Ident); ok && ident.Name == "nil" {
						if isTjoRenderType(recvType) {
							sel.Sel = ast.NewIdent("Page")
							node.Args = []ast.Expr{node.Args[0], node.Args[1], node.Args[2], node.Args[4]}
							record(callPos, "render-page", fmt.Sprintf("rewrite 5-arg Render.%s(..., nil, data) -> Render.Page(..., data)", method))
						} else if (importsTjo || importsRender) && isUnresolvedType(recvType) && isRenderReceiver(sel.X) {
							warnUnresolved(callPos, method)
						}
					} else if isTjoRenderType(recvType) || (isUnresolvedType(recvType) && (importsTjo || importsRender) && isRenderReceiver(sel.X)) {
						warn(callPos, fmt.Sprintf("5-argument Render.%s has non-nil Jet vars; convert to typed struct data (see docs/migrating-from-jet.md)", method))
					}
				}
			}

		case *ast.SelectorExpr:
			selPos := node.Pos()
			switch node.Sel.Name {
			case "NoSurf":
				recvType := recvTypeOf(node.X)
				if isTjoAppType(recvType) {
					node.Sel = ast.NewIdent("CSRF")
					record(selPos, "shim-csrf", "rewrite NoSurf -> CSRF")
				} else if importsTjo && isUnresolvedType(recvType) {
					warnUnresolved(selPos, "NoSurf")
				}
			case "SecureMiddleware":
				if isPkgSelector(info, importIdentByPath, node.X, tjoModulePath+"/security") {
					warn(selPos, "security.SecureMiddleware is mounted automatically by the framework since v0.15.0; remove manual mounting from routes.go")
				}
			case "ExporterZipkin", "WithZipkinExporter":
				if isPkgSelector(info, importIdentByPath, node.X, tjoModulePath+"/otel") {
					warn(selPos, "otel Zipkin exporter was removed in v0.24.0 (#475); migrate to OTLP")
				}
			case "Error", "Info":
				// The field, not err.Error(): its receiver is a LoggingService,
				// or, when types do not resolve, a selector named Logging.
				recvType := recvTypeOf(node.X)
				parent, viaLogging := node.X.(*ast.SelectorExpr)
				viaLogging = viaLogging && parent.Sel.Name == "Logging"
				if isTjoLoggingType(recvType) || (importsTjo && viaLogging && isUnresolvedType(recvType)) {
					warn(selPos, fmt.Sprintf("Logging.%s was removed in v0.24.0 (#178), deprecated since v0.16.0; log through Logging.Logger", node.Sel.Name))
				}
			case "SetPersistence":
				recvType := recvTypeOf(node.X)
				if isTjoJobsType(recvType, "JobManager") || (importsJobs && isUnresolvedType(recvType)) {
					warn(selPos, "JobManager.SetPersistence was removed in v0.24.0 (#178), deprecated since v0.15.0; with a database, tjo.New uses jobs.SQLQueue, where the table is the queue")
				}
			case "EnablePersistence":
				recvType := recvTypeOf(node.X)
				if isTjoJobsType(recvType, "ManagerConfig") {
					warn(selPos, "jobs.ManagerConfig.EnablePersistence was removed in v0.24.0 (#178), deprecated since v0.15.0; give ManagerConfig.NewQueue an SQLQueue instead")
				}
			}

		case *ast.CompositeLit:
			// jobs.ManagerConfig{EnablePersistence: ...}
			litType := recvTypeOf(node)
			typeSel, spelled := node.Type.(*ast.SelectorExpr)
			spelled = spelled && typeSel.Sel.Name == "ManagerConfig" &&
				isPkgSelector(info, importIdentByPath, typeSel.X, tjoModulePath+"/jobs")
			named := isTjoJobsType(litType, "ManagerConfig") ||
				(importsJobs && isUnresolvedType(litType) && spelled)
			if named {
				for _, elt := range node.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "EnablePersistence" {
							warn(kv.Pos(), "jobs.ManagerConfig.EnablePersistence was removed in v0.24.0 (#178), deprecated since v0.15.0; give ManagerConfig.NewQueue an SQLQueue instead")
						}
					}
				}
			}
		}
		return true
	})

	// Add any newly required imports.
	var toAdd []string
	for impPath := range neededImports {
		if _, exists := importIdentByPath[impPath]; !exists {
			toAdd = append(toAdd, impPath)
		}
	}
	sort.Strings(toAdd)
	for _, impPath := range toAdd {
		addImport(file, impPath)
	}

	// Drop chi's middleware import when the request-id rule took its last use.
	if mwIdent, ok := importIdentByPath[chiMiddlewarePath]; rewroteReqID && ok && mwIdent != "_" && mwIdent != "." && !identUsedAsSelector(file, mwIdent) {
		if removedPos, ok := removeImport(file, chiMiddlewarePath); ok {
			record(removedPos, "request-id", "remove unused import "+chiMiddlewarePath)
		}
	}

	// Prune unused github.com/CloudyKit/jet/v6 import if no reference remains.
	jetUsed := false
	if jetIdent, hasJetImport := importIdentByPath[jetImportPath]; hasJetImport {
		if jetIdent == "_" || jetIdent == "." || identUsedAsSelector(file, jetIdent) {
			jetUsed = true
		} else {
			if removedPos, ok := removeImport(file, jetImportPath); ok {
				record(removedPos, "drop-jet", "remove unused import "+jetImportPath)
			}
		}
	}

	if len(changes) == 0 {
		return nil, warnings, nil, jetUsed, nil
	}

	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, nil, nil, jetUsed, fmt.Errorf("upgrade: format %s: %w", rel, err)
	}
	return changes, warnings, buf.Bytes(), jetUsed, nil
}

const chiMiddlewarePath = "github.com/go-chi/chi/v5/middleware"

// isChiMiddlewarePkg reports whether expr names chi's middleware package:
// by the type checker when it resolved the name, and otherwise by the name
// the file imports the package as.
func isChiMiddlewarePkg(expr ast.Expr, info *types.Info, importIdentByPath map[string]string) bool {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	if info != nil {
		if obj, ok := info.Uses[id]; ok {
			pkg, isPkg := obj.(*types.PkgName)
			return isPkg && pkg.Imported().Path() == chiMiddlewarePath
		}
	}
	name, imported := importIdentByPath[chiMiddlewarePath]
	return imported && id.Name == name
}

func isPureSelectorChain(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return isPureSelectorChain(e.X)
	default:
		return false
	}
}

func cloneSelectorChain(expr ast.Expr) ast.Expr {
	switch e := expr.(type) {
	case *ast.Ident:
		return ast.NewIdent(e.Name)
	case *ast.SelectorExpr:
		return &ast.SelectorExpr{X: cloneSelectorChain(e.X), Sel: ast.NewIdent(e.Sel.Name)}
	default:
		return expr
	}
}

func isRenderReceiver(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return strings.Contains(strings.ToLower(e.Name), "render")
	case *ast.SelectorExpr:
		return strings.EqualFold(e.Sel.Name, "Render")
	default:
		return false
	}
}

func identUsedAsSelector(file *ast.File, name string) bool {
	used := false
	ast.Inspect(file, func(n ast.Node) bool {
		if used {
			return false
		}
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
				used = true
				return false
			}
		}
		return true
	})
	return used
}

func addImport(file *ast.File, impPath string) {
	spec := &ast.ImportSpec{
		Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(impPath)},
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		if !gd.Lparen.IsValid() {
			gd.Lparen = gd.Pos()
		}
		gd.Specs = append(gd.Specs, spec)
		return
	}
	newDecl := &ast.GenDecl{
		Tok:   token.IMPORT,
		Specs: []ast.Spec{spec},
	}
	file.Decls = append([]ast.Decl{newDecl}, file.Decls...)
}

func removeImport(file *ast.File, impPath string) (token.Pos, bool) {
	quoted := strconv.Quote(impPath)
	var removedPos token.Pos
	removed := false
	var keptDecls []ast.Decl
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			keptDecls = append(keptDecls, decl)
			continue
		}
		var keptSpecs []ast.Spec
		for _, spec := range gd.Specs {
			is, ok := spec.(*ast.ImportSpec)
			if ok && is.Path.Value == quoted {
				if !removed {
					removedPos = is.Pos()
				}
				removed = true
				continue
			}
			keptSpecs = append(keptSpecs, spec)
		}
		if len(keptSpecs) > 0 {
			gd.Specs = keptSpecs
			keptDecls = append(keptDecls, gd)
		}
	}
	file.Decls = keptDecls
	return removedPos, removed
}

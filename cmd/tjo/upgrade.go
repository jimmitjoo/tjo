package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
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
	goChanges, warnings, jetStillUsed, err := processUpgradeSourceFiles(rootAbs, opts.dryRun)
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

	if !opts.noGet {
		if modInfo.hasReplace {
			fmt.Fprintln(stdout, "\nDependency update: skipped (go.mod has a local replace directive for github.com/jimmitjoo/tjo)")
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

	if !opts.noCLI && !opts.dryRun && !modInfo.hasReplace {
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
	tjoVersion string
	hasReplace bool
	folded     []string
	hasJet     bool
	goLine     string
}

var goDirectiveRe = regexp.MustCompile(`^go\s+(\d+)\.(\d+)(?:\.(\d+))?\s*$`)

func parseGoModInfo(content string) (goModInfo, error) {
	var info goModInfo
	info.hasReplace = frameworkReplaced.MatchString(content)
	if m := frameworkRequirement.FindStringSubmatch(content); m != nil {
		info.tjoVersion = m[1]
	}
	if info.tjoVersion == "" && !info.hasReplace {
		return info, errors.New("upgrade: go.mod does not require github.com/jimmitjoo/tjo")
	}

	foldedSet := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if goDirectiveRe.MatchString(trimmed) {
			info.goLine = trimmed
		}
		for _, sub := range foldedSubmodules {
			if isRequireLineFor(trimmed, sub) && !foldedSet[sub] {
				foldedSet[sub] = true
				info.folded = append(info.folded, sub)
			}
		}
		if isRequireLineFor(trimmed, jetImportPath) {
			info.hasJet = true
		}
	}
	sort.Strings(info.folded)
	return info, nil
}

func isRequireLineFor(trimmed, modPath string) bool {
	if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "replace ") {
		return false
	}
	s := strings.TrimPrefix(trimmed, "require ")
	s = strings.TrimSpace(s)
	fields := strings.Fields(s)
	return len(fields) >= 2 && fields[0] == modPath
}

func rewriteGoMod(content string, info goModInfo, target string, dropJet bool) (string, []upgradeChange) {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	var changes []upgradeChange

	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		lineNo := idx + 1

		// Bump go directive if older than the 1.26 floor.
		if m := goDirectiveRe.FindStringSubmatch(trimmed); m != nil {
			maj, _ := strconv.Atoi(m[1])
			min, _ := strconv.Atoi(m[2])
			if maj < minGoFloorMajor || (maj == minGoFloorMajor && min < minGoFloorMinor) {
				out = append(out, "go "+minGoFloorStr)
				changes = append(changes, upgradeChange{
					File:    "go.mod",
					Line:    lineNo,
					Rule:    "go-floor",
					Summary: fmt.Sprintf("bump %s -> go %s", trimmed, minGoFloorStr),
				})
				continue
			}
		}

		// Drop folded v0.15.0 submodules.
		dropped := false
		for _, sub := range foldedSubmodules {
			if isRequireLineFor(trimmed, sub) {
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
		if dropJet && isRequireLineFor(trimmed, jetImportPath) {
			changes = append(changes, upgradeChange{
				File:    "go.mod",
				Line:    lineNo,
				Rule:    "drop-jet",
				Summary: fmt.Sprintf("remove unused require %s", jetImportPath),
			})
			continue
		}

		// Bump github.com/jimmitjoo/tjo version when different.
		if isRequireLineFor(trimmed, tjoModulePath) && info.tjoVersion != "" && info.tjoVersion != target {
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

func processUpgradeSourceFiles(rootAbs string, dryRun bool) ([]upgradeChange, []upgradeWarning, bool, error) {
	var (
		changes      []upgradeChange
		warnings     []upgradeWarning
		jetStillUsed bool
	)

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

		fileChanges, fileWarnings, updatedSrc, usesJet, rewriteErr := rewriteGoFile(p, rel)
		if rewriteErr != nil {
			return rewriteErr
		}
		if usesJet {
			jetStillUsed = true
		}
		changes = append(changes, fileChanges...)
		warnings = append(warnings, fileWarnings...)

		if len(fileChanges) > 0 && !dryRun {
			if err := os.WriteFile(p, updatedSrc, 0o644); err != nil {
				return fmt.Errorf("upgrade: write %s: %w", rel, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, false, err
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
func rewriteGoFile(path, rel string) ([]upgradeChange, []upgradeWarning, []byte, bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("upgrade: parse %s: %w", rel, err)
	}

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

	neededImports := make(map[string]bool)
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

	// Walk the AST and apply safe mechanical rewrites in place.
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			recvIdent, recvIsIdent := sel.X.(*ast.Ident)
			method := sel.Sel.Name

			switch method {
			case "BuildDSN":
				if len(node.Args) == 0 && isPureSelectorChain(sel.X) {
					// recv.BuildDSN() -> recv.Config.Database.DSN(recv.RootPath)
					base := cloneSelectorChain(sel.X)
					rootArg := &ast.SelectorExpr{X: cloneSelectorChain(sel.X), Sel: ast.NewIdent("RootPath")}
					sel.X = &ast.SelectorExpr{
						X:   &ast.SelectorExpr{X: base, Sel: ast.NewIdent("Config")},
						Sel: ast.NewIdent("Database"),
					}
					sel.Sel = ast.NewIdent("DSN")
					node.Args = []ast.Expr{rootArg}
					record(sel.Pos(), "shim-dsn", "rewrite BuildDSN() -> Config.Database.DSN(RootPath)")
				}

			case "RandomString", "CreateDirIfNotExists", "CreateFileIfNotExists":
				coreName := pkgAlias(tjoModulePath+"/core", "core")
				if recvIsIdent && recvIdent.Name == coreName {
					return true
				}
				if len(node.Args) == 1 {
					sel.X = ast.NewIdent(coreName)
					neededImports[tjoModulePath+"/core"] = true
					record(sel.Pos(), "shim-core", fmt.Sprintf("rewrite %s(...) -> %s.%s(...)", method, coreName, method))
				}

			case "ReadJson":
				apiName := pkgAlias(tjoModulePath+"/api", "api")
				if !(recvIsIdent && recvIdent.Name == apiName) {
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("ReadJSON")
					neededImports[tjoModulePath+"/api"] = true
					record(sel.Pos(), "helper-api", fmt.Sprintf("rewrite ReadJson(...) -> %s.ReadJSON(...)", apiName))
				}

			case "WriteJson":
				apiName := pkgAlias(tjoModulePath+"/api", "api")
				if !(recvIsIdent && recvIdent.Name == apiName) {
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("JSON")
					neededImports[tjoModulePath+"/api"] = true
					record(sel.Pos(), "helper-api", fmt.Sprintf("rewrite WriteJson(...) -> %s.JSON(...)", apiName))
				}

			case "WriteXML":
				apiName := pkgAlias(tjoModulePath+"/api", "api")
				if !(recvIsIdent && recvIdent.Name == apiName) {
					sel.X = ast.NewIdent(apiName)
					sel.Sel = ast.NewIdent("XML")
					neededImports[tjoModulePath+"/api"] = true
					record(sel.Pos(), "helper-api", fmt.Sprintf("rewrite WriteXML(...) -> %s.XML(...)", apiName))
				}

			case "SanitizeHTML", "SanitizeRichText":
				sanName := pkgAlias(tjoModulePath+"/sanitize", "sanitize")
				targetMethod := strings.TrimPrefix(method, "Sanitize")
				if !(recvIsIdent && recvIdent.Name == sanName) && len(node.Args) == 1 {
					sel.X = ast.NewIdent(sanName)
					sel.Sel = ast.NewIdent(targetMethod)
					neededImports[tjoModulePath+"/sanitize"] = true
					record(sel.Pos(), "helper-sanitize", fmt.Sprintf("rewrite %s(...) -> %s.%s(...)", method, sanName, targetMethod))
				}

			case "PutContext", "GetContext", "ListContext", "DeleteContext":
				if len(node.Args) >= 1 {
					newName := strings.TrimSuffix(method, "Context")
					sel.Sel = ast.NewIdent(newName)
					record(sel.Pos(), "fs-context", fmt.Sprintf("rewrite %s(...) -> %s(...)", method, newName))
				}

			case "GoPage":
				if len(node.Args) == 4 && isRenderReceiver(sel.X) {
					sel.Sel = ast.NewIdent("Page")
					record(sel.Pos(), "render-page", "rewrite Render.GoPage(...) -> Render.Page(...)")
				}

			case "Page", "JetPage":
				if len(node.Args) == 5 && isRenderReceiver(sel.X) {
					if ident, ok := node.Args[3].(*ast.Ident); ok && ident.Name == "nil" {
						sel.Sel = ast.NewIdent("Page")
						node.Args = []ast.Expr{node.Args[0], node.Args[1], node.Args[2], node.Args[4]}
						record(sel.Pos(), "render-page", fmt.Sprintf("rewrite 5-arg Render.%s(..., nil, data) -> Render.Page(..., data)", method))
					} else {
						warn(sel.Pos(), fmt.Sprintf("5-argument Render.%s has non-nil Jet vars; convert to typed struct data (see docs/migrating-from-jet.md)", method))
					}
				}
			}

		case *ast.SelectorExpr:
			switch node.Sel.Name {
			case "NoSurf":
				node.Sel = ast.NewIdent("CSRF")
				record(node.Pos(), "shim-csrf", "rewrite NoSurf -> CSRF")
			case "SecureMiddleware":
				warn(node.Pos(), "security.SecureMiddleware is mounted automatically by the framework since v0.15.0; remove manual mounting from routes.go")
			case "ExporterZipkin", "WithZipkinExporter":
				warn(node.Pos(), "otel Zipkin exporter was removed in v0.24.0 (#475); migrate to OTLP")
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

	// Prune unused github.com/CloudyKit/jet/v6 import if no reference remains.
	jetUsed := false
	if jetIdent, hasJetImport := importIdentByPath[jetImportPath]; hasJetImport {
		if jetIdent == "_" || jetIdent == "." || identUsedAsSelector(file, jetIdent) {
			jetUsed = true
		} else {
			if removeImport(file, jetImportPath) {
				record(file.Package, "drop-jet", "remove unused import "+jetImportPath)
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

func removeImport(file *ast.File, impPath string) bool {
	quoted := strconv.Quote(impPath)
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
	return removed
}

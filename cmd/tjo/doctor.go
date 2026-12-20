package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/jimmitjoo/tjo/validate"
)

// doctorFinding is a single static diagnostic reported by `tjo doctor`.
type doctorFinding struct {
	File    string
	Line    int
	Message string
}

func (f doctorFinding) String() string {
	return fmt.Sprintf("%s:%d: %s", f.File, f.Line, f.Message)
}

type doctorOptions struct {
	extraRules []string
}

// doctorIgnoredDirs skips non-application directories when walking Go source.
var doctorIgnoredDirs = map[string]bool{
	".git":         true,
	"db-data":      true,
	"logs":         true,
	"node_modules": true,
	"testdata":     true,
	"tmp":          true,
	"vendor":       true,
}

// noArgValidateRules are built-in validate rules that take no "=arg" value.
var noArgValidateRules = map[string]bool{
	"accepted": true,
	"date":     true,
	"email":    true,
	"required": true,
	"url":      true,
}

// doDoctor runs static checks on the Tjo application in root, writes findings
// to stderr, and returns a non-nil error when any finding is reported (#403).
func doDoctor(root string, args []string, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	opts, err := parseDoctorArgs(args)
	if err != nil {
		return err
	}
	findings, err := runDoctor(root, opts)
	if err != nil {
		return err
	}
	if len(findings) == 0 {
		fmt.Fprintln(stdout, "doctor: no issues found")
		return nil
	}
	for _, f := range findings {
		fmt.Fprintln(stderr, f.String())
	}
	return fmt.Errorf("doctor found %d issue(s)", len(findings))
}

func parseDoctorArgs(args []string) (doctorOptions, error) {
	var opts doctorOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--rules":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("doctor: --rules requires a comma-separated list of rule names")
			}
			i++
			opts.extraRules = append(opts.extraRules, splitRuleNames(args[i])...)
		case strings.HasPrefix(arg, "--rules="):
			opts.extraRules = append(opts.extraRules, splitRuleNames(strings.TrimPrefix(arg, "--rules="))...)
		default:
			return opts, fmt.Errorf("doctor: unknown flag %q (supported: --rules=name1,name2)", arg)
		}
	}
	return opts, nil
}

func runDoctor(root string, opts doctorOptions) ([]doctorFinding, error) {
	findings, err := checkValidateTags(root, opts.extraRules)
	if err != nil {
		return nil, err
	}
	colFindings, err := checkGeneratedColumns(root)
	if err != nil {
		return nil, err
	}
	findings = append(findings, colFindings...)
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].Message < findings[j].Message
	})
	return findings, nil
}

type parsedGoFile struct {
	rel  string
	fset *token.FileSet
	file *ast.File
}

// checkValidateTags parses all non-test Go files under root with go/parser
// (no build, no reflection) and checks every `validate:"..."` struct tag
// against validate.Builtin(), argument syntax via validate.Parse, cross-field
// references, and any declared custom rules (#403).
func checkValidateTags(root string, extraRules []string) ([]doctorFinding, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}

	var files []parsedGoFile
	err = filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == rootAbs {
				return walkErr
			}
			// Skip unreadable subdirectories (such as Docker's 0700 Postgres
			// data dir) and transiently missing entries instead of aborting.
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
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", p, parseErr)
		}
		rel, err := filepath.Rel(rootAbs, p)
		if err != nil {
			return err
		}
		files = append(files, parsedGoFile{
			rel:  filepath.ToSlash(rel),
			fset: fset,
			file: file,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	builtinList := validate.Builtin()
	builtinSet := make(map[string]bool, len(builtinList))
	for _, name := range builtinList {
		builtinSet[name] = true
	}

	customSet := make(map[string]bool, len(extraRules))
	for _, r := range extraRules {
		customSet[r] = true
	}
	for _, pf := range files {
		for _, r := range extractCustomRuleDirectives(pf.file) {
			customSet[r] = true
		}
	}

	knownList := append([]string(nil), builtinList...)
	for r := range customSet {
		if !builtinSet[r] {
			knownList = append(knownList, r)
		}
	}
	sort.Strings(knownList)

	var findings []doctorFinding
	for _, pf := range files {
		findings = append(findings, inspectFileValidateTags(pf, builtinSet, customSet, knownList)...)
	}
	return findings, nil
}

// extractCustomRuleDirectives parses `// tjo:validate-rules a, b` comments.
func extractCustomRuleDirectives(file *ast.File) []string {
	const prefix = "tjo:validate-rules"
	var rules []string
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
			if !strings.HasPrefix(text, prefix) {
				continue
			}
			rest := strings.TrimPrefix(text, prefix)
			if rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '=' && rest[0] != ':' {
				continue
			}
			rest = strings.TrimLeft(rest, " \t=:")
			rules = append(rules, splitRuleNames(rest)...)
		}
	}
	return rules
}

func splitRuleNames(s string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	}) {
		if tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func inspectFileValidateTags(pf parsedGoFile, builtinSet, customSet map[string]bool, knownList []string) []doctorFinding {
	namedStructs := make(map[*ast.StructType]string)
	ast.Inspect(pf.file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		if st, ok := ts.Type.(*ast.StructType); ok {
			namedStructs[st] = ts.Name.Name
		}
		return true
	})

	var findings []doctorFinding
	ast.Inspect(pf.file, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok || st.Fields == nil {
			return true
		}
		structName := namedStructs[st]
		if structName == "" {
			structName = "struct"
		}
		findings = append(findings, checkStructValidateTags(pf, structName, st, builtinSet, customSet, knownList)...)
		return true
	})
	return findings
}

func checkStructValidateTags(pf parsedGoFile, structName string, st *ast.StructType, builtinSet, customSet map[string]bool, knownList []string) []doctorFinding {
	// Collect exported sibling field names identically to validate.planFor:
	// client names for same/required_with/required_if and Go field names for
	// unique's ignore field.
	clientSet := make(map[string]bool)
	goSet := make(map[string]bool)
	goToClient := make(map[string]string)
	var clientList, goList []string

	for _, f := range st.Fields.List {
		rawTag := ""
		if f.Tag != nil {
			if unq, err := strconv.Unquote(f.Tag.Value); err == nil {
				rawTag = unq
			}
		}
		if len(f.Names) == 0 {
			if emb := embeddedTypeName(f.Type); emb != "" && ast.IsExported(emb) {
				if !goSet[emb] {
					goSet[emb] = true
					goList = append(goList, emb)
				}
			}
			continue
		}
		for _, ident := range f.Names {
			if !ast.IsExported(ident.Name) {
				continue
			}
			if !goSet[ident.Name] {
				goSet[ident.Name] = true
				goList = append(goList, ident.Name)
			}
			cn := astClientName(ident.Name, rawTag)
			if !clientSet[cn] {
				clientSet[cn] = true
				clientList = append(clientList, cn)
			}
			goToClient[ident.Name] = cn
		}
	}
	sort.Strings(clientList)
	sort.Strings(goList)

	var findings []doctorFinding
	for _, f := range st.Fields.List {
		if f.Tag == nil {
			continue
		}
		rawTag, err := strconv.Unquote(f.Tag.Value)
		if err != nil {
			continue
		}
		tagVal := reflect.StructTag(rawTag).Get("validate")
		if strings.TrimSpace(tagVal) == "" {
			continue
		}
		line := pf.fset.Position(f.Tag.Pos()).Line
		for _, ident := range f.Names {
			if !ast.IsExported(ident.Name) {
				continue
			}
			label := structName + "." + ident.Name
			for _, part := range strings.Split(tagVal, ",") {
				trimmed := strings.TrimSpace(part)
				if trimmed == "" {
					findings = append(findings, doctorFinding{
						File:    pf.rel,
						Line:    line,
						Message: fmt.Sprintf("%s: empty rule in validate tag", label),
					})
					continue
				}
				name, arg, hasEq := strings.Cut(trimmed, "=")
				if !builtinSet[name] && !customSet[name] {
					msg := formatUnknownRuleMessage(label, name, knownList)
					findings = append(findings, doctorFinding{File: pf.rel, Line: line, Message: msg})
					continue
				}
				if customSet[name] && !builtinSet[name] {
					continue
				}
				if hasEq && noArgValidateRules[name] {
					findings = append(findings, doctorFinding{
						File:    pf.rel,
						Line:    line,
						Message: fmt.Sprintf("%s: rule %q does not take an argument", label, name),
					})
					continue
				}
				if _, parseErr := validate.Parse(trimmed); parseErr != nil {
					findings = append(findings, doctorFinding{
						File:    pf.rel,
						Line:    line,
						Message: fmt.Sprintf("%s: %v", label, parseErr),
					})
					continue
				}
				if msg := checkCrossFieldRule(label, name, arg, clientSet, clientList, goSet, goList, goToClient); msg != "" {
					findings = append(findings, doctorFinding{File: pf.rel, Line: line, Message: msg})
				}
			}
		}
	}
	return findings
}

func formatUnknownRuleMessage(label, name string, knownList []string) string {
	if guess := closestMatch(name, knownList); guess != "" {
		return fmt.Sprintf("%s: unknown rule %q (did you mean %q?; or list custom rules with // tjo:validate-rules)", label, name, guess)
	}
	return fmt.Sprintf("%s: unknown rule %q (list custom rules with // tjo:validate-rules %s)", label, name, name)
}

func checkCrossFieldRule(
	label, name, arg string,
	clientSet map[string]bool, clientList []string,
	goSet map[string]bool, goList []string,
	goToClient map[string]string,
) string {
	switch name {
	case "same", "required_with":
		if clientSet[arg] {
			return ""
		}
		if cn, ok := goToClient[arg]; ok {
			return fmt.Sprintf("%s: %s names unknown field %q (did you mean %q?)", label, name, arg, cn)
		}
		if guess := closestMatch(arg, clientList); guess != "" {
			return fmt.Sprintf("%s: %s names unknown field %q (did you mean %q?)", label, name, arg, guess)
		}
		return fmt.Sprintf("%s: %s names unknown field %q", label, name, arg)

	case "required_if":
		other, _, _ := strings.Cut(arg, ":")
		if other != "" && clientSet[other] {
			return ""
		}
		if cn, ok := goToClient[other]; ok {
			return fmt.Sprintf("%s: required_if names unknown field %q (did you mean %q?)", label, other, cn)
		}
		if guess := closestMatch(other, clientList); guess != "" {
			return fmt.Sprintf("%s: required_if names unknown field %q (did you mean %q?)", label, other, guess)
		}
		return fmt.Sprintf("%s: required_if names unknown field %q", label, other)

	case "unique":
		_, ignore, hasColon := strings.Cut(arg, ":")
		if !hasColon || ignore == "" || goSet[ignore] {
			return ""
		}
		if guess := closestMatch(ignore, goList); guess != "" {
			return fmt.Sprintf("%s: unique names unknown ignore field %q (use the Go field name; did you mean %q?)", label, ignore, guess)
		}
		return fmt.Sprintf("%s: unique names unknown ignore field %q (use the Go field name)", label, ignore)
	}
	return ""
}

// astClientName matches validate.ClientName on AST struct field tags without
// reflecting on a compiled type.
func astClientName(goName, rawTag string) string {
	st := reflect.StructTag(rawTag)
	for _, key := range []string{"form", "json", "path", "query", "header"} {
		if name, _, _ := strings.Cut(st.Get(key), ","); name != "" && name != "-" {
			return name
		}
	}
	return goName
}

func embeddedTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedTypeName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	default:
		return ""
	}
}

func closestMatch(target string, candidates []string) string {
	if target == "" || len(candidates) == 0 {
		return ""
	}
	lower := strings.ToLower(target)
	maxDist := 2
	if len(lower) <= 3 {
		maxDist = 1
	}
	best := ""
	bestDist := maxDist + 1
	for _, c := range candidates {
		d := levenshtein(lower, strings.ToLower(c))
		if d < bestDist {
			bestDist = d
			best = c
		}
	}
	if bestDist <= maxDist {
		return best
	}
	return ""
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, min(ins, sub))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

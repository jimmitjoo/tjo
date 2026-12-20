// Command apireview inventories the public Go API of github.com/jimmitjoo/tjo
// and checks snapshots for breaking API changes using only the Go standard
// library (go/types, go/importer, go/parser, go/ast) (#178).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const modulePath = "github.com/jimmitjoo/tjo"

// APISnapshot is a deterministic, JSON-serializable record of every exported
// symbol across all public packages of a Go module.
type APISnapshot struct {
	Module   string            `json:"module"`
	Packages []PackageSnapshot `json:"packages"`
}

// PackageSnapshot holds the exported symbols of one public package.
type PackageSnapshot struct {
	ImportPath string         `json:"import_path"`
	Symbols    []ExportSymbol `json:"symbols"`
}

// ExportSymbol describes one exported identifier in a package.
type ExportSymbol struct {
	Kind       string `json:"kind"` // const, var, func, type, method, field, interface_method
	Name       string `json:"name"`
	Signature  string `json:"signature"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Deprecated string `json:"deprecated,omitempty"`
}

// AuditFinding records one item surfaced by the pre-v1.0 API audit rules.
type AuditFinding struct {
	Category   string `json:"category"` // deprecated, missing_context, returns_bool, exported_fields
	ImportPath string `json:"import_path"`
	Symbol     string `json:"symbol"`
	Signature  string `json:"signature"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Detail     string `json:"detail"`
}

// AuditReport summarizes an APISnapshot plus rule-based audit findings.
type AuditReport struct {
	Module         string         `json:"module"`
	PackageCount   int            `json:"package_count"`
	SymbolCount    int            `json:"symbol_count"`
	PackageSummary []PkgSummary   `json:"package_summary"`
	Findings       []AuditFinding `json:"findings"`
}

// PkgSummary reports per-package exported symbol counts.
type PkgSummary struct {
	ImportPath string `json:"import_path"`
	Types      int    `json:"types"`
	Funcs      int    `json:"funcs"`
	Methods    int    `json:"methods"`
	VarsConsts int    `json:"vars_consts"`
	Deprecated int    `json:"deprecated"`
}

// DiffItem describes one change between two APISnapshots.
type DiffItem struct {
	ImportPath string `json:"import_path"`
	Symbol     string `json:"symbol"`
	Change     string `json:"change"`
}

// DiffReport separates incompatible (breaking) changes from compatible additions.
type DiffReport struct {
	Breaking   []DiffItem `json:"breaking"`
	Compatible []DiffItem `json:"compatible"`
}

func main() {
	var (
		rootDir      = flag.String("root", ".", "module root directory to inspect")
		snapshotPath = flag.String("snapshot", "", "write API snapshot JSON to this file (or '-' for stdout)")
		diffPath     = flag.String("diff", "", "compare current API against a baseline snapshot JSON file; exits 1 on breaking changes")
		jsonOut      = flag.Bool("json", false, "emit audit report or diff report as JSON")
	)
	flag.Parse()

	absRoot, err := filepath.Abs(*rootDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	snap, err := CollectSnapshot(absRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "apireview: %v\n", err)
		os.Exit(1)
	}

	if *snapshotPath != "" {
		b, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		b = append(b, '\n')
		if *snapshotPath == "-" {
			_, _ = os.Stdout.Write(b)
			return
		}
		if err := os.WriteFile(*snapshotPath, b, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *diffPath != "" {
		raw, err := os.ReadFile(*diffPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "apireview: read baseline %s: %v\n", *diffPath, err)
			os.Exit(2)
		}
		var base APISnapshot
		if err := json.Unmarshal(raw, &base); err != nil {
			fmt.Fprintf(os.Stderr, "apireview: decode baseline %s: %v\n", *diffPath, err)
			os.Exit(2)
		}
		diff := CompareSnapshots(base, snap)
		if *jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(diff)
		} else {
			printDiffReport(os.Stdout, diff)
		}
		if len(diff.Breaking) > 0 {
			os.Exit(1)
		}
		return
	}

	audit := AuditSnapshot(snap)
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(audit)
		return
	}
	printAuditReport(os.Stdout, audit)
}

type goListPackage struct {
	ImportPath string
	Dir        string
	Export     string
	GoFiles    []string
	Module     *struct {
		Path string
	}
}

// isPublicPackage filters out internal packages, binaries, docs, evals, and
// tooling scripts so only importable library packages remain.
func isPublicPackage(modPath, importPath string) bool {
	if importPath != modPath && !strings.HasPrefix(importPath, modPath+"/") {
		return false
	}
	rel := strings.TrimPrefix(importPath, modPath)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return true
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "internal" {
			return false
		}
	}
	switch parts[0] {
	case "cmd", "docs", "evals", "scripts":
		return false
	}
	return true
}

// CollectSnapshot inspects every public package under rootDir via `go list` +
// `go/types` and extracts every exported symbol along with source positions
// and Deprecated doc notices.
func CollectSnapshot(rootDir string) (APISnapshot, error) {
	cmd := exec.Command("go", "list", "-export", "-deps", "-json", "./...")
	cmd.Dir = rootDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return APISnapshot{}, fmt.Errorf("go list: %w\n%s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return APISnapshot{}, fmt.Errorf("go list: %w", err)
	}

	exports := make(map[string]string)
	var publicPkgs []goListPackage
	modName := modulePath

	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p goListPackage
		if err := dec.Decode(&p); err != nil {
			return APISnapshot{}, fmt.Errorf("decode go list output: %w", err)
		}
		if p.ImportPath == "" {
			continue
		}
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
		if p.Module != nil && p.Module.Path != "" && p.Dir == rootDir {
			modName = p.Module.Path
		}
		publicPkgs = append(publicPkgs, p)
	}

	// Keep only public packages belonging to this module.
	var filtered []goListPackage
	seen := make(map[string]bool)
	for _, p := range publicPkgs {
		if seen[p.ImportPath] || !isPublicPackage(modName, p.ImportPath) {
			continue
		}
		seen[p.ImportPath] = true
		filtered = append(filtered, p)
	}
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].ImportPath < filtered[j].ImportPath
	})

	fset := token.NewFileSet()
	gcImp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		exp, ok := exports[path]
		if !ok || exp == "" {
			return nil, fmt.Errorf("no export file for %s", path)
		}
		return os.Open(exp)
	})
	stdImp := importer.Default()

	snap := APISnapshot{Module: modName}
	for _, lp := range filtered {
		var pkg *types.Package
		if exports[lp.ImportPath] != "" {
			pkg, err = gcImp.Import(lp.ImportPath)
		} else {
			pkg, err = stdImp.Import(lp.ImportPath)
		}
		if err != nil {
			return APISnapshot{}, fmt.Errorf("import %s: %w", lp.ImportPath, err)
		}

		meta := collectASTMeta(rootDir, lp.Dir, lp.GoFiles)
		syms := extractPackageSymbols(pkg, meta)
		snap.Packages = append(snap.Packages, PackageSnapshot{
			ImportPath: lp.ImportPath,
			Symbols:    syms,
		})
	}
	return snap, nil
}

type astSymMeta struct {
	file       string
	line       int
	deprecated string
}

func collectASTMeta(rootDir, pkgDir string, goFiles []string) map[string]astSymMeta {
	meta := make(map[string]astSymMeta)
	fset := token.NewFileSet()

	setMeta := func(key string, pos token.Pos, doc *ast.CommentGroup) {
		p := fset.Position(pos)
		rel, err := filepath.Rel(rootDir, p.Filename)
		if err != nil {
			rel = p.Filename
		}
		meta[key] = astSymMeta{
			file:       filepath.ToSlash(rel),
			line:       p.Line,
			deprecated: extractDeprecated(doc),
		}
	}

	for _, name := range goFiles {
		full := filepath.Join(pkgDir, name)
		file, err := parser.ParseFile(fset, full, nil, parser.ParseComments)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil || len(d.Recv.List) == 0 {
					setMeta("func:"+d.Name.Name, d.Name.Pos(), d.Doc)
					continue
				}
				recvName := recvBaseTypeName(d.Recv.List[0].Type)
				if recvName != "" {
					setMeta("method:"+recvName+"."+d.Name.Name, d.Name.Pos(), d.Doc)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !s.Name.IsExported() {
							continue
						}
						doc := s.Doc
						if doc == nil {
							doc = d.Doc
						}
						setMeta("type:"+s.Name.Name, s.Name.Pos(), doc)
						switch st := s.Type.(type) {
						case *ast.StructType:
							for _, f := range st.Fields.List {
								fdoc := f.Doc
								if fdoc == nil {
									fdoc = f.Comment
								}
								if len(f.Names) == 0 {
									emb := recvBaseTypeName(f.Type)
									if emb != "" && ast.IsExported(emb) {
										setMeta("field:"+s.Name.Name+"."+emb, f.Pos(), fdoc)
									}
									continue
								}
								for _, id := range f.Names {
									if id.IsExported() {
										setMeta("field:"+s.Name.Name+"."+id.Name, id.Pos(), fdoc)
									}
								}
							}
						case *ast.InterfaceType:
							for _, m := range st.Methods.List {
								mdoc := m.Doc
								if mdoc == nil {
									mdoc = m.Comment
								}
								for _, id := range m.Names {
									if id.IsExported() {
										setMeta("iface:"+s.Name.Name+"."+id.Name, id.Pos(), mdoc)
									}
								}
							}
						}
					case *ast.ValueSpec:
						doc := s.Doc
						if doc == nil {
							doc = d.Doc
						}
						kind := "var:"
						if d.Tok == token.CONST {
							kind = "const:"
						}
						for _, id := range s.Names {
							if id.IsExported() {
								setMeta(kind+id.Name, id.Pos(), doc)
							}
						}
					}
				}
			}
		}
	}
	return meta
}

func recvBaseTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return recvBaseTypeName(e.X)
	case *ast.IndexExpr:
		return recvBaseTypeName(e.X)
	case *ast.IndexListExpr:
		return recvBaseTypeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	default:
		return ""
	}
}

func extractDeprecated(cg *ast.CommentGroup) string {
	if cg == nil {
		return ""
	}
	for _, line := range strings.Split(cg.Text(), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Deprecated:") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "Deprecated:"))
		}
	}
	return ""
}

func extractPackageSymbols(pkg *types.Package, meta map[string]astSymMeta) []ExportSymbol {
	qual := func(other *types.Package) string {
		if other == nil || other == pkg {
			return ""
		}
		return other.Path()
	}

	var syms []ExportSymbol
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj == nil || !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.Const:
			m := meta["const:"+o.Name()]
			syms = append(syms, ExportSymbol{
				Kind:       "const",
				Name:       o.Name(),
				Signature:  types.TypeString(o.Type(), qual),
				File:       m.file,
				Line:       m.line,
				Deprecated: m.deprecated,
			})
		case *types.Var:
			m := meta["var:"+o.Name()]
			syms = append(syms, ExportSymbol{
				Kind:       "var",
				Name:       o.Name(),
				Signature:  types.TypeString(o.Type(), qual),
				File:       m.file,
				Line:       m.line,
				Deprecated: m.deprecated,
			})
		case *types.Func:
			m := meta["func:"+o.Name()]
			syms = append(syms, ExportSymbol{
				Kind:       "func",
				Name:       o.Name(),
				Signature:  types.TypeString(o.Type(), qual),
				File:       m.file,
				Line:       m.line,
				Deprecated: m.deprecated,
			})
		case *types.TypeName:
			m := meta["type:"+o.Name()]
			typeSig := types.TypeString(o.Type().Underlying(), qual)
			if o.IsAlias() {
				typeSig = "= " + types.TypeString(types.Unalias(o.Type()), qual)
			}
			syms = append(syms, ExportSymbol{
				Kind:       "type",
				Name:       o.Name(),
				Signature:  typeSig,
				File:       m.file,
				Line:       m.line,
				Deprecated: m.deprecated,
			})

			if o.IsAlias() {
				continue
			}

			// Struct fields.
			if st, ok := o.Type().Underlying().(*types.Struct); ok {
				for i := 0; i < st.NumFields(); i++ {
					f := st.Field(i)
					if !f.Exported() {
						continue
					}
					fm := meta["field:"+o.Name()+"."+f.Name()]
					syms = append(syms, ExportSymbol{
						Kind:       "field",
						Name:       o.Name() + "." + f.Name(),
						Signature:  types.TypeString(f.Type(), qual),
						File:       fm.file,
						Line:       fm.line,
						Deprecated: fm.deprecated,
					})
				}
			}

			// Interface methods.
			if iface, ok := o.Type().Underlying().(*types.Interface); ok {
				for i := 0; i < iface.NumMethods(); i++ {
					im := iface.Method(i)
					if !im.Exported() {
						continue
					}
					mm := meta["iface:"+o.Name()+"."+im.Name()]
					syms = append(syms, ExportSymbol{
						Kind:       "interface_method",
						Name:       o.Name() + "." + im.Name(),
						Signature:  types.TypeString(im.Type(), qual),
						File:       mm.file,
						Line:       mm.line,
						Deprecated: mm.deprecated,
					})
				}
				continue
			}

			// Declared methods on named type (pointer + value receivers).
			if named, ok := o.Type().(*types.Named); ok {
				for i := 0; i < named.NumMethods(); i++ {
					meth := named.Method(i)
					if !meth.Exported() {
						continue
					}
					recvLabel := o.Name()
					if sig, ok := meth.Type().(*types.Signature); ok && sig.Recv() != nil {
						if _, isPtr := sig.Recv().Type().(*types.Pointer); isPtr {
							recvLabel = "(*" + o.Name() + ")"
						}
					}
					mm := meta["method:"+o.Name()+"."+meth.Name()]
					syms = append(syms, ExportSymbol{
						Kind:       "method",
						Name:       recvLabel + "." + meth.Name(),
						Signature:  types.TypeString(meth.Type(), qual),
						File:       mm.file,
						Line:       mm.line,
						Deprecated: mm.deprecated,
					})
				}
			}
		}
	}

	sort.Slice(syms, func(i, j int) bool {
		if syms[i].Kind != syms[j].Kind {
			return syms[i].Kind < syms[j].Kind
		}
		return syms[i].Name < syms[j].Name
	})
	return syms
}

// CompareSnapshots reports breaking removals/changes and compatible additions
// between a baseline APISnapshot and the current APISnapshot.
func CompareSnapshots(base, curr APISnapshot) DiffReport {
	var diff DiffReport

	basePkgs := make(map[string]PackageSnapshot, len(base.Packages))
	for _, p := range base.Packages {
		basePkgs[p.ImportPath] = p
	}
	currPkgs := make(map[string]PackageSnapshot, len(curr.Packages))
	for _, p := range curr.Packages {
		currPkgs[p.ImportPath] = p
	}

	for _, bp := range base.Packages {
		cp, ok := currPkgs[bp.ImportPath]
		if !ok {
			diff.Breaking = append(diff.Breaking, DiffItem{
				ImportPath: bp.ImportPath,
				Symbol:     "<package>",
				Change:     "removed exported package",
			})
			continue
		}
		currSyms := make(map[string]ExportSymbol, len(cp.Symbols))
		for _, s := range cp.Symbols {
			currSyms[s.Kind+":"+s.Name] = s
		}
		baseSyms := make(map[string]ExportSymbol, len(bp.Symbols))
		for _, s := range bp.Symbols {
			baseSyms[s.Kind+":"+s.Name] = s
		}

		for _, bs := range bp.Symbols {
			key := bs.Kind + ":" + bs.Name
			cs, ok := currSyms[key]
			if !ok {
				diff.Breaking = append(diff.Breaking, DiffItem{
					ImportPath: bp.ImportPath,
					Symbol:     bs.Name,
					Change:     fmt.Sprintf("removed %s (%s)", bs.Kind, bs.Signature),
				})
				continue
			}
			// For struct types, field additions/removals are checked individually;
			// compare underlying signature for non-structs and for all funcs/methods/vars/consts/fields.
			if bs.Kind != "type" && bs.Signature != cs.Signature {
				diff.Breaking = append(diff.Breaking, DiffItem{
					ImportPath: bp.ImportPath,
					Symbol:     bs.Name,
					Change:     fmt.Sprintf("changed %s signature: %s -> %s", bs.Kind, bs.Signature, cs.Signature),
				})
			} else if bs.Kind == "type" && !strings.HasPrefix(bs.Signature, "struct{") && !strings.HasPrefix(bs.Signature, "interface{") && bs.Signature != cs.Signature {
				diff.Breaking = append(diff.Breaking, DiffItem{
					ImportPath: bp.ImportPath,
					Symbol:     bs.Name,
					Change:     fmt.Sprintf("changed type definition: %s -> %s", bs.Signature, cs.Signature),
				})
			}
		}

		for _, cs := range cp.Symbols {
			key := cs.Kind + ":" + cs.Name
			if _, existed := baseSyms[key]; existed {
				continue
			}
			// Adding a method to an existing exported interface breaks implementers.
			if cs.Kind == "interface_method" {
				ifaceName, _, _ := strings.Cut(cs.Name, ".")
				if _, ifaceExisted := baseSyms["type:"+ifaceName]; ifaceExisted {
					diff.Breaking = append(diff.Breaking, DiffItem{
						ImportPath: cp.ImportPath,
						Symbol:     cs.Name,
						Change:     fmt.Sprintf("added interface method (%s)", cs.Signature),
					})
					continue
				}
			}
			diff.Compatible = append(diff.Compatible, DiffItem{
				ImportPath: cp.ImportPath,
				Symbol:     cs.Name,
				Change:     fmt.Sprintf("added %s (%s)", cs.Kind, cs.Signature),
			})
		}
	}

	for _, cp := range curr.Packages {
		if _, ok := basePkgs[cp.ImportPath]; !ok {
			diff.Compatible = append(diff.Compatible, DiffItem{
				ImportPath: cp.ImportPath,
				Symbol:     "<package>",
				Change:     "added exported package",
			})
		}
	}

	sortDiff := func(items []DiffItem) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].ImportPath != items[j].ImportPath {
				return items[i].ImportPath < items[j].ImportPath
			}
			if items[i].Symbol != items[j].Symbol {
				return items[i].Symbol < items[j].Symbol
			}
			return items[i].Change < items[j].Change
		})
	}
	sortDiff(diff.Breaking)
	sortDiff(diff.Compatible)
	return diff
}

// ioPackageHints names packages where fallible methods generally perform I/O.
var ioPackageHints = map[string]bool{
	"activity":                    true,
	"auth":                        true,
	"cache":                       true,
	"cache/badgercache":           true,
	"cache/tenantcache":           true,
	"database":                    true,
	"email":                       true,
	"events":                      true,
	"filesystems":                 true,
	"filesystems/localfs":         true,
	"filesystems/memfs":           true,
	"filesystems/miniofilesystem": true,
	"filesystems/s3filesystem":    true,
	"filesystems/tenantfs":        true,
	"flags":                       true,
	"gdpr":                        true,
	"httpclient":                  true,
	"inventory":                   true,
	"jobs":                        true,
	"llm":                         true,
	"notify":                      true,
	"payments":                    true,
	"pubsub":                      true,
	"scheduler":                   true,
	"search":                      true,
	"session":                     true,
	"sms":                         true,
	"webhook":                     true,
	"websocket":                   true,
}

var ioVerbPrefixes = []string{
	"Get", "Set", "Put", "List", "Delete", "Remove", "Create", "Update", "Save",
	"Insert", "Find", "Fetch", "Load", "Send", "Publish", "Subscribe", "Enqueue",
	"Dispatch", "Run", "Exec", "Query", "Ping", "Flush", "Forget", "Empty",
	"Migrate", "Seed", "Connect", "Open", "Close", "Download", "Upload",
	"Charge", "Refund", "Capture", "Cancel", "Reserve", "Release", "Commit",
	"Authenticate", "Verify", "Revoke", "Record", "Export", "Erase",
}

// AuditSnapshot scans an APISnapshot for the four pre-v1.0 API review criteria
// in #178: Deprecated notices, I/O signatures without context.Context first,
// bool return values on operations, and structs with many exported fields.
func AuditSnapshot(snap APISnapshot) AuditReport {
	report := AuditReport{
		Module:       snap.Module,
		PackageCount: len(snap.Packages),
	}

	for _, pkg := range snap.Packages {
		relPkg := strings.TrimPrefix(pkg.ImportPath, snap.Module)
		relPkg = strings.TrimPrefix(relPkg, "/")
		summary := PkgSummary{ImportPath: pkg.ImportPath}
		structFields := make(map[string][]ExportSymbol)

		for _, s := range pkg.Symbols {
			report.SymbolCount++
			switch s.Kind {
			case "type":
				summary.Types++
			case "func":
				summary.Funcs++
			case "method", "interface_method":
				summary.Methods++
			case "var", "const":
				summary.VarsConsts++
			case "field":
				typeName, _, _ := strings.Cut(s.Name, ".")
				structFields[typeName] = append(structFields[typeName], s)
			}

			if s.Deprecated != "" {
				summary.Deprecated++
				report.Findings = append(report.Findings, AuditFinding{
					Category:   "deprecated",
					ImportPath: pkg.ImportPath,
					Symbol:     s.Name,
					Signature:  s.Signature,
					File:       s.File,
					Line:       s.Line,
					Detail:     s.Deprecated,
				})
			}

			if s.Kind == "func" || s.Kind == "method" || s.Kind == "interface_method" {
				shortName := s.Name
				if dot := strings.LastIndex(shortName, "."); dot >= 0 {
					shortName = shortName[dot+1:]
				}
				params, results := splitFuncSignature(s.Signature)

				// 1. Check for I/O-shaped methods/funcs returning error without context.Context first.
				if strings.Contains(results, "error") && !firstParamIsContext(params) && !hasHTTPRequestParam(params) {
					if ioPackageHints[relPkg] || relPkg == "" || hasIOParam(params) {
						if hasAnyPrefix(shortName, ioVerbPrefixes) || hasIOParam(params) {
							report.Findings = append(report.Findings, AuditFinding{
								Category:   "missing_context",
								ImportPath: pkg.ImportPath,
								Symbol:     s.Name,
								Signature:  s.Signature,
								File:       s.File,
								Line:       s.Line,
								Detail:     "returns error without context.Context as first parameter",
							})
						}
					}
				}

				// 2. Check for bool returns in I/O packages or on mutating/lookup names.
				if returnsBool(results) && !strings.HasPrefix(shortName, "Is") && !strings.HasPrefix(shortName, "Has") {
					if ioPackageHints[relPkg] || relPkg == "" {
						report.Findings = append(report.Findings, AuditFinding{
							Category:   "returns_bool",
							ImportPath: pkg.ImportPath,
							Symbol:     s.Name,
							Signature:  s.Signature,
							File:       s.File,
							Line:       s.Line,
							Detail:     "returns bool (check whether an error should be returned instead)",
						})
					}
				}
			}
		}

		// 3. Flag structs with >= 6 exported fields or exported dependency/service fields.
		var structNames []string
		for tn := range structFields {
			structNames = append(structNames, tn)
		}
		sort.Strings(structNames)
		for _, tn := range structNames {
			fields := structFields[tn]
			var depFields []string
			for _, f := range fields {
				if looksLikeDependencyField(f.Signature) {
					_, fname, _ := strings.Cut(f.Name, ".")
					depFields = append(depFields, fname+":"+f.Signature)
				}
			}
			if len(depFields) > 0 || len(fields) >= 8 {
				detail := fmt.Sprintf("%d exported fields", len(fields))
				if len(depFields) > 0 {
					detail += fmt.Sprintf(" (dependency/service fields: %s)", strings.Join(depFields, ", "))
				}
				report.Findings = append(report.Findings, AuditFinding{
					Category:   "exported_fields",
					ImportPath: pkg.ImportPath,
					Symbol:     tn,
					Detail:     detail,
				})
			}
		}

		report.PackageSummary = append(report.PackageSummary, summary)
	}

	return report
}

func splitFuncSignature(sig string) (params, results string) {
	if !strings.HasPrefix(sig, "func(") {
		// Generic function: func[T any](...) ...
		idx := strings.Index(sig, "(")
		if idx < 0 {
			return "", ""
		}
		sig = sig[idx:]
	} else {
		sig = strings.TrimPrefix(sig, "func")
	}
	depth := 0
	end := -1
	for i := 0; i < len(sig); i++ {
		switch sig[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return "", ""
	}
	return strings.TrimSpace(sig[1:end]), strings.TrimSpace(sig[end+1:])
}

func firstParamIsContext(params string) bool {
	return strings.HasPrefix(params, "context.Context") || strings.Contains(firstParam(params), "context.Context")
}

func firstParam(params string) string {
	depth := 0
	for i := 0; i < len(params); i++ {
		switch params[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				return strings.TrimSpace(params[:i])
			}
		}
	}
	return strings.TrimSpace(params)
}

func hasHTTPRequestParam(params string) bool {
	return strings.Contains(params, "*net/http.Request") || strings.Contains(params, "http.ResponseWriter")
}

func hasIOParam(params string) bool {
	for _, needle := range []string{"*database/sql.DB", "*database/sql.Tx", "io.Reader", "io.Writer", "*net/http.Client"} {
		if strings.Contains(params, needle) {
			return true
		}
	}
	return false
}

func returnsBool(results string) bool {
	if results == "bool" {
		return true
	}
	if strings.HasPrefix(results, "(") && strings.HasSuffix(results, ")") {
		inner := results[1 : len(results)-1]
		for _, part := range strings.Split(inner, ",") {
			if strings.TrimSpace(part) == "bool" {
				return true
			}
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func looksLikeDependencyField(sig string) bool {
	for _, needle := range []string{
		"*database/sql.DB",
		"*net/http.Client",
		"*log/slog.Logger",
		"chi.Mux",
		"chi.Router",
		"scs.SessionManager",
		"clock.Clock",
		"filesystems.FS",
		"cache.Cache",
	} {
		if strings.Contains(sig, needle) {
			return true
		}
	}
	return false
}

func printAuditReport(w io.Writer, r AuditReport) {
	fmt.Fprintf(w, "API Review Inventory: %s (%d public packages, %d exported symbols)\n\n", r.Module, r.PackageCount, r.SymbolCount)
	fmt.Fprintln(w, "Package Summary:")
	for _, p := range r.PackageSummary {
		rel := strings.TrimPrefix(p.ImportPath, r.Module)
		if rel == "" {
			rel = "."
		} else {
			rel = strings.TrimPrefix(rel, "/")
		}
		fmt.Fprintf(w, "  %-32s types=%-3d funcs=%-3d methods=%-4d vars/consts=%-3d deprecated=%d\n",
			rel, p.Types, p.Funcs, p.Methods, p.VarsConsts, p.Deprecated)
	}

	for _, cat := range []struct {
		key   string
		title string
	}{
		{"deprecated", "Deprecated Symbols"},
		{"missing_context", "I/O Methods/Funcs Returning Error Without context.Context First"},
		{"returns_bool", "Methods/Funcs Returning bool in I/O Packages"},
		{"exported_fields", "Structs with Dependency Fields or >= 8 Exported Fields"},
	} {
		var list []AuditFinding
		for _, f := range r.Findings {
			if f.Category == cat.key {
				list = append(list, f)
			}
		}
		fmt.Fprintf(w, "\n%s (%d):\n", cat.title, len(list))
		for _, f := range list {
			rel := strings.TrimPrefix(f.ImportPath, r.Module)
			if rel == "" {
				rel = "."
			} else {
				rel = strings.TrimPrefix(rel, "/")
			}
			loc := ""
			if f.File != "" && f.Line > 0 {
				loc = fmt.Sprintf(" [%s:%d]", f.File, f.Line)
			}
			if f.Signature != "" {
				fmt.Fprintf(w, "  - %s %s %s%s : %s\n", rel, f.Symbol, f.Signature, loc, f.Detail)
			} else {
				fmt.Fprintf(w, "  - %s %s%s : %s\n", rel, f.Symbol, loc, f.Detail)
			}
		}
	}
}

func printDiffReport(w io.Writer, d DiffReport) {
	fmt.Fprintf(w, "Breaking changes: %d\n", len(d.Breaking))
	for _, item := range d.Breaking {
		fmt.Fprintf(w, "  BREAK  %s %s: %s\n", item.ImportPath, item.Symbol, item.Change)
	}
	fmt.Fprintf(w, "Compatible changes: %d\n", len(d.Compatible))
	for _, item := range d.Compatible {
		fmt.Fprintf(w, "  ADD    %s %s: %s\n", item.ImportPath, item.Symbol, item.Change)
	}
}

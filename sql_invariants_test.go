package tjo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// goFiles parses every non-test .go file in the module.
func goFiles(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(path)] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fset, files
}

// stringsIn calls fn for every string literal in f, with the path of nodes
// from the file down to it.
func stringsIn(f *ast.File, fn func(lit string, pos token.Pos, stack []ast.Node)) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				fn(s, lit.Pos(), stack)
			}
		}
		return true
	})
}

// INSERT IGNORE turns every error into a warning: data too long, a NOT NULL
// column, a bad foreign key. Even in strict sql_mode the row is cut off or
// dropped and the statement reports success (#352, #333). Use ON DUPLICATE
// KEY UPDATE with a no-op assignment for "insert unless it exists".
func TestNoInsertIgnore(t *testing.T) {
	fset, files := goFiles(t)
	re := regexp.MustCompile(`(?i)\bINSERT\s+IGNORE\b`)
	for _, f := range files {
		stringsIn(f, func(lit string, pos token.Pos, _ []ast.Node) {
			if re.MatchString(lit) {
				t.Errorf("%s: INSERT IGNORE hides data errors; use ON DUPLICATE KEY UPDATE", fset.Position(pos))
			}
		})
	}
}

// sqliteOnly are functions whose DDL never runs on MySQL, and why.
var sqliteOnly = map[string]string{
	"jobs/manager.go initializePersistenceSchema": "deprecated SetPersistence; its TEXT PRIMARY KEY and DATETIME fail on MySQL and Postgres before any index",
}

// MySQL has no CREATE INDEX IF NOT EXISTS, and MySQL 8.4 refuses it as a
// syntax error, which on a starter's first boot stopped Migrate (#317). A
// statement with it must sit in the branch of a dialect switch that is not
// MySQL's, in a switch that has a MySQL branch of its own.
func TestNoCreateIndexIfNotExistsOnMySQL(t *testing.T) {
	fset, files := goFiles(t)
	re := regexp.MustCompile(`(?i)\bCREATE\s+(UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\b`)
	for path, f := range files {
		stringsIn(f, func(lit string, pos token.Pos, stack []ast.Node) {
			if !re.MatchString(lit) || notMySQL(stack) {
				return
			}
			if fn := enclosingFunc(stack); sqliteOnly[path+" "+fn] != "" {
				return
			}
			t.Errorf("%s: CREATE INDEX IF NOT EXISTS can run on MySQL, which has no such statement; give MySQL its own branch", fset.Position(pos))
		})
	}
}

// notMySQL reports whether the innermost case clause around the literal is
// not MySQL's while its switch has a case that is.
func notMySQL(stack []ast.Node) bool {
	for i := len(stack) - 1; i > 0; i-- {
		cc, ok := stack[i].(*ast.CaseClause)
		if !ok {
			continue
		}
		sw, ok := stack[i-1].(*ast.BlockStmt)
		if !ok || mentionsMySQL(cc.List) {
			return false
		}
		for _, s := range sw.List {
			if other, ok := s.(*ast.CaseClause); ok && mentionsMySQL(other.List) {
				return true
			}
		}
		return false
	}
	return false
}

func mentionsMySQL(exprs []ast.Expr) bool {
	found := false
	for _, e := range exprs {
		ast.Inspect(e, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.BasicLit:
				if s, err := strconv.Unquote(v.Value); err == nil && (s == "mysql" || s == "mariadb") {
					found = true
				}
			case *ast.Ident:
				if strings.Contains(v.Name, "MySQL") {
					found = true
				}
			}
			return true
		})
	}
	return found
}

func enclosingFunc(stack []ast.Node) string {
	for i := len(stack) - 1; i >= 0; i-- {
		if fd, ok := stack[i].(*ast.FuncDecl); ok {
			return fd.Name.Name
		}
	}
	return ""
}

// A rows.Next loop stops on the last row and on an error alike, so a
// function that loops over rows has to ask rows.Err which it was, or it
// treats part of a result as all of it (Chunk and ChunkByID, the batch
// sweep in jobs, #333). It also closes the rows, unless they were handed to
// it and their owner does.
func TestRowsLoopsCheckErrAndClose(t *testing.T) {
	fset, files := goFiles(t)
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			var body *ast.BlockStmt
			var params *ast.FieldList
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body, params = fn.Body, fn.Type.Params
			case *ast.FuncLit:
				body, params = fn.Body, fn.Type.Params
			default:
				return true
			}
			if body == nil {
				return true
			}
			loops, calls := rowsLoops(n, body)
			for name, pos := range loops {
				if !calls[name+".Err"] {
					t.Errorf("%s: a %s.Next loop without %s.Err reads an error as the end of the rows", fset.Position(pos), name, name)
				}
				if !calls[name+".Close"] && !isParam(params, name) {
					t.Errorf("%s: %s is looped over and never closed", fset.Position(pos), name)
				}
			}
			return true
		})
	}
}

// rowsLoops returns the variables a function's own body loops over with
// for x.Next(), and the x.Method calls it makes, not counting nested
// function literals, which are checked on their own.
func rowsLoops(fn ast.Node, body *ast.BlockStmt) (map[string]token.Pos, map[string]bool) {
	loops := map[string]token.Pos{}
	calls := map[string]bool{}
	ast.Inspect(body, func(m ast.Node) bool {
		if lit, ok := m.(*ast.FuncLit); ok && lit != fn {
			return false
		}
		if fs, ok := m.(*ast.ForStmt); ok && fs.Init == nil && fs.Post == nil {
			if c, ok := fs.Cond.(*ast.CallExpr); ok && len(c.Args) == 0 {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Next" {
					if id, ok := s.X.(*ast.Ident); ok {
						loops[id.Name] = c.Pos()
					}
				}
			}
		}
		if c, ok := m.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok {
				if id, ok := s.X.(*ast.Ident); ok {
					calls[id.Name+"."+s.Sel.Name] = true
				}
			}
		}
		return true
	})
	return loops, calls
}

func isParam(params *ast.FieldList, name string) bool {
	if params == nil {
		return false
	}
	for _, f := range params.List {
		for _, n := range f.Names {
			if n.Name == name {
				return true
			}
		}
	}
	return false
}

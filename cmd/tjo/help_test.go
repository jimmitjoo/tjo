package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/fatih/color"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureHelp(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	origOut := color.Output
	origNoColor := color.NoColor
	color.Output = &buf
	color.NoColor = true
	t.Cleanup(func() {
		color.Output = origOut
		color.NoColor = origNoColor
	})
	showHelp()
	return buf.String()
}

func switchStringCases(t *testing.T, filename, funcName string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, 0)
	require.NoError(t, err)

	var cases []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, expr := range cc.List {
				lit, ok := expr.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				cases = append(cases, val)
			}
			return true
		})
	}
	return cases
}

func TestShowHelpListsAllCommands(t *testing.T) {
	out := captureHelp(t)

	for _, cmd := range switchStringCases(t, "main.go", "main") {
		assert.Contains(t, out, cmd, "showHelp missing top-level command %q", cmd)
	}
	assert.Contains(t, out, "mcp", "showHelp missing standalone command mcp")

	cmds := makeCommands()
	require.NotEmpty(t, cmds, "makeCommands must not be empty")
	seen := make(map[string]bool, len(cmds))
	for _, cmd := range cmds {
		require.NotEmpty(t, cmd.name, "makeCommand has empty name")
		require.NotEmpty(t, cmd.help, "makeCommand %q has empty help", cmd.name)
		require.NotNil(t, cmd.run, "makeCommand %q has nil runner", cmd.name)
		assert.False(t, seen[cmd.name], "duplicate makeCommand %q", cmd.name)
		seen[cmd.name] = true

		assert.True(t,
			strings.Contains(out, "make "+cmd.name+" ") ||
				strings.Contains(out, "make "+cmd.name+"\t") ||
				strings.Contains(out, "make "+cmd.name+"\n"),
			"showHelp missing \"make %s\"", cmd.name)
	}

	for name := range writesFrameworkCode {
		assert.True(t, seen[name], "writesFrameworkCode entry %q is not in makeCommands", name)
	}

	for _, sub := range switchStringCases(t, "migrate.go", "doMigrate") {
		assert.Contains(t, out, "migrate "+sub, "showHelp missing \"migrate %s\"", sub)
	}
	assert.Contains(t, out, "migrate down all", "showHelp missing \"migrate down all\"")

	err := doMake("no-such-subcommand", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unknown subcommand")
}

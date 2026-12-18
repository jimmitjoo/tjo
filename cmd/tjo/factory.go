package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/gertd/go-pluralize"
	"github.com/iancoleman/strcase"
)

// doFactory writes factories/<name>.go with a tjotest.Factory for data.<Name>,
// inserting into the model's table (the plural, as tjo make model names it).
func doFactory(name string) error {
	if name == "" {
		return errors.New("give the model a name, such as Customer")
	}
	model := strcase.ToCamel(name)
	plural := pluralize.NewClient().Plural(model)
	root := getRootPath()
	if err := os.MkdirAll(filepath.Join(root, "factories"), 0o755); err != nil {
		return err
	}
	target := filepath.Join(root, "factories", strcase.ToSnake(name)+".go")
	if fileExists(target) {
		return errors.New(target + " already exists.")
	}
	data, err := templateFS.ReadFile("templates/factories/factory.go.txt")
	if err != nil {
		return err
	}
	content := strings.NewReplacer(
		"$NAME$", model,
		"$PLURAL$", plural,
		"$TABLE$", strcase.ToSnake(plural),
		"$SNAKE$", strcase.ToSnake(model),
		"$APPURL$", appUrl,
	).Replace(string(data))
	return os.WriteFile(target, []byte(content), 0o644)
}

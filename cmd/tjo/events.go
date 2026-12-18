package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/iancoleman/strcase"
)

// doEvent writes events/<name>.go with the event type.
func doEvent(name string) error {
	return writeEventFile(name, "events", "templates/events/event.go.txt")
}

// doListener writes listeners/<name>.go with a listener for events.<Name>,
// which tjo make event creates.
func doListener(name string) error {
	return writeEventFile(name, "listeners", "templates/events/listener.go.txt")
}

func writeEventFile(name, dir, template string) error {
	if name == "" {
		return errors.New("give the event a name, such as OrderPaid")
	}
	root := getRootPath()
	if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
		return err
	}
	target := filepath.Join(root, dir, strcase.ToSnake(name)+".go")
	if fileExists(target) {
		return errors.New(target + " already exists.")
	}
	data, err := templateFS.ReadFile(template)
	if err != nil {
		return err
	}
	content := strings.NewReplacer(
		"$NAME$", strcase.ToCamel(name),
		"$KEBAB$", strcase.ToKebab(name),
		"$APPURL$", appUrl,
	).Replace(string(data))
	return os.WriteFile(target, []byte(content), 0o644)
}

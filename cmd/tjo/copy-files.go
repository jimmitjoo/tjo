package main

import (
	"embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

//go:embed templates
var templateFS embed.FS

func copyFileFromTemplate(templatePath, targetPath string) error {
	// check to ensure targetPath does not already exist
	if fileExists(targetPath) {
		return errors.New(targetPath + " does already exist.")
	}

	// read template file
	data, err := templateFS.ReadFile(templatePath)
	if err != nil {
		return err
	}

	// replace placeholders
	content := string(data)
	content = strings.ReplaceAll(content, "$APPURL$", appUrl)

	return writeFile(targetPath, []byte(content))
}

func copyDataToFile(data []byte, targetPath string) error {
	if err := writeFile(targetPath, data); err != nil {
		exitGracefully(err)
	}

	return nil
}

// writeFile is what both copy helpers write through, so it is the one place
// that creates the folder. email/ and migrations/ are not in the skeleton:
// the generators relied on tjo.New creating them on boot, which it no longer
// does (issue #95). Creating the folder in copyDataToFile alone left
// copyFileFromTemplate, and with it `tjo make mail`, failing on a missing
// email/ in a project that had never run.
func writeFile(targetPath string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return err
	}

	return os.WriteFile(targetPath, data, 0644)
}

func fileExists(fileToCheck string) bool {
	if _, err := os.Stat(fileToCheck); os.IsNotExist(err) {
		return false
	}

	return true
}

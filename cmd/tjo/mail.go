package main

import (
	"path/filepath"
	"strings"
)

// mailFilePaths returns the project-relative paths written by doMail (plus the
// shared layout file ensured alongside them), so CLI and MCP tool replies name
// the exact files on disk.
func mailFilePaths(name string) []string {
	lower := strings.ToLower(name)
	return []string{
		"views/mail/" + lower + ".html",
		"views/mail/" + lower + ".txt",
		"views/mail/layout.html",
	}
}

// doMail writes views/mail/<name>.html and .txt, and the shared mail layout
// if the project has none. Mail lives with the other views so it is compiled
// into the binary with them; app.SendMail renders it.
func doMail(name string) error {
	dir := filepath.Join(getRootPath(), "views", "mail")
	if err := ensureMailLayout(dir); err != nil {
		return err
	}
	lower := strings.ToLower(name)
	if err := copyFileFromTemplate("templates/mail/mail.html.txt", filepath.Join(dir, lower+".html")); err != nil {
		return err
	}
	return copyFileFromTemplate("templates/mail/mail.txt.txt", filepath.Join(dir, lower+".txt"))
}

// ensureMailLayout writes views/mail/layout.html unless it exists: it is the
// application's to change, so it is never overwritten.
func ensureMailLayout(dir string) error {
	layout := filepath.Join(dir, "layout.html")
	if fileExists(layout) {
		return nil
	}
	return copyFileFromTemplate("templates/mail/layout.html", layout)
}

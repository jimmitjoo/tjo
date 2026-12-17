package tjo

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (g *Tjo) DownloadFile(w http.ResponseWriter, r *http.Request, pathToFile, filename string) error {
	// Validate that filename doesn't contain path traversal attempts
	if strings.Contains(filename, "..") || strings.Contains(filename, "/") || strings.Contains(filename, "\\") {
		return errors.New("invalid filename")
	}

	// Clean and validate the base path
	cleanPath := filepath.Clean(pathToFile)

	// Ensure the path is absolute
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return err
	}

	// Join with filename and clean again
	fp := filepath.Join(absPath, filename)
	fileToServe := filepath.Clean(fp)

	// Verify the final path is still within the intended directory
	if !strings.HasPrefix(fileToServe, absPath) {
		return errors.New("invalid file path")
	}

	// Check if file exists and is not a directory
	fileInfo, err := os.Stat(fileToServe)
	if err != nil {
		return err
	}
	if fileInfo.IsDir() {
		return errors.New("cannot download directory")
	}

	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(fileToServe)))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, fileToServe)

	return nil
}

func (g *Tjo) Error404(w http.ResponseWriter, r *http.Request) {
	g.ErrorStatus(w, http.StatusNotFound)
}

func (g *Tjo) Error500(w http.ResponseWriter, r *http.Request) {
	g.ErrorStatus(w, http.StatusInternalServerError)
}

func (g *Tjo) ErrorUnauthorized(w http.ResponseWriter, r *http.Request) {
	g.ErrorStatus(w, http.StatusUnauthorized)
}

func (g *Tjo) ErrorForbidden(w http.ResponseWriter, r *http.Request) {
	g.ErrorStatus(w, http.StatusForbidden)
}

func (g *Tjo) ErrorStatus(w http.ResponseWriter, status int) {
	http.Error(w, http.StatusText(status), status)
}

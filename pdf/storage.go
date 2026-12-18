package pdf

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
)

// Store saves pdfBytes into fs under folder/<filename> and returns the stored key.
func Store(ctx context.Context, fs filesystems.FS, folder, filename string, pdfBytes []byte) (string, error) {
	if fs == nil {
		return "", errors.New("pdf: Store requires a non-nil filesystems.FS")
	}
	if len(pdfBytes) == 0 {
		return "", errors.New("pdf: cannot store empty PDF")
	}
	cleanName, err := cleanPDFFilename(filename)
	if err != nil {
		return "", err
	}
	cleanFolder, err := cleanPDFFolder(folder)
	if err != nil {
		return "", err
	}

	tmpDir, err := os.MkdirTemp("", "tjo-pdf-store-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	localPath := filepath.Join(tmpDir, cleanName)
	if err := os.WriteFile(localPath, pdfBytes, 0o600); err != nil {
		return "", err
	}
	if err := fs.Put(ctx, localPath, cleanFolder); err != nil {
		return "", err
	}
	return path.Join(cleanFolder, cleanName), nil
}

// Attach writes pdfBytes to a private temporary file named filename and appends
// it to msg.Attachments. Always defer the returned cleanup function after the
// mail has been sent so temporary files are removed.
func Attach(msg *tjo.MailMessage, filename string, pdfBytes []byte) (cleanup func(), err error) {
	if msg == nil {
		return nil, errors.New("pdf: Attach requires a non-nil *tjo.MailMessage")
	}
	if len(pdfBytes) == 0 {
		return nil, errors.New("pdf: cannot attach empty PDF")
	}
	cleanName, err := cleanPDFFilename(filename)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "tjo-pdf-mail-*")
	if err != nil {
		return nil, err
	}
	localPath := filepath.Join(tmpDir, cleanName)
	if err := os.WriteFile(localPath, pdfBytes, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, err
	}
	msg.Attachments = append(msg.Attachments, localPath)
	return func() { _ = os.RemoveAll(tmpDir) }, nil
}

func cleanPDFFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return "", fmt.Errorf("pdf: invalid filename %q", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("pdf: control character in filename %q", name)
		}
	}
	if !strings.HasSuffix(strings.ToLower(name), ".pdf") {
		name += ".pdf"
	}
	if strings.TrimSuffix(strings.ToLower(name), ".pdf") == "" {
		return "", fmt.Errorf("pdf: invalid filename %q", name)
	}
	return name, nil
}

func cleanPDFFolder(folder string) (string, error) {
	trimmed := strings.TrimSpace(folder)
	if trimmed == "" || trimmed == "/" || trimmed == "." {
		return "", nil
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("pdf: invalid folder %q", folder)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("pdf: path traversal in folder %q", folder)
		}
	}
	clean := strings.TrimPrefix(path.Clean(trimmed), "/")
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("pdf: invalid folder %q", folder)
	}
	return clean, nil
}

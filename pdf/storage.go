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

// ErrAlreadyExists is returned by Store when the destination key already
// exists in fs, preventing accidental overwrites of archived legal invoices.
var ErrAlreadyExists = errors.New("pdf: document already exists")

// Store saves pdfBytes into fs under folder/<filename> and returns the stored
// key. It refuses to overwrite an existing document (returning ErrAlreadyExists)
// so archived legal invoices remain immutable.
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

	targetKey := path.Join(cleanFolder, cleanName)
	existing, err := fs.List(ctx, targetKey)
	if err != nil {
		return "", fmt.Errorf("pdf: check existing %q: %w", targetKey, err)
	}
	for _, item := range existing {
		if !item.IsDir && strings.TrimPrefix(item.Key, "/") == targetKey {
			return "", fmt.Errorf("%w: %s", ErrAlreadyExists, targetKey)
		}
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
	return targetKey, nil
}

// Attach writes pdfBytes to a private temporary file named filename and appends
// it to msg.Attachments. Call the returned cleanup function ONLY after the mail
// has actually been sent: use defer cleanup() with synchronous app.SendMail,
// not in an HTTP handler that pushes msg onto the asynchronous background mail
// queue (otherwise the file is removed before the mail worker reads it). For
// queued mail, render and attach inside the background job worker, or archive
// with Store and fetch inside the worker.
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

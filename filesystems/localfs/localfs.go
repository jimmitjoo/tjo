// Package localfs stores files on local disk behind filesystems.FS, for
// development and for deployments with one server.
//
//	disk, err := localfs.New("storage/app", localfs.WithURLs(app.Server.URL+"/files", []byte(app.EncryptionKey)))
//	app.HTTP.Router.Mount("/files", disk.Handler())
//	link, err := disk.TemporaryURL(ctx, "invoices/2026/receipt.pdf", time.Hour)
//
// Keys are paths inside the directory. Every access goes through os.Root, so a
// key such as "../.env" or a symlink pointing outside cannot leave it.
package localfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jimmitjoo/tjo/clock"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/urlsigner"
)

// Disk is a directory behind filesystems.FS.
type Disk struct {
	root *os.Root

	base   *url.URL // where Handler is mounted, for TemporaryURL
	signer *urlsigner.Signer
}

// Option configures New.
type Option func(*Disk) error

// WithURLs enables TemporaryURL: links under baseURL (where Handler is
// mounted), signed with secret.
func WithURLs(baseURL string, secret []byte) Option {
	return func(d *Disk) error {
		u, err := url.Parse(strings.TrimRight(baseURL, "/"))
		if err != nil {
			return fmt.Errorf("localfs: base URL: %w", err)
		}
		if len(secret) < 16 {
			return errors.New("localfs: the URL secret must be at least 16 bytes")
		}
		d.base, d.signer = u, &urlsigner.Signer{Secret: secret}
		return nil
	}
}

// New returns a Disk rooted at dir, creating it if needed.
func New(dir string, opts ...Option) (*Disk, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	d := &Disk{root: root}
	for _, o := range opts {
		if err := o(d); err != nil {
			root.Close()
			return nil, err
		}
	}
	return d, nil
}

// Close releases the directory.
func (d *Disk) Close() error { return d.root.Close() }

// Put copies the local file fileName to folder/<its base name>.
func (d *Disk) Put(ctx context.Context, fileName, folder string) error {
	src, err := os.Open(fileName)
	if err != nil {
		return err
	}
	defer src.Close()
	key := strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")
	if dir := path.Dir(key); dir != "." {
		if err := d.root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	dst, err := d.root.Create(key)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

// PutExclusive copies fileName to folder/<its base name> atomically and
// crash-safely: it writes to a hidden temporary file inside the root, syncs and
// closes it, and hard-links it to the final key. Link fails with fs.ErrExist if
// the destination already exists, so a crash mid-copy never leaves a truncated
// file blocking retries.
func (d *Disk) PutExclusive(ctx context.Context, fileName, folder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.Open(fileName)
	if err != nil {
		return err
	}
	defer src.Close()
	key := strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")
	dir := path.Dir(key)
	if dir != "." {
		if err := d.root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpName := ".tmp-" + hex.EncodeToString(rnd[:])
	tmpKey := tmpName
	if dir != "." {
		tmpKey = path.Join(dir, tmpName)
	}
	dst, err := d.root.OpenFile(tmpKey, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer d.root.Remove(tmpKey)

	if err := copyWithContext(ctx, dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.root.Link(tmpKey, key)
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// Get copies each key into destination under its base name.
func (d *Disk) Get(ctx context.Context, destination string, items ...string) error {
	for _, key := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, err := d.root.Open(key)
		if err != nil {
			return err
		}
		dst, err := os.Create(filepath.Join(destination, path.Base(key)))
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		src.Close()
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// List returns the files whose key starts with prefix.
func (d *Disk) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	var out []filesystems.Listing
	err := fs.WalkDir(d.root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() || !strings.HasPrefix(p, prefix) {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		out = append(out, filesystems.Listing{Key: p, Size: float64(info.Size()), LastModified: info.ModTime()})
		return nil
	})
	return out, err
}

// Delete removes the given keys. A key that does not exist is not an error.
func (d *Disk) Delete(ctx context.Context, items []string) error {
	for _, key := range items {
		if err := d.root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// TemporaryURL returns a link to key that Handler serves until ttl has passed
// (by the clock on ctx). It needs WithURLs.
func (d *Disk) TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if d.signer == nil {
		return "", errors.New("localfs: TemporaryURL needs WithURLs")
	}
	if _, err := d.root.Stat(key); err != nil {
		return "", err
	}
	expires := clock.Now(ctx).Add(ttl).Unix()
	escaped := make([]string, 0)
	for _, part := range strings.Split(key, "/") {
		escaped = append(escaped, url.PathEscape(part))
	}
	// What is signed is the request URI the handler will see, so the host
	// part of the base can change (a proxy, another domain) without breaking
	// links.
	uri := d.base.EscapedPath() + "/" + strings.Join(escaped, "/") + "?expires=" + strconv.FormatInt(expires, 10)
	return d.base.Scheme + "://" + d.base.Host + d.signer.GenerateTokenFromString(uri), nil
}

// Handler serves temporary URLs. Mount it where WithURLs says. A missing or
// altered signature, or an expired link, is 403; a file that is gone is 404.
func (d *Disk) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.signer == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		if !d.signer.VerifyToken(r.URL.RequestURI()) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		expires, err := strconv.ParseInt(r.URL.Query().Get("expires"), 10, 64)
		if err != nil || !clock.Now(r.Context()).Before(time.Unix(expires, 0)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, d.base.Path), "/")
		f, err := d.root.Open(key)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		// Uploaded files are served from the application's own origin, so an
		// HTML or SVG file must not run there with its cookies: no sniffing,
		// a sandbox, and anything but a plain image, video, audio or text is
		// a download.
		h := w.Header()
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
		ctype := mime.TypeByExtension(path.Ext(key))
		if !inline(ctype) {
			h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(key)}))
		}
		http.ServeContent(w, r, path.Base(key), info.ModTime(), f)
	})
}

// inline reports whether a type is shown in the browser rather than
// downloaded: images (not SVG, which can carry script), video, audio, plain
// text and PDF.
func inline(ctype string) bool {
	t, _, _ := mime.ParseMediaType(ctype)
	switch {
	case t == "image/svg+xml":
		return false
	case strings.HasPrefix(t, "image/"), strings.HasPrefix(t, "video/"), strings.HasPrefix(t, "audio/"):
		return true
	case t == "text/plain", t == "application/pdf":
		return true
	}
	return false
}

var (
	_ filesystems.FS            = (*Disk)(nil)
	_ filesystems.TemporaryURLs = (*Disk)(nil)
)

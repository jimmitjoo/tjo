package localfs_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/clock"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/filesystems/localfs"
)

func upload(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPutGetListDelete(t *testing.T) {
	disk, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var _ filesystems.FS = disk
	ctx := context.Background()

	if err := disk.Put(ctx, upload(t, "receipt.pdf", "PDF"), "invoices/2026"); err != nil {
		t.Fatal(err)
	}
	list, err := disk.List(ctx, "invoices/")
	if err != nil || len(list) != 1 || list[0].Key != "invoices/2026/receipt.pdf" || list[0].Size != 3 {
		t.Fatalf("list = %+v, err = %v", list, err)
	}

	out := t.TempDir()
	if err := disk.Get(ctx, out, "invoices/2026/receipt.pdf"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "receipt.pdf")); string(b) != "PDF" {
		t.Fatalf("got %q", b)
	}

	if err := disk.Delete(ctx, []string{"invoices/2026/receipt.pdf"}); err != nil {
		t.Fatal(err)
	}
	if list, _ := disk.List(ctx, ""); len(list) != 0 {
		t.Fatalf("after delete: %+v", list)
	}
}

// A key is a name inside the disk's directory, never a way out of it.
func TestPathTraversalIsRefused(t *testing.T) {
	root := t.TempDir()
	disk, err := localfs.New(filepath.Join(root, "files"))
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(root, "secret.txt")
	os.WriteFile(secret, []byte("do not read"), 0o644)
	ctx := context.Background()

	if err := disk.Get(ctx, t.TempDir(), "../secret.txt"); err == nil {
		t.Error("Get read outside the disk")
	}
	if err := disk.Put(ctx, upload(t, "x.txt", "x"), "../escaped"); err == nil {
		t.Error("Put wrote outside the disk")
	}
	if err := disk.Delete(ctx, []string{"../secret.txt"}); err == nil {
		t.Error("Delete reached outside the disk")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatal("the file outside the disk was removed")
	}
}

// A temporary URL works until it expires, through the router, and a changed
// URL does not work at all.
func TestTemporaryURLs(t *testing.T) {
	disk, err := localfs.New(t.TempDir(), localfs.WithURLs("https://shop.example/files", []byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := disk.Put(ctx, upload(t, "manual.pdf", "the manual"), "downloads"); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(clock.With(req.Context(), func() time.Time { return now })))
		})
	})
	r.Mount("/files", disk.Handler())

	link, err := disk.TemporaryURL(ctx, "downloads/manual.pdf", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://shop.example/files/downloads/manual.pdf?") {
		t.Fatalf("link = %s", link)
	}
	get := func(u string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		r.ServeHTTP(res, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(u, "https://shop.example"), nil))
		return res
	}

	res := get(link)
	body, _ := io.ReadAll(res.Body)
	if res.Code != http.StatusOK || string(body) != "the manual" {
		t.Fatalf("before expiry: %d %q", res.Code, body)
	}

	if res := get(strings.Replace(link, "manual.pdf", "other.pdf", 1)); res.Code != http.StatusForbidden {
		t.Fatalf("a changed path: %d", res.Code)
	}
	if res := get(strings.Replace(link, "expires=", "expires=9", 1)); res.Code != http.StatusForbidden {
		t.Fatalf("a changed expiry: %d", res.Code)
	}

	now = now.Add(2 * time.Hour)
	if res := get(link); res.Code != http.StatusForbidden {
		t.Fatalf("after expiry: %d", res.Code)
	}
}

// An uploaded HTML file served from the application's own domain would run its
// scripts with the application's cookies. Served files are never sniffed,
// run sandboxed, and anything that is not a plain image or text is a download.
func TestServedFilesCannotRunScripts(t *testing.T) {
	disk, err := localfs.New(t.TempDir(), localfs.WithURLs("https://shop.example/files", []byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	disk.Put(ctx, upload(t, "evil.html", "<script>steal()</script>"), "uploads")
	disk.Put(ctx, upload(t, "photo.png", "\x89PNG\r\n\x1a\n"), "uploads")
	r := chi.NewRouter()
	r.Mount("/files", disk.Handler())
	serve := func(key string) http.Header {
		link, _ := disk.TemporaryURL(ctx, key, time.Hour)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(link, "https://shop.example"), nil))
		return res.Header()
	}

	h := serve("uploads/evil.html")
	if h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("HTML served as %v", h)
	}
	if h := serve("uploads/photo.png"); strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("an image is a download: %v", h)
	}
}

// A symlink inside the directory that points out of it is not followed.
func TestASymlinkOutIsRefused(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside.txt")
	os.WriteFile(outside, []byte("secret"), 0o644)
	dir := filepath.Join(root, "files")
	disk, err := localfs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Skip("no symlinks here")
	}
	if err := disk.Get(context.Background(), t.TempDir(), "link.txt"); err == nil {
		t.Fatal("followed a symlink out of the directory")
	}
}

// A folder written with a leading slash stores the same key as without.
func TestALeadingSlashInTheFolder(t *testing.T) {
	disk, _ := localfs.New(t.TempDir())
	ctx := context.Background()
	if err := disk.Put(ctx, upload(t, "a.txt", "a"), "/docs"); err != nil {
		t.Fatal(err)
	}
	if list, _ := disk.List(ctx, "docs/"); len(list) != 1 || list[0].Key != "docs/a.txt" {
		t.Fatalf("list = %+v", list)
	}
}

func TestPutExclusiveAtomicAndCrashSafe(t *testing.T) {
	dir := t.TempDir()
	disk, err := localfs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()

	ctx := context.Background()
	src1 := upload(t, "inv.pdf", "%PDF-one")
	if err := disk.PutExclusive(ctx, src1, "invoices/2026"); err != nil {
		t.Fatalf("first PutExclusive: %v", err)
	}
	// Mode must match Put (0644).
	info, err := os.Stat(filepath.Join(dir, "invoices/2026/inv.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("PutExclusive file perm = %#o, want 0644", perm)
	}

	// Second PutExclusive to same key must fail with fs.ErrExist and leave original untouched.
	src2 := upload(t, "inv.pdf", "%PDF-two")
	if err := disk.PutExclusive(ctx, src2, "invoices/2026"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second PutExclusive err = %v, want fs.ErrExist", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "invoices/2026/inv.pdf"))
	if string(got) != "%PDF-one" {
		t.Fatalf("original file overwritten: got %q", got)
	}

	// Canceled context must be honored before writing.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := disk.PutExclusive(cctx, upload(t, "canceled.pdf", "%PDF-c"), "invoices/2026"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PutExclusive err = %v, want context.Canceled", err)
	}

	// No temp files left behind.
	entries, _ := os.ReadDir(filepath.Join(dir, "invoices/2026"))
	if len(entries) != 1 || entries[0].Name() != "inv.pdf" {
		t.Fatalf("unexpected files in dir: %+v", entries)
	}
}

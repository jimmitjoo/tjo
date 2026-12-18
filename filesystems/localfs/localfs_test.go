package localfs_test

import (
	"context"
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

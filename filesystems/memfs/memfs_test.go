package memfs_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
)

// The in-memory filesystem keys files the way S3, MinIO and the local disk
// do, so code tested against it behaves the same in production.
func TestMemfsBehavesLikeTheOthers(t *testing.T) {
	var fs filesystems.FS = memfs.New()
	m := fs.(*memfs.FS)
	ctx := context.Background()

	local := filepath.Join(t.TempDir(), "photo.jpg")
	os.WriteFile(local, []byte("jpg"), 0o644)
	if err := fs.Put(ctx, local, "avatars/42"); err != nil {
		t.Fatal(err)
	}
	if string(m.File("avatars/42/photo.jpg")) != "jpg" {
		t.Fatalf("files = %v", m.Keys())
	}

	list, _ := fs.List(ctx, "avatars/")
	if len(list) != 1 || list[0].Key != "avatars/42/photo.jpg" || list[0].Size != 3 {
		t.Fatalf("list = %+v", list)
	}

	out := t.TempDir()
	if err := fs.Get(ctx, out, "avatars/42/photo.jpg"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "photo.jpg")); string(b) != "jpg" {
		t.Fatalf("got %q", b)
	}
	if err := fs.Get(ctx, out, "missing.txt"); err == nil {
		t.Fatal("Get of a missing key succeeded")
	}

	if err := fs.Delete(ctx, []string{"avatars/42/photo.jpg"}); err != nil {
		t.Fatal(err)
	}
	if len(m.Keys()) != 0 {
		t.Fatalf("after delete: %v", m.Keys())
	}
}

func TestPutExclusive(t *testing.T) {
	m := memfs.New()
	ctx := context.Background()

	f1 := filepath.Join(t.TempDir(), "inv.pdf")
	_ = os.WriteFile(f1, []byte("%PDF-1"), 0o644)
	f2 := filepath.Join(t.TempDir(), "inv.pdf")
	_ = os.WriteFile(f2, []byte("%PDF-2"), 0o644)

	if err := m.PutExclusive(ctx, f1, "invoices"); err != nil {
		t.Fatalf("first PutExclusive: %v", err)
	}
	if err := m.PutExclusive(ctx, f2, "invoices"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second PutExclusive err = %v, want fs.ErrExist", err)
	}
	if got := string(m.File("invoices/inv.pdf")); got != "%PDF-1" {
		t.Fatalf("file overwritten: got %q", got)
	}
}

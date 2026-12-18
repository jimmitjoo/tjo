package memfs_test

import (
	"context"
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

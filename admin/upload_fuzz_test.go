package admin

import (
	"bytes"
	"context"
	"mime/multipart"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/filesystems"
)

// putRecorder is a filesystem that remembers the file Put was handed.
type putRecorder struct{ file, folder string }

func (f *putRecorder) Put(_ context.Context, fileName, folder string) error {
	f.file, f.folder = fileName, folder
	return nil
}
func (f *putRecorder) Get(context.Context, string, ...string) error { return nil }
func (f *putRecorder) List(context.Context, string) ([]filesystems.Listing, error) {
	return nil, nil
}
func (f *putRecorder) Delete(context.Context, []string) error { return nil }

// plainName reports whether name is one a store can keep as it is: letters,
// digits, '.', '-' and '_', neither starting nor ending with '.' or '-', at
// most 128 bytes, and not "." or "..".
func plainName(name string) bool {
	if name == "" || len(name) > 128 || strings.Trim(name, "-.") != name {
		return false
	}
	for _, r := range name {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}

// A multipart filename is the client's to choose. Whatever it is, the file
// is stored under a plain name inside the store's folder, and the path the
// upload returns is the one it was stored under (#181).
func FuzzFileStoreUpload(f *testing.F) {
	for _, seed := range []string{
		"cover.png",
		"../../etc/cron.d/x",
		`..\..\windows\system32\x.dll`,
		"/abs/path.png",
		".htaccess",
		"..",
		".",
		" ",
		"a\x00b.png",
		"ünïcødé.png",
		"-.-",
		strings.Repeat("a", 200) + ".png",
		strings.Repeat("a", 71) + ".hidden-tail" + strings.Repeat("b", 116),
		strings.Repeat("a", 70) + "-x" + strings.Repeat("c", 126),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, filename string) {
		if name := safeFilename(filename); name != "" && !plainName(name) {
			t.Fatalf("safeFilename(%q) = %q, not a plain name", filename, name)
		}

		fs := &putRecorder{}
		store := FileStore{FS: fs, Folder: "covers"}
		stored, err := store.Upload(Context{}, "cover",
			nopCloserReader{bytes.NewReader([]byte("x"))},
			&multipart.FileHeader{Filename: filename, Size: 1})
		if err != nil {
			return
		}
		if dir, base := path.Split(stored); dir != "covers/" || !plainName(base) {
			t.Fatalf("%q stored as %q, want a plain name in covers/", filename, stored)
		}
		if fs.folder != "covers" || filepath.Base(fs.file) != path.Base(stored) {
			t.Fatalf("%q put as %q in %q, but returned as %q", filename, fs.file, fs.folder, stored)
		}
	})
}

package miniofilesystem

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/minio/minio-go/v7"
)

type keyRecorder struct {
	MockMinioClient
	putKeys []string
}

func (k *keyRecorder) FPutObject(ctx context.Context, bucket, object, file string, opts minio.PutObjectOptions) (minio.UploadInfo, error) {
	k.putKeys = append(k.putKeys, object)
	return minio.UploadInfo{Bucket: bucket, Key: object}, nil
}

// Regression (#382): minio.New rejects endpoints with a scheme (such as
// "http://minio:9000"). Every method must return an error with the cause rather
// than returning a typed-nil *minio.Client and panicking.
func TestMinioBadEndpointReturnsErrorAcrossAllMethods(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Minio{
		Endpoint:  "http://minio:9000",
		AccessKey: "a",
		SecretKey: "b",
		Bucket:    "uploads",
	}
	ctx := context.Background()

	calls := []struct {
		name string
		fn   func() error
	}{
		{"Put", func() error { return m.Put(ctx, f, "docs") }},
		{"PutExclusive", func() error { return m.PutExclusive(ctx, f, "docs") }},
		{"List", func() error { _, err := m.List(ctx, "docs"); return err }},
		{"Delete", func() error { return m.Delete(ctx, []string{"docs/a.txt"}) }},
		{"Get", func() error { return m.Get(ctx, t.TempDir(), "docs/a.txt") }},
		{"TemporaryURL", func() error { _, err := m.TemporaryURL(ctx, "docs/a.txt", time.Minute); return err }},
	}

	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("%s panicked on a misconfigured endpoint: %v", tc.name, r)
				}
			}()
			err := tc.fn()
			if err == nil {
				t.Fatalf("%s succeeded against an invalid endpoint", tc.name)
			}
			if !strings.Contains(err.Error(), "http://minio:9000") {
				t.Errorf("%s error = %q, want it to name the endpoint", tc.name, err)
			}
		})
	}
}

// Regression (#382): Module.Initialize validates a configured MinIO endpoint at
// startup so a bad MINIO_ENDPOINT fails fast instead of waiting for the first
// upload, while an unconfigured empty endpoint still lets the app boot.
func TestMinioModuleInitializeValidatesEndpoint(t *testing.T) {
	newApp := func() *tjo.Tjo {
		return &tjo.Tjo{
			Config: &config.Config{},
			Data: &tjo.DataService{
				Files: tjo.NewFileSystemRegistry(),
			},
		}
	}

	t.Run("bad endpoint fails Initialize", func(t *testing.T) {
		app := newApp()
		app.Config.Storage.MinIOEndpoint = "http://minio:9000"
		app.Config.Storage.MinIOAccessKey = "a"
		app.Config.Storage.MinIOSecret = "b"
		app.Config.Storage.MinIOBucket = "uploads"

		err := NewModule().Initialize(app)
		if err == nil {
			t.Fatal("Initialize succeeded with invalid endpoint http://minio:9000")
		}
		if !strings.Contains(err.Error(), "http://minio:9000") {
			t.Errorf("Initialize error = %q, want it to name the endpoint", err)
		}
		if _, ok := app.Data.Files.Get("minio"); ok {
			t.Error("Initialize registered minio filesystem despite invalid endpoint")
		}
	})

	t.Run("valid endpoint succeeds and registers minio", func(t *testing.T) {
		app := newApp()
		app.Config.Storage.MinIOEndpoint = "localhost:9000"
		app.Config.Storage.MinIOAccessKey = "a"
		app.Config.Storage.MinIOSecret = "b"
		app.Config.Storage.MinIOBucket = "uploads"

		if err := NewModule().Initialize(app); err != nil {
			t.Fatalf("Initialize(localhost:9000): %v", err)
		}
		if _, ok := app.Data.Files.Get("minio"); !ok {
			t.Fatal("Initialize did not register minio filesystem")
		}
	})

	t.Run("empty endpoint boots and returns error on use", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "a.txt")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		app := newApp()
		app.Config.Storage.MinIOBucket = "uploads"
		if err := NewModule().Initialize(app); err != nil {
			t.Fatalf("Initialize(empty): %v", err)
		}
		fs, ok := app.Data.Files.Get("minio")
		if !ok {
			t.Fatal("Initialize did not register minio filesystem")
		}
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Put panicked on empty endpoint: %v", r)
			}
		}()
		if err := fs.Put(context.Background(), f, "docs"); err == nil {
			t.Fatal("Put succeeded with empty endpoint")
		}
	})

	t.Run("endpoint userinfo is redacted from error", func(t *testing.T) {
		app := newApp()
		app.Config.Storage.MinIOEndpoint = "http://admin:supersecret@minio:9000"
		err := NewModule().Initialize(app)
		if err == nil {
			t.Fatal("Initialize succeeded with invalid endpoint")
		}
		if strings.Contains(err.Error(), "supersecret") {
			t.Errorf("Initialize error leaked endpoint password: %q", err)
		}
	})
}

// Regression (#382): Put and PutExclusive must compute the exact same bucket
// key without a leading slash, matching memfs, S3 and localfs.
func TestMinioPutAndPutExclusiveUseSameKeyAsMemfs(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, folder := range []string{"/", "", "docs", "/docs/", "/docs/2026"} {
		t.Run("folder="+folder, func(t *testing.T) {
			rec := &keyRecorder{}
			m := &Minio{Bucket: "x", Client: rec}
			ctx := context.Background()

			if err := m.Put(ctx, f, folder); err != nil {
				t.Fatalf("Put(%q): %v", folder, err)
			}
			if err := m.PutExclusive(ctx, f, folder); err != nil {
				t.Fatalf("PutExclusive(%q): %v", folder, err)
			}

			mem := memfs.New()
			if err := mem.Put(ctx, f, folder); err != nil {
				t.Fatalf("memfs.Put(%q): %v", folder, err)
			}
			want := mem.Keys()[0]

			if len(rec.putKeys) != 2 || rec.putKeys[0] != want || rec.putKeys[1] != want {
				t.Fatalf("folder %q: Put/PutExclusive keys = %q, memfs key = %q", folder, rec.putKeys, want)
			}
		})
	}
}

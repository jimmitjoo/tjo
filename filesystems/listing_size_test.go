package filesystems_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/filesystems/localfs"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/filesystems/miniofilesystem"
	"github.com/jimmitjoo/tjo/filesystems/s3filesystem"
	"github.com/minio/minio-go/v7"
)

type stubMinioListClient struct {
	key  string
	size int64
}

func (c *stubMinioListClient) FPutObject(context.Context, string, string, string, minio.PutObjectOptions) (minio.UploadInfo, error) {
	return minio.UploadInfo{}, nil
}

func (c *stubMinioListClient) ListObjects(context.Context, string, minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	ch := make(chan minio.ObjectInfo, 1)
	ch <- minio.ObjectInfo{Key: c.key, Size: c.size, ETag: "etag-1"}
	close(ch)
	return ch
}

func (c *stubMinioListClient) RemoveObject(context.Context, string, string, minio.RemoveObjectOptions) error {
	return nil
}

func (c *stubMinioListClient) FGetObject(context.Context, string, string, string, minio.GetObjectOptions) error {
	return nil
}

// Regression (#384): Listing.Size must report exact int64 bytes across every
// filesystems.FS driver (localfs, memfs, miniofilesystem, s3filesystem).
// MinIO and S3 previously divided by 1024*1024 and returned megabytes while
// localfs and memfs returned bytes.
func TestListingSizeIsBytesAcrossAllDrivers(t *testing.T) {
	const key = "docs/a.pdf"
	sizes := []int64{0, 2048, 5*1024*1024 + 123}

	for _, wantSize := range sizes {
		t.Run(fmt.Sprintf("%d_bytes", wantSize), func(t *testing.T) {
			srcFile := filepath.Join(t.TempDir(), "a.pdf")
			if err := os.WriteFile(srcFile, make([]byte, wantSize), 0o600); err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()

			mem := memfs.New()
			if err := mem.Put(ctx, srcFile, "docs"); err != nil {
				t.Fatalf("memfs Put: %v", err)
			}

			disk, err := localfs.New(t.TempDir())
			if err != nil {
				t.Fatalf("localfs New: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			if err := disk.Put(ctx, srcFile, "docs"); err != nil {
				t.Fatalf("localfs Put: %v", err)
			}

			minioFS := &miniofilesystem.Minio{
				Bucket: "test-bucket",
				Client: &stubMinioListClient{key: key, size: wantSize},
			}

			s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
					`<ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated><KeyCount>1</KeyCount>`+
					`<Contents><Key>%s</Key><Size>%d</Size><ETag>"etag-1"</ETag></Contents></ListBucketResult>`,
					key, wantSize)
			}))
			t.Cleanup(s3Server.Close)
			s3FS := &s3filesystem.S3{
				Key:      "k",
				Secret:   "s",
				Region:   "us-east-1",
				Endpoint: s3Server.URL,
				Bucket:   "test-bucket",
			}

			drivers := []struct {
				name string
				fs   filesystems.FS
			}{
				{name: "memfs", fs: mem},
				{name: "localfs", fs: disk},
				{name: "minio", fs: minioFS},
				{name: "s3", fs: s3FS},
			}

			for _, d := range drivers {
				t.Run(d.name, func(t *testing.T) {
					items, err := d.fs.List(ctx, "docs")
					if err != nil {
						t.Fatalf("%s List: %v", d.name, err)
					}
					if len(items) != 1 {
						t.Fatalf("%s List returned %d items, want 1", d.name, len(items))
					}
					if items[0].Key != key {
						t.Fatalf("%s Key = %q, want %q", d.name, items[0].Key, key)
					}
					var gotSize int64 = items[0].Size
					if gotSize != wantSize {
						t.Fatalf("%s Size = %d, want %d bytes", d.name, gotSize, wantSize)
					}
				})
			}
		})
	}
}

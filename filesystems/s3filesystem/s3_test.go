package s3filesystem

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/stretchr/testify/assert"
)

func TestS3_New(t *testing.T) {
	s3fs := &S3{
		Key:      "test-key",
		Secret:   "test-secret",
		Region:   "us-east-1",
		Endpoint: "https://s3.amazonaws.com",
		Bucket:   "test-bucket",
	}

	assert.Equal(t, "test-key", s3fs.Key)
	assert.Equal(t, "test-secret", s3fs.Secret)
	assert.Equal(t, "us-east-1", s3fs.Region)
	assert.Equal(t, "https://s3.amazonaws.com", s3fs.Endpoint)
	assert.Equal(t, "test-bucket", s3fs.Bucket)
}

func TestS3_getCredentials(t *testing.T) {
	s3fs := &S3{
		Key:    "test-key",
		Secret: "test-secret",
	}

	creds := s3fs.getCredentials()
	assert.NotNil(t, creds)

	// v2 replaced Get() with Retrieve(ctx) on the CredentialsProvider
	// interface.
	value, err := creds.Retrieve(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "test-key", value.AccessKeyID)
	assert.Equal(t, "test-secret", value.SecretAccessKey)
}

func TestS3_Put_FileNotFound(t *testing.T) {
	s3fs := &S3{
		Key:      "test-key",
		Secret:   "test-secret",
		Region:   "us-east-1",
		Endpoint: "https://s3.amazonaws.com",
		Bucket:   "test-bucket",
	}

	// Try to upload a non-existent file
	err := s3fs.Put(context.Background(), "/path/to/nonexistent/file.txt", "folder")
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))
}

func TestS3_List_MockResponse(t *testing.T) {
	// This test demonstrates the structure of List method
	// In real implementation, you'd need to mock AWS SDK properly

	s3fs := &S3{
		Key:      "test-key",
		Secret:   "test-secret",
		Region:   "us-east-1",
		Endpoint: "https://s3.amazonaws.com",
		Bucket:   "test-bucket",
	}

	// In a real test, we would mock the S3 client
	// For now, we can only test with invalid credentials
	listing, err := s3fs.List(context.Background(), "prefix/")

	// This will fail without valid AWS credentials
	assert.Error(t, err)
	assert.Nil(t, listing)
}

func TestS3_Get_EmptyItems(t *testing.T) {
	s3fs := &S3{
		Key:      "test-key",
		Secret:   "test-secret",
		Region:   "us-east-1",
		Endpoint: "https://s3.amazonaws.com",
		Bucket:   "test-bucket",
	}

	// Test with no items
	err := s3fs.Get(context.Background(), "/tmp/destination")
	assert.NoError(t, err) // Should not error with empty items
}

func TestS3_Get_InvalidDestination(t *testing.T) {
	s3fs := &S3{
		Key:      "test-key",
		Secret:   "test-secret",
		Region:   "us-east-1",
		Endpoint: "https://s3.amazonaws.com",
		Bucket:   "test-bucket",
	}

	// Test with items but will fail due to invalid credentials
	err := s3fs.Get(context.Background(), "/tmp/destination", "file1.txt", "file2.txt")
	assert.Error(t, err) // Will error due to invalid credentials
}

func TestS3_Configuration(t *testing.T) {
	tests := []struct {
		name     string
		s3       *S3
		expected struct {
			key      string
			secret   string
			region   string
			endpoint string
			bucket   string
		}
	}{
		{
			name: "Standard AWS S3 configuration",
			s3: &S3{
				Key:      "AKIAIOSFODNN7EXAMPLE",
				Secret:   "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				Region:   "us-west-2",
				Endpoint: "https://s3.amazonaws.com",
				Bucket:   "my-bucket",
			},
			expected: struct {
				key      string
				secret   string
				region   string
				endpoint string
				bucket   string
			}{
				key:      "AKIAIOSFODNN7EXAMPLE",
				secret:   "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				region:   "us-west-2",
				endpoint: "https://s3.amazonaws.com",
				bucket:   "my-bucket",
			},
		},
		{
			name: "Custom S3-compatible endpoint",
			s3: &S3{
				Key:      "custom-key",
				Secret:   "custom-secret",
				Region:   "us-east-1",
				Endpoint: "https://custom-s3.example.com",
				Bucket:   "custom-bucket",
			},
			expected: struct {
				key      string
				secret   string
				region   string
				endpoint string
				bucket   string
			}{
				key:      "custom-key",
				secret:   "custom-secret",
				region:   "us-east-1",
				endpoint: "https://custom-s3.example.com",
				bucket:   "custom-bucket",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected.key, tt.s3.Key)
			assert.Equal(t, tt.expected.secret, tt.s3.Secret)
			assert.Equal(t, tt.expected.region, tt.s3.Region)
			assert.Equal(t, tt.expected.endpoint, tt.s3.Endpoint)
			assert.Equal(t, tt.expected.bucket, tt.s3.Bucket)
		})
	}
}

func TestS3_ListingReportsExactBytes(t *testing.T) {
	const wantBytes int64 = 5*1024*1024 + 123
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated><KeyCount>1</KeyCount>`+
			`<Contents><Key>test/file.txt</Key><Size>5243003</Size><ETag>"abc123"</ETag></Contents></ListBucketResult>`)
	}))
	t.Cleanup(server.Close)

	s3fs := &S3{
		Key:      "k",
		Secret:   "s",
		Region:   "us-east-1",
		Endpoint: server.URL,
		Bucket:   "test-bucket",
	}
	items, err := s3fs.List(context.Background(), "test/")
	assert.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, "test/file.txt", items[0].Key)
	assert.Equal(t, wantBytes, items[0].Size)
}

// TestS3_ClientUsesPathStyleAddressing covers the one v1-to-v2 difference that
// fails silently.
//
// v1 inferred path-style addressing from a custom Endpoint, which is what made
// this package work against MinIO and other S3-compatible servers. v2 infers
// nothing: without UsePathStyle the client builds virtual-host URLs like
// https://bucket.minio.local/, which resolve nowhere. Nothing about that is a
// compile error, and every test in this file passed without it.
//
// This replaces TestS3_ErrorHandling, which constructed awserr values and
// asserted they had a code and a message -- a property of the SDK, not of any
// code in this package.
func TestS3_ClientUsesPathStyleAddressing(t *testing.T) {
	t.Run("custom endpoint", func(t *testing.T) {
		s3fs := &S3{
			Key:      "test-key",
			Secret:   "test-secret",
			Region:   "us-east-1",
			Endpoint: "https://minio.example.test:9000",
			Bucket:   "test-bucket",
		}

		opts := s3fs.client().Options()

		assert.True(t, opts.UsePathStyle, "virtual-host addressing against a custom endpoint resolves nowhere")
		assert.NotNil(t, opts.BaseEndpoint)
		assert.Equal(t, "https://minio.example.test:9000", *opts.BaseEndpoint)
		assert.Equal(t, "us-east-1", opts.Region)
	})

	t.Run("no endpoint leaves BaseEndpoint unset", func(t *testing.T) {
		s3fs := &S3{Key: "k", Secret: "s", Region: "eu-north-1", Bucket: "b"}

		opts := s3fs.client().Options()

		assert.Nil(t, opts.BaseEndpoint, "an empty Endpoint must not become a literal empty base endpoint")
		assert.Equal(t, "eu-north-1", opts.Region)
	})
}

// Benchmark tests
func BenchmarkS3_getCredentials(b *testing.B) {
	s3fs := &S3{
		Key:    "test-key",
		Secret: "test-secret",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s3fs.getCredentials()
	}
}

func BenchmarkS3_Creation(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = &S3{
			Key:      "test-key",
			Secret:   "test-secret",
			Region:   "us-east-1",
			Endpoint: "https://s3.amazonaws.com",
			Bucket:   "test-bucket",
		}
	}
}

// TestDestinationPath pins where downloads land. S3.Get used to ignore its
// destination argument and call os.Create(path.Base(key)), so every file
// landed in the process's working directory -- while the minio implementation
// of the same FS interface honoured it.
func TestDestinationPath(t *testing.T) {
	tests := []struct {
		name        string
		destination string
		key         string
		want        string
	}{
		{"plain key", "/tmp/dest", "report.pdf", "/tmp/dest/report.pdf"},
		{"key in a folder", "/tmp/dest", "reports/q3/report.pdf", "/tmp/dest/report.pdf"},
		{"traversal in the key cannot escape", "/tmp/dest", "../../etc/passwd", "/tmp/dest/passwd"},
		{"absolute key cannot escape", "/tmp/dest", "/etc/passwd", "/tmp/dest/passwd"},
		{"relative destination", "downloads", "a/b/c.txt", "downloads/c.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := destinationPath(tt.destination, tt.key)
			if got != tt.want {
				t.Errorf("destinationPath(%q, %q) = %q, want %q",
					tt.destination, tt.key, got, tt.want)
			}
			if !strings.HasPrefix(got, tt.destination) {
				t.Errorf("%q escapes the destination %q", got, tt.destination)
			}
		})
	}
}

// S3 must satisfy filesystems.FS with context-aware methods.
var _ filesystems.FS = (*S3)(nil)

// TestDeleteHonoursItems: a delete removes the named objects and leaves
// the rest. TestDeleteRemovesOnlyWhatItIsGiven checks the requests against a
// fake; this one checks the objects against a real server.
//
// Verified against MinIO rather than a mock: the failure mode is "deletes more
// than it was asked to", and a mock that records calls proves nothing about
// which objects actually survive.
func TestDeleteHonoursItems(t *testing.T) {
	endpoint := os.Getenv("TJO_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("TJO_TEST_S3_ENDPOINT is not set")
	}

	s := &S3{
		Key:      os.Getenv("TJO_TEST_S3_KEY"),
		Secret:   os.Getenv("TJO_TEST_S3_SECRET"),
		Region:   "us-east-1",
		Endpoint: endpoint,
		Bucket:   os.Getenv("TJO_TEST_S3_BUCKET"),
	}

	ctx := context.Background()
	dir := t.TempDir()
	var keys []string
	for _, name := range []string{"doomed-a", "doomed-b", "keeper"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, p, ""); err != nil {
			t.Fatalf("Put %s: %v", name, err)
		}
		keys = append(keys, strings.TrimPrefix(p, "/"))
	}
	t.Cleanup(func() { _ = s.Delete(context.Background(), keys) })

	if err := s.Delete(ctx, keys[:2]); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	after, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 {
		t.Fatalf("%d objects left, want 1 (the keeper); Delete deleted more than it was asked to", len(after))
	}
	if filepath.Base(after[0].Key) != "keeper" {
		t.Fatalf("survivor is %q, want keeper", after[0].Key)
	}
}

// A cancelled context must stop the operation rather than being ignored.
func TestContextCancellationIsHonoured(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	s := &S3{
		Key:      "k",
		Secret:   "s",
		Region:   "us-east-1",
		Endpoint: server.URL,
		Bucket:   "test-bucket",
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.List(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("List with a cancelled context returned %v, want context.Canceled", err)
	}
	if err := s.Delete(ctx, []string{"avatar.png"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete with a cancelled context returned %v, want context.Canceled", err)
	}
}

// fakeS3 answers the two calls a delete can make, ListObjectsV2 for a bucket
// and DeleteObjects, and records which it was asked for.
type fakeS3 struct {
	mu      sync.Mutex
	lists   int
	deleted []string
	put     []string // object keys uploaded
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method == http.MethodPut {
		// Path style: /<bucket>/<key>
		f.put = append(f.put, strings.TrimPrefix(r.URL.Path, "/test-bucket/"))
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"etag"`)
		return
	}

	if _, ok := r.URL.Query()["delete"]; ok && r.Method == http.MethodPost {
		var req struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = xml.Unmarshal(body, &req)
		for _, o := range req.Objects {
			f.deleted = append(f.deleted, o.Key)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`)
		return
	}

	// Anything else is a listing of the bucket, which holds two objects.
	f.lists++
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated><KeyCount>2</KeyCount>`+
		`<Contents><Key>keep-me</Key><Size>1</Size></Contents><Contents><Key>and-me</Key><Size>1</Size></Contents></ListBucketResult>`)
}

// TestDeleteRemovesOnlyWhatItIsGiven: S3.Delete used to ignore its argument
// and empty the bucket, and emptied it when given no items. The MinIO
// implementation of the same interface has always removed only the named keys,
// so code written and tested against MinIO lost every object in the bucket the
// first time it ran Delete on S3 or passed a list that happened to be empty.
func TestDeleteRemovesOnlyWhatItIsGiven(t *testing.T) {
	newS3 := func(t *testing.T) (*S3, *fakeS3) {
		fake := &fakeS3{}
		server := httptest.NewServer(fake)
		t.Cleanup(server.Close)
		return &S3{Key: "k", Secret: "s", Region: "us-east-1", Endpoint: server.URL, Bucket: "test-bucket"}, fake
	}

	t.Run("Delete with a key", func(t *testing.T) {
		s, fake := newS3(t)
		if err := s.Delete(context.Background(), []string{"avatar.png"}); err != nil {
			t.Fatalf("Delete reported failure: %v", err)
		}
		if fake.lists != 0 || len(fake.deleted) != 1 || fake.deleted[0] != "avatar.png" {
			t.Errorf("listed the bucket %d times and deleted %q, want only avatar.png", fake.lists, fake.deleted)
		}
	})

	for name, del := range map[string]func(*S3) error{
		"Delete with no keys": func(s *S3) error { return s.Delete(context.Background(), []string{}) },
		"Delete with nil":     func(s *S3) error { return s.Delete(context.Background(), nil) },
	} {
		t.Run(name, func(t *testing.T) {
			s, fake := newS3(t)
			if err := del(s); err != nil {
				t.Fatal(err)
			}
			if fake.lists != 0 || len(fake.deleted) != 0 {
				t.Errorf("listed the bucket %d times and deleted %q; an empty list must delete nothing", fake.lists, fake.deleted)
			}
		})
	}
}

// Put stores a file under folder/<its base name>, as MinIO and the local disk
// do. It used the local path as the key, so uploading /tmp/upload123/photo.jpg
// to "avatars" stored "/tmp/upload123/photo.jpg" and ignored the folder.
func TestPutStoresUnderTheFolder(t *testing.T) {
	fake := &fakeS3{}
	server := httptest.NewServer(fake)
	defer server.Close()
	s := &S3{Key: "k", Secret: "s", Region: "us-east-1", Endpoint: server.URL, Bucket: "test-bucket"}

	local := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(local, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(context.Background(), local, "avatars/42"); err != nil {
		t.Fatal(err)
	}
	if len(fake.put) != 1 || fake.put[0] != "avatars/42/photo.jpg" {
		t.Fatalf("uploaded as %q, want avatars/42/photo.jpg", fake.put)
	}
}

// A temporary URL is a presigned GET for the key, valid for ttl.
func TestTemporaryURLIsPresigned(t *testing.T) {
	s := &S3{Key: "k", Secret: "s", Region: "eu-north-1", Endpoint: "https://s3.example.com", Bucket: "shop"}
	link, err := s.TemporaryURL(context.Background(), "invoices/2026/receipt.pdf", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"invoices/2026/receipt.pdf", "X-Amz-Expires=3600", "X-Amz-Signature="} {
		if !strings.Contains(link, want) {
			t.Errorf("%s lacks %s", link, want)
		}
	}
}

func TestGetDownloadsObjectIntoDestination(t *testing.T) {
	const payload = "hello from transfermanager"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/test-bucket/reports/q1.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("ETag", `"etag1"`)
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "26")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-25/26")
		_, _ = io.WriteString(w, payload)
	}))
	defer server.Close()

	s := &S3{Key: "k", Secret: "s", Region: "us-east-1", Endpoint: server.URL, Bucket: "test-bucket"}
	dest := t.TempDir()
	if err := s.Get(context.Background(), dest, "reports/q1.txt"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "q1.txt"))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("downloaded = %q, want %q", got, payload)
	}
}

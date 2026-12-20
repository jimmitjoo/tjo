package miniofilesystem

import (
	"context"
	"errors"
	"github.com/jimmitjoo/tjo/filesystems"
	"os"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

// getEnvOrDefault returns environment variable value or default if not set
func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// MockMinioClient is a mock implementation of the MinioClientInterface
type MockMinioClient struct {
	lastCtx context.Context
}

var mockMinio = &Minio{
	Endpoint:  getEnvOrDefault("MINIO_ENDPOINT", "localhost:9000"),
	AccessKey: getEnvOrDefault("MINIO_ACCESS_KEY", "minioadmin"),
	SecretKey: getEnvOrDefault("MINIO_SECRET_KEY", "minioadmin"),
	UseSSL:    false,
	Region:    getEnvOrDefault("MINIO_REGION", "us-east-1"),
	Bucket:    getEnvOrDefault("MINIO_BUCKET", "testbucket"),
	Client:    &MockMinioClient{},
}

func (m *MockMinioClient) FPutObject(ctx context.Context, bucketName, objectName, filePath string, opts minio.PutObjectOptions) (info minio.UploadInfo, err error) {
	m.lastCtx = ctx
	// Mock implementation here
	return minio.UploadInfo{
		Bucket: bucketName,
		Key:    objectName,
		ETag:   "mock-etag",
		Size:   1234,
	}, nil
}

func (m *MockMinioClient) ListObjects(ctx context.Context, bucketName string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	m.lastCtx = ctx
	objectInfoChan := make(chan minio.ObjectInfo)

	go func() {
		defer close(objectInfoChan)

		// Here you can add the expected objects to the channel
		// This is just a placeholder, replace it with your actual objects
		objectInfoChan <- minio.ObjectInfo{
			Key:          "expectedFileName",
			LastModified: time.Now(),
			ETag:         "mock-etag",
			Size:         1234,
		}
	}()

	return objectInfoChan
}

func (m *MockMinioClient) RemoveObject(ctx context.Context, bucketName, objectName string, opts minio.RemoveObjectOptions) error {
	m.lastCtx = ctx
	// Mock implementation here
	return nil
}

func (m *MockMinioClient) FGetObject(ctx context.Context, bucketName, objectName, filePath string, opts minio.GetObjectOptions) error {
	m.lastCtx = ctx
	// Return an error if the objectName is empty or non-existent
	if objectName == "" || objectName == "nonExistentItem" {
		return errors.New("object does not exist")
	}

	// Return nil for other cases to simulate a successful operation
	return nil
}

func TestMinio_Put(t *testing.T) {
	m := mockMinio

	err := m.Put(context.Background(), "testdata/filetoupload.txt", "testfolder")
	if err != nil {
		t.Errorf("Expected nil, got %v", err)
	}
}

func TestMinio_List(t *testing.T) {
	m := &Minio{
		Endpoint:  getEnvOrDefault("MINIO_ENDPOINT", "localhost:9000"),
		AccessKey: getEnvOrDefault("MINIO_ACCESS_KEY", "minioadmin"),
		SecretKey: getEnvOrDefault("MINIO_SECRET_KEY", "minioadmin"),
		UseSSL:    false,
		Region:    getEnvOrDefault("MINIO_REGION", "us-east-1"),
		Bucket:    getEnvOrDefault("MINIO_BUCKET", "testbucket"),
		Client:    &MockMinioClient{},
	}

	listings, err := m.List(context.Background(), "testfolder")
	if err != nil {
		t.Errorf("Expected nil, got %v", err)
	}

	expectedFileListing := filesystems.Listing{
		Etag: "mock-etag",
		Key:  "expectedFileName",
		Size: 1234,
	}
	for _, listing := range listings {
		if listing.Key != expectedFileListing.Key {
			t.Errorf("Expected %v, got %v", expectedFileListing.Key, listing.Key)
		}
		if listing.Etag != expectedFileListing.Etag {
			t.Errorf("Expected %v, got %v", expectedFileListing.Etag, listing.Etag)
		}
		if listing.Size != expectedFileListing.Size {
			t.Errorf("Expected size %d bytes, got %d", expectedFileListing.Size, listing.Size)
		}
	}
}

func TestMinio_Delete(t *testing.T) {
	m := mockMinio

	items := []string{"testfolder/testfile"}
	if err := m.Delete(context.Background(), items); err != nil {
		t.Errorf("Expected nil, got %v", err)
	}
}

func TestMinio_Get_EmptyItems(t *testing.T) {
	m := mockMinio

	err := m.Get(context.Background(), "destinationFolder")
	if err != nil {
		t.Errorf("Expected nil, got error")
	}
}

func TestMinio_Get_NonExistentItem(t *testing.T) {
	m := mockMinio

	items := []string{"nonExistentItem"}
	err := m.Get(context.Background(), "destinationFolder", items...)
	if err == nil {
		t.Errorf("Expected error, got nil")
	}
}

func TestMinio_Get_MultipleItems(t *testing.T) {
	m := mockMinio

	items := []string{"item1", "item2", "item3"}
	err := m.Get(context.Background(), "destinationFolder", items...)
	if err != nil {
		t.Errorf("Expected nil, got %v", err)
	}
}

func TestMinio_PropagatesContext(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "trace-123")
	client := &MockMinioClient{}
	m := &Minio{Bucket: "testbucket", Client: client}

	if err := m.Put(ctx, "testdata/filetoupload.txt", "folder"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if client.lastCtx != ctx {
		t.Error("Put did not forward caller context to Minio client")
	}
	if err := m.Delete(ctx, []string{"folder/file"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if client.lastCtx != ctx {
		t.Error("Delete did not forward caller context to Minio client")
	}
}

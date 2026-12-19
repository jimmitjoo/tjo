package miniofilesystem

import (
	"context"
	"errors"
	"fmt"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type MinioClientInterface interface {
	FPutObject(ctx context.Context, bucketName, objectName, filePath string, opts minio.PutObjectOptions) (info minio.UploadInfo, err error)
	ListObjects(ctx context.Context, bucketName string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo
	RemoveObject(ctx context.Context, bucketName, objectName string, opts minio.RemoveObjectOptions) error
	FGetObject(ctx context.Context, bucketName, objectName, filePath string, opts minio.GetObjectOptions) error
}

type Minio struct {
	Endpoint  string
	AccessKey string
	SecretKey string
	UseSSL    bool
	Region    string
	Bucket    string
	Client    MinioClientInterface
}

func safeEndpoint(endpoint string) string {
	if strings.Contains(endpoint, "@") {
		if u, err := url.Parse(endpoint); err == nil && u.User != nil {
			return u.Redacted()
		}
	}
	return endpoint
}

func objectKey(folder, fileName string) string {
	return strings.TrimPrefix(path.Join(folder, path.Base(fileName)), "/")
}

func (m *Minio) getCredentials() (MinioClientInterface, error) {
	if m.Client != nil {
		return m.Client, nil
	}

	client, err := minio.New(m.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(m.AccessKey, m.SecretKey, ""),
		Secure: m.UseSSL,
	})
	if err != nil {
		// Log connection error without sensitive details
		slog.Error("minio: could not connect to storage", "error", err)
		return nil, fmt.Errorf("minio: endpoint %q: %w", safeEndpoint(m.Endpoint), err)
	}

	return client, nil
}

// Put uploads a file to the Minio bucket.
func (m *Minio) Put(ctx context.Context, fileName, folder string) error {
	key := objectKey(folder, fileName)
	client, err := m.getCredentials()
	if err != nil {
		return err
	}
	_, err = client.FPutObject(ctx, m.Bucket, key, fileName, minio.PutObjectOptions{})
	if err != nil {
		// Log error without exposing bucket name or internal details
		slog.Error("minio: could not upload file", "file", fileName)
		return err
	}

	return nil
}

// PutExclusive uploads fileName to folder/<base name> only when the key does
// not already exist (If-None-Match: * via SetMatchETagExcept("*")). Returns an
// error wrapping fs.ErrExist if the object already exists.
func (m *Minio) PutExclusive(ctx context.Context, fileName, folder string) error {
	key := objectKey(folder, fileName)
	client, err := m.getCredentials()
	if err != nil {
		return err
	}
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*")
	_, err = client.FPutObject(ctx, m.Bucket, key, fileName, opts)
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "PreconditionFailed" || resp.StatusCode == http.StatusPreconditionFailed {
			return fmt.Errorf("minio: %s: %w", key, fs.ErrExist)
		}
		slog.Error("minio: could not upload file", "file", fileName)
		return err
	}
	return nil
}

func (m *Minio) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	var listing []filesystems.Listing

	if prefix == "/" {
		prefix = ""
	}

	client, err := m.getCredentials()
	if err != nil {
		return nil, err
	}
	objects := client.ListObjects(ctx, m.Bucket, minio.ListObjectsOptions{
		Prefix: prefix,
	})

	for object := range objects {
		if object.Err != nil {
			return listing, object.Err
		}

		if !strings.HasPrefix(object.Key, ".") {
			b := float64(object.Size)
			kb := b / 1024
			mb := kb / 1024
			item := filesystems.Listing{
				Etag:         object.ETag,
				LastModified: object.LastModified,
				Key:          object.Key,
				Size:         mb,
			}

			listing = append(listing, item)
		}
	}

	return listing, nil
}

// Delete removes the named items and nothing else.
//
// It never bypasses Object Lock retention. Asking for GovernanceBypass on
// every delete let a key that may bypass (admin keys can) remove objects
// whose owner had locked them, such as records that must be kept (#357).
// A locked object is refused by the server, and Delete returns that error.
func (m *Minio) Delete(ctx context.Context, items []string) error {
	client, err := m.getCredentials()
	if err != nil {
		return err
	}

	for _, item := range items {
		err := client.RemoveObject(ctx, m.Bucket, item, minio.RemoveObjectOptions{})
		if err != nil {
			// Log error without exposing bucket details
			slog.Error("minio: could not remove file", "file", item)
			return err
		}
	}

	return nil
}

func (m *Minio) Get(ctx context.Context, destination string, items ...string) error {
	client, err := m.getCredentials()
	if err != nil {
		return err
	}
	for _, item := range items {
		objectName := path.Base(item)
		err := client.FGetObject(ctx, m.Bucket, item, path.Join(destination, objectName), minio.GetObjectOptions{})
		if err != nil {
			// Log error without exposing bucket details
			slog.Error("minio: could not download file", "file", item)
			return err
		}
	}

	return nil
}

var _ filesystems.FS = (*Minio)(nil)

// presigner is the part of *minio.Client TemporaryURL needs. It is asserted
// rather than added to MinioClientInterface, so test doubles written against
// that interface keep compiling.
type presigner interface {
	PresignedGetObject(ctx context.Context, bucketName, objectName string, expires time.Duration, reqParams url.Values) (*url.URL, error)
}

// TemporaryURL returns a presigned GET for key, valid for ttl.
func (m *Minio) TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	client, err := m.getCredentials()
	if err != nil {
		return "", err
	}
	p, ok := client.(presigner)
	if !ok {
		return "", errors.New("minio: this client cannot presign URLs")
	}
	u, err := p.PresignedGetObject(ctx, m.Bucket, key, ttl, nil)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

var _ filesystems.TemporaryURLs = (*Minio)(nil)

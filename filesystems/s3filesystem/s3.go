package s3filesystem

//lint:file-ignore SA1019 feature/s3/transfermanager is a new module for the dependency budget, #475

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/jimmitjoo/tjo/filesystems"
)

// deleteBatchLimit is the maximum number of keys DeleteObjects accepts in one
// call. v1 hid this behind s3manager.NewBatchDeleteWithClient, which has no v2
// equivalent, so the batching is ours now.
const deleteBatchLimit = 1000

type S3 struct {
	Key      string
	Secret   string
	Region   string
	Endpoint string
	Bucket   string
}

func (s *S3) getCredentials() aws.CredentialsProvider {
	return credentials.NewStaticCredentialsProvider(s.Key, s.Secret, "")
}

// client builds an S3 client for this configuration.
//
// UsePathStyle is set deliberately. In v1, supplying a custom Endpoint implied
// path-style addressing, which is what made this work against MinIO and other
// S3-compatible servers. v2 infers nothing: without it the client builds
// virtual-host URLs like https://bucket.minio.local/, which resolve nowhere.
// That is a connection error at runtime rather than a compile error, so it
// would have shipped.
func (s *S3) client() *s3.Client {
	cfg := aws.Config{
		Region:      s.Region,
		Credentials: s.getCredentials(),
	}

	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if s.Endpoint != "" {
			o.BaseEndpoint = aws.String(s.Endpoint)
		}
		o.UsePathStyle = true
	})
}

func (s *S3) Put(ctx context.Context, fileName, folder string) error {
	file, err := os.Open(fileName)
	if err != nil {
		return err
	}
	defer file.Close()

	uploader := manager.NewUploader(s.client())

	_, err = uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.Bucket),
		// folder/<base name>, as MinIO and the local disk store it. The key
		// used to be fileName itself, the local path of the upload.
		Key:  aws.String(strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")),
		Body: file,
	})

	return err
}

// PutExclusive uploads fileName to folder/<base name> only when the key does
// not already exist (using S3 conditional PutObject If-None-Match: *). Returns
// an error wrapping fs.ErrExist if the object already exists.
func (s *S3) PutExclusive(ctx context.Context, fileName, folder string) error {
	file, err := os.Open(fileName)
	if err != nil {
		return err
	}
	defer file.Close()

	key := strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")
	_, err = s.client().PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.Bucket),
		Key:         aws.String(key),
		Body:        file,
		IfNoneMatch: aws.String("*"),
	})
	if err != nil {
		var apiErr smithy.APIError
		// Only 412 PreconditionFailed proves the object already exists.
		// 409 ConditionalRequestConflict means a concurrent write is in flight
		// and may still fail, so leave it as a plain retryable error.
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "PreconditionFailed" {
			return fmt.Errorf("s3: %s: %w", key, fs.ErrExist)
		}
		return err
	}
	return nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	var listing []filesystems.Listing

	paginator := s3.NewListObjectsV2Paginator(s.client(), &s3.ListObjectsV2Input{
		Bucket: aws.String(s.Bucket),
		Prefix: aws.String(prefix),
	})

	// v1 called ListObjects, which is the deprecated V1 API and returns at most
	// one page. Paginating means a bucket with more than 1000 objects no longer
	// lists as though it had exactly 1000.
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			// v2 replaced v1's string error codes with concrete types, so this
			// is errors.As rather than a switch on aerr.Code().
			var noBucket *types.NoSuchBucket
			if errors.As(err, &noBucket) {
				fmt.Println("NoSuchBucket:", err.Error())
			} else {
				fmt.Println(err.Error())
			}

			return nil, err
		}

		for _, key := range page.Contents {
			b := float64(aws.ToInt64(key.Size))
			kb := b / 1024
			mb := kb / 1024
			listing = append(listing, filesystems.Listing{
				Etag:         aws.ToString(key.ETag),
				LastModified: aws.ToTime(key.LastModified),
				Key:          aws.ToString(key.Key),
				Size:         mb,
			})
		}
	}

	return listing, nil
}

// Delete removes the named objects, in batches of the API's limit, and nothing
// else. No items means nothing is deleted: an empty list built by a caller is
// far more likely than a wish to empty the bucket, and that used to be what
// the v1-derived implementation did.
func (s *S3) Delete(ctx context.Context, items []string) error {
	if len(items) == 0 {
		return nil
	}
	client := s.client()

	batch := make([]types.ObjectIdentifier, 0, deleteBatchLimit)
	for _, key := range items {
		batch = append(batch, types.ObjectIdentifier{Key: aws.String(key)})
		if len(batch) == deleteBatchLimit {
			if err := s.deleteBatch(ctx, client, batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		return s.deleteBatch(ctx, client, batch)
	}
	return nil
}

func (s *S3) deleteBatch(ctx context.Context, client *s3.Client, batch []types.ObjectIdentifier) error {
	out, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(s.Bucket),
		Delete: &types.Delete{Objects: batch},
	})
	if err != nil {
		return err
	}

	// DeleteObjects reports per-key failures in the response body rather than
	// as an error, so without this a partial failure looks like success.
	if len(out.Errors) > 0 {
		e := out.Errors[0]
		return fmt.Errorf("deleting %s: %s (%d more)",
			aws.ToString(e.Key), aws.ToString(e.Message), len(out.Errors)-1)
	}

	return nil
}

func (s *S3) Get(ctx context.Context, destination string, items ...string) error {
	downloader := manager.NewDownloader(s.client())

	for _, file := range items {
		if err := s.download(ctx, downloader, destination, file); err != nil {
			return err
		}
	}

	return nil
}

// download fetches one object into destination.
//
// Split out of Get so the file is closed at the end of each iteration rather
// than accumulating deferred closes until the whole batch finishes.
func (s *S3) download(ctx context.Context, downloader *manager.Downloader, destination, key string) error {
	target, err := os.Create(destinationPath(destination, key))
	if err != nil {
		return err
	}
	defer func() {
		if err := target.Close(); err != nil {
			fmt.Println(err)
		}
	}()

	_, err = downloader.Download(ctx, target, &s3.GetObjectInput{
		Bucket: aws.String(s.Bucket),
		Key:    aws.String(key),
	})

	return err
}

// destinationPath returns where an object is written locally.
//
// Get used to ignore its destination argument entirely and call
// os.Create(path.Base(key)), dropping every download into the process's working
// directory instead of where the caller asked. The minio implementation of the
// same interface honoured it.
//
// Only the base name of the key is used, so an object named "../../etc/passwd"
// cannot write outside destination.
func destinationPath(destination, key string) string {
	return filepath.Join(destination, path.Base(key))
}

// TemporaryURL returns a presigned GET for key, valid for ttl, so a private
// object (an invoice, a download) can be handed to one browser for a while.
func (s *S3) TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s3.NewPresignClient(s.client()).PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.Bucket),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

var (
	_ filesystems.FS            = (*S3)(nil)
	_ filesystems.TemporaryURLs = (*S3)(nil)
)

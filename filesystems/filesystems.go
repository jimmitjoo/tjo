package filesystems

import (
	"context"
	"time"
)

// FS defines the operations a filesystem backend implements. Every method
// takes a context for cancellation, deadlines and trace propagation.
type FS interface {
	Put(ctx context.Context, fileName, folder string) error
	Get(ctx context.Context, destination string, items ...string) error
	List(ctx context.Context, prefix string) ([]Listing, error)

	// Delete removes the named items and nothing else. Passing none deletes
	// nothing.
	Delete(ctx context.Context, items []string) error
}

// Listing represents a file or directory in a filesystem.
type Listing struct {
	Etag         string
	LastModified time.Time
	Key          string
	// Size is the file size in bytes.
	Size  int64
	IsDir bool
}

// TemporaryURLs is implemented by a filesystem that can hand out a link to a
// private file that works for a while: S3 and MinIO presign, the local disk
// signs a link its own handler serves.
type TemporaryURLs interface {
	TemporaryURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

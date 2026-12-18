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

// Listing is a struct that represents a file or directory in a filesystem
type Listing struct {
	Etag         string
	LastModified time.Time
	Key          string
	Size         float64
	IsDir        bool
}

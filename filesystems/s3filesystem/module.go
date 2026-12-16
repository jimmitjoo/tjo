package s3filesystem

import (
	"context"
	"fmt"

	"github.com/jimmitjoo/tjo"
)

// Module registers S3 as the application's "s3" file system, from the S3_*
// settings:
//
//	app.New(root, s3filesystem.NewModule())
//
// The core used to do this itself whenever S3_BUCKET was set, so an
// application that never stored a file linked the AWS SDK (#97). Importing
// this package is now what puts it in the binary.
type Module struct{}

// NewModule returns the module to pass to tjo.New.
func NewModule() *Module { return &Module{} }

// Name identifies the module in the registry.
func (*Module) Name() string { return "s3filesystem" }

// Initialize registers the file system when S3_BUCKET is set, and nothing
// otherwise, so the same binary runs in an environment without S3.
//
// It asserts the concrete type rather than a narrow interface. This package is
// part of the framework's own Go module and is always the same version as the
// application it is handed, which a separately versioned module cannot assume.
func (*Module) Initialize(app any) error {
	g, ok := app.(*tjo.Tjo)
	if !ok {
		return fmt.Errorf("s3filesystem: Initialize was given %T, not *tjo.Tjo", app)
	}

	c := g.Config.Storage
	if !c.IsS3Enabled() {
		return nil
	}

	g.Data.Files.Register("s3", &S3{
		Key:      c.S3Key,
		Secret:   c.S3Secret,
		Region:   c.S3Region,
		Endpoint: c.S3Endpoint,
		Bucket:   c.S3Bucket,
	})
	return nil
}

// Shutdown has nothing to close: the client is built per call.
func (*Module) Shutdown(context.Context) error { return nil }

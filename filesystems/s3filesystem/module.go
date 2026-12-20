package s3filesystem

import (
	"context"

	"github.com/jimmitjoo/tjo"
)

// Module registers an S3 filesystem as app.Data.Files "s3", from the S3_*
// settings:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(s3filesystem.NewModule()))
//
// tjo.New used to do this itself whenever S3_BUCKET was set, which made every
// application link the AWS SDK (issue #97).
type Module struct{}

// NewModule returns the S3 filesystem module.
func NewModule() *Module { return &Module{} }

// Name implements tjo.Module.
func (m *Module) Name() string { return "s3" }

// Initialize implements tjo.Module.
func (m *Module) Initialize(app *tjo.Tjo) error {
	s := app.Config.Storage
	app.Data.Files.Register("s3", &S3{
		Key:      s.S3Key,
		Secret:   s.S3Secret,
		Region:   s.S3Region,
		Endpoint: s.S3Endpoint,
		Bucket:   s.S3Bucket,
	})
	return nil
}

// Shutdown implements tjo.Module.
func (m *Module) Shutdown(context.Context) error { return nil }

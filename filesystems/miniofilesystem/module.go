package miniofilesystem

import (
	"context"
	"fmt"

	"github.com/jimmitjoo/tjo"
)

// Module registers MinIO as the application's "minio" file system, from the
// MINIO_* settings:
//
//	app.New(root, miniofilesystem.NewModule())
//
// The core used to do this itself, and every generated .env carried MINIO_*
// values, so every application linked the MinIO client whether or not it
// stored a file (#97).
type Module struct{}

// NewModule returns the module to pass to tjo.New.
func NewModule() *Module { return &Module{} }

// Name identifies the module in the registry.
func (*Module) Name() string { return "miniofilesystem" }

// Initialize registers the file system when MINIO_SECRET is set, and nothing
// otherwise. See s3filesystem.Module for why it asserts the concrete type.
func (*Module) Initialize(app any) error {
	g, ok := app.(*tjo.Tjo)
	if !ok {
		return fmt.Errorf("miniofilesystem: Initialize was given %T, not *tjo.Tjo", app)
	}

	c := g.Config.Storage
	if !c.IsMinIOEnabled() {
		return nil
	}

	g.Data.Files.Register("minio", &Minio{
		Endpoint:  c.MinIOEndpoint,
		AccessKey: c.MinIOAccessKey,
		SecretKey: c.MinIOSecret,
		UseSSL:    c.MinIOUseSSL,
		Region:    c.MinIORegion,
		Bucket:    c.MinIOBucket,
	})
	return nil
}

// Shutdown has nothing to close: the client is built per call.
func (*Module) Shutdown(context.Context) error { return nil }

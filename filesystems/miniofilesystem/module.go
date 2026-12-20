package miniofilesystem

import (
	"context"

	"github.com/jimmitjoo/tjo"
)

// Module registers a MinIO filesystem as app.Data.Files "minio", from the
// MINIO_* settings:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(miniofilesystem.NewModule()))
//
// tjo.New used to do this itself whenever MinIO was configured, which made
// every application link the MinIO client (issue #97).
type Module struct{}

// NewModule returns the MinIO filesystem module.
func NewModule() *Module { return &Module{} }

// Name implements tjo.Module.
func (m *Module) Name() string { return "minio" }

// Initialize implements tjo.Module.
func (m *Module) Initialize(app *tjo.Tjo) error {
	s := app.Config.Storage
	fs := &Minio{
		Endpoint:  s.MinIOEndpoint,
		AccessKey: s.MinIOAccessKey,
		SecretKey: s.MinIOSecret,
		UseSSL:    s.MinIOUseSSL,
		Region:    s.MinIORegion,
		Bucket:    s.MinIOBucket,
	}
	if s.MinIOEndpoint != "" {
		client, err := fs.getCredentials()
		if err != nil {
			return err
		}
		fs.Client = client
	}
	app.Data.Files.Register("minio", fs)
	return nil
}

// Shutdown implements tjo.Module.
func (m *Module) Shutdown(context.Context) error { return nil }

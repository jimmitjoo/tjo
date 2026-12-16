package miniofilesystem

import (
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
)

func TestModuleRegistersMinIOFromTheStorageSettings(t *testing.T) {
	app := &tjo.Tjo{Config: &config.Config{}, Data: tjo.NewDataService()}
	app.Config.Storage = config.StorageConfig{
		MinIOEndpoint: "127.0.0.1:9000", MinIOAccessKey: "root", MinIOSecret: "password",
		MinIOUseSSL: true, MinIORegion: "us-east-1", MinIOBucket: "testbucket",
	}

	if err := NewModule().Initialize(app); err != nil {
		t.Fatal(err)
	}

	fs, ok := app.Data.Files.Get("minio")
	if !ok {
		t.Fatal(`nothing registered as "minio"`)
	}
	got := fs.(*Minio)
	want := Minio{
		Endpoint: "127.0.0.1:9000", AccessKey: "root", SecretKey: "password",
		UseSSL: true, Region: "us-east-1", Bucket: "testbucket",
	}
	if got.Endpoint != want.Endpoint || got.AccessKey != want.AccessKey || got.SecretKey != want.SecretKey ||
		got.UseSSL != want.UseSSL || got.Region != want.Region || got.Bucket != want.Bucket {
		t.Errorf("registered %+v, want %+v", *got, want)
	}
}

func TestModuleRegistersNothingWithoutASecret(t *testing.T) {
	app := &tjo.Tjo{Config: &config.Config{}, Data: tjo.NewDataService()}

	if err := NewModule().Initialize(app); err != nil {
		t.Fatal(err)
	}
	if app.Data.Files.Has("minio") {
		t.Error(`registered "minio" with MINIO_SECRET unset`)
	}
}

func TestModuleRejectsAnythingButTheApplication(t *testing.T) {
	if err := NewModule().Initialize("not an application"); err == nil {
		t.Error("Initialize accepted a string")
	}
}

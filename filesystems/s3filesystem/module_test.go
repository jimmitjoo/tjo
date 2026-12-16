package s3filesystem

import (
	"testing"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
)

func TestModuleRegistersS3FromTheStorageSettings(t *testing.T) {
	app := &tjo.Tjo{Config: &config.Config{}, Data: tjo.NewDataService()}
	app.Config.Storage = config.StorageConfig{
		S3Key: "key", S3Secret: "secret", S3Region: "eu-north-1", S3Endpoint: "https://s3.example", S3Bucket: "uploads",
	}

	if err := NewModule().Initialize(app); err != nil {
		t.Fatal(err)
	}

	fs, ok := app.Data.Files.Get("s3")
	if !ok {
		t.Fatal(`nothing registered as "s3"`)
	}
	want := S3{Key: "key", Secret: "secret", Region: "eu-north-1", Endpoint: "https://s3.example", Bucket: "uploads"}
	if got := *fs.(*S3); got != want {
		t.Errorf("registered %+v, want %+v", got, want)
	}
}

// The same binary has to start where S3 is not configured, so an unset bucket
// registers nothing instead of failing or registering a client with no bucket.
func TestModuleRegistersNothingWithoutABucket(t *testing.T) {
	app := &tjo.Tjo{Config: &config.Config{}, Data: tjo.NewDataService()}

	if err := NewModule().Initialize(app); err != nil {
		t.Fatal(err)
	}
	if app.Data.Files.Has("s3") {
		t.Error(`registered "s3" with S3_BUCKET unset`)
	}
}

func TestModuleRejectsAnythingButTheApplication(t *testing.T) {
	if err := NewModule().Initialize("not an application"); err == nil {
		t.Error("Initialize accepted a string")
	}
}

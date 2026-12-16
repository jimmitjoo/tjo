package tjo

import (
	"os/exec"
	"strings"
	"testing"
)

// TestCoreLinksNoOptInModule covers issue #97. The readme says "import only
// what you need", and the core imported every opt-in module itself: an
// application that renders one page linked 701 packages, among them the AWS
// SDK, MinIO, three mail vendors, badger and the OpenTelemetry SDK.
//
// What an application links from the framework is the dependency closure of
// this package, so that is what is checked. A module the application
// registers is its own import, and is allowed to pull in whatever it needs.
func TestCoreLinksNoOptInModule(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}

	out, err := exec.Command(gobin, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}

	forbidden := []string{
		"github.com/aws/aws-sdk-go-v2",
		"github.com/minio/minio-go",
		"github.com/sendgrid/",
		"github.com/mailgun/",
		"github.com/SparkPost/",
		"github.com/dgraph-io/badger",
		"go.opentelemetry.io/otel/sdk",
		"go.opentelemetry.io/otel/exporters",
		"github.com/jimmitjoo/tjo/email",
		"github.com/jimmitjoo/tjo/sms",
		"github.com/jimmitjoo/tjo/otel",
		"github.com/jimmitjoo/tjo/filesystems/s3filesystem",
		"github.com/jimmitjoo/tjo/filesystems/miniofilesystem",
	}

	deps := strings.Fields(string(out))
	for _, dep := range deps {
		for _, prefix := range forbidden {
			if strings.HasPrefix(dep, prefix) {
				t.Errorf("the core links %s", dep)
				break
			}
		}
	}
	t.Logf("the core links %d packages", len(deps))
}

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

	// Prefixes, so a new package under one of them is caught too: the
	// opt-in modules (each its own Go module), the object-storage SDKs, Badger,
	// every OpenTelemetry package, and the mail vendors.
	forbidden := []string{
		"github.com/jimmitjoo/tjo/email",
		"github.com/jimmitjoo/tjo/sms",
		"github.com/jimmitjoo/tjo/otel",
		"github.com/jimmitjoo/tjo/websocket",
		"github.com/jimmitjoo/tjo/filesystems/s3filesystem",
		"github.com/jimmitjoo/tjo/filesystems/miniofilesystem",
		"github.com/jimmitjoo/tjo/cache/badgercache",
		"github.com/aws/",
		"github.com/minio/",
		"github.com/dgraph-io/",
		"go.opentelemetry.io/",
		"github.com/sendgrid/",
		"github.com/mailgun/",
		"github.com/SparkPost/",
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

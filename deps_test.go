package tjo

import (
	"os/exec"
	"strings"
	"testing"
)

// TestCoreLinksNoOptInBackend is the readme's "import only what you need",
// asserted.
//
// The claim was false for as long as it had been made: this package imported
// the email, sms and otel modules, both object-storage clients and badger, so
// an application that rendered one page linked 701 packages, among them an AWS
// SDK and three mail vendors (#97). Nothing noticed, because a dependency
// nobody calls compiles perfectly.
//
// What this package links is what every application links, so its closure is
// the thing to check. A prefix listed here that turns up again fails the build
// rather than a later audit.
func TestCoreLinksNoOptInBackend(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}

	forbidden := []string{
		"github.com/jimmitjoo/tjo/email",
		"github.com/jimmitjoo/tjo/otel",
		"go.opentelemetry.io/",
		"github.com/jimmitjoo/tjo/sms",
		"github.com/jimmitjoo/tjo/filesystems/",
		"github.com/aws/",
		"github.com/minio/",
		"github.com/dgraph-io/",
	}

	for _, pkg := range strings.Fields(string(out)) {
		for _, prefix := range forbidden {
			if strings.HasPrefix(pkg, prefix) {
				t.Errorf("the core links %s", pkg)
			}
		}
	}
}

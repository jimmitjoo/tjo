package activity_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// activity and admin must never transitively pull in net/http/pprof (for
// example via github.com/go-chi/chi/v5/middleware), because ops imports admin
// and net/http/pprof's init registers /debug/pprof/ on http.DefaultServeMux.
func TestActivityAndAdminDoNotImportNetHTTPPprof(t *testing.T) {
	for _, pkg := range []string{"github.com/jimmitjoo/tjo/activity", "github.com/jimmitjoo/tjo/admin"} {
		out, err := exec.Command("go", "list", "-deps", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps %s: %v\n%s", pkg, err, out)
		}
		deps := strings.Fields(string(out))
		if slices.Contains(deps, "net/http/pprof") {
			t.Errorf("%s transitively imports net/http/pprof", pkg)
		}
	}
}

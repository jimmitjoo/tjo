package tjo

import (
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

const (
	// corePackageBudget caps the total dependency closure (`go list -deps .`)
	// of the root package. Measured at 325 on Linux, 335 on Windows and 348 on
	// macOS (Go 1.27); headroom covers minor stdlib splits across Go versions
	// while still catching any accidental SDK leak (#332).
	corePackageBudget = 365

	// coreNonStdlibBudget caps the non-stdlib packages linked by the root
	// package (97 on Linux, 106 on Windows, 121 on macOS), so third-party
	// growth is caught independently of Go stdlib changes (#332).
	coreNonStdlibBudget = 135

	modulePath = "github.com/jimmitjoo/tjo"
)

// allowedCorePackages is the allowlist of packages in this repository that the
// root package may link. Every other package in the module (llm, payments,
// pdf, tax, admin, ops, auth, api, sse, sanitize, email, sms, otel, websocket,
// notify, and any package added later) is opt-in by default and must not enter
// the core's closure unless explicitly added here in a reviewed diff (#332).
var allowedCorePackages = map[string]bool{
	modulePath:                          true,
	modulePath + "/authz":               true,
	modulePath + "/cache":               true,
	modulePath + "/clock":               true,
	modulePath + "/config":              true,
	modulePath + "/events":              true,
	modulePath + "/filesystems":         true,
	modulePath + "/i18n":                true,
	modulePath + "/internal/clientip":   true,
	modulePath + "/internal/httpheader": true,
	modulePath + "/internal/httpwrap":   true, // stdlib only; logging records a response's status with it (#596)
	modulePath + "/internal/jsonstrict": true,
	// Migrate under a context (#178 C). It imports golang-migrate only,
	// which the core already links for Migrate.
	modulePath + "/internal/migratectx": true,
	modulePath + "/internal/pglock":     true,
	modulePath + "/internal/reqid":      true,
	modulePath + "/internal/sqlerr":     true,
	modulePath + "/internal/sqlkeys":    true,
	modulePath + "/jobs":                true,
	modulePath + "/logging":             true,
	modulePath + "/redact":              true, // stdlib only; the logger redacts by default (#173)
	modulePath + "/render":              true,
	modulePath + "/scheduler":           true,
	modulePath + "/security":            true,
	modulePath + "/session":             true,
	// jobs runs a handler under its job's tenant (#171). tenant is stdlib
	// and chi, which the root package links already.
	modulePath + "/tenant":   true,
	modulePath + "/validate": true,
}

// forbiddenCoreVendors guards third-party SDKs that belong only in opt-in
// packages, so even an indirect dependency cannot pull them into every app.
var forbiddenCoreVendors = []string{
	"github.com/aws/",
	"github.com/minio/",
	"github.com/dgraph-io/",
	"go.opentelemetry.io/",
	"github.com/ainsleyclark/go-mail",
	"github.com/sendgrid/",
	"github.com/mailgun/",
	"github.com/SparkPost/",
	"github.com/CloudyKit/",
	"github.com/anthropics/",
	"github.com/openai/",
	"github.com/gorilla/websocket",
	"github.com/microcosm-cc/bluemonday",
	"github.com/go-webauthn/",
	"github.com/coreos/go-oidc",
}

func checkCoreDeps(deps, nonStdDeps []string) []string {
	var violations []string
	for _, dep := range deps {
		if dep == modulePath || strings.HasPrefix(dep, modulePath+"/") {
			if !allowedCorePackages[dep] {
				violations = append(violations, fmt.Sprintf("the core links opt-in package %s (not in allowedCorePackages)", dep))
			}
			continue
		}
		for _, prefix := range forbiddenCoreVendors {
			if strings.HasPrefix(dep, prefix) {
				violations = append(violations, fmt.Sprintf("the core links forbidden vendor %s", dep))
				break
			}
		}
	}
	if len(deps) > corePackageBudget {
		violations = append(violations, fmt.Sprintf("the core links %d packages, exceeding budget %d", len(deps), corePackageBudget))
	}
	if len(nonStdDeps) > coreNonStdlibBudget {
		violations = append(violations, fmt.Sprintf("the core links %d non-stdlib packages, exceeding budget %d", len(nonStdDeps), coreNonStdlibBudget))
	}
	return violations
}

// TestCoreLinksNoOptInModule covers issues #97 and #332. The readme says
// "import only what you need", and the core once imported every opt-in module
// itself: an application that rendered one page linked 701 packages.
//
// What an application links from the framework is the dependency closure of
// this package, so that is what is checked: an allowlist of tjo packages the
// core may link (making every new package opt-in by default), forbidden vendor
// prefixes, and a package-count budget so growth is always a deliberate diff.
func TestCoreLinksNoOptInModule(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}

	out, err := exec.Command(gobin, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	nonStdOut, err := exec.Command(gobin, "list", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list non-stdlib -deps: %v", err)
	}

	deps := strings.Fields(string(out))
	nonStdDeps := strings.Fields(string(nonStdOut))

	for _, v := range checkCoreDeps(deps, nonStdDeps) {
		t.Error(v)
	}
	t.Logf("the core links %d packages (%d non-stdlib)", len(deps), len(nonStdDeps))
}

func TestCoreDepsGuardCatchesLeaksAndBudgetOverflow(t *testing.T) {
	t.Run("unlisted tjo package is rejected", func(t *testing.T) {
		got := checkCoreDeps([]string{modulePath, modulePath + "/notify"}, nil)
		if len(got) != 1 || !strings.Contains(got[0], "github.com/jimmitjoo/tjo/notify") {
			t.Fatalf("got %v, want single violation naming notify", got)
		}
	})

	t.Run("forbidden vendor is rejected", func(t *testing.T) {
		got := checkCoreDeps([]string{modulePath, "github.com/anthropics/anthropic-sdk-go"}, nil)
		if len(got) != 1 || !strings.Contains(got[0], "anthropic-sdk-go") {
			t.Fatalf("got %v, want single violation naming anthropic-sdk-go", got)
		}
	})

	t.Run("total package budget overflow is rejected", func(t *testing.T) {
		deps := make([]string, corePackageBudget+1)
		for i := range deps {
			deps[i] = fmt.Sprintf("fmt/fake%d", i)
		}
		got := checkCoreDeps(deps, nil)
		if len(got) != 1 || !strings.Contains(got[0], "exceeding budget") {
			t.Fatalf("got %v, want budget violation", got)
		}
	})

	t.Run("non-stdlib package budget overflow is rejected", func(t *testing.T) {
		nonStd := make([]string, coreNonStdlibBudget+1)
		for i := range nonStd {
			nonStd[i] = fmt.Sprintf("example.com/pkg%d", i)
		}
		got := checkCoreDeps([]string{modulePath}, nonStd)
		if len(got) != 1 || !strings.Contains(got[0], "non-stdlib") {
			t.Fatalf("got %v, want non-stdlib budget violation", got)
		}
	})
}

// TestNoJetDependencyOrServiceField guards issue #111: Jet is replaced by
// stdlib html/template, so go.mod must not require CloudyKit/jet and
// HTTPService must not expose JetViews.
func TestNoJetDependencyOrServiceField(t *testing.T) {
	goMod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(goMod), "github.com/CloudyKit/") {
		t.Error("go.mod still references github.com/CloudyKit/")
	}
	if _, ok := reflect.TypeOf(HTTPService{}).FieldByName("JetViews"); ok {
		t.Error("HTTPService still exposes JetViews")
	}
}

// TestAPIDoesNotImportDatabase guards issue #395: api.Handle recognizes
// structured errors via an interface rather than pulling database into api's
// dependency closure.
func TestAPIDoesNotImportDatabase(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}
	out, err := exec.Command(gobin, "list", "-deps", "./api").Output()
	if err != nil {
		t.Fatalf("go list -deps ./api: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep == modulePath+"/database" {
			t.Fatalf("package api must not import %s", dep)
		}
	}
}

// TestNoAlwaysLinkedPackageLinksPprof guards #596. net/http/pprof registers
// /debug/pprof/ on http.DefaultServeMux in its init, so an application that
// serves the default mux (a health or metrics port, say) publishes heap
// dumps, command lines and traces. ops/pprof_test.go checks the default mux
// of its own test binary; this checks what an application links, through
// the packages it always or nearly always imports. chi's middleware package
// is the usual way in (its Profiler imports pprof), so it is refused too.
func TestNoAlwaysLinkedPackageLinksPprof(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}
	forbidden := map[string]bool{"net/http/pprof": true, "github.com/go-chi/chi/v5/middleware": true}
	for _, pkg := range []string{".", "./api", "./logging", "./ops", "./admin", "./activity"} {
		out, err := exec.Command(gobin, "list", "-deps", pkg).Output()
		if err != nil {
			t.Fatalf("go list -deps %s: %v", pkg, err)
		}
		for _, dep := range strings.Fields(string(out)) {
			if forbidden[dep] {
				t.Errorf("%s links %s", pkg, dep)
			}
		}
	}
}

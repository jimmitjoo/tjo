package jobs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// ScheduleCron is an in-process cron with no lock: with a shared queue, every
// instance enqueues the job on every tick, so N instances ran a nightly job N
// times, and nothing said so (#363). The scheduler that runs a tick once
// across instances is app.Schedule with OnOneInstance, so ScheduleCron is
// deprecated in its favour, and its doc says why, where editors and
// staticcheck show it.
func TestScheduleCronIsDeprecatedForOnOneInstance(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "manager.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]string{}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Doc != nil {
			docs[fn.Name.Name] = fn.Doc.Text()
		}
	}
	for _, name := range []string{"ScheduleCron", "UnscheduleCron"} {
		doc := docs[name]
		var deprecated string
		for _, para := range strings.Split(doc, "\n\n") {
			if strings.HasPrefix(para, "Deprecated: ") {
				deprecated = para
			}
		}
		if deprecated == "" {
			t.Errorf("%s has no \"Deprecated: \" paragraph in its doc comment:\n%s", name, doc)
			continue
		}
		if !strings.Contains(deprecated, "OnOneInstance") {
			t.Errorf("%s's deprecation does not name OnOneInstance:\n%s", name, deprecated)
		}
	}
	if !strings.Contains(docs["ScheduleCron"], "every instance") {
		t.Errorf("ScheduleCron's doc does not say it enqueues on every instance:\n%s", docs["ScheduleCron"])
	}

	// The package's own example must not teach it.
	example, err := os.ReadFile("example.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(example), ".ScheduleCron(") {
		t.Error("jobs/example.go still schedules with ScheduleCron")
	}
}

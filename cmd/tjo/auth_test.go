package main

import (
	"go/format"
	"strings"
	"testing"
)

// The skeleton's bootstrap.go, as tjo new clones it.
const skeletonBootstrap = `package main

import (
	"log"
	"myapp/data"
	"myapp/handlers"
	"myapp/middleware"
	"os"

	"github.com/jimmitjoo/tjo"
)

func initApplication() *application {
	path, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}

	// Initialize Tjo framework
	app := &tjo.Tjo{}
	err = app.New(path)
	if err != nil {
		log.Fatal(err)
	}

	return &application{App: app}
}
`

// TestMakeAuthRegistersTheEmailModule covers the half of #97 that reaches
// generated code. The handlers make auth writes send mail through the email
// module, so an application where the module is not registered has a
// registration flow that compiles and cannot send.
func TestMakeAuthRegistersTheEmailModule(t *testing.T) {
	out, err := registerEmailModule([]byte(skeletonBootstrap))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)

	for _, want := range []string{
		`"github.com/jimmitjoo/tjo/email"`,
		`email.NewModule(email.WithTemplates(path+"/email")),`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bootstrap.go is missing %s:\n%s", want, got)
		}
	}

	formatted, err := format.Source(out)
	if err != nil {
		t.Fatalf("the patched bootstrap.go does not parse: %v\n%s", err, got)
	}
	if string(formatted) != got {
		t.Errorf("the patched bootstrap.go is not gofmt-clean:\n%s", got)
	}

	again, err := registerEmailModule(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != got {
		t.Error("registering twice changed the file a second time")
	}
}

func TestMakeAuthRefusesABootstrapItCannotPatch(t *testing.T) {
	rewritten := strings.Replace(skeletonBootstrap, "app.New(path)", "app.New(root)", 1)

	_, err := registerEmailModule([]byte(rewritten))
	if err == nil {
		t.Fatal("no app.New(path) to extend, and no error")
	}
	if !strings.Contains(err.Error(), "email.NewModule") {
		t.Errorf("the error does not say what to add by hand: %v", err)
	}
}

// TestMakeAuthRefusesAnOlderFramework is new CLI against an old application.
//
// What make auth writes now compiles against v0.14.0: email.WithTemplates,
// GetModule and Send all exist there. It does not work there. The v0.14.0 core
// drops its own mailer once an email module is registered, and the v0.14.0
// module reads SMTP_* before .env is loaded, so the generated registration
// flow builds, starts, and sends every activation mail to no host.
func TestMakeAuthRefusesAnOlderFramework(t *testing.T) {
	const pinned = "v0.15.0"

	tests := []struct {
		name  string
		goMod string
		have  string
		older bool
	}{
		{"older minor", "require (\n\tgithub.com/jimmitjoo/tjo v0.14.0\n)\n", "v0.14.0", true},
		{"older patch", "require github.com/jimmitjoo/tjo v0.14.9\n", "v0.14.9", true},
		{"same", "require (\n\tgithub.com/jimmitjoo/tjo v0.15.0\n)\n", "v0.15.0", false},
		{"newer, and not a string comparison", "require github.com/jimmitjoo/tjo v0.100.0\n", "v0.100.0", false},
		{
			"a submodule's version is not the framework's",
			"require (\n\tgithub.com/jimmitjoo/tjo v0.15.0\n\tgithub.com/jimmitjoo/tjo/email v0.14.0\n)\n", "v0.15.0", false,
		},
		{
			// CI and a local checkout. The requirement says nothing about
			// the code that will be compiled.
			"replaced",
			"require github.com/jimmitjoo/tjo v0.14.0\n\nreplace github.com/jimmitjoo/tjo => ../tjo\n", "", false,
		},
		{"no requirement to read", "module app\n", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			have, older := frameworkOlderThan([]byte(tt.goMod), pinned)
			if have != tt.have || older != tt.older {
				t.Errorf("frameworkOlderThan = %q, %v; want %q, %v", have, older, tt.have, tt.older)
			}
		})
	}
}

// The comparison is only as good as the version it compares against, and that
// comes out of the embedded go.mod template.
func TestPinnedFrameworkVersionIsReadFromTheTemplate(t *testing.T) {
	pinned, err := pinnedFrameworkVersion()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pinned, "v") || strings.Count(pinned, ".") != 2 {
		t.Errorf("pinned framework version = %q, want vMAJOR.MINOR.PATCH", pinned)
	}
}

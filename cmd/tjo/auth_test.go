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

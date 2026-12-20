package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// From v0.24.0 tjo's routers give request IDs themselves, not through chi's
// middleware.RequestID (#596), so chi's middleware.GetReqID returns "" on
// them. tjo upgrade rewrites a call to it to tjo.RequestID in a file that
// imports tjo, and drops the middleware import when nothing else uses it.
// A file that does not import tjo may serve a router of its own, where chi's
// ID is still the one: it is left as it is, with a warning.
func TestUpgradeRewritesChiGetReqIDToTjoRequestID(t *testing.T) {
	dir := t.TempDir()
	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module reqidapp\n\ngo 1.26.0\n\nrequire (\n\tgithub.com/go-chi/chi/v5 v5.3.1\n\tgithub.com/jimmitjoo/tjo v0.16.0\n)\n\nreplace github.com/jimmitjoo/tjo => "+framework+"\n")
	write("go.sum", string(sum))

	write("handlers.go", `package main

import (
	"log"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo"
)

var app *tjo.Tjo

func show(w http.ResponseWriter, r *http.Request) {
	log.Println("request", middleware.GetReqID(r.Context()))
}
`)
	write("keeps.go", `package main

import (
	"net/http"

	mw "github.com/go-chi/chi/v5/middleware"
	"github.com/jimmitjoo/tjo"
)

var _ *tjo.Tjo

func both(w http.ResponseWriter, r *http.Request) string {
	_ = mw.NoCache
	return mw.GetReqID(r.Context())
}
`)
	own := `package main

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type ids struct{}

func (ids) GetReqID(ctx context.Context) string { return "" }

func ownRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		_ = middleware.GetReqID(r.Context())
		_ = ids{}.GetReqID(r.Context())
	})
	return r
}

func main() { _ = app; _ = ownRouter() }
`
	write("own.go", own)

	var stdout, stderr bytes.Buffer
	if err := doUpgrade(dir, []string{"--to", "v0.24.0"}, &stdout, &stderr); err != nil {
		t.Fatalf("doUpgrade: %v\n%s", err, stderr.String())
	}
	out := stdout.String()

	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	handlers := read("handlers.go")
	if !strings.Contains(handlers, "tjo.RequestID(r.Context())") || strings.Contains(handlers, "GetReqID") {
		t.Errorf("handlers.go not rewritten to tjo.RequestID:\n%s", handlers)
	}
	if strings.Contains(handlers, "chi/v5/middleware") {
		t.Errorf("handlers.go kept the unused middleware import:\n%s", handlers)
	}
	keeps := read("keeps.go")
	if !strings.Contains(keeps, "return tjo.RequestID(r.Context())") || !strings.Contains(keeps, `mw "github.com/go-chi/chi/v5/middleware"`) {
		t.Errorf("keeps.go: want the call rewritten and the import kept for mw.NoCache:\n%s", keeps)
	}
	if got := read("own.go"); got != own {
		t.Errorf("own.go does not import tjo and was changed:\n%s", got)
	}
	for _, want := range []string{"handlers.go:14 [request-id]", "keeps.go:14 [request-id]", "own.go:19"} {
		if !strings.Contains(out, want) {
			t.Errorf("upgrade output missing %q:\n%s", want, out)
		}
	}

	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		if cmdOut, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s\n--- handlers.go ---\n%s", args, err, cmdOut, read("handlers.go"))
		}
	}
}

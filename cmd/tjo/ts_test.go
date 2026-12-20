package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/validate"
)

type TSAddress struct {
	Street string  `json:"street" doc:"Street address"`
	Note   *string `json:"note,omitempty" doc:"Optional delivery note"`
}

type TSOrderLine struct {
	SKU      string `json:"sku" validate:"required"`
	Quantity int    `json:"quantity" validate:"min=1"`
}

type TSOrder struct {
	ID         int64             `json:"id" doc:"Order identifier"`
	Status     string            `json:"status" validate:"in=draft|paid|refunded" doc:"Current lifecycle status"`
	Priority   *string           `json:"priority,omitempty" validate:"in=low|high"`
	Customer   TSAddress         `json:"customer"`
	Lines      []TSOrderLine     `json:"lines"`
	Tags       []string          `json:"tags,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Extra      map[string]any    `json:"extra,omitempty"`
	Receipt    []byte            `json:"receipt,omitempty" doc:"Base64-encoded PDF receipt"`
	CreatedAt  time.Time         `json:"created_at" doc:"Creation timestamp in RFC 3339"`
	CanceledAt *time.Time        `json:"canceled_at,omitempty"`
}

type TSListOrdersInput struct {
	Page   *int    `query:"page" validate:"min=1" doc:"1-based page number"`
	Status *string `query:"status" validate:"in=draft|paid|refunded"`
}

type TSGetOrderInput struct {
	ID int64 `path:"id" validate:"min=1"`
}

type TSCreateOrderInput struct {
	Customer TSAddress     `json:"customer"`
	Lines    []TSOrderLine `json:"lines" validate:"min=1"`
	Note     *string       `json:"note,omitempty"`
}

func buildTestOpenAPIDoc(t *testing.T) *api.Document {
	t.Helper()
	v := validate.New()
	r := chi.NewRouter()
	r.Method("GET", "/orders", api.Handle(v, api.Op{
		Summary: "List orders",
		Errors:  []int{http.StatusUnauthorized},
	}, func(_ context.Context, _ TSListOrdersInput) ([]TSOrder, error) {
		return nil, nil
	}))
	r.Method("POST", "/orders", api.Handle(v, api.Op{
		Summary: "Create an order",
		Status:  http.StatusCreated,
		Errors:  []int{http.StatusBadRequest, http.StatusUnauthorized},
	}, func(_ context.Context, _ TSCreateOrderInput) (TSOrder, error) {
		return TSOrder{}, nil
	}))
	r.Method("GET", "/orders/{id}", api.Handle(v, api.Op{
		Summary: "Fetch one order",
		Errors:  []int{http.StatusNotFound, http.StatusUnauthorized},
	}, func(_ context.Context, _ TSGetOrderInput) (TSOrder, error) {
		return TSOrder{}, nil
	}))
	r.Method("DELETE", "/orders/{id}", api.Handle(v, api.Op{
		Summary: "Delete an order",
		Status:  http.StatusNoContent,
		Errors:  []int{http.StatusNotFound},
	}, func(_ context.Context, _ TSGetOrderInput) (struct{}, error) {
		return struct{}{}, nil
	}))

	doc, err := api.OpenAPI(r, api.Info{Title: "Orders API", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("api.OpenAPI: %v", err)
	}
	return doc
}

// Issue #399: `tjo make ts` produces deterministic, readable TypeScript types
// (interfaces, required/optional, nullable, enums, arrays, maps, JSDoc, Paths
// map, and Problem error type) from an api.Handle OpenAPI document.
func TestMakeTSMatchesGoldenFileAndIsDeterministic(t *testing.T) {
	doc := buildTestOpenAPIDoc(t)
	raw, err := doc.JSON()
	if err != nil {
		t.Fatalf("doc.JSON: %v", err)
	}

	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "openapi.json")
	if err := os.WriteFile(specPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(tmp, "web", "src", "api.d.ts")

	var stdout bytes.Buffer
	if err := runMakeTS([]string{"-o", outPath, specPath}, &stdout); err != nil {
		t.Fatalf("runMakeTS: %v", err)
	}

	gotBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read generated .d.ts: %v", err)
	}
	got := string(gotBytes)

	// Normalize the temp path in the generated header line for golden comparison.
	normalized := strings.ReplaceAll(got, specPath, "openapi.json")

	goldenPath := filepath.Join("testdata", "api.golden.d.ts")
	wantBytes, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden file %s: %v", goldenPath, err)
	}
	want := string(wantBytes)
	if normalized != want {
		t.Fatalf("generated TypeScript does not match %s.\n--- got ---\n%s\n--- want ---\n%s", goldenPath, normalized, want)
	}

	// Second run must produce byte-identical output.
	outPath2 := filepath.Join(tmp, "api2.d.ts")
	if err := runMakeTS([]string{"-o", outPath2, specPath}, &stdout); err != nil {
		t.Fatalf("second runMakeTS: %v", err)
	}
	got2, err := os.ReadFile(outPath2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, got2) {
		t.Fatal("tjo make ts output is not deterministic across runs")
	}

	// If tsc is installed locally or in CI, type-check the generated .d.ts with
	// a strict consumer snippet exercising Paths, Problem, and interfaces.
	if tsc, err := exec.LookPath("tsc"); err == nil {
		consumer := `import type { Paths, Problem, TSOrder } from "./api";

type GetRes = Paths["GET /orders/{id}"]["response"];
type GetParams = Paths["GET /orders/{id}"]["params"];
type CreateBody = Paths["POST /orders"]["body"];
type DelRes = Paths["DELETE /orders/{id}"]["response"];

const p: GetParams = { id: "42" };
const order: TSOrder = {
  created_at: "2026-01-01T00:00:00Z",
  customer: { street: "Main St", note: null },
  id: 1,
  lines: [{ sku: "A", quantity: 1 }],
  status: "paid",
};
const env: GetRes = { success: true, timestamp: 0, data: order };
const body: CreateBody = { customer: { street: "Main St" }, lines: [{ sku: "A", quantity: 1 }] };
const errBody: Problem = { type: "about:blank", title: "Bad Request", status: 400 };
const del: DelRes = undefined as void;
void p; void env; void body; void errBody; void del;
`
		consumerPath := filepath.Join(filepath.Dir(outPath), "check.ts")
		if err := os.WriteFile(consumerPath, []byte(consumer), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(tsc, "--noEmit", "--strict", "--target", "ES2022", "--moduleResolution", "bundler", consumerPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc --noEmit failed on generated .d.ts: %v\n%s", err, out)
		}
	}
}

func TestMakeTSReadsFromHTTPURLAndWritesStdout(t *testing.T) {
	doc := buildTestOpenAPIDoc(t)
	raw, err := doc.JSON()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openapi.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	var stdout bytes.Buffer
	specURL := srv.URL + "/openapi.json"
	if err := runMakeTS([]string{"-o", "-", specURL}, &stdout); err != nil {
		t.Fatalf("runMakeTS(URL): %v", err)
	}
	out := stdout.String()
	if !strings.HasPrefix(out, "// Generated by tjo make ts from "+specURL) {
		t.Errorf("unexpected header: %q", out[:min(len(out), 120)])
	}
	if !strings.Contains(out, "export interface Paths {") || !strings.Contains(out, "export type Problem = ProblemDetails;") {
		t.Errorf("missing Paths or Problem in stdout output:\n%s", out)
	}
}

func TestMakeTSErrorsAndNonObjectSchemas(t *testing.T) {
	t.Run("missing spec argument", func(t *testing.T) {
		if err := runMakeTS(nil, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error with no arguments")
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		if err := runMakeTS([]string{"--bogus", "openapi.json"}, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error for unknown flag")
		}
	})

	t.Run("non-200 HTTP status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()
		if err := runMakeTS([]string{"-o", "-", srv.URL + "/openapi.json"}, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error on HTTP 404")
		}
	})

	t.Run("non-object component and quoted property key", func(t *testing.T) {
		doc := &api.Document{
			OpenAPI: "3.1.0",
			Components: api.Components{
				Schemas: map[string]*api.Schema{
					"Role": {
						Type:        "string",
						Description: "Allowed account roles",
						Enum:        []any{"admin", "member"},
					},
					"Headers": {
						Type: "object",
						Properties: map[string]*api.Schema{
							"x-request-id": {Type: "string"},
						},
						Required: []string{"x-request-id"},
					},
				},
			},
			Paths: map[string]map[string]*api.Operation{},
		}
		ts, err := generateTypeScript(doc, "inline.json")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			`/** Allowed account roles */`,
			`export type Role = "admin" | "member";`,
			`"x-request-id": string;`,
		} {
			if !strings.Contains(ts, want) {
				t.Errorf("missing %q in:\n%s", want, ts)
			}
		}
		if strings.Contains(ts, "export interface Problem") || strings.Contains(ts, "export type Problem") {
			t.Errorf("non-tjo spec without ProblemDetails should not synthesize a tjo Problem type:\n%s", ts)
		}
	})
}

// Regression (#521 review): a user Go type named Record must not shadow TS's
// global Record<K, V> utility type, and component names colliding with the
// generator's own Paths or Problem identifiers must be refused cleanly rather
// than silently merging or replacing them.
func TestMakeTSComponentNameCollisionsAndRecordType(t *testing.T) {
	t.Run("Go type named Record with map field compiles without shadowing Record<>", func(t *testing.T) {
		type Record struct {
			ID     int               `json:"id"`
			Labels map[string]string `json:"labels,omitempty"`
		}
		v := validate.New()
		r := chi.NewRouter()
		r.Method("GET", "/records", api.Handle(v, api.Op{
			Summary: "List records",
			Errors:  []int{http.StatusUnauthorized},
		}, func(_ context.Context, _ struct{}) ([]Record, error) {
			return nil, nil
		}))
		doc, err := api.OpenAPI(r, api.Info{Title: "Records API", Version: "1.0.0"})
		if err != nil {
			t.Fatal(err)
		}
		ts, err := generateTypeScript(doc, "records.json")
		if err != nil {
			t.Fatalf("generateTypeScript: %v", err)
		}
		if strings.Contains(ts, "Record<") {
			t.Fatalf("generated TS uses global Record<...> which collides with user type Record:\n%s", ts)
		}
		if !strings.Contains(ts, "labels?: { [key: string]: string };") {
			t.Errorf("expected index-signature map type in:\n%s", ts)
		}
		if !strings.Contains(ts, "details?: { [key: string]: unknown };") {
			t.Errorf("expected index-signature details map type in:\n%s", ts)
		}
		if tsc, err := exec.LookPath("tsc"); err == nil {
			dir := t.TempDir()
			p := filepath.Join(dir, "api.d.ts")
			if err := os.WriteFile(p, []byte(ts), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(tsc, "--noEmit", "--strict", "--target", "ES2022", p)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("tsc --noEmit --strict failed:\n%s", out)
			}
		}
	})

	t.Run("component named Paths is refused", func(t *testing.T) {
		doc := &api.Document{
			OpenAPI: "3.1.0",
			Components: api.Components{
				Schemas: map[string]*api.Schema{
					"Paths": {Type: "object", Properties: map[string]*api.Schema{"items": {Type: "string"}}},
				},
			},
			Paths: map[string]map[string]*api.Operation{},
		}
		_, err := generateTypeScript(doc, "clash.json")
		if err == nil || !strings.Contains(err.Error(), "Paths") {
			t.Fatalf("got err=%v, want error naming Paths collision", err)
		}
	})

	t.Run("component named Problem alongside ProblemDetails is refused", func(t *testing.T) {
		doc := &api.Document{
			OpenAPI: "3.1.0",
			Components: api.Components{
				Schemas: map[string]*api.Schema{
					"ProblemDetails": {Type: "object", Properties: map[string]*api.Schema{"status": {Type: "integer"}}},
					"Problem":        {Type: "object", Properties: map[string]*api.Schema{"title": {Type: "string"}}},
				},
			},
			Paths: map[string]map[string]*api.Operation{},
		}
		_, err := generateTypeScript(doc, "clash.json")
		if err == nil || !strings.Contains(err.Error(), "Problem") {
			t.Fatalf("got err=%v, want error naming Problem collision", err)
		}
	})
}

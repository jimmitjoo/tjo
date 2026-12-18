package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/validate"
)

type createOrder struct {
	ShopID   int    `path:"shop" validate:"min=1"`
	DryRun   bool   `query:"dry_run"`
	Tenant   string `header:"X-Tenant" validate:"required"`
	Email    string `json:"email" validate:"required,email,max=254"`
	Quantity *int   `json:"quantity" validate:"required,min=1,max=99"`
	Country  string `json:"country" validate:"in=SE|NO"`
}

type order struct {
	ID       string `json:"id"`
	ShopID   int    `json:"shop_id"`
	Quantity int    `json:"quantity"`
	DryRun   bool   `json:"dry_run"`
	Tenant   string `json:"tenant"`
}

var errOutOfStock = errors.New("out of stock")

func ordersRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Method(http.MethodPost, "/shops/{shop}/orders", Handle(validate.New(), Op{Summary: "Create an order", Status: http.StatusCreated},
		func(ctx context.Context, in createOrder) (order, error) {
			switch in.Email {
			case "gone@example.com":
				return order{}, Problem(http.StatusConflict, "OUT_OF_STOCK", "That item is sold out")
			case "boom@example.com":
				return order{}, errOutOfStock // not meant for the client
			}
			return order{ID: "o1", ShopID: in.ShopID, Quantity: *in.Quantity, DryRun: in.DryRun, Tenant: in.Tenant}, nil
		}))
	return r
}

func post(t *testing.T, r http.Handler, target, body string, tenant bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if tenant {
		req.Header.Set("X-Tenant", "acme")
	}
	res := httptest.NewRecorder()
	r.ServeHTTP(res, req)
	return res
}

func TestHandleBindsBodyPathQueryAndHeaders(t *testing.T) {
	res := post(t, ordersRouter(), "/shops/7/orders?dry_run=true", `{"email":"a@example.com","quantity":2,"country":"SE"}`, true)
	if res.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
	var got Envelope[order]
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := order{ID: "o1", ShopID: 7, Quantity: 2, DryRun: true, Tenant: "acme"}
	if !got.Success || got.Data != want {
		t.Fatalf("body = %s", res.Body.String())
	}
}

// Every source is validated together, and the answer names each field the
// way the client sent it.
func TestHandleAnswers422ForEveryBadField(t *testing.T) {
	res := post(t, ordersRouter(), "/shops/0/orders", `{"email":"nope","quantity":0}`, false)
	if res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
	for _, field := range []string{`"shop"`, `"X-Tenant"`, `"email"`, `"quantity"`} {
		if !strings.Contains(res.Body.String(), field) {
			t.Errorf("422 body does not name %s: %s", field, res.Body.String())
		}
	}
}

// The body cannot set what the path says: a client must not move an order
// into another shop by putting shop_id in the JSON.
func TestThePathWinsOverTheBody(t *testing.T) {
	res := post(t, ordersRouter(), "/shops/7/orders", `{"ShopID":9,"email":"a@example.com","quantity":1}`, true)
	if !strings.Contains(res.Body.String(), `"shop_id":7`) {
		t.Fatalf("body = %s", res.Body.String())
	}
}

func TestHandleMapsErrors(t *testing.T) {
	r := ordersRouter()

	res := post(t, r, "/shops/7/orders", `{"email":"gone@example.com","quantity":1}`, true)
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "OUT_OF_STOCK") {
		t.Fatalf("a Problem came back as %d: %s", res.Code, res.Body.String())
	}

	// Any other error is a 500 that does not repeat the error to the client.
	res = post(t, r, "/shops/7/orders", `{"email":"boom@example.com","quantity":1}`, true)
	if res.Code != http.StatusInternalServerError || strings.Contains(res.Body.String(), "out of stock") {
		t.Fatalf("an internal error came back as %d: %s", res.Code, res.Body.String())
	}

	res = post(t, r, "/shops/7/orders", `{"email":`, true)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON came back as %d", res.Code)
	}
}

// The document comes from the same structs and tags: nothing is described
// twice, so nothing can drift.
func TestHandleDescribesItselfFromItsTypes(t *testing.T) {
	doc, err := OpenAPI(ordersRouter(), Info{Title: "Shop", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := doc.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
			} `json:"parameters"`
			RequestBody struct {
				Content map[string]struct {
					Schema Schema `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]Schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	op, ok := d.Paths["/shops/{shop}/orders"]["post"]
	if !ok {
		t.Fatalf("operation missing:\n%s", raw)
	}

	params := map[string]string{}
	for _, p := range op.Parameters {
		params[p.In+":"+p.Name] = map[bool]string{true: "required", false: "optional"}[p.Required]
	}
	for want, req := range map[string]string{"path:shop": "required", "query:dry_run": "optional", "header:X-Tenant": "required"} {
		if params[want] != req {
			t.Errorf("parameter %s = %q, want %s (all: %v)", want, params[want], req, params)
		}
	}

	for _, code := range []string{"201", "400", "422"} {
		if _, ok := op.Responses[code]; !ok {
			t.Errorf("response %s not described", code)
		}
	}

	body := op.RequestBody.Content["application/json"].Schema
	if body.Ref != "" {
		body = d.Components.Schemas[strings.TrimPrefix(body.Ref, "#/components/schemas/")]
	}
	if _, leaked := body.Properties["ShopID"]; leaked {
		t.Errorf("a path parameter is described as a body field: %v", body.Properties)
	}
	email := body.Properties["email"]
	if email == nil || email.Format != "email" || email.MaxLength == nil || *email.MaxLength != 254 {
		t.Errorf("email schema = %+v", email)
	}
	qty := body.Properties["quantity"]
	if qty == nil || qty.Minimum == nil || *qty.Minimum != 1 || qty.Maximum == nil || *qty.Maximum != 99 {
		t.Errorf("quantity schema = %+v", qty)
	}
	if c := body.Properties["country"]; c == nil || len(c.Enum) != 2 {
		t.Errorf("country schema = %+v", c)
	}
	required := strings.Join(body.Required, ",")
	if !strings.Contains(required, "email") || !strings.Contains(required, "quantity") {
		t.Errorf("required = %v", body.Required)
	}
}

// A 204 has no body: Out is struct{}, nothing is written and nothing is
// described as the response.
func TestHandleWith204WritesNoBody(t *testing.T) {
	type in struct {
		ID int `path:"id" validate:"min=1"`
	}
	r := chi.NewRouter()
	r.Method(http.MethodDelete, "/things/{id}", Handle(validate.New(), Op{Status: http.StatusNoContent},
		func(ctx context.Context, _ in) (struct{}, error) { return struct{}{}, nil }))

	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest(http.MethodDelete, "/things/3", nil))
	if res.Code != http.StatusNoContent || res.Body.Len() != 0 {
		t.Fatalf("status %d body %q", res.Code, res.Body.String())
	}

	var op Op
	chi.Walk(r, func(_, _ string, h http.Handler, _ ...func(http.Handler) http.Handler) error {
		op, _ = DescriptionOf(h)
		return nil
	})
	if op.Response != nil || op.Request != nil {
		t.Fatalf("op = %+v", op)
	}
}

// HTTP/2 and chunked requests have ContentLength -1 and, over HTTP/2, no
// Transfer-Encoding. Their body must still be read.
func TestHandleReadsABodyOfUnknownLength(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/shops/7/orders", strings.NewReader(`{"email":"a@example.com","quantity":1}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant", "acme")
	req.ContentLength = -1
	res := httptest.NewRecorder()
	ordersRouter().ServeHTTP(res, req)
	if res.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
}

// A form body naming a path field with a bad value must not leave an error
// for a field the path then sets correctly.
func TestABodyValueForAPathFieldLeavesNoError(t *testing.T) {
	type in struct {
		ShopID int    `path:"shop"`
		Name   string `form:"name" validate:"required"`
	}
	r := chi.NewRouter()
	r.Method(http.MethodPost, "/shops/{shop}", Handle(validate.New(), Op{},
		func(ctx context.Context, in in) (int, error) { return in.ShopID, nil }))
	req := httptest.NewRequest(http.MethodPost, "/shops/7", strings.NewReader("shop=abc&name=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res := httptest.NewRecorder()
	r.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"data":7`) {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
}

func TestHandleRefusesMistakesAtSetup(t *testing.T) {
	type bad struct {
		N int `query:"n" validate:"min=lots"`
	}
	for name, setup := range map[string]func(){
		"nil validator": func() { Handle(nil, Op{}, func(context.Context, createOrder) (order, error) { return order{}, nil }) },
		"bad tag":       func() { Handle(validate.New(), Op{}, func(context.Context, bad) (order, error) { return order{}, nil }) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic at setup", name)
				}
			}()
			setup()
		}()
	}
}

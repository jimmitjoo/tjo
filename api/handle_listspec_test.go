package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/validate"
)

// Regression (#395): an unlisted column, an operator injection in a filter
// value, and a sort= with SQL in it each return a 400 INVALID_LIST_PARAM
// problem response through chi + api.Handle without api importing database.
func TestHandleMapsListSpecErrorTo400ThroughRouter(t *testing.T) {
	spec := database.ListSpec{
		Sort: []string{"created_at", "total"},
		Filters: map[string]database.Filter{
			"status": database.Eq,
			"total":  database.Range,
		},
		Default:    "-created_at",
		MaxPerPage: 100,
	}

	type listReq struct {
		RawQuery string `header:"X-Raw-Query"`
	}
	type listResp struct {
		SQL string `json:"sql"`
	}

	r := chi.NewRouter()
	v := validate.New()
	r.Method("GET", "/orders", api.Handle(v, api.Op{Summary: "List orders"}, func(ctx context.Context, in listReq) (listResp, error) {
		q, err := url.ParseQuery(in.RawQuery)
		if err != nil {
			return listResp{}, api.Problem(http.StatusBadRequest, "BAD_QUERY", "invalid query string")
		}
		qb, err := spec.Apply(database.NewQueryBuilder(nil).Table("orders"), q)
		if err != nil {
			return listResp{}, err
		}
		sqlStr, _, err := qb.ToSQL()
		if err != nil {
			return listResp{}, err
		}
		return listResp{SQL: sqlStr}, nil
	}))

	for _, tc := range []struct {
		name     string
		rawQuery string
		wantCode int
	}{
		{name: "valid sort and filter", rawQuery: "sort=-created_at&status=paid&total_min=100", wantCode: http.StatusOK},
		{name: "unlisted column", rawQuery: "password=secret", wantCode: http.StatusBadRequest},
		{name: "operator injection in value", rawQuery: "total_min=100+OR+1=1", wantCode: http.StatusBadRequest},
		{name: "SQL injection in sort", rawQuery: "sort=created_at%3BDROP+TABLE+orders", wantCode: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/orders?"+tc.rawQuery, nil)
			req.Header.Set("X-Raw-Query", tc.rawQuery)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantCode == http.StatusBadRequest {
				if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
					t.Fatalf("Content-Type = %q, want application/problem+json", ct)
				}
				var body api.ProblemDetails
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal 400 body: %v", err)
				}
				if body.Code != "INVALID_LIST_PARAM" || body.Status != http.StatusBadRequest {
					t.Fatalf("problem = %+v, want INVALID_LIST_PARAM", body)
				}
			}
		})
	}
}

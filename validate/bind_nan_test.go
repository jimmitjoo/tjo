package validate

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A float field takes a number, not NaN or an infinity, from a form, as it
// cannot from JSON (#546).
func TestAFormFloatRefusesNaNAndInfinities(t *testing.T) {
	type form struct {
		Price float64   `form:"price"`
		Ratio *float32  `form:"ratio"`
		Rates []float64 `form:"rates"`
	}
	var got form
	var gotErr error
	r := chi.NewRouter()
	r.Post("/", func(w http.ResponseWriter, r *http.Request) {
		got = form{}
		gotErr = Decode(r, &got)
	})
	post := func(v url.Values) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	for _, bad := range []string{"NaN", "nan", "Inf", "+inf", "-Inf", "infinity", "-Infinity", "1e400", "0x1p5000"} {
		for _, field := range []string{"price", "ratio", "rates"} {
			post(url.Values{field: {bad}})
			var errs Errors
			if !errors.As(gotErr, &errs) || errs[field] == "" {
				t.Errorf("%s=%q: err %v, form %+v", field, bad, gotErr, got)
			}
		}
	}
	post(url.Values{"price": {"12.50"}, "ratio": {"0.5"}, "rates": {"1", "-2.25", "1e10"}})
	if gotErr != nil || got.Price != 12.5 || got.Ratio == nil || *got.Ratio != 0.5 || len(got.Rates) != 3 || got.Rates[2] != 1e10 {
		t.Errorf("numbers: err %v, form %+v", gotErr, got)
	}
}

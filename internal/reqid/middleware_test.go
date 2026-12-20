package reqid

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// seen runs one request through Middleware and returns the ID the handler
// saw in its context.
func seen(t *testing.T, header string) string {
	t.Helper()
	var got string
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = From(r.Context())
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if header != "" {
		r.Header.Set(Header, header)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
	return got
}

func TestMiddlewareGivesEveryRequestAnIDAsChiDid(t *testing.T) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "localhost"
	}
	// chi's format: host/<10 base62>-<counter, at least six digits>.
	shape := regexp.MustCompile(`^` + regexp.QuoteMeta(host) + `/[0-9A-Za-z]{10}-\d{6,}$`)
	a, b := seen(t, ""), seen(t, "")
	if !shape.MatchString(a) || !shape.MatchString(b) {
		t.Fatalf("ids %q and %q, want host/random-000001", a, b)
	}
	if a == b {
		t.Fatalf("two requests got the same id %q", a)
	}
	if prefix := func(s string) string { return s[:strings.LastIndex(s, "-")] }; prefix(a) != prefix(b) {
		t.Errorf("one process, two prefixes: %q and %q", a, b)
	}
}

func TestMiddlewareKeepsAnIncomingIDItCanLog(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		kept         bool
	}{
		{"a proxy's id", "edge-7f3a9c/42", true},
		{"a uuid", "0d6b2c1e-3f4a-4b5c-8d9e-0a1b2c3d4e5f", true},
		{"128 characters", strings.Repeat("a", 128), true},
		{"129 characters", strings.Repeat("a", 129), false},
		{"a newline", "abc\nlevel=error msg=forged", false},
		{"a space", "abc def", false},
		{"not ascii", "abc\u00e9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := seen(t, tc.header)
			if tc.kept && got != tc.header {
				t.Errorf("id %q, want the incoming %q", got, tc.header)
			}
			if !tc.kept && (got == tc.header || got == "") {
				t.Errorf("id %q, want a generated one in place of %q", got, tc.header)
			}
		})
	}
}

// An application's api router mounted in its main router runs the
// middleware twice: the request keeps the outer router's ID, so its log
// lines and activity rows share one (#596).
func TestMiddlewareKeepsTheIDOfAnOuterRouter(t *testing.T) {
	var outer, inner string
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outer = From(r.Context())
		Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inner = From(r.Context())
		})).ServeHTTP(w, r)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if outer == "" || inner != outer {
		t.Errorf("the inner router saw %q, the outer one %q: want the same id", inner, outer)
	}
}

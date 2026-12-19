package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func limitedByAPIKey(auth func(http.Handler) http.Handler) http.Handler {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	var h http.Handler = RateLimitMiddleware(NewTokenBucket(2, 2, time.Minute), APIKeyFunc)(ok)
	if auth != nil {
		h = auth(h)
	}
	return h
}

func through(h http.Handler, n int, key func(i int) string) int {
	passed := 0
	for i := 0; i < n; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		req.Header.Set("X-API-Key", key(i))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			passed++
		}
	}
	return passed
}

// APIKeyFunc keyed on the X-API-Key header before anything had checked it,
// so one client sending a new invented key per request got a new bucket per
// request (#347).
func TestAnInventedAPIKeyDoesNotGetItsOwnBucket(t *testing.T) {
	passed := through(limitedByAPIKey(nil), 10, func(i int) string { return fmt.Sprintf("made-up-%d", i) })
	if passed > 2 {
		t.Fatalf("%d of 10 requests from one peer got through a limit of 2", passed)
	}
}

// After authentication says which key it is, each verified key has its own
// bucket, whatever address it comes from.
func TestAVerifiedAPIKeyHasItsOwnBucket(t *testing.T) {
	verify := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id, ok := strings.CutPrefix(r.Header.Get("X-API-Key"), "valid-"); ok {
				r = r.WithContext(WithVerifiedAPIKey(r.Context(), id))
			}
			next.ServeHTTP(w, r)
		})
	}
	h := limitedByAPIKey(verify)
	if got := through(h, 3, func(int) string { return "valid-a" }); got != 2 {
		t.Fatalf("key a: %d of 3 through, want 2", got)
	}
	if got := through(h, 3, func(int) string { return "valid-b" }); got != 2 {
		t.Fatalf("key b shares a's bucket: %d of 3 through, want 2", got)
	}
}

func TestTheBucketKeyIsNotTheRawKey(t *testing.T) {
	long := strings.Repeat("k", 4096)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r = r.WithContext(WithVerifiedAPIKey(r.Context(), long))
	key := APIKeyFunc(r)
	if strings.Contains(key, "kkkk") || len(key) > 64 {
		t.Fatalf("bucket key %q... (%d bytes) holds the key itself", key[:min(len(key), 20)], len(key))
	}
}
